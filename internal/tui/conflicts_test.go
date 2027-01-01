package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/rs/zerolog"
)

func TestResolveConflicts(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	save := func(branch, newBranch, old, content string) {
		t.Helper()
		if _, err := f.EditFile(ctx, admin, r, forge.FileEdit{Branch: branch, NewBranch: newBranch, OldPath: old, Path: "a.txt", Content: []byte(content)}); err != nil {
			t.Fatal(err)
		}
	}
	save("main", "", "", "a\nb\n1\n2\n3\n4\nf\ng\n")
	save("main", "feat", "a.txt", "a\nB1\n1\n2\n3\n4\nF1\ng\n")
	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "x", "")
	if err != nil {
		t.Fatal(err)
	}
	save("main", "", "a.txt", "a\nB2\n1\n2\n3\n4\nF2\ng\n")

	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	c := &Ctx{F: f, User: admin, St: st, Ctx: ctx}
	s := &issueState{ctx: c, repo: r, issue: pr}
	cmd, ok := s.handle("M")
	if !ok || cmd == nil {
		t.Fatal("M does nothing")
	}
	page, ok := cmd().(pushMsg)
	if !ok {
		t.Fatal("no page")
	}
	page.p.SetSize(100, 40)
	page.p.Init()
	if view := ansi.Strip(page.p.View()); !strings.Contains(view, "conflict 2 of 2, line 7") || !strings.Contains(view, "│ B1") || !strings.Contains(view, "│ F2") {
		t.Errorf("conflicts:\n%s", view)
	}
	cmd, _ = page.p.(*TabPage).global("e")
	form := cmd().(pushMsg).p.(*FormPage)
	form.SetSize(100, 40)
	if _, err := form.submit(form.values()); err == nil || !strings.Contains(err.Error(), "conflict 1") {
		t.Errorf("undecided: %v", err)
	}
	form.Set("a.txt, conflict 1 (line 2)", "main")
	form.Set("a.txt, conflict 2 (line 7)", "both, feat first")
	if _, err := form.submit(form.values()); err != nil {
		t.Fatal(err)
	}
	if b, _, err := f.Git(r).Blob(ctx, "feat", "a.txt", 100); string(b) != "a\nB2\n1\n2\n3\n4\nF1\nF2\ng\n" {
		t.Errorf("a.txt: %q, %v", b, err)
	}
	s.invalidate()
	if cmd, _ := s.handle("M"); cmd == nil {
		t.Error("no answer without conflicts")
	} else if _, ok := cmd().(pushMsg); ok {
		t.Error("a page without conflicts")
	}
}
