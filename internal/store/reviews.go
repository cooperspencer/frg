package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MaxReviewRequests is how many people can be asked to review a pull request.
const MaxReviewRequests = 32

// ReviewRequest is somebody who was asked to review a pull request.
type ReviewRequest struct {
	UserID int64
	User   string
	By     string
	At     time.Time
	Answer string // the review since then: "" (still waiting) | approve | changes
}

// WantedReview is an open pull request that waits for somebody's review.
type WantedReview struct {
	Issue *Issue // without its body
	By    string
	At    time.Time
}

// reviewAnswerSQL is ReviewRequest.Answer for a request rr of a pull request p.
// As for merging, new commits void an approval, but not a request for changes.
const reviewAnswerSQL = `COALESCE((SELECT CASE WHEN c.review='changes' OR c.commit_sha=p.head_sha THEN c.review ELSE '' END
	FROM comments c WHERE c.issue_id=rr.issue_id AND c.author_id=rr.user_id AND c.id>rr.after_comment AND c.review IN ('approve','changes')
	ORDER BY c.id DESC LIMIT 1), '')`

// ReviewRequests lists who was asked to review a pull request.
func (s *Store) ReviewRequests(ctx context.Context, issueID int64) ([]ReviewRequest, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT u.id, u.name, COALESCE(b.name,'deleted'), rr.created_at, `+reviewAnswerSQL+`
		FROM review_requests rr JOIN pull_requests p ON p.issue_id=rr.issue_id JOIN users u ON u.id=rr.user_id
		LEFT JOIN users b ON b.id=rr.requested_by WHERE rr.issue_id=? ORDER BY u.name`, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewRequest
	for rows.Next() {
		var r ReviewRequest
		var at int64
		if err := rows.Scan(&r.UserID, &r.User, &r.By, &at, &r.Answer); err != nil {
			return nil, err
		}
		r.At = time.Unix(at, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RequestReviews asks users to review an open pull request and puts an event
// with the given summary into their inboxes, and only theirs. It leaves out, and
// doesn't notify again, who approved this version or was asked about it and
// hasn't answered. It returns the names of the others.
func (s *Store) RequestReviews(ctx context.Context, i *Issue, actorID int64, users []*User, summary func(names []string) string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var state, head string
	if err := tx.QueryRowContext(ctx, `SELECT i.state, p.head_sha FROM issues i JOIN pull_requests p ON p.issue_id=i.id WHERE i.id=?`, i.ID).Scan(&state, &head); err != nil {
		return nil, notFound(err)
	}
	if state != "open" {
		return nil, fmt.Errorf("the pull request is %s", state)
	}
	t := now()
	var names []string
	var ids []any
	for _, u := range users {
		ask, err := needsAsking(ctx, tx, i.ID, u.ID, head)
		if err != nil {
			return nil, err
		}
		if !ask {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_requests(issue_id,user_id,requested_by,head_sha,after_comment,created_at)
			VALUES (?,?,?,?,(SELECT COALESCE(MAX(id),0) FROM comments WHERE issue_id=?),?)
			ON CONFLICT(issue_id,user_id) DO UPDATE SET requested_by=excluded.requested_by, head_sha=excluded.head_sha,
				after_comment=excluded.after_comment, created_at=excluded.created_at`, i.ID, u.ID, orNull(actorID), head, i.ID, t); err != nil {
			return nil, err
		}
		names, ids = append(names, u.Name), append(ids, u.ID)
	}
	if len(names) == 0 {
		return nil, nil
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_requests WHERE issue_id=?`, i.ID).Scan(&n); err != nil {
		return nil, err
	}
	if n > MaxReviewRequests {
		return nil, fmt.Errorf("at most %d people can be asked to review a pull request", MaxReviewRequests)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO events(repo_id,actor_id,kind,summary,created_at) VALUES (?,?,'review',?,?)`, i.RepoID, orNull(actorID), summary(names), t)
	if err != nil {
		return nil, err
	}
	event, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO notifications(user_id,event_id,reason) VALUES (?,?,?)`, id, event, ReasonReview); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.emailNotifications(ctx, event)
	return names, nil
}

// needsAsking: not who approved this version of the pull request, or was asked
// about it and didn't answer yet.
func needsAsking(ctx context.Context, tx *sql.Tx, issueID, userID int64, head string) (bool, error) {
	var last int64
	var review, sha string
	err := tx.QueryRowContext(ctx, `SELECT id, review, commit_sha FROM comments WHERE issue_id=? AND author_id=? AND review IN ('approve','changes')
		ORDER BY id DESC LIMIT 1`, issueID, userID).Scan(&last, &review, &sha)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if review == "approve" && sha == head {
		return false, nil
	}
	var asked string
	var after int64
	err = tx.QueryRowContext(ctx, `SELECT head_sha, after_comment FROM review_requests WHERE issue_id=? AND user_id=?`, issueID, userID).Scan(&asked, &after)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return asked != head || last > after, err
}

// WithdrawReviewRequest reports whether there was one.
func (s *Store) WithdrawReviewRequest(ctx context.Context, issueID, userID int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM review_requests WHERE issue_id=? AND user_id=?`, issueID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ReviewsWanted lists the open pull requests that wait for a user's review, in
// all repositories, the longest waiting first. Callers check that the user may
// still see them.
func (s *Store) ReviewsWanted(ctx context.Context, userID int64, limit int) ([]WantedReview, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT rr.issue_id, COALESCE(b.name,'deleted'), rr.created_at
		FROM review_requests rr JOIN pull_requests p ON p.issue_id=rr.issue_id JOIN issues i ON i.id=rr.issue_id
		LEFT JOIN users b ON b.id=rr.requested_by
		WHERE rr.user_id=? AND i.state='open' AND `+reviewAnswerSQL+`='' ORDER BY rr.created_at, rr.issue_id LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var wanted []WantedReview
	var ids []string
	for rows.Next() {
		var id, at int64
		var w WantedReview
		if err := rows.Scan(&id, &w.By, &at); err != nil {
			return nil, err
		}
		w.Issue, w.At = &Issue{ID: id}, time.Unix(at, 0)
		wanted, ids = append(wanted, w), append(ids, fmt.Sprint(id))
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return nil, err
	}
	rows.Close()
	issues, err := s.read.QueryContext(ctx, strings.Replace(issueSelect, "i.body", "''", 1)+` WHERE i.id IN (`+strings.Join(ids, ",")+`)`)
	if err != nil {
		return nil, err
	}
	defer issues.Close()
	byID := map[int64]*Issue{}
	for issues.Next() {
		i, err := scanIssue(issues)
		if err != nil {
			return nil, err
		}
		i.Partial = true
		byID[i.ID] = i
	}
	if err := issues.Err(); err != nil {
		return nil, err
	}
	out := wanted[:0]
	for _, w := range wanted {
		if w.Issue = byID[w.Issue.ID]; w.Issue != nil { // deleted meanwhile
			out = append(out, w)
		}
	}
	return out, nil
}

// SuggestedReviewers names people with write access to a repository, except one.
// Site admins who have nothing to do with it aren't among them.
func (s *Store) SuggestedReviewers(ctx context.Context, r *Repo, except int64, limit int) ([]string, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT u.name FROM users u WHERE u.id IN (
			SELECT id FROM users WHERE id=?
			UNION SELECT user_id FROM org_members WHERE org_id=?
			UNION SELECT user_id FROM collaborators WHERE repo_id=? AND role IN ('write','admin'))
		AND u.is_org=0 AND u.suspended=0 AND u.id<>? ORDER BY u.name LIMIT ?`, r.OwnerID, r.OwnerID, r.ID, except, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}
