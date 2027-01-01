package tui

import (
	"fmt"
	"image/color"
	"math"
	"strings"
	"time"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/heatmap"
	"github.com/cooperspencer/frg/internal/refs"
	"github.com/cooperspencer/frg/internal/store"
	zone "github.com/lrstanley/bubblezone/v2"
)

// Styles are built per session from that session's colour profile and
// background so colour downsampling works correctly over SSH.
type Styles struct {
	profile colorprofile.Profile
	dark    bool
	th      *Theme
	hl      *highlighter
	// bgOn switches to the theme's background and text colour ("" = leave
	// the terminal's); see paint
	bgOn string
	// mouse zones of this session (see mouse.go)
	z         *zone.Manager
	frameKeys []string
	// refs are the references that lead somewhere, see withRefs
	refs map[refs.Ref]forge.RefTarget

	App, Header, Brand, Crumb, CrumbSep, User                  lipgloss.Style
	Footer, Key, KeyDesc, Status, Error                        lipgloss.Style
	Tab, TabActive, TabActiveFocus, TabBar                     lipgloss.Style
	Bar, BarCrumb, BarSep, BarUser, BarUnread                  lipgloss.Style // header bar
	Side, SideActive, SideActiveBlur, SideMark, SideNum        lipgloss.Style // tab sidebar
	SideBorder, SideBorderFocus                                lipgloss.Style
	SelMark                                                    lipgloss.Style
	Title, Subtle, Faint, Bold, Accent, Box, BoxFocus          lipgloss.Style
	Selected, SelectedBlur, Row, ColHeader                     lipgloss.Style
	Add, Del, Hunk, FileHdr                                    lipgloss.Style
	Label, Badge                                               lipgloss.Style
	Input, InputFocus, Help                                    lipgloss.Style
	StatusOK, StatusFail, StatusRun, StatusWait, StatusNeutral lipgloss.Style
	Heat                                                       [heatmap.Levels]lipgloss.Style // activity graph shades
}

func NewStyles(profile colorprofile.Profile, dark bool) *Styles {
	s := &Styles{profile: profile, dark: dark, z: newZones()}
	s.SetTheme(DefaultTheme)
	return s
}

func (s *Styles) col(c themeColor) color.Color {
	col := c.resolve(s.dark)
	if col == nil {
		return nil
	}
	return convertColor(s.profile, col)
}

// Profile is the session's active colour profile.
func (s *Styles) Profile() colorprofile.Profile { return s.profile }

// SetProfile switches the colour profile (e.g. upgrading from ANSI256 to
// TrueColor once the terminal reports its capabilities) and rebuilds styles.
func (s *Styles) SetProfile(p colorprofile.Profile) {
	if s.profile == p {
		return
	}
	s.profile = p
	if s.th != nil {
		s.SetTheme(s.th)
	}
}

// convertColor adapts c to p. For ANSI256 it matches against the xterm 256-colour
// palette in perceptual OKLab space rather than x/ansi's HSLuv conversion, which
// maps muted dark backgrounds (like Catppuccin Macchiato #24273A or Nord #2E3440)
// onto vivid blue (#00005F) or teal (#005F5F).
func convertColor(p colorprofile.Profile, c color.Color) color.Color {
	if c == nil || p <= colorprofile.ASCII {
		return nil
	}
	if p == colorprofile.ANSI256 {
		switch c.(type) {
		case ansi.BasicColor, ansi.IndexedColor:
			return c
		default:
			return nearestANSI256(c)
		}
	}
	return p.Convert(c)
}

type okLab struct{ l, a, b float64 }

var ansi256Lab = func() [256]okLab {
	var pal [256]okLab
	q2c := [6]uint8{0x00, 0x5f, 0x87, 0xaf, 0xd7, 0xff}
	for i := 16; i < 232; i++ {
		n := i - 16
		pal[i] = rgbToOKLab(q2c[n/36], q2c[(n/6)%6], q2c[n%6])
	}
	for i := 232; i < 256; i++ {
		v := uint8(8 + 10*(i-232))
		pal[i] = rgbToOKLab(v, v, v)
	}
	return pal
}()

func srgbToLinear(u float64) float64 {
	if u <= 0.04045 {
		return u / 12.92
	}
	return math.Pow((u+0.055)/1.055, 2.4)
}

