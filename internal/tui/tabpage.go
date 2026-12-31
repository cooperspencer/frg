package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Tab is one pane of a TabPage. Most tabs are lists; a tab may instead supply
// a custom view (Custom) that handles its own keys.
type Tab struct {
	Name string
	List *List
	Load func() []Row
	Keys []Key
	// Handle reacts to a key on the selected row (row may be nil). Return
	// handled=false to let the key fall through.
	Handle func(key string, row *Row) (tea.Cmd, bool)
	Custom Pane
	// Header is optional text rendered above the list.
	Header func() string
	// Below is optional content under the list (a directory's README); when
	// it is non-empty the list shrinks to its rows (at most half the space)
	// and Below gets the rest, cut off with BelowMore if it doesn't fit.
	Below     func(w int) string
	BelowMore string

	belowH int // lines available for Below (set by SetSize)
}

// guardKeys makes t's own actions and reloads check allowed() when invoked,
// not just when the page was opened: permissions can change during a long session.
func guardKeys(t *Tab, allowed func() bool) *Tab {
	if load := t.Load; load != nil {
		t.Load = func() []Row {
			if !allowed() {
				return nil
			}
			return load()
		}
	}
	handle := t.Handle
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		for _, key := range t.Keys {
			if key.Key == k && !allowed() {
				return toastErr(forgeForbidden), true
			}
		}
		return handle(k, row)
	}
	return t
}

// Pane is a custom tab body.
type Pane interface {
	Load()
	Update(tea.Msg) (tea.Cmd, bool)
	View() string
	SetSize(w, h int)
	Keys() []Key
	Capturing() bool
}

type TabPage struct {
	ctx       *Ctx
	title     string
	tabs      []*Tab
	t         Tabs
	w, h      int
	top       func() string // optional summary line(s) above tabs
	loaded    map[int]bool
	focusSide bool // false = right pane (content) focused, true = left sidebar focused

	// global handles keys not consumed by the active tab.
	global     func(key string) (tea.Cmd, bool)
	globalKeys []Key
	// onRefresh, if set, decides whether a refreshMsg invalidates cached tabs
	// (returning false ignores unrelated broker events).
	onRefresh func(refreshMsg) bool
	// recheckFn, if set, re-verifies live authorization on every key press;
	// returning false pops this page from the TUI stack immediately.
	recheckFn func() bool
}

func (p *TabPage) recheck() bool {
	if p.recheckFn != nil {
		return p.recheckFn()
	}
	return true
}

func NewTabPage(ctx *Ctx, title string, tabs []*Tab) *TabPage {
	p := &TabPage{ctx: ctx, title: title, tabs: tabs, loaded: map[int]bool{}}
	for _, t := range tabs {
		p.t.Names = append(p.t.Names, t.Name)
	}
	return p
}

func (p *TabPage) Title() string { return p.title }
func (p *TabPage) cur() *Tab     { return p.tabs[p.t.Active] }
func (p *TabPage) hasTabs() bool { return len(p.tabs) > 1 }

func (p *TabPage) setFocusSide(on bool) tea.Cmd {
	if !p.hasTabs() {
		on = false
	}
	p.focusSide = on
	p.t.Focused = on
	return p.syncFocus()
}

func (p *TabPage) syncFocus() tea.Cmd {
	var cmd tea.Cmd
	for i, t := range p.tabs {
		on := !p.focusSide && i == p.t.Active
		if t.List != nil {
			t.List.Focus(on)
		}
		if f, ok := t.Custom.(interface{ SetFocus(bool) tea.Cmd }); ok {
			if c := f.SetFocus(on); c != nil && on {
				cmd = c
			}
		}
	}
	return cmd
}

func (p *TabPage) selectTab(i int, keepSide bool) tea.Cmd {
	if i < 0 || i >= len(p.tabs) {
		return nil
	}
	p.t.Active = i
	if p.w > 0 {
		p.sizeTab(i)
	}
	if !p.loaded[i] {
		p.reload()
	}
	return p.setFocusSide(keepSide)
}

func (p *TabPage) invalidate() {
	clear(p.loaded)
}

func (p *TabPage) refresh(msg refreshMsg) tea.Cmd {
	if p.onRefresh != nil && !p.onRefresh(msg) {
		return nil
	}
	p.invalidate()
	t := p.cur()
	if t.Custom != nil {
		if cmd, ok := t.Custom.Update(msg); ok {
			p.loaded[p.t.Active] = true
			return cmd
		}
	}
	p.reload()
	return nil
}

