package tui

import (
	"context"
	"reflect"
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/rs/zerolog"
)

// TestThemes: names are unique, every colour of every theme is set and
// fixed palettes are valid #RRGGBB (lipgloss ignores a bad one silently).
func TestThemes(t *testing.T) {
	t.Parallel()

	hex := regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
	for _, p := range palettes {
		v := reflect.ValueOf(p)
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if f.Type.Kind() != reflect.String || f.Name == "name" || f.Name == "desc" || f.Name == "subtle" && v.Field(i).String() == "" {
				continue
			}
			if !hex.MatchString(v.Field(i).String()) {
				t.Errorf("%s.%s = %q", p.name, f.Name, v.Field(i).String())
			}
		}
	}
	seen := map[string]bool{}
	for _, th := range Themes {
		if seen[th.Name] {
			t.Errorf("duplicate theme %q", th.Name)
		}
		seen[th.Name] = true
		v := reflect.ValueOf(*th)
		for i := range v.NumField() {
			if th == DefaultTheme && v.Type().Field(i).Name == "Bg" {
				continue // the default keeps the terminal's background
			}
			if tc, ok := v.Field(i).Interface().(themeColor); ok && tc.isZero() {
				t.Errorf("%s: %s unset", th.Name, v.Type().Field(i).Name)
			}
		}
		for i, c := range th.Heat {
			if c.isZero() {
				t.Errorf("%s: heat level %d unset", th.Name, i)
			}
		}
	}
	for _, want := range []string{
		"catppuccin-mocha", "catppuccin-macchiato", "catppuccin-latte",
		"nord", "nord-light", "onedark", "onelight", "monokai", "monokai-pro-spectrum",
		"rose-pine", "rose-pine-moon", "rose-pine-dawn",
		"tokyo-night", "tokyo-night-storm", "tokyo-night-moon", "tokyo-night-day",
		"kanagawa", "kanagawa-dragon", "kanagawa-lotus",
		"everforest", "everforest-light", "gruvbox-material",
		"github-dark", "github-dark-dimmed", "github-light",
		"ayu-dark", "ayu-mirage", "ayu-light",
		"flexoki-dark", "flexoki-light", "oxocarbon-dark", "oxocarbon-light",
		"modus-vivendi", "modus-operandi",
		"night-owl", "palenight", "vesper", "poimandres", "synthwave84", "cyberdream", "horizon",
		"pastellar", "neon-alley",
	} {
		if th, ok := ThemeByName(want); !ok || th.Name != want {
			t.Errorf("ThemeByName(%q) = %s, %v", want, th.Name, ok)
		}
	}
	if th, ok := ThemeByName("Nord "); !ok || th.Name != "nord" {
		t.Error("theme names are matched case-insensitively")
	}
	if th, ok := ThemeByName("nope"); ok || th != DefaultTheme {
		t.Error("an unknown theme should give the default, not ok")
	}
	if m := mix("#000000", "#FFFFFF", 0.5); m != "#808080" {
		t.Errorf("mix = %s", m)
	}
}

