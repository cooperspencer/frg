package store

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/refs"
)

type Issue struct {
	ID        int64
	RepoID    int64
	Number    int64
	AuthorID  int64
	Author    string
	Title     string
	Body      string
	State     string // open | closed | merged
	IsPR      bool
	Labels    []string
	Assignees []string // names of who is responsible for it
	Comments  int
	CreatedAt time.Time
	// BoardColumn is the board column id (0 = none yet) and BoardPos the
	// position inside it; see Forge.Board.
	BoardColumn int64
	BoardPos    int
	UpdatedAt   time.Time
	Partial     bool // read without its body, see IssueFilter.NoBody

	PR *PullRequest // populated for pull requests
}

type PullRequest struct {
	HeadRepoID int64
	HeadRepo   string // owner/name
	HeadBranch string
	BaseBranch string
	HeadSHA    string
	MergeSHA   string
	MergedBy   string
	Draft      bool // not ready to be merged
}

// Status is the state to show: that of the issue, or "draft" for an open pull
// request that is one.
func (i *Issue) Status() string {
	if i.PR != nil && i.PR.Draft && i.State == "open" {
		return "draft"
	}
	return i.State
}

const issueSelect = `SELECT i.id, i.repo_id, i.number, COALESCE(i.author_id,0), COALESCE(u.name,'deleted'), i.title, i.body, i.state, i.is_pr, i.labels,
	(SELECT COUNT(*) FROM comments c WHERE c.issue_id=i.id), i.created_at, i.updated_at,
	COALESCE(p.head_repo_id,0), COALESCE(hu.name || '/' || hr.name,''), COALESCE(p.head_branch,''), COALESCE(p.base_branch,''),
	COALESCE(p.head_sha,''), COALESCE(p.merge_sha,''), COALESCE(mu.name,''), COALESCE(p.draft,0)=1, i.board_column, i.board_pos,
	(SELECT COALESCE(group_concat(x.name),'') FROM issue_assignees a JOIN users x ON x.id=a.user_id WHERE a.issue_id=i.id)
	FROM issues i LEFT JOIN users u ON u.id=i.author_id
	LEFT JOIN pull_requests p ON p.issue_id=i.id
	LEFT JOIN repos hr ON hr.id=p.head_repo_id LEFT JOIN users hu ON hu.id=hr.owner_id
	LEFT JOIN users mu ON mu.id=p.merged_by`

func scanIssue(sc interface{ Scan(...any) error }) (*Issue, error) {
	var i Issue
	var labels, assignees string
	var c, u int64
	var pr PullRequest
	if err := sc.Scan(&i.ID, &i.RepoID, &i.Number, &i.AuthorID, &i.Author, &i.Title, &i.Body, &i.State, &i.IsPR, &labels,
		&i.Comments, &c, &u, &pr.HeadRepoID, &pr.HeadRepo, &pr.HeadBranch, &pr.BaseBranch, &pr.HeadSHA, &pr.MergeSHA, &pr.MergedBy, &pr.Draft, &i.BoardColumn, &i.BoardPos, &assignees); err != nil {
		return nil, notFound(err)
	}
	if labels != "" {
		i.Labels = strings.Split(labels, ",")
	}
	if assignees != "" {
		i.Assignees = sortedNames(strings.Split(assignees, ","))
	}
	i.CreatedAt, i.UpdatedAt = time.Unix(c, 0), time.Unix(u, 0)
	if i.IsPR {
		i.PR = &pr
	}
	return &i, nil
}

// sortedNames sorts names without regard to case, and drops duplicates.
func sortedNames(names []string) []string {
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(strings.Compare(strings.ToLower(a), strings.ToLower(b)), strings.Compare(a, b))
	})
	return slices.Compact(names)
}

