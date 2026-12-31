// Package tui is the primary interface of frg: a Bubble Tea application
// served over SSH. Each session gets its own App with the user's identity.
package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

// Ctx is shared by all pages of a session.
type Ctx struct {
	F      *forge.Forge
	User   *store.User // nil = anonymous
	PubKey gossh.PublicKey
	St     *Styles
	Ctx    context.Context
}

func (c *Ctx) Access(r *store.Repo) store.Access { return c.F.AccessLevel(c.Ctx, c.User, r) }

// Key is a footer hint.
type Key struct{ Key, Desc string }

// Page is one screen on the navigation stack.
type Page interface {
	Init() tea.Cmd
	Update(tea.Msg) (Page, tea.Cmd)
	View() string
	Title() string
	Keys() []Key
	SetSize(w, h int)
}

// capturer pages consume all keys (text entry), so global shortcuts are disabled.
type capturer interface{ Capturing() bool }

// ---------------------------------------------------------------- messages

type pushMsg struct{ p Page }
type popMsg struct{}
type replaceMsg struct{ p Page }
type toastMsg struct {
	text string
	err  bool
}
type refreshMsg struct{ topic string }
type tickMsg time.Time

func push(p Page) tea.Cmd    { return func() tea.Msg { return pushMsg{p} } }
func replace(p Page) tea.Cmd { return func() tea.Msg { return replaceMsg{p} } }
func pop() tea.Msg           { return popMsg{} }
func noopCmd() tea.Msg       { return nil }
func toast(s string) tea.Cmd { return func() tea.Msg { return toastMsg{text: s} } }
func toastErr(err error) tea.Cmd {
	return func() tea.Msg {
		if errors.Is(err, forge.ErrForbidden) {
			return toastMsg{text: "permission denied", err: true}
		}
		return toastMsg{text: err.Error(), err: true}
	}
}

// do runs fn asynchronously and reports the outcome as a toast; on success it
// optionally follows with `then` (e.g. pop + refresh).
func do(fn func() error, ok string, then ...tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		if err := fn(); err != nil {
			if errors.Is(err, forge.ErrForbidden) {
				return toastMsg{text: "permission denied", err: true}
			}
			return toastMsg{text: err.Error(), err: true}
		}
		return batchMsg(append([]tea.Cmd{toast(ok)}, then...))
	}
}

type batchMsg []tea.Cmd

// ---------------------------------------------------------------- app

type App struct {
	ctx    *Ctx
	stack  []Page
	w, h   int
	toast  string
	toastE bool
	toastT time.Time
	help   bool
	sub    <-chan string
	unsub  func()
	unread int
	// noMouse: mouse reporting is off (ctrl+g) so the terminal can select text
	noMouse bool
	pal     *cmdPalette // the open command palette (ctrl+k), or nil
}

func New(ctx *Ctx, first Page) *App {
	ctx.St.SetTheme(sessionTheme(ctx))
	a := &App{ctx: ctx, stack: []Page{first}}
	a.sub, a.unsub = ctx.F.Broker.Subscribe()
	return a
}

type closer interface{ Close() }

func closePage(p Page) {
	if c, ok := p.(closer); ok {
		c.Close()
	}
}

func (a *App) Close() {
	for _, p := range a.stack {
		closePage(p)
	}
	if a.unsub != nil {
		a.unsub()
	}
	a.ctx.St.Close()
}

func (a *App) top() Page { return a.stack[len(a.stack)-1] }

func (a *App) waitBroker() tea.Cmd {
	return func() tea.Msg {
		topic, ok := <-a.sub
		if !ok {
			return nil
		}
		return refreshMsg{topic}
	}
}

func tick() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (a *App) Init() tea.Cmd {
	a.refreshUnread()
	cmds := []tea.Cmd{a.top().Init(), a.waitBroker(), tick()}
	// Over SSH, OpenSSH rarely forwards COLORTERM, so modern terminals arrive
	// as TERM=xterm-256color / tmux-256color (ANSI256). Query XTVERSION
	// (CSI > 0 q) asynchronously to upgrade true-colour terminals without
	// blocking or breaking terminals that ignore it (such as Apple Terminal).
	if a.ctx.St.Profile() == colorprofile.ANSI256 {
		cmds = append(cmds, tea.RequestTerminalVersion)
	}
	return tea.Batch(cmds...)
}

