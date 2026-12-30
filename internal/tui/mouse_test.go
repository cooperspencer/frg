package tui

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/rs/zerolog"
)

// screen renders view the way App.View does (marks scanned out) and lets a
// test click on text it shows.
type screen struct {
	t     *testing.T
	st    *Styles
	lines []string
}

var zoneMarker = regexp.MustCompile(`\x1b\[\d+z`)

func render(t *testing.T, st *Styles, view func() string) *screen {
	t.Helper()
	st.frame()
	return shown(t, st, st.scan(view()))
}

// shown takes a frame that was already scanned (App.View).
func shown(t *testing.T, st *Styles, out string) *screen {
	t.Helper()
	if zoneMarker.MatchString(out) {
		t.Fatalf("zone markers left in the output: %q", out)
	}
	time.Sleep(20 * time.Millisecond) // zones are stored by the manager's worker
	return &screen{t: t, st: st, lines: strings.Split(ansi.Strip(out), "\n")}
}

// at returns a left click on the first occurrence of text.
func (s *screen) at(text string) tea.MouseClickMsg {
	s.t.Helper()
	for y, l := range s.lines {
		if i := strings.Index(l, text); i >= 0 {
			return tea.MouseClickMsg{X: ansi.StringWidth(l[:i]), Y: y, Button: tea.MouseLeft}
		}
	}
	s.t.Fatalf("%q not on screen:\n%s", text, strings.Join(s.lines, "\n"))
	return tea.MouseClickMsg{}
}

func TestKeyMsg(t *testing.T) {
	t.Parallel()

	for key, want := range map[string]string{"enter": "enter", "ctrl+s": "ctrl+s", "shift+tab": "shift+tab", "esc": "esc",
		"y": "y", "L": "L", "?": "?", "space": "space", "up": "up"} {
		k, ok := keyMsg(key)
		if !ok || k.String() != want {
			t.Errorf("keyMsg(%q) = %q, %v; want %q", key, k.String(), ok, want)
		}
	}
	for _, key := range []string{"a/E/D", "1-9", "↑/↓ j/k", "n/esc", ""} {
		if _, ok := keyMsg(key); ok {
			t.Errorf("keyMsg(%q) should not be a single key", key)
		}
	}
}

func TestClickTabsAndRows(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	var opened string
	list := func(names ...string) *Tab {
		return &Tab{List: NewList(st, Column{Title: "NAME", Flex: 1}), Load: func() []Row {
			var rows []Row
			for _, n := range names {
				rows = append(rows, Row{Cols: []string{n}, Data: n})
			}
			return rows
		}, Handle: func(k string, row *Row) (tea.Cmd, bool) {
			if k == "enter" && row != nil {
				opened = row.Data.(string)
			}
			return nil, true
		}}
	}
	a, b := list("alpha", "beta"), list("gamma")
	a.Name, b.Name = "First", "Second"
	p := NewTabPage(&Ctx{St: st}, "x", []*Tab{a, b})
	p.SetSize(80, 20)
	p.Init()

	s := render(t, st, p.View)
	p.Update(s.at("beta"))
	if a.List.Cursor() != 1 || opened != "" {
		t.Fatalf("click selects without opening: cursor %d, opened %q", a.List.Cursor(), opened)
	}
	s = render(t, st, p.View)
	p.Update(s.at("beta"))
	if opened != "beta" {
		t.Fatalf("click on the selected row should open it, opened %q", opened)
	}
	p.Update(s.at("Second"))
	if p.t.Active != 1 || p.focusSide {
		t.Fatalf("click on a tab: active %d focusSide %v", p.t.Active, p.focusSide)
	}
	if s := render(t, st, p.View); !strings.Contains(strings.Join(s.lines, "\n"), "gamma") {
		t.Errorf("second tab not loaded after click")
	}

	// when sidebar is focused, clicking the already-selected row focuses the
	// right pane without opening it immediately
	opened = ""
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if !p.focusSide {
		t.Fatal("tab should focus sidebar")
	}
	s = render(t, st, p.View)
	p.Update(s.at("gamma"))
	if p.focusSide || opened != "" {
		t.Fatalf("click from sidebar should focus right pane without opening: focusSide=%v opened=%q", p.focusSide, opened)
	}
}

func TestClickForm(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	f := NewForm(&Ctx{St: st}, "x", []*Field{{Label: "Name", Value: "hello"}, {Label: "Kind", Options: []string{"one", "two"}},
		{Label: "LFS", Checkbox: true, Placeholder: "Use LFS"}}, func(map[string]string) (tea.Cmd, error) { return nil, nil })
	f.SetSize(80, 30)
	f.Init()

	s := render(t, st, f.View)
	f.Update(s.at("two"))
	if f.focus != 1 || f.values()["Kind"] != "two" {
		t.Fatalf("click on a choice: focus %d, values %v", f.focus, f.values())
	}
	f.Update(s.at("Use LFS"))
	if f.focus != 2 || f.values()["LFS"] != "true" {
		t.Fatalf("click on a checkbox: focus %d, values %v", f.focus, f.values())
	}
	m := s.at("hello")
	m.X += 2 // between "he" and "llo"
	f.Update(m)
	if f.focus != 0 || f.fields[0].ti.Position() != 2 {
		t.Fatalf("click in a text field: focus %d, cursor %d", f.focus, f.fields[0].ti.Position())
	}
}

// TestClickFrame: footer hints act as their keys, breadcrumbs go back and
// the wheel moves the selection.
func TestClickFrame(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st := stylesFor(colorprofile.TrueColor)
	ctx := &Ctx{F: f, St: st, Ctx: context.Background()}

	pressed := ""
	tab := &Tab{Name: "Things", List: NewList(st, Column{Title: "NAME", Flex: 1}), Keys: []Key{{"n", "new thing"}},
		Load:   func() []Row { return []Row{{Cols: []string{"one"}}, {Cols: []string{"two"}}} },
		Handle: func(k string, _ *Row) (tea.Cmd, bool) { pressed = k; return nil, true }}
	home := NewTabPage(ctx, "Home", []*Tab{tab})
	app := New(ctx, home)
	defer app.Close()
	app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	app.Init()

	app.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	if tab.List.Cursor() != 1 {
		t.Errorf("wheel down: cursor %d", tab.List.Cursor())
	}
	app.Update(shown(t, st, app.View().Content).at("new thing"))
	if pressed != "n" {
		t.Errorf("click on a footer hint: pressed %q", pressed)
	}

	// ctrl+g turns mouse reporting off (to select text) and on again
	if _, cmd := app.Update(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl}); cmd == nil || !app.noMouse || app.View().MouseMode != tea.MouseModeNone {
		t.Errorf("ctrl+g didn't turn the mouse off")
	}
	if app.Update(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl}); app.noMouse || app.View().MouseMode != tea.MouseModeCellMotion {
		t.Errorf("second ctrl+g didn't turn the mouse back on")
	}

	app.Update(pushMsg{NewTextPage(ctx, "Detail", "body")})
	app.Update(shown(t, st, app.View().Content).at("Home"))
	if len(app.stack) != 1 {
		t.Errorf("click on the Home breadcrumb: %d pages open", len(app.stack))
	}
}
