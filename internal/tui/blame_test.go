package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/rs/zerolog"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
)

func TestBlamePage(t *testing.T) {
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
	commit := func(who, text string) string {
		t.Helper()
		sha, err := f.Git(r).WriteFiles(ctx, "main", map[string][]byte{"a.go": []byte(text)}, "by "+who, gitx.Signature{Name: who, Email: who + "@x.y"}, "")
		must(err)
		return sha
	}
	first := commit("ann", "package a\n\nfunc x() {\n\tone()\n}\n")
	second := commit("ben", "package a\n\nfunc x() {\n\ttwo\x1b]0;evil\x07()\n}\n")
	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	s := &repoState{ctx: &Ctx{F: f, User: admin, St: st, Ctx: ctx}, repo: r, git: f.Git(r), ref: "main"}

	open := func(p Page) string {
		t.Helper()
		p.SetSize(130, 30)
		p.Init()
		if strings.Contains(p.View(), "\x1b]") {
			t.Error("the file can send escape sequences")
		}
		return ansi.Strip(p.View())
	}
	press := func(p Page, key tea.KeyPressMsg) Page {
		t.Helper()
		_, cmd := p.Update(key)
		if cmd == nil {
			t.Fatalf("%s does nothing", key)
		}
		msg, ok := cmd().(pushMsg)
		if !ok {
			t.Fatalf("%s opens nothing: %T", key, cmd())
		}
		return msg.p
	}
	file := s.filePage("a.go")
	file.SetSize(130, 30)
	open(press(file, tea.KeyPressMsg{Code: 'B', Text: "B"}))

	p := s.blamePage("main", "a.go", 4)
	view := open(p)
	for _, want := range []string{"ann", "ben", "    two", second[:8] + " by ben"} { // the header is about line 4
		if !strings.Contains(view, want) {
			t.Errorf("%q is missing:\n%s", want, view)
		}
	}
	if view := open(press(p, tea.KeyPressMsg{Code: 'b', Text: "b"})); !strings.Contains(view, "one()") || strings.Contains(view, "ben") || !strings.Contains(view, first[:8]+" by ann") {
		t.Errorf("before that change:\n%s", view)
	}
	if view := open(press(p, tea.KeyPressMsg{Code: tea.KeyEnter})); !strings.Contains(view, "two") || !strings.Contains(view, "one") {
		t.Errorf("the commit:\n%s", view)
	}
}