// isTrueColorTerminal reports whether an XTVERSION response identifies a
// terminal emulator known to support 24-bit TrueColor.
func isTrueColorTerminal(version string) bool {
	v := strings.ToLower(strings.TrimSpace(version))
	for _, needle := range []string{
		"iterm2", "ghostty", "kitty", "wezterm", "alacritty", "foot",
		"konsole", "vte", "windows terminal", "ms-terminal", "xterm.js",
		"xterm", "mintty", "warp", "tabby", "contour", "zellij", "zutty",
		"hyper", "waveterm", "blackbox", "putty", "termius", "blink",
		"mobaxterm", "securecrt",
	} {
		if strings.Contains(v, needle) {
			return true
		}
	}
	for _, prefix := range []string{"rio ", "rio(", "rio-", "st ", "st(", "st-"} {
		if strings.HasPrefix(v, prefix) {
			return true
		}
	}
	return v == "rio" || v == "st"
}

func (a *App) refreshUnread() {
	if a.ctx.User != nil {
		a.unread = a.ctx.F.UnreadCount(a.ctx.Ctx, a.ctx.User)
	}
}

// one line each: the header bar and the key hints
const headerH, footerH = 1, 1

func (a *App) contentSize() (int, int) {
	h := a.h - headerH - footerH
	if h < 3 {
		h = 3
	}
	return a.w, h
}

// reauth reloads the session's account before every key press, so a removed
// key, a suspended/deleted account, lost admin rights, or revoked repository
// permissions take effect right away instead of when the SSH session ends. It
// reports false when the session must end.
func (a *App) reauth() bool {
	c := a.ctx
	if c.User != nil {
		u, err := c.F.SessionUser(c.Ctx, c.User.ID, c.PubKey, (*store.SSHKey).AllowsTUI)
		switch {
		case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrAccountSuspended):
			return false
		case err != nil:
			return true // a database hiccup: keep what we had
		}
		*c.User = *u // in place: pages hold this pointer
	}
	// Re-verify access on open stack pages (e.g., if a repo became private or
	// collaborator/org membership was revoked mid-session).
	for len(a.stack) > 1 {
		if rc, ok := a.stack[len(a.stack)-1].(interface{ recheck() bool }); ok && !rc.recheck() {
			a.stack = a.stack[:len(a.stack)-1]
			continue
		}
		break
	}
	return true
}

