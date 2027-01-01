package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"time"
)

// Attachment is a file that somebody uploaded to show it in an issue, a pull
// request or a comment. Their texts refer to it by AttachmentPath and its UID.
type Attachment struct {
	ID        int64
	UID       string // random, 32 hex digits
	RepoID    int64
	AuthorID  int64
	Name      string
	Type      string // of pictures that browsers may show, else application/octet-stream
	Size      int64
	SHA256    string
	CreatedAt time.Time
	// Used: a description or comment refers to it. Until then, and after the
	// last one doesn't any more, only its author sees it.
	Used bool
}

// AttachmentPath is where the web UI serves attachments. It doesn't contain
// the repository, which can be renamed.
const AttachmentPath = "/-/attachments/"

var attachmentRe = regexp.MustCompile(`/-/attachments/([0-9a-f]{32})\b`)

// AttachmentUIDs returns the attachments that text refers to, each once.
func AttachmentUIDs(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range attachmentRe.FindAllStringSubmatch(text, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// AttachmentLimits are upper bounds for the attachments of a repository
// (0 = none).
type AttachmentLimits struct {
	RepoBytes   int64 // of everybody
	AuthorFiles int   // of the one who uploads
	AuthorBytes int64
}

var (
	ErrRepoAttachmentsFull   = errors.New("the attachments of this repository take all the space they may")
	ErrAuthorAttachmentsFull = errors.New("you have uploaded as many files to this repository as people without write access may")
)

// CheckAttachmentSpace reports whether size more bytes of an author fit.
func (s *Store) CheckAttachmentSpace(ctx context.Context, repoID, authorID, size int64, l AttachmentLimits) error {
	return attachmentSpace(ctx, s.read, repoID, authorID, size, l)
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func attachmentSpace(ctx context.Context, q queryer, repoID, authorID, size int64, l AttachmentLimits) error {
	if l == (AttachmentLimits{}) {
		return nil
	}
	var all, mine int64
	var files int
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(size),0), COALESCE(SUM(CASE WHEN author_id=? THEN size END),0), COUNT(CASE WHEN author_id=? THEN 1 END)
		FROM attachments WHERE repo_id=?`, authorID, authorID, repoID).Scan(&all, &mine, &files); err != nil {
		return err
	}
	switch {
	case l.RepoBytes > 0 && all+size > l.RepoBytes:
		return ErrRepoAttachmentsFull
	case l.AuthorFiles > 0 && files >= l.AuthorFiles, l.AuthorBytes > 0 && mine+size > l.AuthorBytes:
		return ErrAuthorAttachmentsFull
	}
	return nil
}

// AddAttachment records a file that nothing refers to yet.
func (s *Store) AddAttachment(ctx context.Context, a *Attachment, l AttachmentLimits) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := attachmentSpace(ctx, tx, a.RepoID, a.AuthorID, a.Size, l); err != nil {
		return err
	}
	t := now()
	res, err := tx.ExecContext(ctx, `INSERT INTO attachments(uid,repo_id,author_id,name,type,size,sha256,created_at,unused_since) VALUES (?,?,?,?,?,?,?,?,?)`,
		a.UID, a.RepoID, a.AuthorID, a.Name, a.Type, a.Size, a.SHA256, t, t)
	if err != nil {
		return err
	}
	a.ID, _ = res.LastInsertId()
	a.CreatedAt = time.Unix(t, 0)
	return tx.Commit()
}

const attachmentSelect = `SELECT id, uid, repo_id, COALESCE(author_id,0), name, type, size, sha256, created_at, unused_since=0 FROM attachments`

func scanAttachment(sc interface{ Scan(...any) error }) (*Attachment, error) {
	var a Attachment
	var t int64
	if err := sc.Scan(&a.ID, &a.UID, &a.RepoID, &a.AuthorID, &a.Name, &a.Type, &a.Size, &a.SHA256, &t, &a.Used); err != nil {
		return nil, notFound(err)
	}
	a.CreatedAt = time.Unix(t, 0)
	return &a, nil
}

func (s *Store) Attachment(ctx context.Context, uid string) (*Attachment, error) {
	return scanAttachment(s.read.QueryRowContext(ctx, attachmentSelect+` WHERE uid=?`, uid))
}

func (s *Store) attachments(ctx context.Context, where string, args ...any) ([]*Attachment, error) {
	rows, err := s.read.QueryContext(ctx, attachmentSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Attachment
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AllAttachments lists those of all repositories.
func (s *Store) AllAttachments(ctx context.Context) ([]*Attachment, error) {
	return s.attachments(ctx, ` ORDER BY id`)
}

// RepoAttachments lists those of a repository.
func (s *Store) RepoAttachments(ctx context.Context, repoID int64) ([]*Attachment, error) {
	return s.attachments(ctx, ` WHERE repo_id=?`, repoID)
}

// UnusedAttachments lists up to limit that nothing refers to since before t.
func (s *Store) UnusedAttachments(ctx context.Context, t time.Time, limit int) ([]*Attachment, error) {
	return s.attachments(ctx, ` WHERE unused_since>0 AND unused_since<? LIMIT ?`, t.Unix(), limit)
}

// DeleteUnusedAttachment deletes the record of an attachment, unless something
// refers to it again. It reports whether it did.
func (s *Store) DeleteUnusedAttachment(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM attachments WHERE id=? AND unused_since>0`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// useAttachments records which attachments the text of an issue (commentID 0)
// or of a comment refers to, now that editorID saved it. Files of another
// repository don't count, nor does an unused one of somebody else: whoever
// learns its address must not be able to publish it.
func useAttachments(ctx context.Context, tx *sql.Tx, issueID, commentID, editorID int64, text string) error {
	before := map[int64]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT attachment_id FROM attachment_uses WHERE issue_id=? AND comment_id=?`, issueID, commentID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		before[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, uid := range AttachmentUIDs(text) {
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM attachments WHERE uid=? AND repo_id=(SELECT repo_id FROM issues WHERE id=?) AND (unused_since=0 OR author_id=?)`,
			uid, issueID, editorID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if before[id] {
			delete(before, id)
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO attachment_uses(issue_id,comment_id,attachment_id) VALUES (?,?,?)`, issueID, commentID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET unused_since=0 WHERE id=?`, id); err != nil {
			return err
		}
	}
	for id := range before { // the text doesn't have them any more
		if _, err := tx.ExecContext(ctx, `DELETE FROM attachment_uses WHERE issue_id=? AND comment_id=? AND attachment_id=?`, issueID, commentID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET unused_since=? WHERE id=? AND NOT EXISTS (SELECT 1 FROM attachment_uses WHERE attachment_id=?)`,
			now(), id, id); err != nil {
			return err
		}
	}
	return nil
}
