package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// TestGuardKeys: a tab's listed actions check permission when pressed;
// other keys fall through untouched.
func TestGuardKeys(t *testing.T) {
	t.Parallel()

	ran := ""
	allowed := true
	tab := guardKeys(&Tab{Keys: []Key{{"d", "delete"}}, Handle: func(k string, _ *Row) (tea.Cmd, bool) {
		ran = k
		return nil, true
	}}, func() bool { return allowed })

	tab.Handle("d", nil)
	if ran != "d" {
		t.Fatal("allowed action didn't run")
	}
	ran, allowed = "", false
	if cmd, ok := tab.Handle("d", nil); !ok || cmd == nil || ran != "" {
		t.Fatalf("denied action ran (ran=%q, handled=%v)", ran, ok)
	}
	if tab.Handle("x", nil); ran != "x" {
		t.Fatal("unlisted key should fall through to the tab")
	}
}

// TestSidebar: wide pages put the tabs in a sidebar left of the content,
// narrow ones in a line above it; every line fills the width exactly and
// the sidebar scrolls to keep the active tab in view.
func TestSidebar(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	var tabs []*Tab
	for i := range 14 {
		i := i
		tabs = append(tabs, &Tab{Name: fmt.Sprintf("Tab %d", i), List: NewList(st, Column{Title: "NAME", Flex: 1}),
			Load: func() []Row {
				return []Row{{Cols: []string{fmt.Sprintf("row of %d a", i)}}, {Cols: []string{fmt.Sprintf("row of %d b", i)}}}
			}})
	}
	p := NewTabPage(&Ctx{St: st}, "x", tabs)
	p.SetSize(100, 20)
	p.Init()
	lines := strings.Split(ansi.Strip(p.View()), "\n")
	if len(lines) != 20 {
		t.Fatalf("%d lines, want 20", len(lines))
	}
	for i, l := range lines {
		if ansi.StringWidth(l) != 100 {
			t.Errorf("line %d is %d wide: %q", i, ansi.StringWidth(l), l)
		}
	}
	// starts focused on the right pane: no focus bar in the sidebar yet
	if p.focusSide || !tabs[0].List.focused {
		t.Fatalf("expected initial focus in right pane (focusSide=%v, listFocused=%v)", p.focusSide, tabs[0].List.focused)
	}
	if !strings.HasPrefix(lines[0], "  Tab 0") || !strings.Contains(lines[0], "│") || !strings.Contains(lines[1], "▍row of 0 a") {
		t.Errorf("initial view should focus the right pane:\n%s", strings.Join(lines[:3], "\n"))
	}
	if tabs[0].List.w != 100-p.sideW() {
		t.Errorf("list width %d, want the content width %d", tabs[0].List.w, 100-p.sideW())
	}

	// tab moves focus to the left sidebar
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if !p.focusSide || tabs[0].List.focused {
		t.Fatalf("tab should focus sidebar (focusSide=%v, listFocused=%v)", p.focusSide, tabs[0].List.focused)
	}
	lines = strings.Split(ansi.Strip(p.View()), "\n")
	if !strings.HasPrefix(lines[0], "▍ Tab 0") || strings.Contains(lines[1], "▍row of 0 a") {
		t.Errorf("focused sidebar should move ▍ to sidebar:\n%s", strings.Join(lines[:3], "\n"))
	}

	// short: the sidebar scrolls to the active (last) tab
	p.SetSize(100, 6)
	p.selectTab(13, true)
	v := ansi.Strip(p.View())
	if !strings.Contains(v, "▍ Tab 13") || !strings.Contains(v, "↑ more") || strings.Contains(v, "Tab 0 ") {
		t.Errorf("scrolled sidebar:\n%s", v)
	}

	// narrow: a tab line instead
	p.SetSize(60, 20)
	lines = strings.Split(ansi.Strip(p.View()), "\n")
	if p.sideW() != 0 || strings.Contains(lines[0], "│") || !strings.HasPrefix(lines[1], "────") {
		t.Errorf("narrow page should have a tab line:\n%s", strings.Join(lines[:3], "\n"))
	}
}