func rgbToOKLab(r8, g8, b8 uint8) okLab {
	r := srgbToLinear(float64(r8) / 255.0)
	g := srgbToLinear(float64(g8) / 255.0)
	b := srgbToLinear(float64(b8) / 255.0)
	l := math.Cbrt(0.4122214708*r + 0.5363325363*g + 0.0514459929*b)
	m := math.Cbrt(0.2119034982*r + 0.6806995451*g + 0.1073969566*b)
	s := math.Cbrt(0.0883024619*r + 0.2817188376*g + 0.6299787005*b)
	return okLab{
		l: 0.2104542553*l + 0.7936177850*m - 0.0040720468*s,
		a: 1.9779984951*l - 2.4285922050*m + 0.4505937099*s,
		b: 0.0259040371*l + 0.7827717662*m - 0.8086757660*s,
	}
}

func nearestANSI256(c color.Color) ansi.IndexedColor {
	r, g, b, _ := c.RGBA()
	lab := rgbToOKLab(uint8(r>>8), uint8(g>>8), uint8(b>>8))
	best, bestD := 16, math.MaxFloat64
	for i := 16; i < 256; i++ {
		dl := lab.l - ansi256Lab[i].l
		da := lab.a - ansi256Lab[i].a
		db := lab.b - ansi256Lab[i].b
		if d := dl*dl + da*da + db*db; d < bestD {
			best, bestD = i, d
		}
	}
	return ansi.IndexedColor(best)
}

// Theme is the session's current theme.
func (s *Styles) Theme() *Theme { return s.th }