func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.w, a.h = msg.Width, msg.Height
		w, h := a.contentSize()
		for _, p := range a.stack {
			p.SetSize(w, h)
		}
		return a, nil
	case tea.TerminalVersionMsg:
		if a.ctx.St.Profile() < colorprofile.TrueColor {
			if isTrueColorTerminal(msg.Name) {
				return a, func() tea.Msg { return tea.ColorProfileMsg{Profile: colorprofile.TrueColor} }
			}
			// Terminal answered XTVERSION (so it handles modern queries safely);
			// ask it for RGB/Tc true-colour capabilities (e.g. tmux).
			return a, tea.Batch(tea.RequestCapability("RGB"), tea.RequestCapability("Tc"))
		}
		return a, nil
	case tea.ColorProfileMsg:
		if msg.Profile > a.ctx.St.Profile() {
			a.ctx.St.SetProfile(msg.Profile)
			return a, a.forward(refreshMsg{"pop"})
		}
		return a, nil
	case batchMsg:
		return a, tea.Sequence(msg...)
	case pushMsg:
		w, h := a.contentSize()
		msg.p.SetSize(w, h)
		a.stack = append(a.stack, msg.p)
		return a, msg.p.Init()
	case replaceMsg:
		closePage(a.top())
		w, h := a.contentSize()
		msg.p.SetSize(w, h)
		a.stack[len(a.stack)-1] = msg.p
		return a, msg.p.Init()
	case popMsg:
		if len(a.stack) > 1 {
			closePage(a.top())
			a.stack = a.stack[:len(a.stack)-1]
			// let the revealed page reload its data
			return a, a.forward(refreshMsg{"pop"})
		}
		return a, nil
	case toastMsg:
		a.toast, a.toastE, a.toastT = SanitizeLine(msg.text), msg.err, time.Now()
		return a, nil
	case refreshMsg:
		if msg.topic == "local" || msg.topic == "pop" {
			return a, a.forward(msg)
		}
		a.refreshUnread()
		return a, tea.Batch(a.forward(msg), a.waitBroker())
	case tickMsg:
		if a.toast != "" && time.Since(a.toastT) > 4*time.Second {
			a.toast = ""
		}
		return a, tea.Batch(a.forward(msg), tick())
	case tea.MouseMsg:
		return a, a.mouse(msg)
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			return a, tea.Quit
		}
		if msg.String() == "ctrl+g" { // works while typing too
			a.noMouse = !a.noMouse
			if a.noMouse {
				return a, toast("mouse off: drag to select text · ctrl+g turns it back on")
			}
			return a, toast("mouse on · ctrl+g to select text")
		}
		if !a.reauth() {
			return a, tea.Quit
		}
		if a.help {
			a.help = false
			return a, nil
		}
		if a.pal != nil {
			run, done, cmd := a.pal.update(msg)
			if done {
				a.pal = nil
			}
			if run != nil {
				return a, run.Run()
			}
			return a, cmd
		}
		capturing := false
		if c, ok := a.top().(capturer); ok {
			capturing = c.Capturing()
		}
		if !capturing {
			switch msg.String() {
			case "?":
				a.help = true
				return a, nil
			case "ctrl+k":
				a.pal = newCmdPalette(a.ctx.St, a.commands())
				return a, nil
			case "q":
				if len(a.stack) == 1 {
					return a, tea.Quit
				}
				return a, pop
			case "esc", "backspace":
				// pages get first shot at esc (e.g. clearing a filter)
				p, cmd := a.top().Update(msg)
				a.stack[len(a.stack)-1] = p
				if cmd != nil {
					return a, cmd
				}
				if len(a.stack) > 1 {
					return a, pop
				}
				return a, nil
			case "T":
				if _, ok := a.top().(*ThemePage); !ok {
					return a, push(NewThemePage(a.ctx))
				}
			case "H":
				if o, ok := a.top().(interface{ OwnsKey(string) bool }); ok && o.OwnsKey("H") {
					break
				}
				if len(a.stack) > 1 {
					for _, p := range a.stack[1:] {
						closePage(p)
					}
					a.stack = a.stack[:1]
					return a, a.forward(refreshMsg{"pop"})
				}
			}
		}
	}
	return a, a.forward(msg)
}

// mouse handles clicks on the frame (breadcrumbs, key hints), turns the
// wheel into ↑/↓ and hands other clicks to the page.
func (a *App) mouse(m tea.MouseMsg) tea.Cmd {
	st := a.ctx.St
	if w, ok := m.(tea.MouseWheelMsg); ok {
		if a.help {
			return nil
		}
		if w.Button != tea.MouseWheelUp && w.Button != tea.MouseWheelDown {
			return nil
		}
		if a.pal != nil {
			if w.Button == tea.MouseWheelUp {
				a.pal.move(-1)
			} else {
				a.pal.move(1)
			}
			return nil
		}
		k := tea.KeyPressMsg{Code: tea.KeyDown}
		if w.Button == tea.MouseWheelUp {
			k.Code = tea.KeyUp
		}
		_, cmd := a.Update(k)
		return cmd
	}
	if !isClick(m) {
		return nil
	}
	if !a.reauth() {
		return tea.Quit
	}
	if a.help {
		a.help = false
		return nil
	}
	if a.pal != nil {
		run, done := a.pal.click(m)
		if done {
			a.pal = nil
		}
		if run != nil {
			return run.Run()
		}
		return nil
	}
	for _, key := range st.frameKeys {
		if st.Hit("key:"+key, m) {
			k, _ := keyMsg(key)
			_, cmd := a.Update(k)
			return cmd
		}
	}
	if st.Hit("home", m) {
		return a.popTo(0)
	}
	for i := range a.stack[:len(a.stack)-1] {
		if st.Hit(fmt.Sprintf("crumb:%d", i), m) {
			return a.popTo(i)
		}
	}
	return a.forward(m)
}