// TestTabPagePaneNavigation: starts in right pane, tab switches between left
// and right panes, arrow keys navigate the focused pane, left/right never
// switch panes on a sidebar layout, and digits jump directly to a tab.
func TestTabPagePaneNavigation(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	makeTab := func(name string, rows ...string) *Tab {
		return &Tab{Name: name, List: NewList(st, Column{Title: "NAME", Flex: 1}), Load: func() []Row {
			var out []Row
			for _, r := range rows {
				out = append(out, Row{Cols: []string{r}})
			}
			return out
		}}
	}
	t0 := makeTab("First", "a1", "a2")
	t1 := makeTab("Second", "b1", "b2")
	t2 := makeTab("Third", "c1", "c2")
	p := NewTabPage(&Ctx{St: st}, "x", []*Tab{t0, t1, t2})
	p.SetSize(100, 20)
	p.Init()

	// right pane focused: down moves list, left/right do not switch tabs
	p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if t0.List.Cursor() != 1 || p.t.Active != 0 {
		t.Fatalf("down in right pane: cursor=%d active=%d", t0.List.Cursor(), p.t.Active)
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	p.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	if p.focusSide || p.t.Active != 0 {
		t.Fatalf("left/right must not switch pane or tab: focusSide=%v active=%d", p.focusSide, p.t.Active)
	}

	// tab focuses left sidebar; down/up move between tabs; left/right are no-ops
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if !p.focusSide {
		t.Fatal("tab should focus sidebar")
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	p.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	if !p.focusSide || p.t.Active != 0 {
		t.Fatalf("left/right in vertical sidebar should not change focus or tab: focusSide=%v active=%d", p.focusSide, p.t.Active)
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if !p.focusSide || p.t.Active != 1 || t1.List.focused {
		t.Fatalf("down in sidebar: focusSide=%v active=%d listFocused=%v", p.focusSide, p.t.Active, t1.List.focused)
	}
	// down at bottom clamps rather than wrapping
	p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if p.t.Active != 2 {
		t.Fatalf("down should clamp at last tab: active=%d", p.t.Active)
	}
	// enter returns focus to the right pane
	p.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if p.focusSide || !t2.List.focused {
		t.Fatalf("enter in sidebar should focus right pane: focusSide=%v listFocused=%v", p.focusSide, t2.List.focused)
	}

	// digit jumps directly to a tab and keeps focus in the right pane
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	p.Update(tea.KeyPressMsg{Code: '1', Text: "1"})
	if p.focusSide || p.t.Active != 0 || !t0.List.focused {
		t.Fatalf("digit 1: focusSide=%v active=%d listFocused=%v", p.focusSide, p.t.Active, t0.List.focused)
	}

	// esc in sidebar returns nil cmd so App can pop the page as usual
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if _, cmd := p.Update(tea.KeyPressMsg{Code: tea.KeyEscape}); cmd != nil {
		t.Fatal("esc in sidebar should fall through to App")
	}

	// narrow terminal: top tab line accepts left/right when focused
	p.SetSize(60, 20)
	p.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	if p.t.Active != 1 {
		t.Fatalf("right in narrow tab bar: active=%d", p.t.Active)
	}

	// single-tab page: tab does not focus a hidden sidebar
	single := NewTabPage(&Ctx{St: st}, "only", []*Tab{makeTab("Only", "x")})
	single.SetSize(100, 20)
	single.Init()
	single.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if single.focusSide {
		t.Fatal("single-tab page must not focus sidebar")
	}
}

// TestSearchPaneTabOut: on a multi-tab page, tab leaves the search box back to
// the sidebar; on a standalone search page, tab stays inside search.
func TestSearchPaneTabOut(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	sp := newSearchPane(&Ctx{St: st}, nil, false)
	other := &Tab{Name: "Repos", List: NewList(st, Column{Title: "NAME", Flex: 1})}
	p := NewTabPage(&Ctx{St: st}, "Home", []*Tab{other, {Name: "Search", Custom: sp}})
	p.SetSize(100, 20)
	p.Init()

	// browsing past Search in the sidebar does not steal focus into the query input
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if !p.focusSide || sp.typing {
		t.Fatalf("selecting Search in sidebar should not start typing: focusSide=%v typing=%v", p.focusSide, sp.typing)
	}
	// tab into Search auto-focuses the empty query input
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if p.focusSide || !sp.typing {
		t.Fatalf("tab into empty Search should focus input: focusSide=%v typing=%v", p.focusSide, sp.typing)
	}
	// tab from the query input returns to the sidebar cleanly
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if !p.focusSide || sp.typing {
		t.Fatalf("tab from Search input should return to sidebar: focusSide=%v typing=%v", p.focusSide, sp.typing)
	}
}

// TestViewPaneFocusAndScroll: viewPane (PR Conversation/Files) updates its
// focus indicator when tab switches between sidebar and content, and supports
// home/end/ctrl+n/ctrl+p scrolling.
func TestViewPaneFocusAndScroll(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	lines := make([]string, 40)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %02d", i+1)
	}
	body := strings.Join(lines, "\n")
	conv := newViewPane(st, "Conversation", func(int) string { return body })
	commits := &Tab{Name: "Commits", List: NewList(st, Column{Title: "SHA", Flex: 1})}
	p := NewTabPage(&Ctx{St: st}, "#1", []*Tab{{Name: "Conversation", Custom: conv}, commits})
	p.SetSize(100, 12)
	p.Init()

	if !conv.focused {
		t.Fatal("viewPane should start focused")
	}
	if v := ansi.Strip(p.View()); !strings.Contains(v, "▍ Conversation") {
		t.Fatalf("focused viewPane should show focus bar:\n%s", v)
	}

	// ctrl+n / end / home scroll the viewport
	p.Update(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	if conv.vp.YOffset() == 0 {
		t.Fatal("ctrl+n should scroll viewPane down")
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	if !conv.vp.AtBottom() {
		t.Fatal("end should jump viewPane to bottom")
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyHome})
	if !conv.vp.AtTop() {
		t.Fatal("home should jump viewPane to top")
	}

	// tab moves focus to sidebar and blurs viewPane
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if !p.focusSide || conv.focused {
		t.Fatalf("tab should blur viewPane: focusSide=%v convFocused=%v", p.focusSide, conv.focused)
	}
	if v := ansi.Strip(p.View()); !strings.Contains(v, "▍ Conversation  1") || strings.Contains(v, "│ ▍ Conversation") {
		t.Fatalf("blurred viewPane should drop its focus bar:\n%s", v)
	}
}

// TestRunPageNavigationAndFilter: RunPage respects Jobs filter mode, enters
// the log pane one-way on enter (tab toggles both ways), and updates follow on
// home/end.
func TestRunPageNavigationAndFilter(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	p := NewRunPage(&Ctx{F: f, St: st, Ctx: context.Background()}, &store.Repo{}, &store.Run{Pipeline: "ci", Number: 1})
	defer p.Close()
	p.jobs.SetRows([]Row{
		{Cols: []string{"✓", "build", "2s"}, Filter: "build", Data: &store.Job{ID: 1, Name: "build"}},
		{Cols: []string{"✓", "check", "1s"}, Filter: "check", Data: &store.Job{ID: 2, Name: "check"}},
	})
	p.SetSize(120, 20)
	var logLines []string
	for i := range 40 {
		logLines = append(logLines, fmt.Sprintf("step %d", i))
	}
	p.logBuf.WriteString(strings.Join(logLines, "\n"))
	p.renderLog()
	p.log.GotoBottom()

	// filtering jobs: typing 'c' and 'enter' stays in Jobs and filters instead of cancelling or switching panes
	p.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	if !p.jobs.Filtering() {
		t.Fatal("/ should enter filter mode on Jobs")
	}
	p.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	if p.focusLog || !p.jobs.Filtering() || p.jobs.Len() != 1 {
		t.Fatalf("typing 'c' while filtering should filter jobs: focusLog=%v filtering=%v len=%d", p.focusLog, p.jobs.Filtering(), p.jobs.Len())
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if p.focusLog || p.jobs.Filtering() {
		t.Fatalf("enter should exit filter mode without jumping to log: focusLog=%v filtering=%v", p.focusLog, p.jobs.Filtering())
	}

	// enter in Jobs focuses Log; enter in Log does not bounce back to Jobs
	p.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !p.focusLog || p.jobs.focused {
		t.Fatalf("enter in Jobs should focus Log: focusLog=%v jobsFocused=%v", p.focusLog, p.jobs.focused)
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !p.focusLog {
		t.Fatal("enter in Log should not bounce back to Jobs")
	}

	// reload sample log content for scroll testing (subscribe reset it for job 2)
	p.logBuf.Reset()
	p.logBuf.WriteString(strings.Join(logLines, "\n"))
	p.renderLog()
	p.log.GotoBottom()

	// home/end update follow state
	p.Update(tea.KeyPressMsg{Code: tea.KeyHome})
	if p.follow || !p.log.AtTop() {
		t.Fatalf("home in Log: follow=%v atTop=%v", p.follow, p.log.AtTop())
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	if !p.follow || !p.log.AtBottom() {
		t.Fatalf("end in Log: follow=%v atBottom=%v", p.follow, p.log.AtBottom())
	}

	// tab toggles back to Jobs
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if p.focusLog || !p.jobs.focused {
		t.Fatalf("tab from Log should focus Jobs: focusLog=%v jobsFocused=%v", p.focusLog, p.jobs.focused)
	}
}

// TestEscClearsConfirmedFilterWithoutPop: on a sub-page list with a confirmed
// "/" filter, the first esc clears the filter without popping the page, and
// the second esc pops as usual.
func TestEscClearsConfirmedFilterWithoutPop(t *testing.T) {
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

	home := NewTabPage(ctx, "Home", []*Tab{{Name: "Home", List: NewList(st, Column{Title: "NAME", Flex: 1})}})
	subTab := &Tab{
		Name: "Sub",
		List: NewList(st, Column{Title: "NAME", Flex: 1}),
		Load: func() []Row { return []Row{{Cols: []string{"alpha"}}, {Cols: []string{"beta"}}} },
	}
	sub := NewTabPage(ctx, "Sub", []*Tab{subTab})
	app := New(ctx, home)
	defer app.Close()
	app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	app.Init()
	app.Update(pushMsg{sub})

	app.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	app.Update(tea.KeyPressMsg{Code: 'b', Text: "b"})
	app.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if subTab.List.Filtering() || subTab.List.Len() != 1 {
		t.Fatalf("confirmed filter: filtering=%v len=%d", subTab.List.Filtering(), subTab.List.Len())
	}

	// first esc clears filter and keeps sub-page open
	_, cmd := app.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd != nil {
		if msg := cmd(); msg != nil {
			app.Update(msg)
		}
	}
	if len(app.stack) != 2 || subTab.List.Len() != 2 {
		t.Fatalf("first esc should clear filter without popping: stack=%d len=%d", len(app.stack), subTab.List.Len())
	}

	// second esc pops back to Home
	_, cmd = app.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd != nil {
		if msg := cmd(); msg != nil {
			app.Update(msg)
		}
	}
	if len(app.stack) != 1 {
		t.Fatalf("second esc should pop sub-page: stack=%d", len(app.stack))
	}
}

// TestTabPageLazyLoadAndCaching: inactive viewPanes are not loaded on open or
// tab switch, revisiting a tab reuses cached content, tab focus changes do not
// reload, and explicit refresh (r) invalidates the cache.
func TestTabPageLazyLoadAndCaching(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	convLoads, filesLoads, focusRenders := 0, 0, 0
	conv := newViewPane(st, "Conversation", func(int) string { convLoads++; return "conv" })
	conv.onFocus = func(int) string { focusRenders++; return "conv-focus" }
	files := newViewPane(st, "Files", func(int) string { filesLoads++; return "files" })

	p := NewTabPage(&Ctx{St: st}, "#1", []*Tab{
		{Name: "Conversation", Custom: conv},
		{Name: "Files", Custom: files},
	})
	p.onRefresh = func(msg refreshMsg) bool {
		return msg.topic == "local" || msg.topic == "issue:1"
	}
	p.SetSize(100, 20)
	p.Init()

	if convLoads != 1 || filesLoads != 0 {
		t.Fatalf("initial open: convLoads=%d filesLoads=%d, want 1 and 0", convLoads, filesLoads)
	}

	// pressing tab focuses sidebar without reloading data
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if convLoads != 1 || filesLoads != 0 || focusRenders != 1 {
		t.Fatalf("tab on Conversation: convLoads=%d filesLoads=%d focusRenders=%d", convLoads, filesLoads, focusRenders)
	}

	// switching to Files loads Files once (not twice)
	p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if convLoads != 1 || filesLoads != 1 {
		t.Fatalf("first visit to Files: convLoads=%d filesLoads=%d, want 1 and 1", convLoads, filesLoads)
	}

	// tab into Files and back does not re-highlight Files
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	p.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if filesLoads != 1 {
		t.Fatalf("tab on Files should not reload: filesLoads=%d", filesLoads)
	}

	// switching back to Conversation and back to Files reuses cached tabs
	p.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if convLoads != 1 || filesLoads != 1 {
		t.Fatalf("revisiting cached tabs should not reload: convLoads=%d filesLoads=%d", convLoads, filesLoads)
	}

	// unrelated broker refresh is ignored
	p.Update(refreshMsg{topic: "repo:999"})
	if filesLoads != 1 {
		t.Fatalf("unrelated refreshMsg should be ignored: filesLoads=%d", filesLoads)
	}

	// pressing r refreshes active tab and invalidates other tabs
	p.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
	if filesLoads != 2 {
		t.Fatalf("r should reload active tab: filesLoads=%d", filesLoads)
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if convLoads != 2 {
		t.Fatalf("other tab should reload on next visit after refresh: convLoads=%d", convLoads)
	}
}
