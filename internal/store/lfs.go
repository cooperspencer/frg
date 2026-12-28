package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Git LFS object bookkeeping. The bytes live on disk (see forge/lfs.go); the
// database records which objects exist and which repositories may serve them.

// LFSObjectSize returns the size of an object that repoID may serve, or
// ErrNotFound if the repository has no such object.
func (s *Store) LFSObjectSize(ctx context.Context, repoID int64, oid string) (int64, error) {
	var n int64
	err := s.read.QueryRowContext(ctx, `SELECT o.size FROM lfs_repo_objects ro JOIN lfs_objects o ON o.oid=ro.oid
		WHERE ro.repo_id=? AND ro.oid=?`, repoID, oid).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return n, err
}

// LFSObjectKnown reports whether the object's bytes are stored at all (for
// any repository).
func (s *Store) LFSObjectKnown(ctx context.Context, oid string) bool {
	var one int
	return s.read.QueryRowContext(ctx, `SELECT 1 FROM lfs_objects WHERE oid=?`, oid).Scan(&one) == nil
}

// LinkLFSObject records a stored object and makes it servable by repoID.
func (s *Store) LinkLFSObject(ctx context.Context, repoID int64, oid string, size int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := now()
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO lfs_objects(oid,size,created_at) VALUES (?,?,?)`, oid, size, t); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO lfs_repo_objects(repo_id,oid,created_at) VALUES (?,?,?)`, repoID, oid, t); err != nil {
		return err
	}
	return tx.Commit()
}

// CopyLFSLinks lets repository to serve the given objects of repository from
// (all of them if oids is nil): used for forks and merged pull requests.
func (s *Store) CopyLFSLinks(ctx context.Context, from, to int64, oids []string) (int, error) {
	if oids == nil {
		res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO lfs_repo_objects(repo_id,oid,created_at)
			SELECT ?, oid, ? FROM lfs_repo_objects WHERE repo_id=?`, to, now(), from)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	total := 0
	for _, oid := range oids {
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO lfs_repo_objects(repo_id,oid,created_at)
			SELECT ?, oid, ? FROM lfs_repo_objects WHERE repo_id=? AND oid=?`, to, now(), from, oid)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}
	return total, tx.Commit()
}

// LFSUsage is the number and total size of objects repoID can serve.
func (s *Store) LFSUsage(ctx context.Context, repoID int64) (count int, bytes int64, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(o.size),0) FROM lfs_repo_objects ro
		JOIN lfs_objects o ON o.oid=ro.oid WHERE ro.repo_id=?`, repoID).Scan(&count, &bytes)
	return
}

// UnreferencedLFSObjects removes and returns objects no repository links to
// any more, so their files can be deleted.
func (s *Store) UnreferencedLFSObjects(ctx context.Context) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT oid FROM lfs_objects WHERE oid NOT IN (SELECT oid FROM lfs_repo_objects)`)
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		var oid string
		if err := rows.Scan(&oid); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, oid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, oid := range out {
		if _, err := tx.ExecContext(ctx, `DELETE FROM lfs_objects WHERE oid=?`, oid); err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}

// ------------------------------------------------------------------ LFS locks

// LFSLock is a Git LFS file lock held on a repository path.
type LFSLock struct {
	ID       int64
	RepoID   int64
	Path     string
	OwnerID  int64
	Owner    string
	LockedAt time.Time
}

const lfsLockSelect = `SELECT l.id, l.repo_id, l.path, l.owner_id, u.name, l.locked_at
	FROM lfs_locks l JOIN users u ON u.id=l.owner_id`

func scanLFSLock(sc interface{ Scan(...any) error }) (*LFSLock, error) {
	var l LFSLock
	var ts int64
	if err := sc.Scan(&l.ID, &l.RepoID, &l.Path, &l.OwnerID, &l.Owner, &ts); err != nil {
		return nil, notFound(err)
	}
	l.LockedAt = time.Unix(ts, 0).UTC()
	return &l, nil
}

// CreateLFSLock atomically inserts a lock for (repoID, path) or returns the
// existing lock with created=false if the path is already locked.
func (s *Store) CreateLFSLock(ctx context.Context, repoID, ownerID int64, path string) (lock *LFSLock, created bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	ts := now()
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO lfs_locks(repo_id, path, owner_id, locked_at) VALUES (?,?,?,?)`,
		repoID, path, ownerID, ts)
	if err != nil {
		return nil, false, err
	}
	n, _ := res.RowsAffected()
	if n == 1 {
		id, _ := res.LastInsertId()
		lock, err = scanLFSLock(tx.QueryRowContext(ctx, lfsLockSelect+` WHERE l.id=?`, id))
		if err != nil {
			return nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		return lock, true, nil
	}
	lock, err = scanLFSLock(tx.QueryRowContext(ctx, lfsLockSelect+` WHERE l.repo_id=? AND l.path=?`, repoID, path))
	if err != nil {
		return nil, false, err
	}
	return lock, false, nil
}

// LFSLockByID returns one lock belonging to repoID.
func (s *Store) LFSLockByID(ctx context.Context, repoID, id int64) (*LFSLock, error) {
	return scanLFSLock(s.read.QueryRowContext(ctx, lfsLockSelect+` WHERE l.id=? AND l.repo_id=?`, id, repoID))
}

// LFSLockByPath returns the active lock for path in repoID, if any.
func (s *Store) LFSLockByPath(ctx context.Context, repoID int64, path string) (*LFSLock, error) {
	return scanLFSLock(s.read.QueryRowContext(ctx, lfsLockSelect+` WHERE l.repo_id=? AND l.path=?`, repoID, path))
}

// ListLFSLocks returns active locks for repoID ordered by id, optionally
// filtered by id or path, with cursor-based pagination (afterID, limit).
// nextCursor is non-zero when more rows follow.
func (s *Store) ListLFSLocks(ctx context.Context, repoID int64, pathFilter string, idFilter, afterID int64, limit int) ([]*LFSLock, int64, error) {
	if limit <= 0 {
		limit = 100
	}
	if idFilter > 0 {
		l, err := s.LFSLockByID(ctx, repoID, idFilter)
		if errors.Is(err, ErrNotFound) {
			return nil, 0, nil
		}
		if err != nil {
			return nil, 0, err
		}
		if (pathFilter != "" && l.Path != pathFilter) || (afterID > 0 && l.ID <= afterID) {
			return nil, 0, nil
		}
		return []*LFSLock{l}, 0, nil
	}
	if pathFilter != "" {
		l, err := s.LFSLockByPath(ctx, repoID, pathFilter)
		if errors.Is(err, ErrNotFound) {
			return nil, 0, nil
		}
		if err != nil {
			return nil, 0, err
		}
		if afterID > 0 && l.ID <= afterID {
			return nil, 0, nil
		}
		return []*LFSLock{l}, 0, nil
	}
	rows, err := s.read.QueryContext(ctx, lfsLockSelect+` WHERE l.repo_id=? AND l.id>? ORDER BY l.id ASC LIMIT ?`, repoID, afterID, limit+1)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*LFSLock
	for rows.Next() {
		l, err := scanLFSLock(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var next int64
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].ID
	}
	return out, next, nil
}

// DeleteLFSLock removes a lock by id within repoID.
func (s *Store) DeleteLFSLock(ctx context.Context, repoID, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM lfs_locks WHERE id=? AND repo_id=?`, id, repoID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