func nextNumber(ctx context.Context, tx *sql.Tx, repoID int64) (int64, error) {
	var n int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(number),0)+1 FROM issues WHERE repo_id=?`, repoID).Scan(&n)
	return n, err
}

func (s *Store) CreateIssue(ctx context.Context, repoID, authorID int64, title, body string, labels ...string) (*Issue, error) {
	return s.createIssue(ctx, repoID, authorID, title, body, labels, nil)
}

func (s *Store) CreatePullRequest(ctx context.Context, repoID, authorID int64, title, body string, pr PullRequest) (*Issue, error) {
	return s.createIssue(ctx, repoID, authorID, title, body, nil, &pr)
}

func (s *Store) createIssue(ctx context.Context, repoID, authorID int64, title, body string, labels []string, pr *PullRequest) (*Issue, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, fmt.Errorf("title is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	n, err := nextNumber(ctx, tx, repoID)
	if err != nil {
		return nil, err
	}
	t := now()
	res, err := tx.ExecContext(ctx, `INSERT INTO issues(repo_id,number,author_id,title,body,is_pr,labels,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		repoID, n, authorID, title, body, b2i(pr != nil), strings.Join(labels, ","), t, t)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	if pr != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pull_requests(issue_id,head_repo_id,head_branch,base_branch,head_sha,draft) VALUES (?,?,?,?,?,?)`,
			id, pr.HeadRepoID, pr.HeadBranch, pr.BaseBranch, pr.HeadSHA, b2i(pr.Draft)); err != nil {
			return nil, err
		}
		if err := addCloses(ctx, tx, id, repoID, refs.Closing(body)); err != nil {
			return nil, err
		}
	}
	if err := useAttachments(ctx, tx, id, 0, authorID, body); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.IssueByNumber(ctx, repoID, n)
}

func (s *Store) IssueByID(ctx context.Context, id int64) (*Issue, error) {
	return scanIssue(s.read.QueryRowContext(ctx, issueSelect+` WHERE i.id=?`, id))
}

func (s *Store) IssueByNumber(ctx context.Context, repoID, number int64) (*Issue, error) {
	return scanIssue(s.read.QueryRowContext(ctx, issueSelect+` WHERE i.repo_id=? AND i.number=?`, repoID, number))
}

// likeText escapes text for a pattern of LIKE … ESCAPE '\'.
var likeText = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

type IssueFilter struct {
	Limit, Offset int
	PRs           bool   // list pull requests instead of issues
	State         string // "" = all, open, closed (closed includes merged)
	Query         string
	Labels        []string // all of them
	Assignee      string   // name
	Unassigned    bool     // nobody is assigned
	NoBody        bool     // leave Issue.Body empty: lists don't show it, and it can be large
}

func (f IssueFilter) where(repoID int64) (string, []any) {
	q := ` WHERE i.repo_id=? AND i.is_pr=?`
	args := []any{repoID, b2i(f.PRs)}
	switch f.State {
	case "open":
		q += ` AND i.state='open'`
	case "closed":
		q += ` AND i.state IN ('closed','merged')`
	}
	if f.Query != "" {
		query := f.Query
		if len(query) > 256 {
			query = query[:256]
		}
		q += ` AND (i.title LIKE ? ESCAPE '\' OR i.body LIKE ? ESCAPE '\')`
		like := "%" + likeText.Replace(query) + "%"
		args = append(args, like, like)
	}
	for _, l := range f.Labels {
		q += ` AND ',' || i.labels || ',' LIKE ? ESCAPE '\'`
		args = append(args, "%,"+likeText.Replace(l)+",%")
	}
	if f.Assignee != "" {
		q += ` AND i.id IN (SELECT a.issue_id FROM issue_assignees a JOIN users x ON x.id=a.user_id WHERE x.name=?)`
		args = append(args, f.Assignee)
	}
	if f.Unassigned {
		q += ` AND NOT EXISTS (SELECT 1 FROM issue_assignees a WHERE a.issue_id=i.id)`
	}
	return q, args
}

