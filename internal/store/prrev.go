package store

import (
	"context"
	"database/sql"
	"time"
)

// PRRevision is one version of a pull request's head.
type PRRevision struct {
	N         int
	HeadSHA   string
	BaseSHA   string // merge base with the base branch when pushed
	PusherID  int64
	Pusher    string
	CreatedAt time.Time
}

// AddPRRevision records a new head unless it equals the latest revision;
// it returns the number of the latest revision.
func (s *Store) AddPRRevision(ctx context.Context, issueID int64, head, base string, pusherID int64) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int
	var last string
	err = tx.QueryRowContext(ctx, `SELECT n, head_sha FROM pr_revisions WHERE issue_id=? ORDER BY n DESC LIMIT 1`, issueID).Scan(&n, &last)
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	if last == head {
		return n, nil
	}
	var pusher any
	if pusherID > 0 {
		pusher = pusherID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pr_revisions(issue_id,n,head_sha,base_sha,pusher_id,created_at) VALUES (?,?,?,?,?,?)`,
		issueID, n+1, head, base, pusher, now()); err != nil {
		return 0, err
	}
	return n + 1, tx.Commit()
}

// PRRevisions lists a pull request's revisions, oldest first.
func (s *Store) PRRevisions(ctx context.Context, issueID int64) ([]PRRevision, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT r.n, r.head_sha, r.base_sha, COALESCE(r.pusher_id,0), COALESCE(u.name,''), r.created_at
		FROM pr_revisions r LEFT JOIN users u ON u.id=r.pusher_id WHERE r.issue_id=? ORDER BY r.n`, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PRRevision
	for rows.Next() {
		var r PRRevision
		var ts int64
		if err := rows.Scan(&r.N, &r.HeadSHA, &r.BaseSHA, &r.PusherID, &r.Pusher, &ts); err != nil {
			return nil, err
		}
		r.CreatedAt = time.Unix(ts, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// OpenPRsForBase lists open pull requests into repoID's branch (the PRs
// stacked on a PR whose head is that branch).
func (s *Store) OpenPRsForBase(ctx context.Context, repoID int64, branch string) ([]*Issue, error) {
	rows, err := s.read.QueryContext(ctx, issueSelect+` WHERE i.state='open' AND i.repo_id=? AND p.base_branch=? ORDER BY i.number`, repoID, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Issue
	for rows.Next() {
		i, err := scanIssue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// OpenPRsForBaseRecent lists up to limit open pull requests targeting repoID's
// branch, most recently updated first.
func (s *Store) OpenPRsForBaseRecent(ctx context.Context, repoID int64, branch string, limit int) ([]*Issue, error) {
	rows, err := s.read.QueryContext(ctx, issueSelect+` WHERE i.state='open' AND i.repo_id=? AND p.base_branch=? ORDER BY i.updated_at DESC, i.number DESC LIMIT ?`, repoID, branch, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Issue
	for rows.Next() {
		i, err := scanIssue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// SetPRBase retargets a pull request to another base branch.
func (s *Store) SetPRBase(ctx context.Context, issueID int64, branch string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pull_requests SET base_branch=? WHERE issue_id=?`, branch, issueID)
	return err
}

// recentPush is how long AddRecentPush is remembered.
const recentPush = 24 * time.Hour

// RecentPush is a branch that somebody pushed to lately.
type RecentPush struct {
	Branch string
	At     time.Time
}

// AddRecentPush remembers for a day that a user pushed to a branch.
func (s *Store) AddRecentPush(ctx context.Context, userID, repoID int64, branch string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM recent_pushes WHERE created_at<?`, time.Now().Add(-recentPush).Unix()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO recent_pushes(user_id,repo_id,branch,created_at) VALUES (?,?,?,?)
		ON CONFLICT(user_id,repo_id,branch) DO UPDATE SET created_at=excluded.created_at`, userID, repoID, branch, now())
	return err
}

// RecentPushes returns the branches of a repository that a user pushed to in
// the last day, newest first, without those that have an open pull request.
func (s *Store) RecentPushes(ctx context.Context, userID, repoID int64, limit int) ([]RecentPush, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT branch, created_at FROM recent_pushes rp
		WHERE user_id=? AND repo_id=? AND created_at>=? AND NOT EXISTS (
			SELECT 1 FROM pull_requests p JOIN issues i ON i.id=p.issue_id
			WHERE p.head_repo_id=rp.repo_id AND p.head_branch=rp.branch AND i.state='open')
		ORDER BY created_at DESC, branch LIMIT ?`, userID, repoID, time.Now().Add(-recentPush).Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecentPush
	for rows.Next() {
		var p RecentPush
		var at int64
		if err := rows.Scan(&p.Branch, &at); err != nil {
			return nil, err
		}
		p.At = time.Unix(at, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// HadPR says whether this version of a branch was in a pull request before.
func (s *Store) HadPR(ctx context.Context, repoID int64, branch, sha string) (had bool, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pull_requests WHERE head_repo_id=? AND head_branch=? AND head_sha=?)`, repoID, branch, sha).Scan(&had)
	return had, err
}
