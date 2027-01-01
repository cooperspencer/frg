package forge

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/store"
)

const pngHead = "\x89PNG\r\n\x1a\n"

// attachmentFiles are the files of attachments on the disk.
func attachmentFiles(t *testing.T, f *Forge) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(f.Cfg.Path("attachments"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, filepath.Base(p))
		}
		return nil
	})
	return out
}

func TestAttachments(t *testing.T) {
	t.Parallel()

	f := newEnvTestForge(t)
	f.Cfg.Attachments.MaxFileMB = 1
	ctx := context.Background()
	admin, _ := f.Store.UserByName(ctx, "admin")
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	eve, _ := f.Store.CreateUser(ctx, "eve", false, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.CreateRepo(ctx, bob, "bob", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, r, "bob", "read"); err != nil {
		t.Fatal(err)
	}
	add := func(u *store.User, r *store.Repo, name, content string) *store.Attachment {
		t.Helper()
		a, err := f.AddAttachment(ctx, u, r, name, strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	sees := func(what string, u *store.User, a *store.Attachment, want bool) {
		t.Helper()
		_, rc, err := f.OpenAttachment(ctx, u, nil, a.UID)
		if err == nil {
			rc.Close()
		} else if !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: %v", what, err)
		}
		if (err == nil) != want {
			t.Errorf("%s: visible = %v, want %v", what, err == nil, want)
		}
	}

	// who may upload, and what
	if _, err := f.AddAttachment(ctx, eve, r, "x", strings.NewReader("x")); !errors.Is(err, ErrForbidden) {
		t.Errorf("without access: %v", err)
	}
	if _, err := f.AddAttachment(ctx, nil, r, "x", strings.NewReader("x")); !errors.Is(err, ErrForbidden) {
		t.Errorf("signed out: %v", err)
	}
	readOnly := *bob
	readOnly.Grant = &store.Grant{Scopes: map[string]store.Access{store.ScopeIssues: store.AccessRead}}
	if _, err := f.AddAttachment(ctx, &readOnly, r, "x", strings.NewReader("x")); !errors.Is(err, ErrForbidden) {
		t.Errorf("token without issues:write: %v", err)
	}
	elsewhere := *bob
	elsewhere.Grant = &store.Grant{Scopes: map[string]store.Access{store.ScopeIssues: store.AccessWrite}, Repos: []string{"bob/app"}}
	if _, err := f.AddAttachment(ctx, &elsewhere, r, "x", strings.NewReader("x")); !errors.Is(err, ErrForbidden) {
		t.Errorf("token for another repository: %v", err)
	}
	if _, err := f.AddAttachment(ctx, bob, r, "x", strings.NewReader("")); err == nil {
		t.Error("an empty file was accepted")
	}
	if _, err := f.AddAttachment(ctx, bob, r, "x", strings.NewReader(strings.Repeat("x", 1<<20+1))); !errors.Is(err, ErrAttachmentTooLarge) {
		t.Errorf("too large: %v", err)
	}
	if left := attachmentFiles(t, f); len(left) > 0 {
		t.Errorf("refused uploads left %v", left)
	}

	shot := add(bob, r, `C:\me\shot [1].png`, pngHead+"data")
	if got, want := AttachmentMarkdown(shot), "![shot _1_.png](/-/attachments/"+shot.UID+")"; got != want {
		t.Errorf("Markdown: %s, want %s", got, want)
	}
	page := add(bob, r, "evil.png", "<html><script>alert(1)</script>")
	if IsPicture(page) || page.Type != "application/octet-stream" || strings.HasPrefix(AttachmentMarkdown(page), "!") {
		t.Errorf("HTML called .png is a picture: %+v", page)
	}

	// unused: only for its author, also if somebody else knows the address
	sees("author, unused", bob, shot, true)
	sees("owner, unused", admin, shot, false)
	i, err := f.CreateIssue(ctx, admin, r, "stolen", AttachmentMarkdown(shot))
	if err != nil {
		t.Fatal(err)
	}
	sees("owner, in a text of their own", admin, shot, false)
	if _, err := f.CreateIssue(ctx, bob, other, "elsewhere", AttachmentMarkdown(shot)); err != nil {
		t.Fatal(err)
	}
	sees("owner, in another repository", admin, shot, false)

	// used by a comment
	c := &store.Comment{Body: "look " + AttachmentMarkdown(shot) + AttachmentMarkdown(shot)}
	if err := f.Comment(ctx, bob, r, i, c); err != nil {
		t.Fatal(err)
	}
	sees("owner", admin, shot, true)
	sees("without access", eve, shot, false)
	sees("signed out", nil, shot, false)
	if _, _, err := f.OpenAttachment(ctx, bob, other, shot.UID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("as a file of another repository: %v", err)
	}

	// who may edit it
	if err := f.EditComment(ctx, eve, r, i, c.ID, "x"); !errors.Is(err, ErrForbidden) {
		t.Errorf("edit without access: %v", err)
	}
	if err := f.EditComment(ctx, &readOnly, r, i, c.ID, "x"); !errors.Is(err, ErrForbidden) {
		t.Errorf("edit with a read-only token: %v", err)
	}
	if err := f.EditComment(ctx, &elsewhere, r, i, c.ID, "x"); !errors.Is(err, ErrForbidden) {
		t.Errorf("edit with a token for another repository: %v", err)
	}
	mine := &store.Comment{Body: "the owner's"}
	if err := f.Comment(ctx, admin, r, i, mine); err != nil {
		t.Fatal(err)
	}
	if err := f.EditComment(ctx, bob, r, i, mine.ID, "x"); !errors.Is(err, ErrForbidden) {
		t.Errorf("somebody else's comment: %v", err)
	}
	if err := f.EditComment(ctx, bob, r, i, c.ID, " \n"); err == nil {
		t.Error("a comment became empty")
	}
	if err := f.EditComment(ctx, bob, r, i, c.ID, strings.Repeat("x", maxTextBytes+1)); err == nil {
		t.Error("a comment became too large")
	}
	i2, err := f.CreateIssue(ctx, bob, r, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.EditComment(ctx, bob, r, i2, c.ID, "x"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("comment of another issue: %v", err)
	}

	// The description has it too, now that it isn't a secret: removing it from
	// one of the two changes nothing.
	i2.Body = AttachmentMarkdown(shot)
	if err := f.EditIssue(ctx, bob, r, i2); err != nil {
		t.Fatal(err)
	}
	if err := f.EditComment(ctx, admin, r, i, c.ID, "removed"); err != nil {
		t.Fatal(err)
	}
	got, err := f.Store.Comment(ctx, i.ID, c.ID)
	if err != nil || got.Body != "removed" || got.Author != "bob" || got.EditedBy != "admin" || got.EditedAt.IsZero() {
		t.Errorf("edited comment: %+v, %v", got, err)
	}
	sees("still in the description", admin, shot, true)
	i2.Body = "nothing"
	if err := f.EditIssue(ctx, bob, r, i2); err != nil {
		t.Fatal(err)
	}
	sees("owner, removed", admin, shot, false)
	sees("author, removed", bob, shot, true)

	// A day later they are gone, but not what is in use.
	keep := add(bob, r, "log.txt", "text")
	if err := f.Comment(ctx, bob, r, i, &store.Comment{Body: AttachmentMarkdown(keep)}); err != nil {
		t.Fatal(err)
	}
	if n, err := f.ExpireAttachments(ctx); n != 0 || err != nil {
		t.Errorf("deleted %d too early, %v", n, err)
	}
	ageAttachments(t, f)
	if n, err := f.ExpireAttachments(ctx); n != 2 || err != nil {
		t.Errorf("deleted %d, want 2, %v", n, err)
	}
	sees("expired", bob, shot, false)
	sees("in use", admin, keep, true)
	if files := attachmentFiles(t, f); len(files) != 1 || files[0] != keep.UID {
		t.Errorf("files: %v", files)
	}

	// turned off: no new ones
	f.Cfg.Attachments.Enabled = false
	if _, err := f.AddAttachment(ctx, bob, r, "x", strings.NewReader("x")); !errors.Is(err, ErrAttachmentsOff) {
		t.Errorf("turned off: %v", err)
	}
	sees("turned off, old file", admin, keep, true)
	f.Cfg.Attachments.Enabled = true

	// with the repository, and with its owner
	if err := f.DeleteRepo(ctx, admin, r); err != nil {
		t.Fatal(err)
	}
	add(bob, other, "x", "x")
	if err := f.DeleteUser(ctx, admin, bob); err != nil {
		t.Fatal(err)
	}
	if files := attachmentFiles(t, f); len(files) != 0 {
		t.Errorf("left after deleting the repositories: %v", files)
	}
}

// ageAttachments makes the unused ones look unused since a day and an hour.
func ageAttachments(t *testing.T, f *Forge) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+f.Cfg.Path("frg.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE attachments SET unused_since=unused_since-? WHERE unused_since>0`, 25*3600); err != nil {
		t.Fatal(err)
	}
}

func TestAttachmentLimits(t *testing.T) {
	t.Parallel()

	f := newEnvTestForge(t)
	ctx := context.Background()
	admin, _ := f.Store.UserByName(ctx, "admin")
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for n := range maxGuestAttachments {
		if _, err := f.AddAttachment(ctx, bob, r, "x", strings.NewReader("x")); err != nil {
			t.Fatalf("file %d: %v", n, err)
		}
	}
	if _, err := f.AddAttachment(ctx, bob, r, "x", strings.NewReader("x")); !errors.Is(err, store.ErrAuthorAttachmentsFull) {
		t.Errorf("one more of a guest: %v", err)
	}
	if _, err := f.AddAttachment(ctx, admin, r, "x", strings.NewReader("x")); err != nil {
		t.Errorf("one more of the owner: %v", err)
	}
	f.Cfg.Attachments.MaxRepoMB = 1
	if _, err := f.AddAttachment(ctx, admin, r, "x", io.LimitReader(zeros{}, 1<<20)); !errors.Is(err, store.ErrRepoAttachmentsFull) {
		t.Errorf("over the limit of the repository: %v", err)
	}
	if n := len(attachmentFiles(t, f)); n != maxGuestAttachments+1 {
		t.Errorf("%d files", n)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestAttachmentName(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"a.png": "a.png", "/etc/passwd": "passwd", `C:\x\y.txt`: "y.txt", "..": "file", "": "file", "a/..": "file", "/": "file",
		"a\x1b[31m\r\nb.png": "a[31mb.png", "ünï.png": "ünï.png", "a\xffb": "a_b",
		strings.Repeat("ä", 200) + ".png": strings.Repeat("ä", 98) + ".png",
	} {
		if got := attachmentName(in); got != want {
			t.Errorf("attachmentName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestEditReview: an edited review says the same about the same commit.
func TestEditReview(t *testing.T) {
	t.Parallel()

	f := newEnvTestForge(t)
	ctx := context.Background()
	admin, _ := f.Store.UserByName(ctx, "admin")
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	i, err := f.CreateIssue(ctx, admin, r, "x", "")
	if err != nil {
		t.Fatal(err)
	}
	c := &store.Comment{IssueID: i.ID, AuthorID: admin.ID, Body: "good", Review: "approve", CommitSHA: "abc", Path: "a.go", Line: 3}
	if err := f.Store.AddComment(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := f.EditComment(ctx, admin, r, i, c.ID, ""); err != nil {
		t.Errorf("an approval without text: %v", err)
	}
	got, err := f.Store.Comment(ctx, i.ID, c.ID)
	if err != nil || got.Body != "" || got.Review != "approve" || got.CommitSHA != "abc" || got.Path != "a.go" || got.Line != 3 {
		t.Errorf("edited review: %+v, %v", got, err)
	}
}