func (s *Store) CountIssues(ctx context.Context, repoID int64, f IssueFilter) (int, error) {
	where, args := f.where(repoID)
	var count int
	err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM issues i`+where, args...).Scan(&count)
	return count, err
}

func (s *Store) ListIssues(ctx context.Context, repoID int64, f IssueFilter) ([]*Issue, error) {
	where, args := f.where(repoID)
	sel := issueSelect
	if f.NoBody {
		sel = strings.Replace(sel, "i.body", "''", 1)
	}
	q := sel + where + ` ORDER BY i.number DESC`
	if f.Limit > 0 {
		q += ` LIMIT ? OFFSET ?`
		args = append(args, f.Limit, f.Offset)
	}
	rows, err := s.read.QueryContext(ctx, q, args...)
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
		i.Partial = f.NoBody
		out = append(out, i)
	}
	return out, rows.Err()
}

// OpenPRsForBranch finds open PRs whose head is repoID:branch (used to update head SHA on push).
func (s *Store) OpenPRsForHead(ctx context.Context, headRepoID int64, branch string) ([]*Issue, error) {
	rows, err := s.read.QueryContext(ctx, issueSelect+` WHERE i.state='open' AND p.head_repo_id=? AND p.head_branch=?`, headRepoID, branch)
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

// UpdateIssue saves the title, body and labels as editorID wants them. The
// state has its own functions, so that an edit of an issue read earlier can't
// undo a merge.
func (s *Store) UpdateIssue(ctx context.Context, i *Issue, editorID int64) error {
	if i.Partial {
		return fmt.Errorf("issue #%d was read without its description", i.Number)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE issues SET title=?, body=?, labels=?, updated_at=? WHERE id=?`,
		i.Title, i.Body, strings.Join(i.Labels, ","), now(), i.ID); err != nil {
		return err
	}
	if i.IsPR {
		if err := updateCloses(ctx, tx, i); err != nil {
			return err
		}
	}
	if err := useAttachments(ctx, tx, i.ID, 0, editorID, i.Body); err != nil {
		return err
	}
	return tx.Commit()
}

// SetIssueState opens or closes an issue. It reports false, and changes
// nothing, if the issue is gone or is a merged pull request.
func (s *Store) SetIssueState(ctx context.Context, id int64, state string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE issues SET state=?, updated_at=? WHERE id=? AND state<>'merged'`, state, now(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetDraft changes whether an open pull request is a draft, and reports whether
// it did.
func (s *Store) SetDraft(ctx context.Context, issueID int64, draft bool) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE pull_requests SET draft=? WHERE issue_id=? AND draft<>?
		AND EXISTS (SELECT 1 FROM issues i WHERE i.id=issue_id AND i.state='open')`, b2i(draft), issueID, b2i(draft))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`, now(), issueID)
	return true, err
}

func (s *Store) SetPRHead(ctx context.Context, issueID int64, sha string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pull_requests SET head_sha=? WHERE issue_id=?`, sha, issueID)
	if err == nil {
		s.db.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`, now(), issueID)
	}
	return err
}

func (s *Store) MarkMerged(ctx context.Context, issueID, userID int64, mergeSHA string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE pull_requests SET merge_sha=?, merged_by=? WHERE issue_id=?`, mergeSHA, orNull(userID), issueID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auto_merges WHERE issue_id=?`, issueID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE issues SET state='merged', updated_at=? WHERE id=?`, now(), issueID); err != nil {
		return err
	}
	return tx.Commit()
}

// ------------------------------------------------------------------ comments

type Comment struct {
	ID        int64
	IssueID   int64
	AuthorID  int64
	Author    string
	Body      string
	Review    string // '' | approve | changes | comment
	Path      string
	Line      int
	CommitSHA string // PR head SHA at the time of a review
	CreatedAt time.Time
	EditedAt  time.Time // zero = never
	EditedBy  string

	ReplyTo    int64 // the comment that starts the thread this is a reply in, or 0
	ResolvedAt time.Time
	ResolvedBy string // who resolved the thread that this starts, "" if it is open
}

