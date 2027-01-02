package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestAskForReviews(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, r, "bob", "write"); err != nil {
		t.Fatal(err)
	}
	for _, x := range []forge.FileEdit{{Branch: "main", Path: "a", Content: []byte("1")}, {Branch: "main", NewBranch: "feat", OldPath: "a", Path: "a", Content: []byte("2")}} {
		if _, err := f.EditFile(ctx, admin, r, x); err != nil {
			t.Fatal(err)
		}
	}
	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "Feature", "")
	if err != nil {
		t.Fatal(err)
	}

	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	open := func(u *store.User) *FormPage {
		t.Helper()
		s := &issueState{ctx: &Ctx{F: f, User: u, St: st, Ctx: ctx}, repo: r, issue: pr}
		s.ensureLoaded()
		cmd, ok := s.handle("V")
		if !ok || cmd == nil {
			t.Fatal("V does nothing")
		}
		p, ok := cmd().(pushMsg)
		if !ok {
			return nil
		}
		p.p.SetSize(100, 30)
		return p.p.(*FormPage)
	}
	view := func(p Page) string {
		p.SetSize(120, 40)
		p.Init()
		return ansi.Strip(p.View())
	}
	if open(nil) != nil {
		t.Error("anonymous users get the form")
	}
	toReview := func() string {
		tab := toReviewTab(&Ctx{F: f, User: bob, St: st, Ctx: ctx})
		rows := tab.Load()
		if len(rows) == 0 {
			return ""
		}
		cmd, _ := tab.Handle("enter", &rows[0])
		if got := view(cmd().(pushMsg).p); !strings.Contains(got, "waiting for a review by bob") {
			t.Errorf("the pull request from the list:\n%s", got)
		}
		return ansi.Strip(strings.Join(rows[0].Cols, " "))
	}
	if got := toReview(); got != "" {
		t.Errorf("to review at first: %q", got)
	}

	form := open(admin)
	if got := ansi.Strip(form.View()); !strings.Contains(got, "bob") || strings.Contains(got, "No longer ask") {
		t.Errorf("form:\n%s", got)
	}
	if _, err := form.submit(form.values()); err == nil {
		t.Error("asked nobody")
	}
	form.Set("Ask", "bob")
	if _, err := form.submit(form.values()); err != nil {
		t.Fatal(err)
	}
	if got := toReview(); !strings.Contains(got, "admin/app") || !strings.Contains(got, "#1 Feature") {
		t.Errorf("to review: %q", got)
	}

	form = open(admin)
	form.Set("No longer ask", "bob")
	if _, err := form.submit(form.values()); err != nil {
		t.Fatal(err)
	}
	if got := toReview(); got != "" {
		t.Errorf("to review after all: %q", got)
	}
}
