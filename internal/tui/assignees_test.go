package tui

import (
	"context"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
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

func TestIssueTemplateField(t *testing.T) {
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
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	must(err)
	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	newForm := func() *FormPage {
		p := newIssueForm(&Ctx{F: f, User: admin, St: st, Ctx: ctx}, r, "New", func(*store.Issue) (tea.Cmd, error) { return nil, nil }).(*FormPage)
		p.SetSize(120, 40)
		return p
	}
	if _, ok := newForm().values()["Template"]; ok {
		t.Error("there is no template to choose")
	}
	_, err = f.Git(r).WriteFiles(ctx, "main", map[string][]byte{
		".frg/issue_templates/a.md":   []byte("---\nname: Bug\ntitle: '[Bug] '\nlabels: bug\nassignees: admin\n---\nWhat?"),
		".frg/issue_templates/b.md":   []byte("---\nname: Bug\n---\nWhy?"),
		".frg/issue_templates/bad.md": []byte("---\na: [\n---\n"),
	}, "m", gitx.Signature{Name: "a", Email: "a@b.c"}, "")
	must(err)

	p := newForm()
	fl := p.fields[0]
	if want := []string{"none", "Bug", "Bug (b)"}; !slices.Equal(fl.Options, want) || !strings.Contains(fl.Hint, "bad.md") {
		t.Fatalf("offers %q, %q", fl.Options, fl.Hint)
	}
	choose := func(name string) { p.Set("Template", name); p.changed(fl) }
	is := func(when, title, text, who string) {
		t.Helper()
		if v := p.values(); v["Title"] != title || v["Description"] != text || v["Assignees"] != who {
			t.Errorf("%s: %q", when, v)
		}
	}
	choose("Bug")
	is("chosen", "[Bug]", "What?", "admin")
	if !strings.Contains(fl.Hint, "labels: bug") {
		t.Errorf("hint %q", fl.Hint)
	}
	choose("Bug (b)")
	is("another one", "", "Why?", "")
	p.Set("Description", "typed")
	choose("Bug")
	is("what was typed stays", "[Bug]", "typed", "admin")
	p.Set("Assignees", "")
	_, err = p.submit(p.values())
	must(err)
	i, err := f.Store.IssueByNumber(ctx, r.ID, 1)
	must(err)
	if i.Body != "typed" || !slices.Equal(i.Labels, []string{"bug"}) || len(i.Assignees) != 0 {
		t.Errorf("opened %+v", i)
	}
	choose("none")
	is("none", "", "typed", "")
}