func (p *TabPage) moveTab(delta int) tea.Cmd {
	next := clamp(p.t.Active+delta, 0, len(p.tabs)-1)
	if next == p.t.Active {
		return nil
	}
	return p.selectTab(next, true)
}

// Switch makes tab i the active one and focuses its content (the command
// palette's "Go to").
func (p *TabPage) Switch(i int) tea.Cmd {
	return p.selectTab(i, false)
}

func (p *TabPage) Capturing() bool {
	if p.focusSide {
		return false
	}
	t := p.cur()
	if t.Custom != nil {
		return t.Custom.Capturing()
	}
	return t.List != nil && t.List.Filtering()
}

func (p *TabPage) OwnsKey(k string) bool {
	if p.focusSide {
		return false
	}
	if o, ok := p.cur().Custom.(interface{ OwnsKey(string) bool }); ok {
		return o.OwnsKey(k)
	}
	return false
}

func (p *TabPage) Keys() []Key {
	if p.focusSide {
		move := "↑↓"
		if p.tabLine() {
			move = "←→"
		}
		return []Key{{move, "select tab"}, {"tab", "content"}, {"enter", "open"}}
	}
	t := p.cur()
	var keys []Key
	if p.hasTabs() {
		pane := "sidebar"
		if p.tabLine() {
			pane = "tabs"
		}
		keys = append(keys, Key{"tab", pane})
	}
	if t.Custom != nil {
		keys = append(keys, t.Custom.Keys()...)
		if !p.Capturing() {
			keys = append(keys, p.globalKeys...)
		}
		return keys
	}
	return append(append(append(keys, t.Keys...), p.globalKeys...), Key{"/", "filter"})
}

func (p *TabPage) Init() tea.Cmd {
	p.reload()
	return p.syncFocus()
}

func (p *TabPage) reload() {
	t := p.cur()
	if t.Custom != nil {
		t.Custom.Load()
	} else if t.Load != nil && t.List != nil {
		t.List.SetRows(t.Load())
		if t.Below != nil && p.w > 0 {
			p.SetSize(p.w, p.h) // the list's height depends on its rows
		}
	}
	p.loaded[p.t.Active] = true
}

// fit truncates every line to the content width so headers never wrap and
// break the height budget.
func (p *TabPage) fit(s string) string { return fitWidth(s, p.contentW()) }

func fitWidth(s string, w int) string {
	if w <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if ansi.StringWidth(l) > w {
			lines[i] = ansi.Truncate(l, w, "…")
		}
	}
	return strings.Join(lines, "\n")
}

// block cuts or pads s to exactly w×h cells, so panes line up side by side.
func block(s string, w, h int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > h {
		lines = lines[:h]
	}
	for len(lines) < h {
		lines = append(lines, "")
	}
	for i, l := range lines {
		if n := ansi.StringWidth(l); n > w {
			lines[i] = ansi.Truncate(l, w, "…")
		} else if n < w {
			lines[i] = l + strings.Repeat(" ", w-n)
		}
	}
	return strings.Join(lines, "\n")
}

// Layout: an optional summary (top) spans the page, then the tabs sit in a
// sidebar left of the content. Pages with one tab have no tab navigation;
// terminals too narrow for a sidebar get the tabs as one line above the
// content instead.
const sidebarMinPage = 70

// sideW is the sidebar's width including its border and the gap after it,
// or 0 without one.
func (p *TabPage) sideW() int {
	if len(p.tabs) < 2 || p.w < sidebarMinPage {
		return 0
	}
	n := 0
	for _, t := range p.tabs {
		n = max(n, ansi.StringWidth(t.Name))
	}
	return min(max(n+8, 17), 25) // "▍ " name " 1 " "│ "
}

func (p *TabPage) tabLine() bool { return len(p.tabs) > 1 && p.sideW() == 0 }

func (p *TabPage) contentW() int { return p.w - p.sideW() }

// topH is the height of the summary and the rule under it.
func (p *TabPage) topH() int {
	if p.top == nil {
		return 0
	}
	return lipgloss.Height(p.top()) + 1
}

func (p *TabPage) SetSize(w, h int) {
	p.w, p.h = w, h
	for i := range p.tabs {
		p.sizeTab(i)
	}
}