// SetTheme rebuilds every style from t. It works in place: pages hold this
// *Styles, so the whole session switches; text a page rendered earlier (list
// rows) keeps its colours until the page reloads.
func (s *Styles) SetTheme(t *Theme) {
	s.th = t
	s.hl = newHighlighter(s.profile, s.dark, t)
	s.bgOn = ""
	if !t.Bg.isZero() && (s.profile == colorprofile.TrueColor || s.profile == colorprofile.ANSI256) {
		// not with 16 colours: the nearest one would be a solid block
		s.bgOn = onSeq(lipgloss.NewStyle().Foreground(s.col(t.Text)).Background(s.col(t.Bg)))
	}
	cAccent, cAccent2, cText, cSubtle, cFaint, cBorder := s.col(t.Accent), s.col(t.Accent2), s.col(t.Text), s.col(t.Subtle), s.col(t.Faint), s.col(t.Border)
	cSelBg, cSelBg2, cBar := s.col(t.SelBg), s.col(t.SelBg2), s.col(t.Bar)
	cGreen, cRed, cYellow, cBlue := s.col(t.Green), s.col(t.Red), s.col(t.Yellow), s.col(t.Blue)
	cOnAccent := s.col(t.OnAccent)
	ns := lipgloss.NewStyle
	s.App = ns().Foreground(cText)
	s.Header = ns().Padding(0, 1)
	s.Brand = ns().Bold(true).Foreground(cOnAccent).Background(cAccent).Padding(0, 1)
	s.Crumb = ns().Foreground(cText).Bold(true)
	s.CrumbSep = ns().Foreground(cFaint)
	s.User = ns().Foreground(cSubtle)
	s.Footer = ns().Padding(0, 1).Foreground(cSubtle)
	s.Key = ns().Foreground(cAccent).Bold(true)
	s.KeyDesc = ns().Foreground(cSubtle)
	s.Status = ns().Foreground(cGreen)
	s.Error = ns().Foreground(cRed).Bold(true)
	s.Tab = ns().Foreground(cSubtle).Padding(0, 1)
	s.TabActive = ns().Foreground(cAccent).Bold(true).Padding(0, 1).Underline(true)
	s.TabActiveFocus = ns().Foreground(cAccent).Background(cSelBg).Bold(true).Padding(0, 1).Underline(true)
	s.TabBar = ns().BorderStyle(lipgloss.NormalBorder()).BorderBottom(true).BorderForeground(cBorder)
	// the header bar: every piece carries the bar's background, or a
	// piece's reset would cut a hole into it
	s.Bar = ns().Background(cBar)
	s.BarCrumb = s.Bar.Foreground(cText).Bold(true)
	s.BarSep = s.Bar.Foreground(cFaint)
	s.BarUser = s.Bar.Foreground(cSubtle)
	s.BarUnread = s.Bar.Foreground(cAccent).Bold(true)
	s.Side = ns().Foreground(cSubtle)
	s.SideActive = ns().Foreground(cAccent).Background(cSelBg).Bold(true)
	s.SideActiveBlur = ns().Foreground(cText).Background(cSelBg2).Bold(true)
	s.SideMark = ns().Foreground(cAccent).Background(cSelBg)
	s.SideNum = ns().Foreground(cFaint)
	s.SideBorder = ns().Foreground(cBorder)
	s.SideBorderFocus = ns().Foreground(cAccent)
	s.SelMark = ns().Foreground(cAccent).Background(cSelBg)
	s.Title = ns().Bold(true).Foreground(cText)
	s.Subtle = ns().Foreground(cSubtle)
	s.Faint = ns().Foreground(cFaint)
	s.Bold = ns().Bold(true)
	s.Accent = ns().Foreground(cAccent2)
	s.Box = ns().Border(lipgloss.RoundedBorder()).BorderForeground(cBorder).Padding(0, 1)
	s.BoxFocus = s.Box.BorderForeground(cAccent)
	s.Selected = ns().Background(cSelBg).Bold(true)
	s.SelectedBlur = ns().Background(cSelBg2)
	s.Row = ns()
	s.ColHeader = ns().Foreground(cFaint).Bold(true)
	s.Add = ns().Foreground(cGreen)
	s.Del = ns().Foreground(cRed)
	s.Hunk = ns().Foreground(cBlue)
	s.FileHdr = ns().Bold(true).Foreground(cAccent2)
	s.Label = ns().Foreground(cAccent).Bold(true)
	s.Badge = ns().Padding(0, 1).Foreground(cOnAccent).Background(cSubtle)
	s.Input = ns().Border(lipgloss.RoundedBorder()).BorderForeground(cBorder).Padding(0, 1)
	s.InputFocus = s.Input.BorderForeground(cAccent)
	s.Help = ns().Border(lipgloss.RoundedBorder()).BorderForeground(cAccent).Padding(1, 2)
	s.StatusOK = ns().Foreground(cGreen)
	s.StatusFail = ns().Foreground(cRed)
	s.StatusRun = ns().Foreground(cYellow)
	s.StatusWait = ns().Foreground(cBlue)
	s.StatusNeutral = ns().Foreground(cSubtle)
	for i, c := range t.Heat {
		s.Heat[i] = ns().Foreground(s.col(c))
	}
}

// StatusIcon renders a coloured glyph + word for CI / issue states.
func (s *Styles) StatusIcon(status string) string {
	switch status {
	case store.StatusSuccess:
		return s.StatusOK.Render("✓")
	case store.StatusFailure, store.StatusError:
		return s.StatusFail.Render("✗")
	case store.StatusRunning:
		return s.StatusRun.Render("●")
	case store.StatusManual, store.StatusDelayed, store.StatusQueued, store.StatusPending, store.StatusBlocked, "waiting":
		return s.StatusWait.Render("○")
	case store.StatusApproval, store.StatusReview:
		return s.Label.Render("◇")
	case store.StatusCancelled:
		return s.StatusNeutral.Render("⊘")
	case "rejected":
		return s.StatusFail.Render("⊘")
	case store.StatusSkipped:
		return s.StatusNeutral.Render("↷")
	case "open":
		return s.StatusOK.Render("●")
	case "closed":
		return s.StatusFail.Render("●")
	case "merged":
		return lipgloss.NewStyle().Foreground(s.col(s.th.Accent)).Render("◆")
	}
	return s.Faint.Render("·")
}

func (s *Styles) StatusText(status string) string {
	st := s.StatusNeutral
	switch status {
	case store.StatusSuccess, "open":
		st = s.StatusOK
	case store.StatusFailure, store.StatusError, "closed", "rejected":
		st = s.StatusFail
	case store.StatusRunning:
		st = s.StatusRun
	case store.StatusManual, store.StatusDelayed, store.StatusQueued, store.StatusPending, store.StatusBlocked, "waiting":
		st = s.StatusWait
	case "merged", store.StatusApproval, store.StatusReview:
		st = s.Label
	}
	label := status
	if status == store.StatusApproval || status == store.StatusReview {
		label = "needs approval"
	}
	return s.StatusIcon(status) + " " + st.Render(label)
}

