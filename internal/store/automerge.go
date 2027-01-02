package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// AutoMerge is a request to merge a pull request once nothing is in the way.
type AutoMerge struct {
	IssueID      int64
	UserID       int64 // who asked, and merges it
	User         string
	Scopes       string   // of the token they asked with, see ParseScopes
	Repos        []string // that token is for
	Method       string
	HeadSHA      string // only this commit
	BaseBranch   string // only into this branch
	DeleteBranch bool
	CreatedAt    time.Time
}

// SetAutoMerge stores a, in place of an earlier request.
func (s *Store) SetAutoMerge(ctx context.Context, a *AutoMerge) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO auto_merges(issue_id,user_id,scopes,repos,method,head_sha,base_branch,delete_branch,created_at) VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(issue_id) DO UPDATE SET user_id=excluded.user_id, scopes=excluded.scopes, repos=excluded.repos, method=excluded.method,
			head_sha=excluded.head_sha, base_branch=excluded.base_branch, delete_branch=excluded.delete_branch, created_at=excluded.created_at`,
		a.IssueID, a.UserID, a.Scopes, strings.Join(a.Repos, " "), a.Method, a.HeadSHA, a.BaseBranch, b2i(a.DeleteBranch), now())
	return err
}

// AutoMerge returns the request for an open pull request, nil if there is none.
func (s *Store) AutoMerge(ctx context.Context, issueID int64) (*AutoMerge, error) {
	a := &AutoMerge{IssueID: issueID}
	var repos string
	var at int64
	err := s.read.QueryRowContext(ctx, `SELECT a.user_id, u.name, a.scopes, a.repos, a.method, a.head_sha, a.base_branch, a.delete_branch=1, a.created_at
		FROM auto_merges a JOIN users u ON u.id=a.user_id JOIN issues i ON i.id=a.issue_id WHERE a.issue_id=? AND i.state='open'`, issueID).
		Scan(&a.UserID, &a.User, &a.Scopes, &repos, &a.Method, &a.HeadSHA, &a.BaseBranch, &a.DeleteBranch, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	a.Repos, a.CreatedAt = strings.Fields(repos), time.Unix(at, 0)
	return a, err
}

// DeleteAutoMerge forgets a request and reports whether there was one.
func (s *Store) DeleteAutoMerge(ctx context.Context, issueID int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM auto_merges WHERE issue_id=?`, issueID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// AutoMerges lists the pull requests that are to be merged at a commit, or all
// if head is "".
func (s *Store) AutoMerges(ctx context.Context, head string) ([]int64, error) {
	where, args := ``, []any{}
	if head != "" {
		where, args = ` WHERE head_sha=?`, []any{head}
	}
	rows, err := s.read.QueryContext(ctx, `SELECT issue_id FROM auto_merges`+where+` ORDER BY issue_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// AutoMergeUser returns who waits for the checks of a commit of repoID to merge
// it, 0 if nobody does.
func (s *Store) AutoMergeUser(ctx context.Context, repoID int64, head string) (id int64, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT a.user_id FROM auto_merges a JOIN issues i ON i.id=a.issue_id
		WHERE a.head_sha=? AND i.repo_id=? AND i.state='open' LIMIT 1`, head, repoID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, err
}
