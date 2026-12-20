package tui

import (
	"fmt"
	"sort"
	"strings"
	"unicode"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The command palette (ctrl+k) finds anything to do by typing a few
// letters: the current screen's actions and tabs, general commands and every
// repository you can see. It sits over the dimmed screen; actions run as the
// key press they stand for, so screens need nothing to take part.

type command struct {
	Label string // what it does, e.g. "New issue"
	Kind  string // Action, Go to, General, Repository
	Hint  string // its key, if it has one
	Desc  string // searched too, shown dim (a repository's description)
	Run   func() tea.Cmd
}

type cmdPalette struct {
	st      *Styles
	input   textinput.Model
	all     []command
	shown   []match
	cursor  int
	offset  int
	maxRows int
}

type match struct {
	cmd   command
	score int
	pos   map[int]bool // matched runes of the label
}

func newCmdPalette(st *Styles, cmds []command) *cmdPalette {
	ti := st.TextInput()
	ti.Prompt = "› "
	ti.Placeholder = "Type a command, tab or repository…"
	ti.Focus()
	p := &cmdPalette{st: st, input: ti, all: cmds, maxRows: 10}
	p.filter()
	return p
}

// commands collects what the palette offers on the current screen.
func (a *App) commands() []command {
	var cmds []command
	press := func(key string) func() tea.Cmd {
		return func() tea.Cmd {
			k, _ := keyMsg(key)
			_, cmd := a.Update(k)
			return cmd
		}
	}
	// the screen's own actions, as its key hints list them
	seen := map[string]bool{}
	for _, k := range a.top().Keys() {
		if _, ok := keyMsg(k.Key); !ok || seen[k.Key] || k.Key == "esc" || k.Key == "?" {
			continue
		}
		seen[k.Key] = true
		cmds = append(cmds, command{Label: capitalize(k.Desc), Kind: "Action", Hint: k.Key, Run: press(k.Key)})
	}
	if tp, ok := a.top().(*TabPage); ok {
		for i, t := range tp.tabs {
			if i == tp.t.Active {
				continue
			}
			hint := ""
			if i < 10 {
				hint = fmt.Sprint((i + 1) % 10)
			}
			cmds = append(cmds, command{Label: t.Name, Kind: "Go to", Hint: hint, Run: func() tea.Cmd { return tp.Switch(i) }})
		}
	}
	general := []command{
		{Label: "Pick a theme", Hint: "T", Run: press("T")},
		{Label: "Keyboard help", Hint: "?", Run: press("?")},
		{Label: "Refresh", Hint: "r", Run: press("r")},
		{Label: "Mouse on/off (to select text)", Hint: "ctrl+g", Run: press("ctrl+g")},
	}
	if len(a.stack) > 1 {
		general = append([]command{{Label: "Home", Hint: "H", Run: press("H")}, {Label: "Back", Hint: "esc", Run: func() tea.Cmd { return pop }}}, general...)
	}
	general = append(general, command{Label: "Quit", Hint: "ctrl+c", Run: func() tea.Cmd { return tea.Quit }})
	for _, c := range general {
		c.Kind = "General"
		cmds = append(cmds, c)
	}
	repos, _ := a.ctx.F.VisibleRepos(a.ctx.Ctx, a.ctx.User)
	for _, r := range repos {
		cmds = append(cmds, command{Label: r.FullName(), Kind: "Repository", Desc: SanitizeLine(r.Description),
			Run: func() tea.Cmd { return push(NewRepoPage(a.ctx, r)) }})
	}
	return cmds
}

func capitalize(s string) string {
	r := []rune(s)
	if len(r) > 0 {
		r[0] = unicode.ToUpper(r[0])
	}
	return string(r)
}

// filter ranks the commands against the query; with none they keep their
// order (screen actions first).
func (p *cmdPalette) filter() {
	q := strings.ToLower(strings.TrimSpace(p.input.Value()))
	p.shown = p.shown[:0]
	for i, c := range p.all {
		score, pos, ok := fuzzyScore(c, q)
		if ok {
			p.shown = append(p.shown, match{cmd: c, score: score*1000 - i, pos: pos})
		}
	}
	if q != "" {
		sort.SliceStable(p.shown, func(i, j int) bool { return p.shown[i].score > p.shown[j].score })
	}
	p.cursor, p.offset = 0, 0
}

// fuzzyScore matches every space-separated term of q in order against the
// command (its label first, then kind and description). Matches at the start
// of words and runs of consecutive letters score higher; whole substrings of
// the label the most.
func fuzzyScore(c command, q string) (int, map[int]bool, bool) {
	pos := map[int]bool{}
	if q == "" {
		return 0, pos, true
	}
	label := []rune(strings.ToLower(c.Label))
	text := []rune(strings.ToLower(c.Label + " " + c.Kind + " " + c.Desc))
	total := 0
	for _, term := range strings.Fields(q) {
		if i := strings.Index(string(label), term); i >= 0 {
			total += 50 + len(term)*5
			if i == 0 {
				total += 30
			}
			start := len([]rune(string(label)[:i]))
			for k := range []rune(term) {
				pos[start+k] = true
			}
			continue
		}
		t := []rune(term)
		j, prev, score := 0, -2, 0
		for i := 0; i < len(text) && j < len(t); i++ {
			if text[i] != t[j] {
				continue
			}
			score++
			if i == 0 || strings.ContainsRune(" -_/.", text[i-1]) {
				score += 8
			}
			if i == prev+1 {
				score += 5
			}
			if i < len(label) {
				pos[i] = true
				score += 2
			}
			prev = i
			j++
		}
		if j < len(t) {
			return 0, nil, false
		}
		total += score
	}
	return total, pos, true
}

func (p *cmdPalette) selected() *command {
	if p.cursor < 0 || p.cursor >= len(p.shown) {
		return nil
	}
	return &p.shown[p.cursor].cmd
}

func (p *cmdPalette) move(d int) {
	if len(p.shown) == 0 {
		return
	}
	p.cursor = (p.cursor + d + len(p.shown)) % len(p.shown)
	if p.cursor < p.offset {
		p.offset = p.cursor
	}
	if p.cursor >= p.offset+p.maxRows {
		p.offset = p.cursor - p.maxRows + 1
	}
}

// update handles a key; run is the command to execute (the palette closes),
// done closes it without one.
func (p *cmdPalette) update(msg tea.KeyPressMsg) (run *command, done bool, cmd tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+k":
		return nil, true, nil
	case "enter":
		if c := p.selected(); c != nil {
			return c, true, nil
		}
		return nil, false, nil
	case "up", "ctrl+p", "shift+tab":
		p.move(-1)
		return nil, false, nil
	case "down", "ctrl+n", "tab":
		p.move(1)
		return nil, false, nil
	}
	before := p.input.Value()
	p.input, cmd = p.input.Update(msg)
	if p.input.Value() != before {
		p.filter()
	}
	return nil, false, cmd
}

