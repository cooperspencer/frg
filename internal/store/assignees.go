package store

import (
	"context"
	"fmt"
	"strings"
)

// MaxAssignees is how many people can be assigned to an issue or pull request.
const MaxAssignees = 16

// Assign changes who is responsible for an issue or pull request, and puts an
// event into the inboxes of those it is about, except the actor. It returns
// the names of those who weren't assigned before, or were. summary is for both;
// without a change nothing happens.
func (s *Store) Assign(ctx context.Context, i *Issue, actorID int64, add, remove []*User, summary func(added, removed []string) string) (added, removed []string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	t := now()
	var ids []any
	change := func(u *User, names *[]string, q string, args ...any) error {
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n > 0 {
			*names, ids = append(*names, u.Name), append(ids, u.ID)
		}
		return err
	}
	for _, u := range remove {
		if err := change(u, &removed, `DELETE FROM issue_assignees WHERE issue_id=? AND user_id=?`, i.ID, u.ID); err != nil {
			return nil, nil, err
		}
	}
	for _, u := range add {
		if err := change(u, &added, `INSERT INTO issue_assignees(issue_id,user_id,assigned_by,created_at) VALUES (?,?,?,?)
			ON CONFLICT(issue_id,user_id) DO NOTHING`, i.ID, u.ID, orNull(actorID), t); err != nil {
			return nil, nil, err
		}
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_assignees WHERE issue_id=?`, i.ID).Scan(&n); err != nil {
		return nil, nil, err
	}
	if n > MaxAssignees && len(added) > 0 {
		return nil, nil, fmt.Errorf("at most %d people can be assigned", MaxAssignees)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`, t, i.ID); err != nil {
		return nil, nil, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO events(repo_id,actor_id,kind,summary,created_at) VALUES (?,?,'assign',?,?)`, i.RepoID, orNull(actorID), summary(added, removed), t)
	if err != nil {
		return nil, nil, err
	}
	event, err := res.LastInsertId()
	if err != nil {
		return nil, nil, err
	}
	args := append([]any{event, ReasonAssigned, i.RepoID, actorID}, ids...)
	if _, err := tx.ExecContext(ctx, `INSERT INTO notifications(user_id,event_id,reason) SELECT u.id, ?, ? FROM users u JOIN repos r ON r.id=?
		WHERE u.id<>? AND u.id IN (?`+strings.Repeat(",?", len(ids)-1)+`) AND `+userCanReadRepoSQL, args...); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	s.emailNotifications(ctx, event)
	return added, removed, nil
}

// TakesPart reports whether a user wrote an issue or a comment in it, was asked
// for a review, mentioned or assigned, or watches it.
func (s *Store) TakesPart(ctx context.Context, userID, issueID int64) (bool, error) {
	var on bool
	err := s.read.QueryRowContext(ctx, `SELECT ? IN (`+takesPartSQL+`) IS TRUE`, append([]any{userID}, takesPartArgs(issueID)...)...).Scan(&on)
	return on, err
}

// Assignees names who is assigned to something in a repository, for a filter.
func (s *Store) Assignees(ctx context.Context, repoID int64, prs bool) ([]string, error) {
	return s.userNames(ctx, `WHERE u.id IN (SELECT a.user_id FROM issues i CROSS JOIN issue_assignees a ON a.issue_id=i.id WHERE i.repo_id=? AND i.is_pr=?)`, repoID, b2i(prs))
}

// IssueLabels lists the labels in use in a repository.
func (s *Store) IssueLabels(ctx context.Context, repoID int64, prs bool) ([]string, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT DISTINCT labels FROM issues WHERE repo_id=? AND is_pr=? AND labels<>''`, repoID, b2i(prs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, err
		}
		out = append(out, strings.Split(l, ",")...)
	}
	return sortedNames(out), rows.Err()
}