func ago(t time.Time) string {
	if t.Unix() <= 0 {
		return "—"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Format("2006-01-02")
}

func dur(d time.Duration) string {
	if d <= 0 {
		return "—"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

func humanSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/1024/1024)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1024/1024/1024)
}

// colorDiff styles a unified diff patch line by line.
func (s *Styles) colorDiff(patch string, width int) string {
	patch = SanitizeText(patch)
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(patch, "\n"), "\n") {
		l = expandTabs(l)
		switch {
		case strings.HasPrefix(l, "@@"):
			b.WriteString(s.Hunk.Render(l))
		case strings.HasPrefix(l, "+"):
			b.WriteString(s.Add.Render(l))
		case strings.HasPrefix(l, "-"):
			b.WriteString(s.Del.Render(l))
		default:
			b.WriteString(l)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func reapplyAfterReset(s, seq string) string {
	s = strings.ReplaceAll(s, "\x1b[0m", "\x1b[0m"+seq)
	return strings.ReplaceAll(s, "\x1b[m", "\x1b[m"+seq)
}

// paint gives a finished frame the theme's background: every line starts in
// it, gets it back after each reset (every styled piece ends with one) and is
// padded to the full width, so no cell shows the terminal's own background.
// Pieces with a background of their own (selection, header bar) keep it.
func (s *Styles) paint(frame string, w int) string {
	if s.bgOn == "" {
		return frame
	}
	lines := strings.Split(frame, "\n")
	for i, l := range lines {
		l = reapplyAfterReset(l, s.bgOn)
		if n := ansi.StringWidth(l); n < w {
			l += strings.Repeat(" ", w-n)
		}
		lines[i] = s.bgOn + l + sgrReset
	}
	return strings.Join(lines, "\n")
}

func expandTabs(s string) string { return strings.ReplaceAll(s, "\t", "    ") }

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func trimRef(ref string) string {
	ref = strings.TrimPrefix(ref, "refs/heads/")
	ref = strings.TrimPrefix(ref, "refs/tags/")
	return ref
}

// TextInput returns a text input styled with the session's theme.
func (s *Styles) TextInput() textinput.Model {
	ns := lipgloss.NewStyle
	ti := textinput.New()
	st := textinput.StyleState{
		Prompt:      ns().Foreground(s.col(s.th.Accent)),
		Text:        ns().Foreground(s.col(s.th.Text)),
		Placeholder: ns().Foreground(s.col(s.th.Faint)),
		Suggestion:  ns().Foreground(s.col(s.th.Faint)),
	}
	// a steady cursor: blinking would repaint the screen over SSH twice a second
	ti.SetStyles(textinput.Styles{
		Focused: st,
		Blurred: st,
		Cursor: textinput.CursorStyle{
			Color: s.col(s.th.Text),
			Blink: false,
		},
	})
	return ti
}

// TextArea is TextInput for multi-line fields.
func (s *Styles) TextArea() textarea.Model {
	ns := lipgloss.NewStyle
	ta := textarea.New()
	focused := textarea.StyleState{
		Base:             ns(),
		CursorLine:       ns(),
		CursorLineNumber: ns().Foreground(s.col(s.th.Subtle)),
		EndOfBuffer:      ns().Foreground(s.col(s.th.Faint)),
		LineNumber:       ns().Foreground(s.col(s.th.Faint)),
		Placeholder:      ns().Foreground(s.col(s.th.Faint)),
		Prompt:           ns().Foreground(s.col(s.th.Accent)),
		Text:             ns().Foreground(s.col(s.th.Text)),
	}
	blurred := focused
	blurred.Text = ns().Foreground(s.col(s.th.Subtle))
	ta.SetStyles(textarea.Styles{
		Focused: focused,
		Blurred: blurred,
		Cursor: textarea.CursorStyle{
			Color: s.col(s.th.Text),
			Blink: false,
		},
	})
	return ta
}
