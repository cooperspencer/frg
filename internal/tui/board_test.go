package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func testBoard(cards int) *forge.Board {
	b := &forge.Board{}
	for i, name := range []string{"To do", "In progress", "Review", "Done"} {
		b.Lanes = append(b.Lanes, forge.BoardLane{Column: store.BoardColumn{ID: int64(i + 1), Name: name}})
	}
	for n := 1; n <= cards; n++ {
		b.Lanes[0].Cards = append(b.Lanes[0].Cards, &store.Issue{Number: int64(n), State: "open", Author: "andy",
			Title: fmt.Sprintf("issue number %d with a fairly long title that wraps", n), Labels: []string{"bug"}})
	}
	b.Lanes[3].Cards = []*store.Issue{{Number: 99, State: "closed", Title: "done thing"}}
	b.Lanes[3].Hidden = 4
	return b
}

// TestBoardView: every line fills the width exactly, the height is kept, and
// the selected card stays visible when the column scrolls.
func TestBoardView(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	for _, w := range []int{60, 80, 130} {
		p := newBoardPane(&Ctx{St: st}, nil)
		p.b = testBoard(12)
		p.SetSize(w, 20)
		p.sel[0] = 11 // the last card, far below the fold
		out := p.View()
		lines := strings.Split(out, "\n")
		if len(lines) != 20 {
			t.Errorf("w=%d: %d lines, want 20", w, len(lines))
		}
		for i, l := range lines {
			if lw := ansi.StringWidth(l); lw > w {
				t.Errorf("w=%d line %d is %d wide: %q", w, i, lw, ansi.Strip(l))
			}
		}
		plain := ansi.Strip(out)
		if !strings.Contains(plain, "#12 ") || !strings.Contains(plain, "↑") {
			t.Errorf("w=%d: selected card not scrolled into view:\n%s", w, plain)
		}
		if strings.Contains(plain, "#1 ") {
			t.Errorf("w=%d: first card should have scrolled away:\n%s", w, plain)
		}
	}
	// wide enough: all four columns, and the done column's hidden count
	p := newBoardPane(&Ctx{St: st}, nil)
	p.b = testBoard(1)
	p.SetSize(130, 20)
	plain := ansi.Strip(p.View())
	for _, s := range []string{"To do", "In progress", "Review", "Done", "✓ #99", "+ 4 older closed"} {
		if !strings.Contains(plain, s) {
			t.Errorf("missing %q:\n%s", s, plain)
		}
	}
	// narrow: only the lanes around the selection
	p.SetSize(60, 20)
	p.col = 3
	plain = ansi.Strip(p.View())
	if strings.Contains(plain, "To do") || !strings.Contains(plain, "Done") {
		t.Errorf("narrow board should show the selected lane:\n%s", plain)
	}
	if h := ansi.Strip(p.Header()); !strings.Contains(h, "columns 3–4 of 4") || !strings.Contains(h, "1 open") || !strings.Contains(h, "5 closed") {
		t.Errorf("header: %q", h)
	}
}

func TestTabsView(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	names := []string{"Code", "Commits", "Branches", "Tags", "Issues", "Board", "Pull requests", "Pipelines", "Releases", "Packages", "Activity", "Settings"}
	tb := Tabs{Names: names}
	if v := ansi.Strip(tb.View(st, 200)); !strings.Contains(v, "1 Code") || !strings.Contains(v, "0 Packages") || strings.Contains(v, "1 Settings") {
		t.Errorf("wide: %q", v)
	}
	if v := ansi.Strip(tb.View(st, 120)); strings.Contains(v, "1 Code") || !strings.Contains(v, "Settings") {
		t.Errorf("120: %q", v)
	}
	tb.Active = len(names) - 1
	v := ansi.Strip(tb.View(st, 80))
	if !strings.Contains(v, "Settings") || !strings.HasPrefix(v, "‹") || ansi.StringWidth(v) > 80 {
		t.Errorf("80, last tab active: %q", v)
	}
	tb.Active = 0
	if v := ansi.Strip(tb.View(st, 80)); !strings.HasPrefix(v, " Code") || !strings.HasSuffix(v, "…") {
		t.Errorf("80, first tab active: %q", v)
	}
}

// TestBoardTabAndArrows: ←/→ stay inside the board columns (never switching
// tabs even at the edges), while tab switches focus between board and sidebar.
func TestBoardTabAndArrows(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	bp := newBoardPane(&Ctx{St: st}, nil)
	bp.b = testBoard(2)
	issues := &Tab{Name: "Issues", List: NewList(st, Column{Title: "TITLE", Flex: 1})}
	prs := &Tab{Name: "PRs", List: NewList(st, Column{Title: "TITLE", Flex: 1})}
	p := NewTabPage(&Ctx{St: st}, "repo", []*Tab{issues, {Name: "Board", Custom: bp}, prs})
	p.SetSize(120, 20)
	p.t.Active = 1
	p.syncFocus()

	// ← at column 0 stays on the board
	p.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	if p.t.Active != 1 || bp.col != 0 {
		t.Fatalf("left at col 0: active=%d col=%d", p.t.Active, bp.col)
	}
	// → moves across all columns and clamps at the last one without switching tabs
	for range 6 {
		p.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	}
	if p.t.Active != 1 || bp.col != 3 {
		t.Fatalf("right at last col: active=%d col=%d", p.t.Active, bp.col)
	}
	// tab switches focus to sidebar and blurs the board
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if !p.focusSide || bp.focused {
		t.Fatalf("tab from board: focusSide=%v boardFocused=%v", p.focusSide, bp.focused)
	}
	if p.OwnsKey("H") {
		t.Fatal("sidebar focus should let global H go Home")
	}
	// return focus to board: H is owned by the board to move cards left
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if !p.OwnsKey("H") {
		t.Fatal("focused board should own H so App does not jump Home")
	}
	// tab back to sidebar and ↑ switches to Issues
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	p.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if p.t.Active != 0 || !p.focusSide {
		t.Fatalf("up in sidebar: active=%d focusSide=%v", p.t.Active, p.focusSide)
	}
}