// TestThemePage: moving the selection previews a theme on the session, esc
// (closing the page) puts the old one back, enter keeps it and saves it for
// the account, and the next session starts with it.
func TestThemePage(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Theme = "nord"
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := context.Background()
	u, _ := f.Store.CreateUser(c, "andy", false, false)
	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	ctx := &Ctx{F: f, St: st, Ctx: c, User: u}
	app := New(ctx, NewTextPage(ctx, "Home", "hi"))
	defer app.Close()
	app.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	if st.Theme().Name != "nord" {
		t.Fatalf("a user without a theme gets the server's: %s", st.Theme().Name)
	}

	key := func(k string) {
		m, _ := keyMsg(k)
		_, cmd := app.Update(m)
		for cmd != nil { // run the command chain (do → batch → pop)
			msg := cmd()
			cmd = nil
			if b, ok := msg.(batchMsg); ok {
				for _, c := range b {
					app.Update(c())
				}
			} else if msg != nil {
				_, cmd = app.Update(msg)
			}
		}
	}
	key("T")
	if _, ok := app.top().(*ThemePage); !ok {
		t.Fatal("T should open the theme picker")
	}
	key("down")
	if st.Theme().Name == "nord" {
		t.Fatal("moving should preview the next theme")
	}
	if v := ansi.Strip(app.View().Content); !strings.Contains(v, "passed") || !strings.Contains(v, "Greet") {
		t.Errorf("picker without its sample:\n%s", v)
	}
	key("esc")
	if len(app.stack) != 1 || st.Theme().Name != "nord" {
		t.Fatalf("esc should go back to the old theme: %s, %d pages", st.Theme().Name, len(app.stack))
	}

	key("T")
	key("/")
	for _, r := range "mocha" {
		key(string(r))
	}
	key("enter") // ends the filter
	key("enter") // picks
	if len(app.stack) != 1 || st.Theme().Name != "catppuccin-mocha" {
		t.Fatalf("enter should keep the theme: %s, %d pages", st.Theme().Name, len(app.stack))
	}
	if got := f.Store.UserTheme(c, u.ID); got != "catppuccin-mocha" {
		t.Fatalf("saved theme %q", got)
	}
	st2 := stylesFor(colorprofile.TrueColor)
	defer st2.Close()
	app2 := New(&Ctx{F: f, St: st2, Ctx: c, User: u}, NewTextPage(ctx, "Home", "hi"))
	defer app2.Close()
	if st2.Theme().Name != "catppuccin-mocha" {
		t.Errorf("next session: %s", st2.Theme().Name)
	}
}

// TestPaintBackground: a theme paints its background into every cell of the
// frame, also after each styled piece's reset; the default theme and 16
// colour terminals keep the terminal's own background.
func TestPaintBackground(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	nord, _ := ThemeByName("nord")
	frame := func(p colorprofile.Profile, th *Theme) (string, *Styles) {
		st := stylesFor(p)
		ctx := &Ctx{F: f, St: st, Ctx: context.Background()}
		tab := &Tab{Name: "Things", List: NewList(st, Column{Title: "NAME", Flex: 1}),
			Load: func() []Row { return []Row{{Cols: []string{st.Bold.Render("one")}}, {Cols: []string{"two"}}} }}
		app := New(ctx, NewTabPage(ctx, "Home", []*Tab{tab, {Name: "More", List: NewList(st)}}))
		t.Cleanup(app.Close)
		st.SetTheme(th)
		app.Update(tea.WindowSizeMsg{Width: 90, Height: 12})
		app.Init()
		return app.View().Content, st
	}

	v, st := frame(colorprofile.TrueColor, nord)
	if !strings.Contains(st.bgOn, "48;2;46;52;64") { // #2E3440
		t.Fatalf("nord's background sequence: %q", st.bgOn)
	}
	lines := strings.Split(v, "\n")
	if len(lines) != 12 {
		t.Fatalf("%d lines", len(lines))
	}
	for i, l := range lines {
		if !strings.HasPrefix(l, st.bgOn) || ansi.StringWidth(l) != 90 {
			t.Errorf("line %d not painted to the full width (%d): %q", i, ansi.StringWidth(l), l)
		}
		// every reset but the line's last is followed by the background
		body := strings.TrimSuffix(l, sgrReset)
		for _, rst := range []string{"\x1b[0m", "\x1b[m"} {
			if n, m := strings.Count(body, rst), strings.Count(body, rst+st.bgOn); n != m {
				t.Errorf("line %d: %d of %d resets (%q) drop the background: %q", i, n-m, n, rst, l)
			}
		}
	}
	s := shown(t, st, v)
	if s.at("More").Y != 2 {
		t.Error("painting must not move what the mouse clicks on")
	}

	if v, st := frame(colorprofile.TrueColor, DefaultTheme); st.bgOn != "" || strings.Contains(v, "48;2;46;52;64") {
		t.Error("the default theme keeps the terminal's background")
	}
	if _, st := frame(colorprofile.ANSI, nord); st.bgOn != "" {
		t.Error("with 16 colours the background would be a solid block: leave it")
	}
}