// click runs the row under the mouse; a click elsewhere closes the palette.
func (p *cmdPalette) click(m tea.MouseMsg) (run *command, done bool) {
	for i := p.offset; i < len(p.shown) && i < p.offset+p.maxRows; i++ {
		if p.st.Hit(fmt.Sprintf("pal:%d", i), m) {
			return &p.shown[i].cmd, true
		}
	}
	if p.st.Hit("pal", m) {
		return nil, false
	}
	return nil, true
}

// box renders the palette itself, w cells wide.
func (p *cmdPalette) box(w int) string {
	st := p.st
	inner := w - 4 // border and padding
	p.input.SetWidth(inner - 3)
	var b strings.Builder
	b.WriteString(p.input.View() + "\n")
	b.WriteString(st.Faint.Render(strings.Repeat("─", inner)) + "\n")
	if len(p.shown) == 0 {
		b.WriteString(st.Faint.Render("No matches"))
	}
	for i := p.offset; i < len(p.shown) && i < p.offset+p.maxRows; i++ {
		m := p.shown[i]
		right := st.Faint.Render(fmt.Sprintf("%10s", m.cmd.Kind))
		if m.cmd.Hint != "" {
			right += "  " + st.Key.Render(fmt.Sprintf("%-6s", m.cmd.Hint))
		} else {
			right += "        "
		}
		sel := i == p.cursor
		var label strings.Builder
		for k, r := range []rune(m.cmd.Label) {
			switch {
			case m.pos[k]:
				label.WriteString(st.Label.Underline(true).Render(string(r)))
			case sel:
				label.WriteString(st.Bold.Render(string(r)))
			default:
				label.WriteString(string(r))
			}
		}
		left := label.String()
		if m.cmd.Desc != "" {
			left += "  " + st.Faint.Render(m.cmd.Desc)
		}
		room := inner - 2 - ansi.StringWidth(right)
		left = ansi.Truncate(left, max(room, 1), "…")
		line := left + strings.Repeat(" ", max(room-ansi.StringWidth(left), 1)) + right
		if sel {
			line = st.SelMark.Render("▍") + " " + line
		} else {
			line = "  " + line
		}
		b.WriteString(st.Zone(fmt.Sprintf("pal:%d", i), line))
		if i < p.offset+p.maxRows-1 && i < len(p.shown)-1 {
			b.WriteByte('\n')
		}
	}
	if n := len(p.shown); n > p.maxRows {
		b.WriteString("\n" + st.Faint.Render(fmt.Sprintf("  %d of %d · ↑↓ to see more", p.cursor+1, n)))
	}
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(st.col(st.th.Accent)).Padding(0, 1).Width(w - 2)
	return st.Zone("pal", box.Render(b.String()))
}

// overlay lays the palette over the screen, which is dimmed and loses its
// colours (and clickable zones) while the palette is open.
func (p *cmdPalette) overlay(screen string, w, h int) string {
	bw := min(76, w-4)
	if bw < 30 {
		bw = w
	}
	box := strings.Split(p.box(bw), "\n")
	lines := strings.Split(ansi.Strip(screen), "\n")
	for len(lines) < h {
		lines = append(lines, "")
	}
	x := max((w-bw)/2, 0)
	y := min(max(h/6, 1), max(h-len(box), 0))
	for i, l := range lines {
		if n := ansi.StringWidth(l); n < w {
			l += strings.Repeat(" ", w-n)
		}
		if bi := i - y; bi >= 0 && bi < len(box) {
			lines[i] = p.st.Faint.Render(ansi.Truncate(l, x, "")) + box[bi] + p.st.Faint.Render(ansi.TruncateLeft(l, x+bw, ""))
		} else {
			lines[i] = p.st.Faint.Render(l)
		}
	}
	return strings.Join(lines, "\n")
}
