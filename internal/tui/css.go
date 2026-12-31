package tui

import (
	"fmt"
	"image/color"
	"strings"

	"github.com/alecthomas/chroma/v2"
)

// ThemeCSS renders every theme as CSS custom properties, so the web UI offers
// the same themes as the TUI: html[data-theme=NAME] selects one. The default
// theme follows the browser's light or dark preference.
func ThemeCSS() string {
	var b strings.Builder
	for _, t := range Themes {
		sel := fmt.Sprintf("[data-theme=%q]", t.Name)
		if t == DefaultTheme {
			fmt.Fprintf(&b, ":root,%s{%s}\n", sel, t.cssVars(false))
			fmt.Fprintf(&b, "@media (prefers-color-scheme:dark){:root,%s{%s}}\n", sel, t.cssVars(true))
			continue
		}
		fmt.Fprintf(&b, "%s{%s}\n", sel, t.cssVars(t.Dark))
	}
	return b.String()
}

func (t *Theme) cssVars(dark bool) string {
	var b strings.Builder
	scheme := "light"
	if dark {
		scheme = "dark"
	}
	b.WriteString("color-scheme:" + scheme)
	bg := t.Bg
	if bg.isZero() { // the terminal's own background: pick one for the browser
		bg = adaptiveColor("#FFFFFF", "#0F1117")
	}
	set := func(name string, c themeColor) { fmt.Fprintf(&b, ";--%s:%s", name, cssHex(c.resolve(dark))) }
	set("bg", bg)
	set("accent", t.Accent)
	set("accent2", t.Accent2)
	set("text", t.Text)
	set("subtle", t.Subtle)
	set("faint", t.Faint)
	set("border", t.Border)
	set("sel", t.SelBg)
	set("raised", t.SelBg2)
	set("bar", t.Bar)
	set("green", t.Green)
	set("red", t.Red)
	set("yellow", t.Yellow)
	set("blue", t.Blue)
	set("pink", t.Pink)
	set("teal", t.Teal)
	set("on-accent", t.OnAccent)
	set("on-color", t.OnColor)
	for i, c := range t.Heat {
		set(fmt.Sprintf("heat%d", i), c)
	}
	set("syn-kw", t.SynKeyword)
	set("syn-str", t.SynString)
	set("syn-com", t.SynComment)
	set("syn-num", t.SynConstant)
	set("syn-fn", t.SynFunction)
	set("syn-typ", t.SynType)
	set("syn-tag", t.SynTag)
	set("add-bg", t.DiffAddBg)
	set("del-bg", t.DiffDelBg)
	return b.String()
}

// LogoCSS sets only the colours of the logo, for the favicon: a page's
// stylesheet doesn't reach it. The default theme follows the browser here too.
func (t *Theme) LogoCSS() string {
	vars := func(dark bool) string {
		return fmt.Sprintf(":root{--accent:%s;--bar:%s}", cssHex(t.Accent.resolve(dark)), cssHex(t.Bar.resolve(dark)))
	}
	if t != DefaultTheme {
		return vars(t.Dark)
	}
	return vars(false) + "@media (prefers-color-scheme:dark){" + vars(true) + "}"
}

func cssHex(c color.Color) string {
	if c == nil {
		return "transparent"
	}
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
}

// LexerFor picks the syntax highlighter for a file by name, then by content;
// nil if there is none.
func LexerFor(name, code string) chroma.Lexer { return lexerFor(name, code) }
