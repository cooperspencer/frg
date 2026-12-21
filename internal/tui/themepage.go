package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/cooperspencer/frg/internal/store"
)

// sessionTheme is the theme a session starts with: the user's pick, else
// the server's default (config theme).
func sessionTheme(ctx *Ctx) *Theme {
	if ctx.User != nil {
		if name := ctx.F.Store.UserTheme(ctx.Ctx, ctx.User.ID); name != "" {
			if t, ok := ThemeByName(name); ok {
				return t
			}
		}
	}
	t, _ := ThemeByName(ctx.F.Cfg.Theme)
	return t
}

// ThemePage lists the themes. Moving the selection previews a theme on the
// whole session; enter keeps it (and saves it for the account), esc goes
// back to the one before.
type ThemePage struct {
	ctx   *Ctx
	list  *List
	orig  *Theme
	saved bool
	w, h  int
}

func NewThemePage(ctx *Ctx) *ThemePage {
	p := &ThemePage{ctx: ctx, orig: ctx.St.Theme()}
	p.list = NewList(ctx.St, Column{Title: "", Width: 1}, Column{Title: "THEME", Width: 22}, Column{Title: "", Width: 8},
		Column{Title: "", Flex: 1, HideBelow: 60})
	p.list.NoHeader = true
	p.list.KeepColors = true // the swatches are the point
	p.list.SetRows(p.rows())
	for i, t := range Themes {
		if t == p.orig {
			p.list.SetCursor(i)
		}
	}
	return p
}

func (p *ThemePage) Title() string { return "Theme" }
func (p *ThemePage) Init() tea.Cmd { return nil }

func (p *ThemePage) Capturing() bool { return p.list.Filtering() }

func (p *ThemePage) Keys() []Key {
	return []Key{{"↑↓", "preview"}, {"enter", "use theme"}, {"/", "filter"}}
}

// rows: the current theme's mark, the name, a swatch in the theme's own
// colours and its description.
func (p *ThemePage) rows() []Row {
	st := p.ctx.St
	var rows []Row
	for _, t := range Themes {
		mark := " "
		if t == p.orig {
			mark = st.StatusOK.Render("✓")
		}
		var sw strings.Builder
		for _, c := range []themeColor{t.Accent, t.Accent2, t.Green, t.Yellow, t.Red, t.Blue, t.Pink, t.Teal} {
			sw.WriteString(lipgloss.NewStyle().Foreground(st.col(c)).Render("●"))
		}
		rows = append(rows, Row{Cols: []string{mark, st.Bold.Render(t.Name), sw.String(), st.Subtle.Render(t.Desc)},
			Filter: t.Name + " " + t.Desc, Data: t})
	}
	return rows
}

// preview applies the selected theme to the session and redraws the rows
// in it.
func (p *ThemePage) preview() {
	r := p.list.Selected()
	if r == nil {
		return
	}
	if t := r.Data.(*Theme); t != p.ctx.St.Theme() {
		p.ctx.St.SetTheme(t)
		p.list.SetRows(p.rows())
	}
}

func (p *ThemePage) apply() tea.Cmd {
	r := p.list.Selected()
	if r == nil {
		return nil
	}
	t := r.Data.(*Theme)
	p.ctx.St.SetTheme(t)
	p.saved = true
	msg := "theme: " + t.Name
	if p.ctx.User == nil {
		return tea.Sequence(pop, toast(msg+" (for this session; sign in to keep it)"))
	}
	f, c, id := p.ctx.F, p.ctx.Ctx, p.ctx.User.ID
	return do(func() error { return f.Store.SetUserTheme(c, id, t.Name) }, msg, pop)
}

// Close puts the theme from before back unless one was picked.
func (p *ThemePage) Close() {
	if !p.saved {
		p.ctx.St.SetTheme(p.orig)
	}
}

func (p *ThemePage) SetSize(w, h int) {
	p.w, p.h = w, h
	p.list.SetSize(w, max(h-p.previewH()-2, 3))
}

func (p *ThemePage) Update(msg tea.Msg) (Page, tea.Cmd) {
	switch msg := msg.(type) {
	case refreshMsg:
		p.list.SetRows(p.rows())
		return p, nil
	case tea.MouseMsg:
		if !isClick(msg) {
			return p, nil
		}
		if i := p.list.RowAt(msg); i >= 0 {
			if i == p.list.Cursor() {
				return p, p.apply()
			}
			p.list.SetCursor(i)
			p.preview()
		}
	case tea.KeyPressMsg:
		if !p.list.Filtering() && msg.String() == "enter" {
			return p, p.apply()
		}
		if ok, cmd := p.list.Update(msg); ok {
			p.preview()
			return p, cmd
		}
	}
	return p, nil
}

// previewH is the height of the sample below the list.
func (p *ThemePage) previewH() int { return 9 }

func (p *ThemePage) View() string {
	st := p.ctx.St
	head := " " + st.Subtle.Render("Move to preview a theme on everything, ") + st.Key.Render("enter") +
		st.Subtle.Render(" keeps it, ") + st.Key.Render("esc") + st.Subtle.Render(" goes back.")
	return head + "\n\n" + p.list.View() + "\n" + st.Faint.Render(strings.Repeat("─", p.w)) + "\n" + p.sample()
}

// sample shows the current theme on the things frg draws most.
func (p *ThemePage) sample() string {
	st := p.ctx.St
	code := st.HighlightLang("go", "// Greet says hello.\nfunc Greet(name string) string {\n\treturn fmt.Sprintf(\"hello %s, #%d\", name, 42)\n}")
	diff := st.colorDiff("@@ -1,2 +1,2 @@\n-old line\n+new line\n unchanged", p.w)
	statuses := strings.Join([]string{st.StatusBadge(store.StatusSuccess), st.StatusBadge(store.StatusFailure),
		st.StatusBadge(store.StatusRunning), st.StatusBadge(store.StatusQueued)}, " ")
	labels := st.Label.Render("bug") + " " + st.Accent.Render("main") + " " + st.Accent.Render("a1b2c3d4") + " " +
		st.Faint.Render("2h ago")
	var heat strings.Builder
	for i := range st.Heat {
		heat.WriteString(st.Heat[i].Render("■ "))
	}
	left := indent(strings.TrimRight(code, "\n"), " ") + "\n\n " + statuses + "\n " + labels + "  " + heat.String()
	right := strings.TrimRight(diff, "\n")
	if p.w < 90 {
		return left
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, lipgloss.NewStyle().Width(p.w/2+10).Render(left), right)
}