// popTo closes the pages above stack[i] (a click on its breadcrumb).
func (a *App) popTo(i int) tea.Cmd {
	if i >= len(a.stack)-1 {
		return nil
	}
	for _, p := range a.stack[i+1:] {
		closePage(p)
	}
	a.stack = a.stack[:i+1]
	return a.forward(refreshMsg{"pop"})
}

func (a *App) forward(msg tea.Msg) tea.Cmd {
	p, cmd := a.top().Update(msg)
	a.stack[len(a.stack)-1] = p
	return cmd
}

func (a *App) View() tea.View {
	v := tea.NewView(a.render())
	v.AltScreen = true
	if !a.noMouse {
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

func (a *App) render() string {
	if a.w == 0 {
		return "loading…"
	}
	st := a.ctx.St
	st.frame()
	// header bar: brand  crumbs › … ……… unread  user; a click on a crumb
	// goes back to it
	var crumbs []string
	for i, p := range a.stack {
		if t := p.Title(); t != "" {
			c := st.BarCrumb.Render(t)
			if i < len(a.stack)-1 {
				c = st.Zone(fmt.Sprintf("crumb:%d", i), st.BarUser.Render(t))
			}
			crumbs = append(crumbs, c)
		}
	}
	if len(crumbs) > 3 {
		crumbs = append([]string{st.BarSep.Render("…")}, crumbs[len(crumbs)-3:]...)
	}
	left := st.Zone("home", st.Brand.Render(a.ctx.F.Cfg.Name)) + st.Bar.Render("  ") + strings.Join(crumbs, st.BarSep.Render(" › "))
	who := "anonymous"
	if a.ctx.User != nil {
		who = a.ctx.User.Name
		if a.ctx.User.IsAdmin {
			who += " · admin"
		}
	}
	right := st.BarUser.Render(who + " ")
	if a.unread > 0 {
		right = st.BarUnread.Render(fmt.Sprintf("● %d unread", a.unread)) + st.BarSep.Render("  ") + right
	}
	gap := a.w - ansi.StringWidth(left) - ansi.StringWidth(right)
	if gap < 1 {
		left = ansi.Truncate(left, max(a.w-ansi.StringWidth(right)-1, 0), "…")
		gap = max(a.w-ansi.StringWidth(left)-ansi.StringWidth(right), 0)
	}
	header := left + st.Bar.Render(strings.Repeat(" ", gap)) + right
	if ansi.StringWidth(header) > a.w {
		header = ansi.Truncate(header, a.w, "")
	}

	w, h := a.contentSize()
	var body string
	if a.help {
		body = a.helpView(w, h)
	} else {
		body = a.top().View()
	}
	body = lipgloss.NewStyle().Width(w).Height(h).MaxHeight(h).MaxWidth(w).Render(body)
	if a.pal != nil {
		body = a.pal.overlay(body, w, h)
	}

	// footer: toast or key hints
	var foot string
	if a.toast != "" {
		if a.toastE {
			foot = st.Error.Render("✗ " + a.toast)
		} else {
			foot = st.Status.Render("✓ " + a.toast)
		}
	} else {
		// ctrl+k first: it reaches everything else, so it must not be cut off
		keys := append(append([]Key{{"ctrl+k", "commands"}}, a.top().Keys()...), Key{"?", "help"})
		if len(a.stack) > 1 {
			keys = append(keys, Key{"esc", "back"})
		} else {
			keys = append(keys, Key{"q", "quit"})
		}
		var parts []string
		for _, k := range keys {
			parts = append(parts, st.KeyZone(k.Key, st.Key.Render(k.Key)+" "+st.KeyDesc.Render(k.Desc)))
		}
		foot = strings.Join(parts, "   ")
	}
	footer := st.Footer.Render(ansi.Truncate(foot, a.w-2, "…"))
	return st.paint(SanitizeSGR(st.scan(header+"\n"+body+"\n"+footer)), a.w)
}

func (a *App) helpView(w, h int) string {
	st := a.ctx.St
	section := func(title string, keys []Key) string {
		var b strings.Builder
		b.WriteString(st.Title.Render(title) + "\n")
		for _, k := range keys {
			b.WriteString(fmt.Sprintf("  %s  %s\n", st.Key.Render(fmt.Sprintf("%-10s", k.Key)), st.KeyDesc.Render(k.Desc)))
		}
		return b.String()
	}
	global := []Key{
		{"↑/↓ j/k", "move"}, {"enter", "open"}, {"tab", "switch pane"}, {"1-9, 0", "jump to tab"},
		{"/", "filter list"}, {"esc", "back / clear filter"}, {"H", "home"}, {"r", "refresh"},
		{"ctrl+u/d", "half page up/down"}, {"q", "back / quit"}, {"ctrl+c", "quit"},
		{"ctrl+g", "mouse on/off (off: select text)"}, {"T", "theme"}, {"ctrl+k", "command palette"},
	}
	content := section("Global", global) + "\n" + section("This screen", a.top().Keys()) +
		"\n" + st.Faint.Render("press any key to close")
	return lipgloss.Place(w, h, lipgloss.Center, lipgloss.Center, st.Help.Render(content))
}

// ---------------------------------------------------------------- tabs helper

type Tabs struct {
	Names   []string
	Active  int
	Focused bool
}

// SelectDigit jumps to tab 1–9 or 0 (the tenth tab).
func (t *Tabs) SelectDigit(s string) bool {
	if len(s) == 1 && s[0] >= '0' && s[0] <= '9' {
		i := int(s[0] - '1')
		if s == "0" {
			i = 9 // the tenth tab
		}
		if i < len(t.Names) {
			t.Active = i
			return true
		}
	}
	return false
}

// Click switches to the tab under the mouse, reporting whether it hit one.
func (t *Tabs) Click(st *Styles, m tea.MouseMsg) bool {
	for i := range t.Names {
		if st.Hit(fmt.Sprintf("tab:%d", i), m) {
			t.Active = i
			return true
		}
	}
	return false
}

func (t *Tabs) View(st *Styles, w int) string {
	render := func(numbers bool) []string {
		var parts []string
		for i, n := range t.Names {
			label := n
			if numbers && i < 10 { // digits 1-9 and 0 select the first ten tabs
				label = fmt.Sprintf("%d %s", (i+1)%10, n)
			}
			if i == t.Active {
				style := st.TabActive
				if t.Focused {
					style = st.TabActiveFocus
				}
				parts = append(parts, st.Zone(fmt.Sprintf("tab:%d", i), style.Render(label)))
			} else {
				parts = append(parts, st.Zone(fmt.Sprintf("tab:%d", i), st.Tab.Render(label)))
			}
		}
		return parts
	}
	parts := render(true)
	if width(parts) > w {
		parts = render(false)
	}
	// still too wide: drop tabs on the left until the active one fits
	// (with room for the "‹" and "…" markers)
	need := func(from int) int {
		n := width(parts[from:t.Active+1]) + 1
		if from > 0 {
			n++
		}
		return n
	}
	from := 0
	for from < t.Active && width(parts) > w && need(from) > w {
		from++
	}
	line := strings.Join(parts[from:], "")
	if from > 0 {
		line = st.Faint.Render("‹") + line
	}
	if ansi.StringWidth(line) > w {
		line = ansi.Truncate(line, w, "…")
	}
	return line
}

func width(parts []string) int {
	n := 0
	for _, p := range parts {
		n += ansi.StringWidth(p)
	}
	return n
}
