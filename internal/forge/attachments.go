package forge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
)

// Files in issues, pull requests and their comments. An upload comes first; the
// text then refers to it with Markdown, as to any other picture or link. The
// database keeps track of which texts do: whoever can read the repository can
// read those files. One that nothing refers to is only there for its author,
// and deleted after a day.

const (
	attachmentUnusedAge = 24 * time.Hour
	maxAttachmentName   = 200

	// People without write access can't upload more than this to a repository.
	maxGuestAttachments     = 100
	maxGuestAttachmentBytes = 100 << 20
)

var (
	ErrAttachmentsOff     = errors.New("attachments are turned off on this server (attachments.enabled)")
	ErrAttachmentTooLarge = errors.New("the file is too large")
)

// AttachmentTypes are the pictures that browsers may show. Everything else is
// only ever downloaded: SVG and HTML can contain scripts.
var AttachmentTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// MaxAttachmentBytes is the largest accepted file (0 = no limit).
func (f *Forge) MaxAttachmentBytes() int64 { return int64(f.Cfg.Attachments.MaxFileMB) << 20 }

func attachmentKey(uid string) string { return "attachments/" + uid[:2] + "/" + uid }

// IsPicture reports whether a is shown, not downloaded.
func IsPicture(a *store.Attachment) bool { return slices.Contains(AttachmentTypes, a.Type) }

// AttachmentMarkdown is the text that shows a, or links to it.
func AttachmentMarkdown(a *store.Attachment) string {
	label := strings.Map(func(r rune) rune { // without what means something in Markdown
		if strings.ContainsRune("[]\\`<>*|~&!", r) {
			return '_'
		}
		return r
	}, a.Name)
	s := "[" + label + "](" + store.AttachmentPath + a.UID + ")"
	if IsPicture(a) {
		s = "!" + s
	}
	return s
}

// LinkAttachments returns text with the whole URLs of attachments, for where
// people read it outside of the web UI.
func (f *Forge) LinkAttachments(text string) string {
	if !f.Cfg.Web.Enabled || f.Cfg.HTTP.PublicURL == "" {
		return text
	}
	return strings.ReplaceAll(text, "]("+store.AttachmentPath, "]("+f.Cfg.HTTP.PublicURL+store.AttachmentPath)
}

