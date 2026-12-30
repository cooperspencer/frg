package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/rs/zerolog"
)

func TestFuzzyScore(t *testing.T) {
	t.Parallel()

	cmd := func(label string) command { return command{Label: label, Kind: "Action"} }
	if _, _, ok := fuzzyScore(cmd("New issue"), "nwis"); !ok {
		t.Error("letters in order should match")
	}
	if _, _, ok := fuzzyScore(cmd("New issue"), "xyz"); ok {
		t.Error("missing letters must not match")
	}
	if _, _, ok := fuzzyScore(command{Label: "andy/api", Kind: "Repository"}, "repo api"); !ok {
		t.Error("every term must match, the kind counts too")
	}
	exact, _, _ := fuzzyScore(cmd("Issues"), "iss")
	scattered, _, _ := fuzzyScore(cmd("Pipelines status"), "iss")
	if exact <= scattered {
		t.Errorf("a substring at the start (%d) should beat scattered letters (%d)", exact, scattered)
	}
	_, pos, _ := fuzzyScore(cmd("New issue"), "iss")
	if !pos[4] || !pos[5] || !pos[6] || pos[0] {
		t.Errorf("highlighted letters: %v", pos)
	}
}

// TestPalette: ctrl+k opens the palette over the screen, typing narrows it,
// enter runs the choice (switching a tab, opening a repository, pressing a
// screen's key), esc closes it, and keys don't reach the page meanwhile.
func TestPalette(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := context.Background()
	u, _ := f.Store.CreateUser(c, "andy", true, false)
	for _, n := range []string{"api", "web"} {
		if _, err := f.CreateRepoWith(c, u, "andy", n, "the "+n+" project", forge.RepoOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	ctx := &Ctx{F: f, St: st, Ctx: c, User: u}
	pressed := ""
	things := &Tab{Name: "Things", List: NewList(st, Column{Title: "NAME", Flex: 1}), Keys: []Key{{"n", "new thing"}},
		Load:   func() []Row { return []Row{{Cols: []string{"one"}}} },
		Handle: func(k string, _ *Row) (tea.Cmd, bool) { pressed = k; return nil, true }}
	other := &Tab{Name: "Others", List: NewList(st, Column{Title: "NAME", Flex: 1})}
	home := NewTabPage(ctx, "Home", []*Tab{things, other})
	app := New(ctx, home)
	defer app.Close()
	app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	app.Init()

	exec := func(cmd tea.Cmd) {
		for cmd != nil {
			msg := cmd()
			cmd = nil
			if msg != nil {
				_, cmd = app.Update(msg)
			}
		}
	}
	typ := func(s string) {
		for _, r := range s {
			exec(func() tea.Msg { return tea.KeyPressMsg{Code: r, Text: string(r)} })
		}
	}
	key := func(km tea.KeyPressMsg) { _, cmd := app.Update(km); exec(cmd) }
	open := func() {
		t.Helper()
		key(tea.KeyPressMsg{Code: 'k', Mod: tea.ModCtrl})
		if app.pal == nil {
			t.Fatal("ctrl+k should open the palette")
		}
	}

	open()
	v := ansi.Strip(app.View().Content)
	for _, want := range []string{"New thing", "Others", "Pick a theme"} {
		if !strings.Contains(v, want) {
			t.Errorf("palette without %q:\n%s", want, v)
		}
	}
	// Only one repository fits before scrolling. Their update times can differ.
	typ("api")
	if !strings.Contains(ansi.Strip(app.View().Content), "andy/api") {
		t.Fatal("missing filtered repository")
	}
	key(tea.KeyPressMsg{Code: tea.KeyEscape})
	open()
	typ("n")
	if pressed != "" {
		t.Fatal("keys typed into the palette must not reach the page")
	}
	key(tea.KeyPressMsg{Code: tea.KeyEscape})
	if app.pal != nil || len(app.stack) != 1 {
		t.Fatal("esc should only close the palette")
	}

	open()
	typ("new th")
	key(tea.KeyPressMsg{Code: tea.KeyEnter})
	if pressed != "n" || app.pal != nil {
		t.Fatalf("enter on an action should press its key: pressed %q", pressed)
	}

	open()
	typ("others")
	key(tea.KeyPressMsg{Code: tea.KeyEnter})
	if home.t.Active != 1 {
		t.Fatalf("Go to should switch the tab: active %d", home.t.Active)
	}

	open()
	typ("web")
	key(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(app.stack) != 2 || app.top().Title() != "andy/web" {
		t.Fatalf("choosing a repository should open it: %d pages, top %q", len(app.stack), app.top().Title())
	}

	// mouse: a click on a row runs it, one outside closes the palette
	open()
	typ("pick a theme")
	s := shown(t, st, app.View().Content)
	_, cmd := app.Update(s.at("Pick a theme"))
	exec(cmd)
	if _, ok := app.top().(*ThemePage); !ok || app.pal != nil {
		t.Fatalf("a click on a row should run it: top %T", app.top())
	}
	key(tea.KeyPressMsg{Code: tea.KeyEscape})
	open()
	app.Update(tea.MouseClickMsg{X: 0, Y: 29, Button: tea.MouseLeft})
	if app.pal != nil {
		t.Error("a click outside should close the palette")
	}

	// the footer offers it first
	if v := ansi.Strip(app.View().Content); !strings.Contains(strings.Split(v, "\n")[29], "ctrl+k commands") {
		t.Errorf("footer: %q", strings.Split(v, "\n")[29])
	}
}