// TestKeepColors: a list with KeepColors draws its selected row with the
// row's own colours on the selection background, all the way across.
func TestKeepColors(t *testing.T) {
	t.Parallel()

	st := stylesFor(colorprofile.TrueColor)
	defer st.Close()
	red := lipgloss.NewStyle().Foreground(lipgloss.Color("#FF0000")).Render("●")
	l := NewList(st, Column{Title: "", Flex: 1})
	l.NoHeader = true
	l.SetSize(30, 3)
	l.SetRows([]Row{{Cols: []string{red + " red"}}})
	plain := l.View()
	if strings.Contains(plain, "255;0;0") {
		t.Fatal("a normal list draws the selected row in one colour")
	}
	l.KeepColors = true
	v := l.View()
	if !strings.Contains(v, "255;0;0") {
		t.Errorf("KeepColors lost the row's colour: %q", v)
	}
	on := onSeq(st.Selected)
	if strings.Count(v, "\x1b[0m"+on)+strings.Count(v, "\x1b[m"+on) < 1 || ansi.StringWidth(strings.Split(v, "\n")[0]) != 30 {
		t.Errorf("selection background must come back after resets and fill the width: %q", v)
	}
}

// TestANSI256Backgrounds: downsampling dark muted theme backgrounds to 256
// colours must stay in the dark neutral greyscale ramp rather than snapping to
// vivid blue (17, #00005F) or teal (23, #005F5F).
func TestANSI256Backgrounds(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"catppuccin-mocha", "catppuccin-macchiato", "catppuccin-frappe",
		"nord", "onedark", "monokai-pro-octagon", "dracula",
		"tokyo-night", "tokyo-night-storm", "tokyo-night-moon",
		"rose-pine", "rose-pine-moon",
		"kanagawa", "everforest", "solarized-dark", "palenight", "ayu-mirage",
	} {
		th, ok := ThemeByName(name)
		if !ok {
			t.Fatalf("missing theme %q", name)
		}
		got, ok := convertColor(colorprofile.ANSI256, th.Bg.resolve(true)).(ansi.IndexedColor)
		if !ok {
			t.Fatalf("%s: expected IndexedColor, got %T", name, got)
		}
		if got < 232 || got > 238 {
			t.Errorf("%s: bg mapped to ANSI256 index %d (expected dark grey 232..238)", name, got)
		}
	}
}

// TestColorProfileUpgrade: an ANSI256 session upgrades to TrueColor when a
// known true-colour terminal answers XTVERSION, rebuilding bgOn with 24-bit RGB.
func TestColorProfileUpgrade(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Theme = "catppuccin-macchiato"
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	st := stylesFor(colorprofile.ANSI256)
	ctx := &Ctx{F: f, St: st, Ctx: context.Background()}
	app := New(ctx, NewThemePage(ctx))
	defer app.Close()
	app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if strings.Contains(st.bgOn, "48;2;") {
		t.Fatalf("expected 256-colour bg before upgrade, got %q", st.bgOn)
	}
	if strings.Contains(st.bgOn, "48;5;17") {
		t.Fatalf("macchiato must not map to vivid blue 17: %q", st.bgOn)
	}

	_, cmd := app.Update(tea.TerminalVersionMsg{Name: "iTerm2 3.5.10"})
	if cmd == nil {
		t.Fatal("expected upgrade command on known true-colour terminal")
	}
	msg := cmd()
	cp, ok := msg.(tea.ColorProfileMsg)
	if !ok || cp.Profile != colorprofile.TrueColor {
		t.Fatalf("expected ColorProfileMsg{TrueColor}, got %#v", msg)
	}
	app.Update(cp)
	if st.Profile() != colorprofile.TrueColor {
		t.Fatalf("profile = %v, want TrueColor", st.Profile())
	}
	if !strings.Contains(st.bgOn, "48;2;36;39;58") { // #24273A
		t.Fatalf("expected exact 24-bit macchiato bg after upgrade, got %q", st.bgOn)
	}
}
