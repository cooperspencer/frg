package tui

import (
	"context"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestAssignForm(t *testing.T) {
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
	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)

	newForm := func(u *store.User) *FormPage {
		p := newIssueForm(&Ctx{F: f, User: u, St: st, Ctx: ctx}, r, "New", func(*store.Issue) (tea.Cmd, error) { return nil, nil }).(*FormPage)
		p.SetSize(120, 40)
		return p
	}
	if _, ok := newForm(bob).values()["Assignees"]; ok {
		t.Error("a reader is asked whom to assign")
	}
	p := newForm(bob)
	p.Set("Title", "x")
	_, err = p.submit(p.values())
	must(err)
	p = newForm(admin)
	p.Set("Title", "y")
	p.Set("Assignees", "@me")
	_, err = p.submit(p.values())
	must(err)

	assigned := func(n int64) []string {
		i, err := f.Store.IssueByNumber(ctx, r.ID, n)
		must(err)
		return i.Assignees
	}
	if got := assigned(2); !slices.Equal(got, []string{"admin"}) {
		t.Errorf("the new issue: %q", got)
	}
	press := func(u *store.User) tea.Msg {
		i, err := f.Store.IssueByNumber(ctx, r.ID, 1)
		must(err)
		s := &issueState{ctx: &Ctx{F: f, User: u, St: st, Ctx: ctx}, repo: r, issue: i}
		cmd, ok := s.handle("a")
		if !ok || cmd == nil {
			t.Fatal("a does nothing")
		}
		return cmd()
	}
	edit := func(from, to string) {
		t.Helper()
		p := press(admin).(pushMsg).p.(*FormPage)
		p.SetSize(120, 40)
		if got := p.values()["Assignees"]; got != from {
			t.Errorf("starts with %q, want %q", got, from)
		}
		p.Set("Assignees", to)
		_, err := p.submit(p.values())
		must(err)
	}
	if _, ok := press(bob).(pushMsg); ok {
		t.Error("a reader can assign")
	}
	edit("", "admin bob") // bob wrote it
	edit("admin, bob", "Bob")
	if got := assigned(1); !slices.Equal(got, []string{"bob"}) {
		t.Errorf("assigned to %q", got)
	}
	if _, ok := press(bob).(pushMsg); !ok {
		t.Error("bob can't unassign themselves")
	}
}
