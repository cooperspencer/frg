package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestThreadsForm(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	must(err)
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	must(err)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	must(err)
	for _, x := range []forge.FileEdit{{Branch: "main", Path: "a", Content: []byte("1\n")}, {Branch: "main", NewBranch: "feat", OldPath: "a", Path: "a", Content: []byte("2\n")}} {
		_, err := f.EditFile(ctx, admin, r, x)
		must(err)
	}
	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "x", "")
	must(err)
	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	form := func(u *store.User) *FormPage {
		t.Helper()
		i, err := f.Store.IssueByID(ctx, pr.ID)
		must(err)
		s := &issueState{ctx: &Ctx{F: f, User: u, St: st, Ctx: ctx}, repo: r, issue: i}
		cmd, ok := s.handle("T")
		if !ok || cmd == nil {
			t.Fatal("T does nothing")
		}
		m, ok := cmd().(pushMsg)
		if !ok {
			return nil
		}
		p := m.p.(*FormPage)
		p.SetSize(120, 40)
		return p
	}
	submit := func(p *FormPage, set ...string) error {
		for n := 0; n < len(set); n += 2 {
			p.Set(set[n], set[n+1])
		}
		_, err := p.submit(p.values())
		return err
	}
	if form(admin) != nil {
		t.Error("a form without threads")
	}
	for _, body := range []string{"why?", "```suggestion\nthree\n```"} {
		must(f.Comment(ctx, bob, r, pr, &store.Comment{Body: body, Review: "comment", Path: "a", Line: 1}))
	}
	if _, ok := form(bob).values()["Apply"]; ok {
		t.Error("bob may not write, but is asked whether to apply the change")
	}
	p := form(admin)
	if err := submit(p); err == nil {
		t.Error("nothing to do, and no error")
	}
	if err := submit(p, "Apply", "true"); err == nil || !strings.Contains(err.Error(), "nobody suggests") {
		t.Errorf("applying what nobody suggests: %v", err)
	}
	must(submit(form(admin), "Reply", "because", "Resolved", "true"))
	p = form(admin) // the other thread comes first now
	if err := submit(p, "Apply", "true", "Reply", "x"); err == nil {
		t.Error("the reply would be lost")
	}
	must(submit(p, "Reply", ""))
	if b, _, err := f.Git(r).Blob(ctx, "refs/heads/feat", "a", 10); err != nil || string(b) != "three\n" {
		t.Errorf("the file: %q, %v", b, err)
	}
	cs, err := f.Store.Comments(ctx, pr.ID)
	must(err)
	if len(cs) != 3 || cs[0].ResolvedBy != "admin" || cs[1].ResolvedBy != "admin" || cs[2].ReplyTo != cs[0].ID {
		t.Errorf("comments: %+v", cs)
	}
	must(submit(form(admin), "Resolved", "false"))
	if cs, _ = f.Store.Comments(ctx, pr.ID); cs[0].ResolvedBy != "" {
		t.Error("the first thread is still resolved")
	}
}
