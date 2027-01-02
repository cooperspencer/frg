package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Why somebody is notified of an event.
const (
	ReasonWatching  = ""           // they watch the repository
	ReasonTakesPart = "takes_part" // in the issue or pull request
	ReasonMentioned = "mentioned"
	ReasonReview    = "review"     // they were asked for one
	ReasonAssigned  = "assigned"   // they are responsible for it now, or not any more
	ReasonAutoMerge = "auto_merge" // they asked for the merge that this is about
)

// Audience is who is notified of an event of an issue or pull request. Whoever
// caused it, can't read the repository, or doesn't watch the issue any more
// isn't (but is when mentioned).
type Audience int

const (
	// ForConversation: who watches the repository, takes part (wrote it or a
	// comment, was asked for a review, is assigned, was mentioned, or watches it), and is mentioned.
	ForConversation Audience = iota
	ForWatchers              // of the repository
	ForMentioned
)

// IssueEvent is an event of an issue or pull request.
type IssueEvent struct {
	ChangeID  int64 // see RecordChangeEvent
	RepoID    int64
	ActorID   int64
	IssueID   int64 // 0: of the repository
	Kind      string
	Summary   string
	Mentioned []string // names, which needn't exist
	For       Audience
	// Tell is a user who waits for this (0: nobody): they are told even if they
	// are the actor, as it can happen long after what they did.
	Tell int64
}

// RecordEvent stores an activity entry and notifies who watches the repository
// (excluding the actor).
func (s *Store) RecordEvent(ctx context.Context, repoID, actorID int64, kind, summary string) error {
	return s.RecordChangeEvent(ctx, 0, repoID, actorID, kind, summary)
}

// RecordChangeEvent is RecordEvent for a consequence of a ref change (0:
// none). The same event of the same change is recorded once.
func (s *Store) RecordChangeEvent(ctx context.Context, changeID, repoID, actorID int64, kind, summary string) error {
	return s.RecordIssueEvent(ctx, IssueEvent{ChangeID: changeID, RepoID: repoID, ActorID: actorID, Kind: kind, Summary: summary, For: ForWatchers})
}

// takesPartSQL selects the users who take part in an issue (see takesPartArgs).
const takesPartSQL = `SELECT author_id FROM issues WHERE id=?
	UNION SELECT author_id FROM comments WHERE issue_id=?
	UNION SELECT user_id FROM review_requests WHERE issue_id=?
	UNION SELECT user_id FROM issue_assignees WHERE issue_id=?
	UNION SELECT user_id FROM issue_watches WHERE issue_id=? AND watching=1`

func takesPartArgs(issueID int64) []any { return []any{issueID, issueID, issueID, issueID, issueID} }