func (p *TabPage) sizeTab(i int) {
	cw := p.contentW()
	t := p.tabs[i]
	bh := p.h - p.topH()
	if p.tabLine() {
		bh -= 2
	}
	if t.Header != nil && i == p.t.Active {
		bh -= lipgloss.Height(t.Header())
	}
	if bh < 2 {
		bh = 2
	}
	t.belowH = 0
	if t.List != nil && t.Below != nil && i == p.t.Active {
		if below := t.Below(cw); below != "" {
			rows := t.List.Len()
			if t.List.Filtering() || t.List.filter.Value() != "" {
				rows++
			}
			if !t.List.NoHeader {
				rows++
			}
			listH := min(max(rows, 1), max(bh/2, 3))
			if bh-listH-1 >= 3 {
				t.belowH = bh - listH - 1 // one line separates list and README
				bh = listH
			}
		}
	}
	if t.List != nil {
		t.List.SetSize(cw, bh)
	}
	if t.Custom != nil {
		t.Custom.SetSize(cw, bh)
	}
}

func (p *TabPage) Update(msg tea.Msg) (Page, tea.Cmd) {
	t := p.cur()
	switch msg := msg.(type) {
	case refreshMsg:
		return p, p.refresh(msg)
	case tickMsg:
		if t.Custom != nil {
			if cmd, ok := t.Custom.Update(msg); ok {
				return p, cmd
			}
		}
		return p, nil
	case tea.MouseMsg:
		if !isClick(msg) {
			return p, nil
		}
		if p.t.Click(p.ctx.St, msg) {
			return p, p.selectTab(p.t.Active, false)
		}
		if t.Custom != nil {
			focusCmd := p.setFocusSide(false)
			cmd, _ := t.Custom.Update(msg)
			return p, tea.Batch(focusCmd, cmd)
		}
		if t.List != nil {
			// a click selects a row; a click on the selected row opens it
			if i := t.List.RowAt(msg); i >= 0 {
				wasSide := p.focusSide
				p.setFocusSide(false)
				if wasSide || i != t.List.Cursor() {
					t.List.SetCursor(i)
					return p, nil
				}
				return p.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			}
		}
		if p.ctx.St.Hit("content", msg) {
			return p, p.setFocusSide(false)
		}
		return p, nil
	case tea.KeyPressMsg:
		k := msg.String()
		if p.focusSide {
			switch k {
			case "tab", "shift+tab", "enter":
				return p, p.setFocusSide(false)
			case "up", "k", "ctrl+p":
				return p, p.moveTab(-1)
			case "down", "j", "ctrl+n":
				return p, p.moveTab(1)
			case "left", "h":
				if p.tabLine() {
					return p, p.moveTab(-1)
				}
				return p, nil
			case "right", "l":
				if p.tabLine() {
					return p, p.moveTab(1)
				}
				return p, nil
			case "home", "g":
				return p, p.selectTab(0, true)
			case "end", "G":
				return p, p.selectTab(len(p.tabs)-1, true)
			case "r":
				return p, tea.Batch(p.refresh(refreshMsg{"local"}), toast("refreshed"))
			}
			if p.t.SelectDigit(k) {
				return p, p.selectTab(p.t.Active, false)
			}
			if p.global != nil {
				if cmd, ok := p.global(k); ok {
					return p, cmd
				}
			}
			return p, nil
		}

		if p.hasTabs() && (k == "tab" || k == "shift+tab") {
			canTabOut := !p.Capturing()
			if !canTabOut {
				if to, ok := t.Custom.(interface{ TabOut() bool }); ok && to.TabOut() {
					canTabOut = true
				}
			}
			if canTabOut {
				return p, p.setFocusSide(true)
			}
		}
		if !p.Capturing() {
			if p.t.SelectDigit(k) {
				return p, p.selectTab(p.t.Active, false)
			}
			if k == "r" {
				return p, tea.Batch(p.refresh(refreshMsg{"local"}), toast("refreshed"))
			}
		}
		if t.Custom != nil {
			if cmd, ok := t.Custom.Update(msg); ok {
				return p, cmd
			}
		}
		if t.List != nil {
			if ok, cmd := t.List.Update(msg); ok {
				return p, cmd
			}
		}
		if t.Handle != nil {
			var row *Row
			if t.List != nil {
				row = t.List.Selected()
			}
			if cmd, ok := t.Handle(k, row); ok {
				return p, cmd
			}
		}
		if p.global != nil && !p.Capturing() {
			if cmd, ok := p.global(k); ok {
				return p, cmd
			}
		}
	default:
		if t.Custom != nil {
			cmd, _ := t.Custom.Update(msg)
			return p, cmd
		}
	}
	return p, nil
}