// StartsThread reports whether others can reply to c and resolve it.
func (c *Comment) StartsThread() bool { return c.Path != "" && c.ReplyTo == 0 }

// checkEmpty: only a verdict on a pull request says something without text.
func (c *Comment) checkEmpty() error {
	if strings.TrimSpace(c.Body) == "" && c.Review == "" {
		return fmt.Errorf("comment is empty")
	}
	return nil
}

func (s *Store) AddComment(ctx context.Context, c *Comment) error {
	if err := c.checkEmpty(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO comments(issue_id,author_id,body,review,path,line,commit_sha,created_at,reply_to) VALUES (?,?,?,?,?,?,?,?,?)`,
		c.IssueID, c.AuthorID, c.Body, c.Review, c.Path, c.Line, c.CommitSHA, now(), orNull(c.ReplyTo))
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	if err := useAttachments(ctx, tx, c.IssueID, id, c.AuthorID, c.Body); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`, now(), c.IssueID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.ID = id
	return nil
}

// UpdateComment saves the text of a comment, and nothing else of it, as
// editorID wants it.
func (s *Store) UpdateComment(ctx context.Context, c *Comment, editorID int64) error {
	if err := c.checkEmpty(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := now()
	res, err := tx.ExecContext(ctx, `UPDATE comments SET body=?, edited_at=?, edited_by=? WHERE id=? AND issue_id=?`, c.Body, t, orNull(editorID), c.ID, c.IssueID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := useAttachments(ctx, tx, c.IssueID, c.ID, editorID, c.Body); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`, t, c.IssueID); err != nil {
		return err
	}
	return tx.Commit()
}

// ThreadSize is how many comments an issue has, and their size in bytes.
func (s *Store) ThreadSize(ctx context.Context, issueID int64) (n int, size int64, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(octet_length(body)),0) FROM comments WHERE issue_id=?`, issueID).Scan(&n, &size)
	return n, size, err
}

func (s *Store) Comments(ctx context.Context, issueID int64) ([]Comment, error) {
	return s.comments(ctx, `c.issue_id=? ORDER BY c.id`, issueID)
}

// Comment returns a comment of an issue.
func (s *Store) Comment(ctx context.Context, issueID, id int64) (*Comment, error) {
	cs, err := s.comments(ctx, `c.id=? AND c.issue_id=?`, id, issueID)
	if err != nil {
		return nil, err
	}
	if len(cs) == 0 {
		return nil, ErrNotFound
	}
	return &cs[0], nil
}

func (s *Store) comments(ctx context.Context, where string, args ...any) ([]Comment, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT c.id, c.issue_id, COALESCE(c.author_id,0), COALESCE(u.name,'deleted'), c.body, c.review, c.path, c.line, c.commit_sha, c.created_at,
		c.edited_at, CASE WHEN c.edited_at>0 THEN COALESCE(e.name,'deleted') ELSE '' END,
		COALESCE(c.reply_to,0), c.resolved_at, CASE WHEN c.resolved_at>0 THEN COALESCE(d.name,'deleted') ELSE '' END
		FROM comments c LEFT JOIN users u ON u.id=c.author_id LEFT JOIN users e ON e.id=c.edited_by LEFT JOIN users d ON d.id=c.resolved_by WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Comment
	for rows.Next() {
		var c Comment
		var ts, edited, resolved int64
		if err := rows.Scan(&c.ID, &c.IssueID, &c.AuthorID, &c.Author, &c.Body, &c.Review, &c.Path, &c.Line, &c.CommitSHA, &ts, &edited, &c.EditedBy, &c.ReplyTo, &resolved, &c.ResolvedBy); err != nil {
			return nil, err
		}
		c.CreatedAt = time.Unix(ts, 0)
		if edited > 0 {
			c.EditedAt = time.Unix(edited, 0)
		}
		if resolved > 0 {
			c.ResolvedAt = time.Unix(resolved, 0)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ResolveThread marks the thread that a comment starts as resolved by a user, or
// as open. It keeps who resolved it first.
func (s *Store) ResolveThread(ctx context.Context, id, userID int64, resolved bool) error {
	q, args := `UPDATE comments SET resolved_at=0, resolved_by=NULL WHERE id=?`, []any{id}
	if resolved {
		q, args = `UPDATE comments SET resolved_at=?, resolved_by=? WHERE id=? AND resolved_at=0`, []any{now(), userID, id}
	}
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

// DismissPRApprovals invalidates prior approval reviews on issueID (e.g. when
// a stacked pull request is automatically retargeted onto a different base
// branch with stricter protection rules) while preserving comment history.
func (s *Store) DismissPRApprovals(ctx context.Context, issueID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE comments SET commit_sha='retargeted' WHERE issue_id=? AND review='approve'`, issueID)
	return err
}

// ------------------------------------------------------------------ releases

type Release struct {
	ID        int64
	RepoID    int64
	Tag       string
	Title     string
	Notes     string
	Author    string
	CreatedAt time.Time
}

func (s *Store) CreateRelease(ctx context.Context, repoID, authorID int64, tag, title, notes string) (*Release, error) {
	if title == "" {
		title = tag
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO releases(repo_id,tag,title,notes,author_id,created_at) VALUES (?,?,?,?,?,?)`,
		repoID, tag, title, notes, authorID, now())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("a release for %s already exists", tag)
		}
		return nil, err
	}
	return s.Release(ctx, repoID, tag)
}

func (s *Store) Releases(ctx context.Context, repoID int64) ([]*Release, error) {
	return s.releases(ctx, `r.repo_id=?`, repoID)
}

func (s *Store) releases(ctx context.Context, where string, args ...any) ([]*Release, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT r.id, r.repo_id, r.tag, r.title, r.notes, COALESCE(u.name,'deleted'), r.created_at
		FROM releases r LEFT JOIN users u ON u.id=r.author_id WHERE `+where+` ORDER BY r.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Release
	for rows.Next() {
		var r Release
		var ts int64
		if err := rows.Scan(&r.ID, &r.RepoID, &r.Tag, &r.Title, &r.Notes, &r.Author, &ts); err != nil {
			return nil, err
		}
		r.CreatedAt = time.Unix(ts, 0)
		out = append(out, &r)
	}
	return out, rows.Err()
}

func (s *Store) DeleteRelease(ctx context.Context, repoID int64, tag string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM releases WHERE repo_id=? AND tag=?`, repoID, tag)
	return err
}

// ------------------------------------------------------------------ events

type Event struct {
	ID        int64
	RepoID    int64
	Repo      string
	Actor     string
	Kind      string
	Summary   string
	CreatedAt time.Time
	Read      bool
	Reason    string // of a notification: why it was sent, see ReasonMentioned
}

// EmailRecipient is a user opted into email notifications for an event.
type EmailRecipient struct {
	UserID int64
	Name   string
	Email  string
	Reason string
}

// emailNotifications hands a new event to OnNotify, if somebody wants emails.
func (s *Store) emailNotifications(ctx context.Context, eventID int64) {
	if s.OnNotify == nil {
		return
	}
	if ev, rcpts, err := s.notificationEmailData(ctx, eventID); err == nil && len(rcpts) > 0 {
		s.OnNotify(ev, rcpts)
	}
}

// notificationEmailData loads the opted-in email recipients and event metadata
// for one newly created event. Only invoked when OnNotify is configured.
func (s *Store) notificationEmailData(ctx context.Context, eventID int64) (Event, []EmailRecipient, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT u.id, u.name, u.email, n.reason
		FROM notifications n
		JOIN users u ON u.id=n.user_id
		WHERE n.event_id=? AND u.is_org=0 AND u.suspended=0 AND u.email_notifications=1 AND trim(u.email)<>''`, eventID)
	if err != nil {
		return Event{}, nil, err
	}
	defer rows.Close()
	var rcpts []EmailRecipient
	for rows.Next() {
		var r EmailRecipient
		if err := rows.Scan(&r.UserID, &r.Name, &r.Email, &r.Reason); err != nil {
			return Event{}, nil, err
		}
		rcpts = append(rcpts, r)
	}
	if err := rows.Err(); err != nil || len(rcpts) == 0 {
		return Event{}, nil, err
	}
	var ev Event
	var ts int64
	err = s.read.QueryRowContext(ctx, eventSelect+` WHERE e.id=?`, eventID).
		Scan(&ev.ID, &ev.RepoID, &ev.Repo, &ev.Actor, &ev.Kind, &ev.Summary, &ts)
	if err != nil {
		return Event{}, nil, notFound(err)
	}
	ev.CreatedAt = time.Unix(ts, 0)
	return ev, rcpts, nil
}

// orNull is NULL for the ID 0.
func orNull(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

const eventSelect = `SELECT e.id, COALESCE(e.repo_id,0), COALESCE(ou.name || '/' || r.name,''), COALESCE(a.name,'system'), e.kind, e.summary, e.created_at
	FROM events e LEFT JOIN repos r ON r.id=e.repo_id LEFT JOIN users ou ON ou.id=r.owner_id LEFT JOIN users a ON a.id=e.actor_id`

func scanEvents(rows *sql.Rows, withRead bool) ([]Event, error) {
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var ts int64
		dst := []any{&e.ID, &e.RepoID, &e.Repo, &e.Actor, &e.Kind, &e.Summary, &ts}
		if withRead {
			dst = append(dst, &e.Read, &e.Reason)
		}
		if err := rows.Scan(dst...); err != nil {
			return nil, err
		}
		e.CreatedAt = time.Unix(ts, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) RepoEvents(ctx context.Context, repoID int64, limit int) ([]Event, error) {
	rows, err := s.read.QueryContext(ctx, eventSelect+` WHERE e.repo_id=? ORDER BY e.id DESC LIMIT ?`, repoID, limit)
	if err != nil {
		return nil, err
	}
	return scanEvents(rows, false)
}

// Feed returns recent events from repositories visible to u.
func (s *Store) Feed(ctx context.Context, u *User, limit int) ([]Event, error) {
	repos, err := s.VisibleRepos(ctx, u)
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	return s.FeedIn(ctx, repos, limit)
}

// FeedIn returns recent events restricted to repos.
func (s *Store) FeedIn(ctx context.Context, repos []*Repo, limit int) ([]Event, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	ids := make([]string, len(repos))
	for i, r := range repos {
		ids[i] = fmt.Sprint(r.ID)
	}
	rows, err := s.read.QueryContext(ctx, eventSelect+` WHERE e.repo_id IN (`+strings.Join(ids, ",")+`) ORDER BY e.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanEvents(rows, false)
}

func (s *Store) Notifications(ctx context.Context, userID int64, limit int) ([]Event, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT e.id, COALESCE(e.repo_id,0), COALESCE(ou.name || '/' || r.name,''), COALESCE(a.name,'system'), e.kind, e.summary, e.created_at, n.read, n.reason
		FROM notifications n
		JOIN events e ON e.id=n.event_id
		JOIN repos r ON r.id=e.repo_id
		JOIN users u ON u.id=n.user_id
		LEFT JOIN users ou ON ou.id=r.owner_id
		LEFT JOIN users a ON a.id=e.actor_id
		WHERE n.user_id=? AND `+userCanReadRepoSQL+`
		ORDER BY n.id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	return scanEvents(rows, true)
}

// NotificationsIn returns userID's notifications restricted to repos.
func (s *Store) NotificationsIn(ctx context.Context, userID int64, repos []*Repo, limit int) ([]Event, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	ids := make([]string, len(repos))
	for i, r := range repos {
		ids[i] = fmt.Sprint(r.ID)
	}
	rows, err := s.read.QueryContext(ctx, `SELECT e.id, COALESCE(e.repo_id,0), COALESCE(ou.name || '/' || r.name,''), COALESCE(a.name,'system'), e.kind, e.summary, e.created_at, n.read, n.reason
		FROM notifications n
		JOIN events e ON e.id=n.event_id
		JOIN repos r ON r.id=e.repo_id
		LEFT JOIN users ou ON ou.id=r.owner_id
		LEFT JOIN users a ON a.id=e.actor_id
		WHERE n.user_id=? AND e.repo_id IN (`+strings.Join(ids, ",")+`)
		ORDER BY n.id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	return scanEvents(rows, true)
}

func (s *Store) UnreadCount(ctx context.Context, userID int64) int {
	var n int
	s.read.QueryRowContext(ctx, `SELECT COUNT(*)
		FROM notifications n
		JOIN events e ON e.id=n.event_id
		JOIN repos r ON r.id=e.repo_id
		JOIN users u ON u.id=n.user_id
		WHERE n.user_id=? AND n.read=0 AND `+userCanReadRepoSQL, userID).Scan(&n)
	return n
}

// UnreadCountIn counts userID's unread notifications restricted to repos.
func (s *Store) UnreadCountIn(ctx context.Context, userID int64, repos []*Repo) int {
	if len(repos) == 0 {
		return 0
	}
	ids := make([]string, len(repos))
	for i, r := range repos {
		ids[i] = fmt.Sprint(r.ID)
	}
	var n int
	s.read.QueryRowContext(ctx, `SELECT COUNT(*)
		FROM notifications n
		JOIN events e ON e.id=n.event_id
		WHERE n.user_id=? AND n.read=0 AND e.repo_id IN (`+strings.Join(ids, ",")+`)`, userID).Scan(&n)
	return n
}

func (s *Store) MarkNotificationsRead(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE notifications SET read=1 WHERE user_id=?`, userID)
	return err
}

// ------------------------------------------------------------ activity graph

// Contribution is the number of a user's contributions in one 15-minute
// bucket starting at Timestamp (unix seconds).
type Contribution struct {
	Timestamp int64
	Count     int
}

// contributionKinds are the event kinds that count as something a user did:
// pipeline runs and settings or access changes don't.
const contributionKinds = `'push','tag','issue','pr','comment','release','wiki','repo','fork','package'`

// Contributions counts what actorID did since `since` in the repositories
// visible to viewer (nil = anonymous), in 15-minute buckets, oldest first.
// Events that only follow from another action ("PR #3 updated to …" after a
// push) aren't counted twice.
func (s *Store) Contributions(ctx context.Context, viewer *User, actorID int64, since time.Time) ([]Contribution, error) {
	repos, err := s.VisibleRepos(ctx, viewer)
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	return s.ContributionsIn(ctx, repos, actorID, since)
}

// ContributionsIn counts actorID's contributions restricted to repos.
func (s *Store) ContributionsIn(ctx context.Context, repos []*Repo, actorID int64, since time.Time) ([]Contribution, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	ids := make([]string, len(repos))
	for i, r := range repos {
		ids[i] = fmt.Sprint(r.ID)
	}
	rows, err := s.read.QueryContext(ctx, `SELECT created_at/900*900 AS b, COUNT(*) FROM events
		WHERE actor_id=? AND created_at>=? AND kind IN (`+contributionKinds+`) AND summary NOT LIKE 'PR #%'
		AND repo_id IN (`+strings.Join(ids, ",")+`) GROUP BY b ORDER BY b`, actorID, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Contribution
	for rows.Next() {
		var c Contribution
		if err := rows.Scan(&c.Timestamp, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CountOpen returns how many issues and pull requests of a repository are open.
func (s *Store) CountOpen(ctx context.Context, repoID int64) (issues, prs int, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT COALESCE(SUM(is_pr=0),0), COALESCE(SUM(is_pr=1),0) FROM issues WHERE repo_id=? AND state='open'`, repoID).
		Scan(&issues, &prs)
	return issues, prs, err
}