// RecordIssueEvent stores an activity entry and notifies each person once, with
// the most personal reason. Who is mentioned takes part from then on.
func (s *Store) RecordIssueEvent(ctx context.Context, e IssueEvent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO events(repo_id,actor_id,kind,summary,created_at,change_id) VALUES (?,?,?,?,?,?)
		ON CONFLICT(change_id, repo_id, kind, summary) WHERE change_id IS NOT NULL DO NOTHING`, e.RepoID, orNull(e.ActorID), e.Kind, e.Summary, now(), orNull(e.ChangeID))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	told := "" // leaves out who was told already; most events tell only watchers
	notify := func(reason, who string, args ...any) error {
		actor := e.ActorID
		if reason == ReasonAutoMerge {
			actor = 0
		}
		args = append(append([]any{id, reason, e.RepoID}, args...), actor)
		if told != "" {
			args = append(args, id)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO notifications(user_id,event_id,reason)
			SELECT u.id, ?, ? FROM users u JOIN repos r ON r.id=?
			WHERE `+who+` AND u.id<>? AND u.is_org=0 `+told+` AND `+userCanReadRepoSQL, args...)
		told = `AND NOT EXISTS (SELECT 1 FROM notifications n WHERE n.event_id=? AND n.user_id=u.id)`
		return err
	}
	if e.Tell != 0 {
		if err := notify(ReasonAutoMerge, "u.id=?", e.Tell); err != nil {
			return err
		}
	}
	if len(e.Mentioned) > 0 {
		in, args := inNames(e.Mentioned)
		if err := notify(ReasonMentioned, "u.name IN ("+in+")", args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO issue_watches(issue_id,user_id,watching)
			SELECT ?, user_id, 1 FROM notifications WHERE event_id=? ON CONFLICT(issue_id,user_id) DO NOTHING`, e.IssueID, id); err != nil {
			return err
		}
	}
	const unlessQuit = ` EXCEPT SELECT user_id FROM issue_watches WHERE issue_id=? AND watching=0)`
	if e.For == ForConversation {
		if err := notify(ReasonTakesPart, `u.id IN (`+takesPartSQL+unlessQuit, append(takesPartArgs(e.IssueID), e.IssueID)...); err != nil {
			return err
		}
	}
	if e.For != ForMentioned {
		who, args := `u.id IN (SELECT user_id FROM watches WHERE repo_id=?`, []any{e.RepoID}
		if e.IssueID != 0 {
			who, args = who+unlessQuit, append(args, e.IssueID)
		} else {
			who += `)`
		}
		if err := notify(ReasonWatching, who, args...); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emailNotifications(ctx, id)
	return nil
}

func inNames(names []string) (string, []any) {
	args := make([]any, len(names))
	for i, n := range names {
		args[i] = n
	}
	return "?" + strings.Repeat(",?", len(names)-1), args
}

// NewlyMentioned returns those of names who can be told that they were added to
// a text of an issue: not if they were mentioned in it before or don't watch it
// any more, so that edits can't notify somebody again and again.
func (s *Store) NewlyMentioned(ctx context.Context, repoID, issueID, actorID int64, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	in, args := inNames(names)
	return s.userNames(ctx, `JOIN repos r ON r.id=? WHERE u.name IN (`+in+`) AND u.id<>? AND u.is_org=0
		AND NOT EXISTS (SELECT 1 FROM issue_watches w WHERE w.issue_id=? AND w.user_id=u.id) AND `+userCanReadRepoSQL,
		append(append([]any{repoID}, args...), actorID, issueID)...)
}

// UserNames returns those of names that there are, as they are spelled.
func (s *Store) UserNames(ctx context.Context, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	in, args := inNames(names)
	return s.userNames(ctx, `WHERE u.name IN (`+in+`)`, args...)
}

func (s *Store) userNames(ctx context.Context, where string, args ...any) ([]string, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT u.name FROM users u `+where+` ORDER BY u.name`, args...)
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

// WatchIssue sets whether a user is notified of what happens in an issue or
// pull request, whatever else says so. Mentions get through in any case.
func (s *Store) WatchIssue(ctx context.Context, userID, issueID int64, on bool) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO issue_watches(issue_id,user_id,watching) VALUES (?,?,?)
		ON CONFLICT(issue_id,user_id) DO UPDATE SET watching=excluded.watching`, issueID, userID, b2i(on))
	return err
}

// WatchesIssue reports whether a user is notified of what happens in i.
func (s *Store) WatchesIssue(ctx context.Context, userID int64, i *Issue) (bool, error) {
	var on bool
	err := s.read.QueryRowContext(ctx, `SELECT watching=1 FROM issue_watches WHERE issue_id=? AND user_id=?`, i.ID, userID).Scan(&on)
	if !errors.Is(err, sql.ErrNoRows) {
		return on, err
	}
	err = s.read.QueryRowContext(ctx, `SELECT ? IN (`+takesPartSQL+` UNION SELECT user_id FROM watches WHERE repo_id=? AND user_id=?) IS TRUE`,
		append(append([]any{userID}, takesPartArgs(i.ID)...), i.RepoID, userID)...).Scan(&on)
	return on, err
}