func (p *TabPage) View() string {
	st := p.ctx.St
	var b strings.Builder
	sw, cw := p.sideW(), p.contentW()
	if p.top != nil {
		b.WriteString(fitWidth(p.top(), p.w) + "\n")
		rule := strings.Repeat("─", max(p.w, 0))
		if sw > 0 {
			rule = strings.Repeat("─", sw-2) + "┬" + strings.Repeat("─", max(p.w-sw+1, 0))
		}
		b.WriteString(st.SideBorder.Render(rule) + "\n")
	}
	h := p.h - p.topH()
	if sw == 0 {
		if p.tabLine() {
			b.WriteString(p.t.View(st, p.w) + "\n" + st.Faint.Render(strings.Repeat("─", p.w)) + "\n")
		}
		b.WriteString(p.content(cw))
		return b.String()
	}
	b.WriteString(lipgloss.JoinHorizontal(lipgloss.Top, p.sidebar(sw, h), st.Zone("content", block(p.content(cw), cw, h))))
	return b.String()
}

// content is the active tab's body: its header, then the list (with the
// README below) or the custom pane.
func (p *TabPage) content(cw int) string {
	st := p.ctx.St
	var b strings.Builder
	t := p.cur()
	if t.Header != nil {
		b.WriteString(p.fit(t.Header()) + "\n")
	}
	if t.Custom != nil {
		b.WriteString(t.Custom.View())
	} else if t.List != nil {
		b.WriteString(t.List.View())
		if t.belowH > 0 {
			lines := strings.Split(strings.TrimRight(t.Below(cw), "\n"), "\n")
			if len(lines) > t.belowH {
				lines = append(lines[:t.belowH-1], st.Faint.Render("  "+t.BelowMore))
			}
			b.WriteString("\n" + st.Faint.Render(strings.Repeat("─", cw)) + "\n" + p.fit(strings.Join(lines, "\n")))
		}
	}
	return b.String()
}

// sidebar lists the tabs, the active one highlighted, each with the digit
// that jumps to it; a click switches to it. When there are more tabs than
// lines it scrolls to keep the active one in view.
func (p *TabPage) sidebar(sw, h int) string {
	st := p.ctx.St
	inner := sw - 2
	from := 0
	if len(p.tabs) > h {
		from = min(max(p.t.Active-h/2, 0), len(p.tabs)-h)
	}
	lines := make([]string, 0, h)
	for i := from; i < len(p.tabs) && len(lines) < h; i++ {
		num := "  "
		if i < 10 {
			num = fmt.Sprintf("%d ", (i+1)%10)
		}
		name := ansi.Truncate(p.tabs[i].Name, inner-2-len(num), "…")
		gap := strings.Repeat(" ", max(inner-2-ansi.StringWidth(name)-len(num), 0))
		var l string
		if i == p.t.Active {
			if p.focusSide {
				l = st.SideMark.Render("▍") + st.SideActive.Render(" "+name+gap) + st.SideActive.Faint(true).Render(num)
			} else {
				l = st.SideActiveBlur.Render("  "+name+gap) + st.SideActiveBlur.Faint(true).Render(num)
			}
		} else {
			l = "  " + st.Side.Render(name+gap) + st.SideNum.Render(num)
		}
		lines = append(lines, st.Zone(fmt.Sprintf("tab:%d", i), l))
	}
	if from > 0 {
		lines[0] = st.Faint.Render(block("  ↑ more", inner, 1))
	}
	if from+h < len(p.tabs) {
		lines[h-1] = st.Faint.Render(block("  ↓ more", inner, 1))
	}
	for len(lines) < h {
		lines = append(lines, strings.Repeat(" ", inner))
	}
	border := st.SideBorder
	if p.focusSide {
		border = st.SideBorderFocus
	}
	for i := range lines {
		lines[i] += border.Render("│") + " "
	}
	return strings.Join(lines, "\n")
}
