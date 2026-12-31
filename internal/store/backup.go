package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// SchemaVersion is the version of the databases that this program writes.
func SchemaVersion() int { return len(migrations) }

// OpenCurrent opens a database, but doesn't create or upgrade it.
func OpenCurrent(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	return open(path, func(s *Store, path string) error {
		var v int
		if err := s.db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&v); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if v != len(migrations) {
			return fmt.Errorf("%s has schema version %d, and this version of frg uses %d: run the frg that the server runs", path, v, len(migrations))
		}
		s.schemaVer = v
		return nil
	})
}

// Snapshot writes a consistent copy of the database to dst, which must not
// exist. Others can go on reading and writing.
func (s *Store) Snapshot(ctx context.Context, dst string) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// VACUUM INTO accepts an existing file if it is empty
	_, err = s.db.DB.ExecContext(ctx, `VACUUM INTO ?`, dst)
	return err
}

// Check looks for damage in the database itself.
func (s *Store) Check(ctx context.Context) error {
	problems, err := s.strings(ctx, `PRAGMA integrity_check(20)`)
	if err != nil {
		return err
	}
	if len(problems) > 0 && problems[0] != "ok" {
		return errors.New(strings.Join(problems, "; "))
	}
	tables, err := s.strings(ctx, `SELECT DISTINCT "table" FROM pragma_foreign_key_check`)
	if err != nil {
		return err
	}
	if len(tables) > 0 {
		return fmt.Errorf("rows that belong to nothing in %s", strings.Join(tables, ", "))
	}
	return nil
}

// Ping reads from the database.
func (s *Store) Ping(ctx context.Context) error {
	var n int
	return s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n)
}

// PingWrite verifies that the writer connection can acquire a real SQLite
// write lock (detecting SQLITE_READONLY or a wedged writer without mutating
// data or growing the WAL).
func (s *Store) PingWrite(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	return tx.Rollback()
}

func (s *Store) strings(ctx context.Context, q string) ([]string, error) {
	rows, err := s.read.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// StoredObject is a file that is named after its content.
type StoredObject struct {
	ID   string // sha256:<hex> or, for LFS, <hex>
	Size int64
}

func (s *Store) AllPackageBlobs(ctx context.Context) ([]StoredObject, error) {
	return s.storedObjects(ctx, `SELECT digest, size FROM pkg_blobs`)
}

func (s *Store) AllLFSObjects(ctx context.Context) ([]StoredObject, error) {
	return s.storedObjects(ctx, `SELECT oid, size FROM lfs_objects`)
}

func (s *Store) storedObjects(ctx context.Context, q string) ([]StoredObject, error) {
	rows, err := s.read.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredObject
	for rows.Next() {
		var o StoredObject
		if err := rows.Scan(&o.ID, &o.Size); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// AllArtifacts lists the artifacts of all jobs.
func (s *Store) AllArtifacts(ctx context.Context) ([]Artifact, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, job_id, name, size, path, sha256, storage_key FROM artifacts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Artifact
	for rows.Next() {
		var a Artifact
		if err := rows.Scan(&a.ID, &a.JobID, &a.Name, &a.Size, &a.Path, &a.SHA256, &a.StorageKey); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