// attachmentName makes the name of an uploaded file harmless: some browsers
// send a path, and it ends up in headers, terminals and Markdown.
func attachmentName(name string) string {
	name = path.Base(strings.ReplaceAll(strings.ToValidUTF8(name, "_"), `\`, "/"))
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, name))
	if name == "" || name == "." || name == ".." || name == "/" {
		return "file"
	}
	if len(name) > maxAttachmentName { // keep the extension
		ext := path.Ext(name)
		if len(ext) > 20 {
			ext = ""
		}
		name = cutText(strings.TrimSuffix(name, ext), maxAttachmentName-len(ext)) + ext
	}
	return name
}

// AddAttachment stores a file for an issue, a pull request or a comment in r.
// Everybody who may open issues may do that. Put AttachmentMarkdown in the text
// to show it to others.
func (f *Forge) AddAttachment(ctx context.Context, actor *store.User, r *store.Repo, name string, body io.Reader) (*store.Attachment, error) {
	if !f.Cfg.Attachments.Enabled {
		return nil, ErrAttachmentsOff
	}
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) {
		return nil, ErrForbidden
	}
	acc := f.AccessLevel(ctx, actor, r)
	if acc < store.AccessRead {
		return nil, ErrForbidden
	}
	limits := store.AttachmentLimits{RepoBytes: int64(f.Cfg.Attachments.MaxRepoMB) << 20}
	if acc < store.AccessWrite {
		limits.AuthorFiles, limits.AuthorBytes = maxGuestAttachments, maxGuestAttachmentBytes
	}
	// before reading it, and again when its size is known
	if err := f.Store.CheckAttachmentSpace(ctx, r.ID, actor.ID, 1, limits); err != nil {
		return nil, err
	}
	dir := f.Cfg.Path("attachments", "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	in := body
	limit := f.MaxAttachmentBytes()
	if limit > 0 {
		in = io.LimitReader(body, limit+1)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), in)
	if err != nil {
		return nil, err
	}
	if limit > 0 && n > limit {
		return nil, fmt.Errorf("%w: at most %d MB", ErrAttachmentTooLarge, f.Cfg.Attachments.MaxFileMB)
	}
	if n == 0 {
		return nil, errors.New("the file is empty")
	}
	head := make([]byte, 512)
	m, err := tmp.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	// What the file is, not what its name or the browser says.
	typ := http.DetectContentType(head[:m])
	if !slices.Contains(AttachmentTypes, typ) {
		typ = "application/octet-stream"
	}
	uid := make([]byte, 16)
	if _, err := rand.Read(uid); err != nil {
		return nil, err
	}
	a := &store.Attachment{UID: hex.EncodeToString(uid), RepoID: r.ID, AuthorID: actor.ID, Name: attachmentName(name), Type: typ, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}
	// The record comes first: if the server stops in between, a day later it is
	// deleted as unused, while nothing would find a file without one.
	if err := f.Store.AddAttachment(ctx, a, limits); err != nil {
		return nil, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	clean := context.WithoutCancel(ctx)
	if _, err := f.Objects.Put(ctx, attachmentKey(a.UID), tmp, n); err != nil {
		f.Store.DeleteUnusedAttachment(clean, a.ID)
		return nil, err
	}
	if _, err := f.Store.Attachment(clean, a.UID); errors.Is(err, store.ErrNotFound) { // with its repository, just now
		f.deleteAttachmentFiles(clean, []*store.Attachment{a})
		return nil, store.ErrNotFound
	}
	return a, nil
}

// OpenAttachment opens a file for actor (nil = signed out). r is the
// repository it has to belong to, or nil for any.
func (f *Forge) OpenAttachment(ctx context.Context, actor *store.User, r *store.Repo, uid string) (*store.Attachment, io.ReadCloser, error) {
	a, err := f.Store.Attachment(ctx, uid)
	if err != nil {
		return nil, nil, err
	}
	if r == nil {
		if r, err = f.Store.RepoByID(ctx, a.RepoID); err != nil {
			return nil, nil, err
		}
	}
	if a.RepoID != r.ID || f.AccessLevel(ctx, actor, r) < store.AccessRead || !a.Used && (actor == nil || actor.ID != a.AuthorID) {
		return nil, nil, store.ErrNotFound
	}
	rc, _, err := f.Objects.Open(ctx, attachmentKey(a.UID))
	if storage.IsNotFound(err) {
		f.Log.Warn().Str("attachment", a.UID).Msg("the file of an attachment is missing")
		return nil, nil, store.ErrNotFound
	}
	return a, rc, err
}

func (f *Forge) deleteAttachmentFiles(ctx context.Context, as []*store.Attachment) {
	for _, a := range as {
		if err := f.Objects.Delete(ctx, attachmentKey(a.UID)); err != nil {
			f.Log.Warn().Err(err).Str("attachment", a.UID).Msg("deleting the file of an attachment")
		}
	}
}

// ExpireAttachments deletes the files that nothing refers to for a day: they
// were never posted, or somebody removed them from the text.
func (f *Forge) ExpireAttachments(ctx context.Context) (int, error) {
	n := 0
	for {
		as, err := f.Store.UnusedAttachments(ctx, time.Now().Add(-attachmentUnusedAge), 100)
		if err != nil || len(as) == 0 {
			return n, err
		}
		for _, a := range as {
			ok, err := f.Store.DeleteUnusedAttachment(ctx, a.ID)
			if err != nil {
				return n, err
			}
			if ok {
				f.deleteAttachmentFiles(ctx, []*store.Attachment{a})
				n++
			}
		}
	}
}

func (f *Forge) attachmentPath(uid string) string {
	return f.Cfg.Path(filepath.FromSlash(attachmentKey(uid)))
}

// ---------------------------------------------------------------- comments

// MayEdit reports whether actor, with access acc to the repository, may edit a
// comment: its author and people with write access, as for the description of an
// issue.
func (f *Forge) MayEdit(actor *store.User, acc store.Access, c *store.Comment) bool {
	return actor.CanWriteScope(store.ScopeIssues) && (acc >= store.AccessWrite || acc >= store.AccessRead && actor.ID == c.AuthorID)
}

// EditComment changes the text of a comment or review. What a review says about
// the pull request, and for which commit, stays.
func (f *Forge) EditComment(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, id int64, body string) error {
	if i == nil || i.RepoID != r.ID {
		return store.ErrNotFound
	}
	c, err := f.Store.Comment(ctx, i.ID, id)
	if err != nil {
		return err
	}
	acc := f.AccessLevel(ctx, actor, r)
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) || !f.MayEdit(actor, acc, c) {
		return ErrForbidden
	}
	if body == c.Body {
		return nil
	}
	if err := checkSize("the comment", body, maxTextBytes); err != nil {
		return err
	}
	if acc < store.AccessWrite && len(body) > len(c.Body) {
		_, size, err := f.Store.ThreadSize(ctx, i.ID)
		if err != nil {
			return err
		}
		if size-int64(len(c.Body))+int64(len(body)) > maxThreadBytes {
			return errThreadFull
		}
	}
	if strings.TrimSpace(body) == "" && c.Review == "comment" {
		return errors.New("comment is empty")
	}
	old := c.Body
	c.Body = body
	if err := f.Store.UpdateComment(ctx, c, actor.ID); err != nil {
		return err
	}
	f.editedMentions(ctx, actor, i, old, body)
	if actor.ID != c.AuthorID {
		f.audited(ctx, actor, "comment.edit", r.FullName(), "issue=%d comment=%d author=%s", i.Number, c.ID, c.Author)
	}
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return nil
}
