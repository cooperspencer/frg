package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/gitx"
)

func TestPickReadme(t *testing.T) {
	t.Parallel()

	ents := func(names ...string) []gitx.TreeEntry {
		var out []gitx.TreeEntry
		for _, n := range names {
			typ := "blob"
			if strings.HasSuffix(n, "/") {
				typ, n = "tree", strings.TrimSuffix(n, "/")
			}
			out = append(out, gitx.TreeEntry{Name: n, Type: typ})
		}
		return out
	}
	for want, names := range map[string][]string{
		"README.md":   {"main.go", "README.txt", "README.md", "readme"},
		"readme":      {"readme", "readme.txt"},
		"Readme.rst":  {"Readme.rst", "docs/"},
		"":            {"main.go", "README/", "READMEFIRST.md"},
		"README.adoc": {"README.adoc"},
	} {
		if got := pickReadme(ents(names...)); got != want {
			t.Errorf("pickReadme(%v) = %q, want %q", names, got, want)
		}
	}
}

// TestTabBelow: a tab with content below its list shrinks the list to its
// rows, keeps the page height, and cuts long content with a hint.
func TestTabBelow(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	ctx := &Ctx{St: st}
	readme := ""
	tab := &Tab{Name: "Code", List: NewList(st, Column{Title: "NAME", Flex: 1})}
	tab.List.NoHeader = true
	tab.Load = func() []Row { return []Row{{Cols: []string{"a.go"}}, {Cols: []string{"b.go"}}} }
	tab.Below = func(w int) string { return readme }
	tab.BelowMore = "… more"
	p := NewTabPage(ctx, "x", []*Tab{tab})
	p.SetSize(80, 30)

	readme = strings.Repeat("line\n", 100)
	p.Init()
	v := ansi.Strip(p.View())
	lines := strings.Split(v, "\n")
	if lipgloss.Height(v) != 30 {
		t.Errorf("height %d, want 30:\n%s", lipgloss.Height(v), v)
	}
	// one tab: no tab navigation, the list starts at the top
	if !strings.Contains(lines[0], "a.go") || !strings.Contains(lines[1], "b.go") || !strings.HasPrefix(lines[2], "────") || lines[3] != "line" {
		t.Errorf("list then README:\n%s", strings.Join(lines[:8], "\n"))
	}
	if !strings.Contains(lines[len(lines)-1], "… more") {
		t.Errorf("long README not cut with the hint: %q", lines[len(lines)-1])
	}

	readme = "short\n"
	p.reload()
	v = ansi.Strip(p.View())
	if !strings.Contains(v, "short") || strings.Contains(v, "… more") {
		t.Errorf("short README:\n%s", v)
	}

	// without a README the list gets the whole height
	readme = ""
	p.reload()
	seps := 0
	v = ansi.Strip(p.View())
	for _, l := range strings.Split(v, "\n") {
		if strings.HasPrefix(l, "────") {
			seps++
		}
	}
	if seps != 0 || lipgloss.Height(v) != 30 {
		t.Errorf("no README:\n%s", v)
	}
	if tab.List.h != 30 {
		t.Errorf("list height without README: %d", tab.List.h)
	}
}

// TestListFilterMessages: a filter that hides every row says so (not the
// list's "nothing here" text), and ClearFilter brings the rows back.
func TestListFilterMessages(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	l := NewList(st, Column{Title: "NAME", Flex: 1})
	l.Empty = "Nothing here yet."
	l.SetSize(60, 5)
	l.SetRows([]Row{{Cols: []string{"invoice.go"}}})
	l.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	for _, r := range "internal" {
		l.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	if v := ansi.Strip(l.View()); !strings.Contains(v, "No matches for “internal”") {
		t.Errorf("filter hiding everything:\n%s", v)
	}
	l.ClearFilter()
	if v := ansi.Strip(l.View()); !strings.Contains(v, "invoice.go") || l.Filtering() {
		t.Errorf("after ClearFilter:\n%s", v)
	}
}
