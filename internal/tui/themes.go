package tui

import (
	"fmt"
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/cooperspencer/frg/internal/heatmap"
)

// themeColor is either a fixed colour or a light/dark pair that resolves
// against the session's background.
type themeColor struct {
	Light, Dark color.Color
}

func fixedColor(hex string) themeColor {
	c := lipgloss.Color(hex)
	return themeColor{Light: c, Dark: c}
}

func adaptiveColor(light, dark string) themeColor {
	return themeColor{Light: lipgloss.Color(light), Dark: lipgloss.Color(dark)}
}

func (c themeColor) resolve(dark bool) color.Color {
	if dark {
		return c.Dark
	}
	return c.Light
}

func (c themeColor) isZero() bool { return c.Light == nil && c.Dark == nil }

// Theme is a session's colour palette. The default theme adapts to the
// terminal's background; the others are fixed palettes of popular editor
// themes and paint their own background (see Styles.paint).
type Theme struct {
	Name string
	Desc string
	Dark bool // meant for a dark background

	// Bg is the background painted behind the whole TUI; zero (the default
	// theme) leaves the terminal's own.
	Bg themeColor

	Accent, Accent2, Text, Subtle, Faint, Border themeColor
	SelBg, SelBg2, Bar                           themeColor
	Green, Red, Yellow, Blue, Pink, Teal         themeColor
	OnAccent                                     themeColor // text on the accent (brand, badges)
	OnColor                                      themeColor // text on status and lane colours
	Heat                                         [heatmap.Levels]themeColor

	// syntax highlighting and diffs
	SynKeyword, SynString, SynComment, SynConstant themeColor
	SynFunction, SynType, SynTag                   themeColor
	DiffAddBg, DiffDelBg                           themeColor
}

// DefaultTheme is frg's own palette, adapting to light and dark terminals.
var DefaultTheme = &Theme{
	Name: "default", Desc: "frg's own, follows your terminal's light or dark background", Dark: true,
	Accent:   adaptiveColor("#6D28D9", "#A78BFA"),
	Accent2:  adaptiveColor("#0E7490", "#67E8F9"),
	Text:     adaptiveColor("#1F2937", "#E5E7EB"),
	Subtle:   adaptiveColor("#6B7280", "#9CA3AF"),
	Faint:    adaptiveColor("#9CA3AF", "#6B7280"),
	Border:   adaptiveColor("#D1D5DB", "#374151"),
	SelBg:    adaptiveColor("#EDE9FE", "#2E1065"),
	SelBg2:   adaptiveColor("#F3F4F6", "#1F2937"),
	Bar:      adaptiveColor("#F3F4F6", "#1A1D24"),
	Green:    adaptiveColor("#15803D", "#4ADE80"),
	Red:      adaptiveColor("#B91C1C", "#F87171"),
	Yellow:   adaptiveColor("#A16207", "#FACC15"),
	Blue:     adaptiveColor("#1D4ED8", "#60A5FA"),
	Pink:     adaptiveColor("#BE185D", "#F472B6"),
	Teal:     adaptiveColor("#0F766E", "#2DD4BF"),
	OnAccent: fixedColor("#FFFFFF"),
	OnColor:  adaptiveColor("#FFFFFF", "#111827"),
	Heat: [heatmap.Levels]themeColor{
		adaptiveColor("#E5E7EB", "#2D333B"),
		adaptiveColor("#BBF7D0", "#14532D"),
		adaptiveColor("#4ADE80", "#15803D"),
		adaptiveColor("#16A34A", "#22C55E"),
		adaptiveColor("#14532D", "#86EFAC"),
	},
	// GitHub-like syntax colours
	SynKeyword:  adaptiveColor("#CF222E", "#FF7B72"),
	SynString:   adaptiveColor("#0A3069", "#A5D6FF"),
	SynComment:  adaptiveColor("#6E7781", "#8B949E"),
	SynConstant: adaptiveColor("#0550AE", "#79C0FF"),
	SynFunction: adaptiveColor("#8250DF", "#D2A8FF"),
	SynType:     adaptiveColor("#953800", "#FFA657"),
	SynTag:      adaptiveColor("#116329", "#7EE787"),
	DiffAddBg:   adaptiveColor("#E6FFEC", "#12261E"),
	DiffDelBg:   adaptiveColor("#FFEBE9", "#2D1215"),
}

// palette is the compact form of a fixed theme; the rest is mixed from it.
type palette struct {
	name, desc                           string
	dark                                 bool
	bg                                   string // the theme's background (only mixed into tints)
	surface                              string // raised background: header bar, selection base
	border                               string
	text                                 string
	subtle                               string // "" = mixed from text and bg
	faint                                string
	accent                               string
	accent2                              string
	red, green, yellow, blue, pink, teal string
	// syntax: keyword, string, function, type, number/constant, comment
	kw, str, fn, typ, num, comment string
}

func (p palette) theme() *Theme {
	c := fixedColor
	subtle := p.subtle
	if subtle == "" {
		subtle = mix(p.text, p.bg, 0.3)
	}
	t := &Theme{
		Name: p.name, Desc: p.desc, Dark: p.dark,
		Bg:     c(p.bg),
		Accent: c(p.accent), Accent2: c(p.accent2), Text: c(p.text), Subtle: c(subtle), Faint: c(p.faint), Border: c(p.border),
		SelBg:  c(mix(p.surface, p.accent, 0.22)),
		SelBg2: c(p.surface),
		Bar:    c(mix(p.bg, p.surface, 0.75)),
		Green:  c(p.green), Red: c(p.red), Yellow: c(p.yellow), Blue: c(p.blue), Pink: c(p.pink), Teal: c(p.teal),
		OnAccent: c(p.bg), OnColor: c(p.bg),
		SynKeyword: c(p.kw), SynString: c(p.str), SynComment: c(p.comment), SynConstant: c(p.num),
		SynFunction: c(p.fn), SynType: c(p.typ), SynTag: c(p.red),
		DiffAddBg: c(mix(p.bg, p.green, 0.16)), DiffDelBg: c(mix(p.bg, p.red, 0.16)),
	}
	t.Heat[0] = c(p.surface)
	for i := 1; i < heatmap.Levels; i++ {
		t.Heat[i] = c(mix(p.bg, p.green, 0.15+0.85*float64(i)/float64(heatmap.Levels-1)))
	}
	return t
}

// mix blends two #RRGGBB colours: f=0 is a, f=1 is b.
func mix(a, b string, f float64) string {
	var ar, ag, ab, br, bg, bb int
	fmt.Sscanf(strings.TrimPrefix(a, "#"), "%02x%02x%02x", &ar, &ag, &ab)
	fmt.Sscanf(strings.TrimPrefix(b, "#"), "%02x%02x%02x", &br, &bg, &bb)
	m := func(x, y int) int { return int(float64(x) + (float64(y)-float64(x))*f + 0.5) }
	return fmt.Sprintf("#%02X%02X%02X", m(ar, br), m(ag, bg), m(ab, bb))
}

var palettes = []palette{
	// Catppuccin — https://catppuccin.com/palette
	{name: "catppuccin-mocha", desc: "Catppuccin, the darkest flavour", dark: true,
		bg: "#1E1E2E", surface: "#313244", border: "#45475A", text: "#CDD6F4", subtle: "#A6ADC8", faint: "#6C7086",
		accent: "#CBA6F7", accent2: "#74C7EC", red: "#F38BA8", green: "#A6E3A1", yellow: "#F9E2AF", blue: "#89B4FA", pink: "#F5C2E7", teal: "#94E2D5",
		kw: "#CBA6F7", str: "#A6E3A1", fn: "#89B4FA", typ: "#F9E2AF", num: "#FAB387", comment: "#9399B2"},
	{name: "catppuccin-macchiato", desc: "Catppuccin, medium contrast", dark: true,
		bg: "#24273A", surface: "#363A4F", border: "#494D64", text: "#CAD3F5", subtle: "#A5ADCB", faint: "#6E738D",
		accent: "#C6A0F6", accent2: "#7DC4E4", red: "#ED8796", green: "#A6DA95", yellow: "#EED49F", blue: "#8AADF4", pink: "#F5BDE6", teal: "#8BD5CA",
		kw: "#C6A0F6", str: "#A6DA95", fn: "#8AADF4", typ: "#EED49F", num: "#F5A97F", comment: "#939AB7"},
	{name: "catppuccin-frappe", desc: "Catppuccin, muted and soft", dark: true,
		bg: "#303446", surface: "#414559", border: "#51576D", text: "#C6D0F5", subtle: "#A5ADCE", faint: "#737994",
		accent: "#CA9EE6", accent2: "#85C1DC", red: "#E78284", green: "#A6D189", yellow: "#E5C890", blue: "#8CAAEE", pink: "#F4B8E4", teal: "#81C8BE",
		kw: "#CA9EE6", str: "#A6D189", fn: "#8CAAEE", typ: "#E5C890", num: "#EF9F76", comment: "#949CBB"},
	{name: "catppuccin-latte", desc: "Catppuccin, the light flavour",
		bg: "#EFF1F5", surface: "#DCE0E8", border: "#BCC0CC", text: "#4C4F69", subtle: "#6C6F85", faint: "#9CA0B0",
		accent: "#8839EF", accent2: "#209FB5", red: "#D20F39", green: "#40A02B", yellow: "#DF8E1D", blue: "#1E66F5", pink: "#EA76CB", teal: "#179299",
		kw: "#8839EF", str: "#40A02B", fn: "#1E66F5", typ: "#DF8E1D", num: "#FE640B", comment: "#7C7F93"},

	// Nord — https://www.nordtheme.com
	{name: "nord", desc: "arctic, north-bluish", dark: true,
		bg: "#2E3440", surface: "#3B4252", border: "#4C566A", text: "#D8DEE9", faint: "#616E88",
		accent: "#88C0D0", accent2: "#8FBCBB", red: "#BF616A", green: "#A3BE8C", yellow: "#EBCB8B", blue: "#81A1C1", pink: "#B48EAD", teal: "#8FBCBB",
		kw: "#81A1C1", str: "#A3BE8C", fn: "#88C0D0", typ: "#8FBCBB", num: "#B48EAD", comment: "#616E88"},
	{name: "nord-light", desc: "Nord, Snow Storm light",
		bg: "#ECEFF4", surface: "#E5E9F0", border: "#D8DEE9", text: "#2E3440", subtle: "#4C566A", faint: "#7B88A1",
		accent: "#5E81AC", accent2: "#3E7C87", red: "#BF616A", green: "#4F7A48", yellow: "#B57C1A", blue: "#5E81AC", pink: "#8F5A84", teal: "#3E7C87",
		kw: "#5E81AC", str: "#4F7A48", fn: "#3E7C87", typ: "#B57C1A", num: "#8F5A84", comment: "#7B88A1"},

	// One Dark / One Light — Atom's defaults
	{name: "onedark", desc: "Atom's One Dark", dark: true,
		bg: "#282C34", surface: "#2C313C", border: "#3E4451", text: "#ABB2BF", faint: "#5C6370",
		accent: "#61AFEF", accent2: "#56B6C2", red: "#E06C75", green: "#98C379", yellow: "#E5C07B", blue: "#61AFEF", pink: "#C678DD", teal: "#56B6C2",
		kw: "#C678DD", str: "#98C379", fn: "#61AFEF", typ: "#E5C07B", num: "#D19A66", comment: "#5C6370"},
	{name: "onelight", desc: "Atom's One Light",
		bg: "#FAFAFA", surface: "#EAEAEB", border: "#DBDBDC", text: "#383A42", subtle: "#696C77", faint: "#A0A1A7",
		accent: "#4078F2", accent2: "#0184BC", red: "#E45649", green: "#50A14F", yellow: "#C18401", blue: "#4078F2", pink: "#A626A4", teal: "#0184BC",
		kw: "#A626A4", str: "#50A14F", fn: "#4078F2", typ: "#C18401", num: "#986801", comment: "#A0A1A7"},

	// Monokai — the TextMate classic, and Monokai Pro with its filters
	{name: "monokai", desc: "the classic Monokai", dark: true,
		bg: "#272822", surface: "#3E3D32", border: "#49483E", text: "#F8F8F2", faint: "#75715E",
		accent: "#AE81FF", accent2: "#66D9EF", red: "#F92672", green: "#A6E22E", yellow: "#E6DB74", blue: "#66D9EF", pink: "#FD971F", teal: "#66D9EF",
		kw: "#F92672", str: "#E6DB74", fn: "#A6E22E", typ: "#66D9EF", num: "#AE81FF", comment: "#75715E"},
	{name: "monokai-pro", desc: "Monokai Pro", dark: true,
		bg: "#2D2A2E", surface: "#403E41", border: "#5B595C", text: "#FCFCFA", subtle: "#C1C0C0", faint: "#727072",
		accent: "#AB9DF2", accent2: "#78DCE8", red: "#FF6188", green: "#A9DC76", yellow: "#FFD866", blue: "#78DCE8", pink: "#FC9867", teal: "#78DCE8",
		kw: "#FF6188", str: "#FFD866", fn: "#A9DC76", typ: "#78DCE8", num: "#AB9DF2", comment: "#727072"},
	{name: "monokai-pro-machine", desc: "Monokai Pro, Machine filter", dark: true,
		bg: "#273136", surface: "#3A4449", border: "#545F62", text: "#F2FFFC", subtle: "#B8C4C3", faint: "#6B7678",
		accent: "#BAA0F8", accent2: "#7CD5F1", red: "#FF6D7E", green: "#A2E57B", yellow: "#FFED72", blue: "#7CD5F1", pink: "#FFB270", teal: "#7CD5F1",
		kw: "#FF6D7E", str: "#FFED72", fn: "#A2E57B", typ: "#7CD5F1", num: "#BAA0F8", comment: "#6B7678"},
	{name: "monokai-pro-octagon", desc: "Monokai Pro, Octagon filter", dark: true,
		bg: "#282A3A", surface: "#3A3D4B", border: "#535763", text: "#EAF2F1", subtle: "#B2B9BD", faint: "#696D77",
		accent: "#C39AC9", accent2: "#9CD1BB", red: "#FF657A", green: "#BAD761", yellow: "#FFD76D", blue: "#9CD1BB", pink: "#FF9B5E", teal: "#9CD1BB",
		kw: "#FF657A", str: "#FFD76D", fn: "#BAD761", typ: "#9CD1BB", num: "#C39AC9", comment: "#696D77"},
	{name: "monokai-pro-ristretto", desc: "Monokai Pro, Ristretto filter", dark: true,
		bg: "#2C2525", surface: "#403838", border: "#5B5353", text: "#FFF1F3", subtle: "#C3B7B8", faint: "#72696A",
		accent: "#A8A9EB", accent2: "#85DACC", red: "#FD6883", green: "#ADDA78", yellow: "#F9CC6C", blue: "#85DACC", pink: "#F38D70", teal: "#85DACC",
		kw: "#FD6883", str: "#F9CC6C", fn: "#ADDA78", typ: "#85DACC", num: "#A8A9EB", comment: "#72696A"},
	{name: "monokai-pro-spectrum", desc: "Monokai Pro, Spectrum filter", dark: true,
		bg: "#222222", surface: "#363537", border: "#525053", text: "#F7F1FF", subtle: "#BAB6C0", faint: "#69676C",
		accent: "#948AE3", accent2: "#5AD4E6", red: "#FC618D", green: "#7BD88F", yellow: "#FCE566", blue: "#5AD4E6", pink: "#FD9353", teal: "#5AD4E6",
		kw: "#FC618D", str: "#FCE566", fn: "#7BD88F", typ: "#5AD4E6", num: "#948AE3", comment: "#69676C"},
	{name: "monokai-pro-light", desc: "Monokai Pro, Light filter",
		bg: "#FAF4F2", surface: "#EDE7E5", border: "#D3CDCC", text: "#29242A", subtle: "#706B6E", faint: "#A59FA0",
		accent: "#7058BE", accent2: "#1C8CA8", red: "#E14775", green: "#269D69", yellow: "#CC7A0A", blue: "#1C8CA8", pink: "#E16032", teal: "#1C8CA8",
		kw: "#E14775", str: "#CC7A0A", fn: "#269D69", typ: "#1C8CA8", num: "#7058BE", comment: "#A59FA0"},

	// Rosé Pine — https://rosepinetheme.com/palette
	{name: "rose-pine", desc: "Rosé Pine, main", dark: true,
		bg: "#191724", surface: "#26233A", border: "#403D52", text: "#E0DEF4", subtle: "#908CAA", faint: "#6E6A86",
		accent: "#C4A7E7", accent2: "#9CCFD8", red: "#EB6F92", green: "#9CCFD8", yellow: "#F6C177", blue: "#31748F", pink: "#EBBCBA", teal: "#31748F",
		kw: "#31748F", str: "#F6C177", fn: "#EBBCBA", typ: "#9CCFD8", num: "#C4A7E7", comment: "#6E6A86"},
	{name: "rose-pine-moon", desc: "Rosé Pine Moon, dusk", dark: true,
		bg: "#232136", surface: "#393552", border: "#44415A", text: "#E0DEF4", subtle: "#908CAA", faint: "#6E6A86",
		accent: "#C4A7E7", accent2: "#9CCFD8", red: "#EB6F92", green: "#9CCFD8", yellow: "#F6C177", blue: "#3E8FB0", pink: "#EA9A97", teal: "#3E8FB0",
		kw: "#3E8FB0", str: "#F6C177", fn: "#EA9A97", typ: "#9CCFD8", num: "#C4A7E7", comment: "#6E6A86"},
	{name: "rose-pine-dawn", desc: "Rosé Pine Dawn, light",
		bg: "#FAF4ED", surface: "#F2E9E1", border: "#DFDAD9", text: "#575279", subtle: "#797593", faint: "#9893A5",
		accent: "#907AA9", accent2: "#56949F", red: "#B4637A", green: "#56949F", yellow: "#EA9D34", blue: "#286983", pink: "#D7827E", teal: "#286983",
		kw: "#286983", str: "#EA9D34", fn: "#D7827E", typ: "#56949F", num: "#907AA9", comment: "#9893A5"},

	// Tokyo Night — https://github.com/folke/tokyonight.nvim
	{name: "tokyo-night", desc: "Tokyo Night", dark: true,
		bg: "#1A1B26", surface: "#292E42", border: "#3B4261", text: "#C0CAF5", subtle: "#A9B1D6", faint: "#565F89",
		accent: "#7AA2F7", accent2: "#7DCFFF", red: "#F7768E", green: "#9ECE6A", yellow: "#E0AF68", blue: "#7AA2F7", pink: "#BB9AF7", teal: "#73DACA",
		kw: "#BB9AF7", str: "#9ECE6A", fn: "#7AA2F7", typ: "#2AC3DE", num: "#FF9E64", comment: "#565F89"},
	{name: "tokyo-night-storm", desc: "Tokyo Night, Storm", dark: true,
		bg: "#24283B", surface: "#292E42", border: "#3B4261", text: "#C0CAF5", subtle: "#A9B1D6", faint: "#565F89",
		accent: "#7AA2F7", accent2: "#7DCFFF", red: "#F7768E", green: "#9ECE6A", yellow: "#E0AF68", blue: "#7AA2F7", pink: "#BB9AF7", teal: "#1ABC9C",
		kw: "#BB9AF7", str: "#9ECE6A", fn: "#7AA2F7", typ: "#2AC3DE", num: "#FF9E64", comment: "#565F89"},
	{name: "tokyo-night-moon", desc: "Tokyo Night, Moon", dark: true,
		bg: "#222436", surface: "#2F334D", border: "#3B4261", text: "#C8D3F5", subtle: "#828BB8", faint: "#636DA6",
		accent: "#82AAFF", accent2: "#86E1FC", red: "#FF757F", green: "#C3E88D", yellow: "#FFC777", blue: "#82AAFF", pink: "#C099FF", teal: "#4FD6BE",
		kw: "#C099FF", str: "#C3E88D", fn: "#82AAFF", typ: "#65BCFF", num: "#FF966C", comment: "#636DA6"},
	{name: "tokyo-night-day", desc: "Tokyo Night, Day (light)",
		bg: "#E1E2E7", surface: "#D0D5E3", border: "#B4B5B9", text: "#3760BF", subtle: "#6172B0", faint: "#848CB5",
		accent: "#2E7DE9", accent2: "#007197", red: "#F52A65", green: "#587539", yellow: "#8C6C3E", blue: "#2E7DE9", pink: "#9854F1", teal: "#118C74",
		kw: "#9854F1", str: "#587539", fn: "#2E7DE9", typ: "#007197", num: "#B15C00", comment: "#848CB5"},

	// Dracula
	{name: "dracula", desc: "Dracula", dark: true,
		bg: "#282A36", surface: "#343746", border: "#44475A", text: "#F8F8F2", faint: "#6272A4",
		accent: "#BD93F9", accent2: "#8BE9FD", red: "#FF5555", green: "#50FA7B", yellow: "#F1FA8C", blue: "#8BE9FD", pink: "#FF79C6", teal: "#8BE9FD",
		kw: "#FF79C6", str: "#F1FA8C", fn: "#50FA7B", typ: "#8BE9FD", num: "#BD93F9", comment: "#6272A4"},

	// Gruvbox
	{name: "gruvbox-dark", desc: "Gruvbox, retro groove", dark: true,
		bg: "#282828", surface: "#3C3836", border: "#504945", text: "#EBDBB2", subtle: "#BDAE93", faint: "#928374",
		accent: "#FE8019", accent2: "#8EC07C", red: "#FB4934", green: "#B8BB26", yellow: "#FABD2F", blue: "#83A598", pink: "#D3869B", teal: "#8EC07C",
		kw: "#FB4934", str: "#B8BB26", fn: "#8EC07C", typ: "#FABD2F", num: "#D3869B", comment: "#928374"},
	{name: "gruvbox-light", desc: "Gruvbox, light",
		bg: "#FBF1C7", surface: "#EBDBB2", border: "#D5C4A1", text: "#3C3836", subtle: "#665C54", faint: "#928374",
		accent: "#AF3A03", accent2: "#427B58", red: "#9D0006", green: "#79740E", yellow: "#B57614", blue: "#076678", pink: "#8F3F71", teal: "#427B58",
		kw: "#9D0006", str: "#79740E", fn: "#427B58", typ: "#B57614", num: "#8F3F71", comment: "#928374"},
	{name: "gruvbox-material", desc: "Gruvbox Material, warm and soft", dark: true,
		bg: "#282828", surface: "#32302F", border: "#504945", text: "#D4BE98", subtle: "#A89984", faint: "#7C6F64",
		accent: "#E78A4E", accent2: "#89B482", red: "#EA6962", green: "#A9B665", yellow: "#D8A657", blue: "#7DAEA3", pink: "#D3869B", teal: "#89B482",
		kw: "#EA6962", str: "#A9B665", fn: "#A9B665", typ: "#D8A657", num: "#D3869B", comment: "#928374"},

	// Kanagawa — https://github.com/rebelot/kanagawa.nvim
	{name: "kanagawa", desc: "Kanagawa Wave, after Hokusai's wave", dark: true,
		bg: "#1F1F28", surface: "#2A2A37", border: "#54546D", text: "#DCD7BA", subtle: "#C8C093", faint: "#727169",
		accent: "#957FB8", accent2: "#7FB4CA", red: "#E46876", green: "#98BB6C", yellow: "#E6C384", blue: "#7E9CD8", pink: "#D27E99", teal: "#7AA89F",
		kw: "#957FB8", str: "#98BB6C", fn: "#7E9CD8", typ: "#7AA89F", num: "#D27E99", comment: "#727169"},
	{name: "kanagawa-dragon", desc: "Kanagawa Dragon, dark ink", dark: true,
		bg: "#181616", surface: "#282727", border: "#393836", text: "#C5C9C5", subtle: "#A6A69C", faint: "#625E5A",
		accent: "#8992A7", accent2: "#8EA4A2", red: "#C4746E", green: "#87A987", yellow: "#C4B28A", blue: "#8BA4B0", pink: "#A292A3", teal: "#8EA4A2",
		kw: "#8992A7", str: "#8A9A7B", fn: "#8BA4B0", typ: "#7AA89F", num: "#A292A3", comment: "#737C73"},
	{name: "kanagawa-lotus", desc: "Kanagawa Lotus, warm parchment light",
		bg: "#F2ECBC", surface: "#E7DBA0", border: "#D5CEA3", text: "#545464", subtle: "#716E61", faint: "#8A8980",
		accent: "#624C83", accent2: "#597B75", red: "#C84053", green: "#6F894E", yellow: "#77713F", blue: "#4D699B", pink: "#B35B79", teal: "#597B75",
		kw: "#624C83", str: "#6F894E", fn: "#4D699B", typ: "#597B75", num: "#B35B79", comment: "#8A8980"},

	// Everforest — https://github.com/sainnhe/everforest
	{name: "everforest", desc: "Everforest, comfortable green", dark: true,
		bg: "#2D353B", surface: "#3D484D", border: "#475258", text: "#D3C6AA", subtle: "#9DA9A0", faint: "#7A8478",
		accent: "#83C092", accent2: "#7FBBB3", red: "#E67E80", green: "#A7C080", yellow: "#DBBC7F", blue: "#7FBBB3", pink: "#D699B6", teal: "#83C092",
		kw: "#E67E80", str: "#A7C080", fn: "#83C092", typ: "#DBBC7F", num: "#D699B6", comment: "#859289"},
	{name: "everforest-light", desc: "Everforest, warm light",
		bg: "#FDF6E3", surface: "#F4F0D9", border: "#E0DCC7", text: "#5C6A72", subtle: "#829181", faint: "#939F91",
		accent: "#35A77C", accent2: "#3A94C5", red: "#F85552", green: "#8DA101", yellow: "#DFA000", blue: "#3A94C5", pink: "#DF69BA", teal: "#35A77C",
		kw: "#F85552", str: "#8DA101", fn: "#35A77C", typ: "#DFA000", num: "#DF69BA", comment: "#939F91"},

	// Solarized
	{name: "solarized-dark", desc: "Solarized, dark", dark: true,
		bg: "#002B36", surface: "#073642", border: "#20505C", text: "#93A1A1", subtle: "#839496", faint: "#586E75",
		accent: "#268BD2", accent2: "#2AA198", red: "#DC322F", green: "#859900", yellow: "#B58900", blue: "#268BD2", pink: "#D33682", teal: "#2AA198",
		kw: "#859900", str: "#2AA198", fn: "#268BD2", typ: "#B58900", num: "#D33682", comment: "#586E75"},
	{name: "solarized-light", desc: "Solarized, light",
		bg: "#FDF6E3", surface: "#EEE8D5", border: "#D9D2BF", text: "#586E75", subtle: "#657B83", faint: "#93A1A1",
		accent: "#268BD2", accent2: "#2AA198", red: "#DC322F", green: "#859900", yellow: "#B58900", blue: "#268BD2", pink: "#D33682", teal: "#2AA198",
		kw: "#859900", str: "#2AA198", fn: "#268BD2", typ: "#B58900", num: "#D33682", comment: "#93A1A1"},

	// GitHub Primer — https://primer.style
	{name: "github-dark", desc: "GitHub Dark", dark: true,
		bg: "#0D1117", surface: "#161B22", border: "#30363D", text: "#E6EDF3", subtle: "#8B949E", faint: "#6E7681",
		accent: "#58A6FF", accent2: "#79C0FF", red: "#F85149", green: "#3FB950", yellow: "#D29922", blue: "#58A6FF", pink: "#D2A8FF", teal: "#39C5CF",
		kw: "#FF7B72", str: "#A5D6FF", fn: "#D2A8FF", typ: "#FFA657", num: "#79C0FF", comment: "#8B949E"},
	{name: "github-dark-dimmed", desc: "GitHub Dark Dimmed", dark: true,
		bg: "#22272E", surface: "#2D333B", border: "#444C56", text: "#ADBAC7", subtle: "#768390", faint: "#636E7B",
		accent: "#539BF5", accent2: "#6CB6FF", red: "#F47067", green: "#57AB5A", yellow: "#C69026", blue: "#539BF5", pink: "#DCBDFB", teal: "#39C5CF",
		kw: "#F47067", str: "#96D0FF", fn: "#DCBDFB", typ: "#F69D50", num: "#6CB6FF", comment: "#768390"},
	{name: "github-light", desc: "GitHub Light",
		bg: "#FFFFFF", surface: "#F6F8FA", border: "#D0D7DE", text: "#1F2328", subtle: "#656D76", faint: "#8C959F",
		accent: "#0969DA", accent2: "#0550AE", red: "#CF222E", green: "#1A7F37", yellow: "#9A6700", blue: "#0969DA", pink: "#8250DF", teal: "#1B7C83",
		kw: "#CF222E", str: "#0A3069", fn: "#8250DF", typ: "#953800", num: "#0550AE", comment: "#6E7781"},

	// Ayu — https://github.com/ayu-theme/ayu-colors
	{name: "ayu-dark", desc: "Ayu Dark", dark: true,
		bg: "#0B0E14", surface: "#131721", border: "#232A38", text: "#BFBDB6", subtle: "#8A9199", faint: "#565B66",
		accent: "#E6B450", accent2: "#39BAE6", red: "#F07178", green: "#AAD94C", yellow: "#FFB454", blue: "#59C2FF", pink: "#D2A6FF", teal: "#95E6CB",
		kw: "#FF8F40", str: "#AAD94C", fn: "#FFB454", typ: "#59C2FF", num: "#D2A6FF", comment: "#636A72"},
	{name: "ayu-mirage", desc: "Ayu Mirage, slate dark", dark: true,
		bg: "#1F2430", surface: "#272D38", border: "#363E4D", text: "#CCCAC2", subtle: "#8A9199", faint: "#5C6773",
		accent: "#FFCC66", accent2: "#73D0FF", red: "#F28779", green: "#D5FF80", yellow: "#FFD173", blue: "#73D0FF", pink: "#DFBFFF", teal: "#95E6CB",
		kw: "#FFAD66", str: "#D5FF80", fn: "#FFD173", typ: "#73D0FF", num: "#DFBFFF", comment: "#6C7A8B"},
	{name: "ayu-light", desc: "Ayu Light",
		bg: "#FCFCFC", surface: "#F0F0F0", border: "#DCDCDC", text: "#5C6166", subtle: "#8A9199", faint: "#ABB0B6",
		accent: "#E6822E", accent2: "#399EE6", red: "#F07171", green: "#86B300", yellow: "#C98200", blue: "#399EE6", pink: "#A37ACC", teal: "#4CBF99",
		kw: "#FA8D3E", str: "#86B300", fn: "#E69500", typ: "#399EE6", num: "#A37ACC", comment: "#ABB0B6"},

	// Flexoki — https://stephango.com/flexoki
	{name: "flexoki-dark", desc: "Flexoki Dark, inky warm dark", dark: true,
		bg: "#100F0F", surface: "#1C1B1A", border: "#343331", text: "#CECDC3", subtle: "#878580", faint: "#575653",
		accent: "#DA702C", accent2: "#3AA99F", red: "#D14D41", green: "#879A39", yellow: "#D0A215", blue: "#4385BE", pink: "#CE5D97", teal: "#3AA99F",
		kw: "#879A39", str: "#3AA99F", fn: "#DA702C", typ: "#D0A215", num: "#8B7EC8", comment: "#6F6E69"},
	{name: "flexoki-light", desc: "Flexoki Light, warm paper",
		bg: "#FFFCF0", surface: "#F2F0E5", border: "#DAD8CE", text: "#100F0F", subtle: "#6F6E69", faint: "#9F9D96",
		accent: "#BC5215", accent2: "#24837B", red: "#AF3029", green: "#66800B", yellow: "#AD8301", blue: "#205EA6", pink: "#A02F6F", teal: "#24837B",
		kw: "#66800B", str: "#24837B", fn: "#BC5215", typ: "#AD8301", num: "#5E409D", comment: "#878580"},

	// Oxocarbon — IBM Carbon inspired
	{name: "oxocarbon-dark", desc: "Oxocarbon Dark, IBM Carbon", dark: true,
		bg: "#161616", surface: "#262626", border: "#393939", text: "#F2F4F8", subtle: "#DDE1E6", faint: "#525252",
		accent: "#BE95FF", accent2: "#33B1FF", red: "#EE5396", green: "#42BE65", yellow: "#FFE97B", blue: "#78A9FF", pink: "#FF7EB6", teal: "#08BDBA",
		kw: "#78A9FF", str: "#BE95FF", fn: "#FF7EB6", typ: "#33B1FF", num: "#82CFFF", comment: "#525252"},
	{name: "oxocarbon-light", desc: "Oxocarbon Light, IBM Carbon",
		bg: "#FFFFFF", surface: "#F2F4F8", border: "#DDE1E6", text: "#161616", subtle: "#525252", faint: "#8D8D8D",
		accent: "#6929C4", accent2: "#0F62FE", red: "#EE5396", green: "#198038", yellow: "#B28600", blue: "#0F62FE", pink: "#FF7EB6", teal: "#007D79",
		kw: "#0F62FE", str: "#6929C4", fn: "#EE5396", typ: "#007D79", num: "#1192E8", comment: "#6F6F6F"},

	// Modus — WCAG AAA high-contrast themes
	{name: "modus-vivendi", desc: "Modus Vivendi, high-contrast dark", dark: true,
		bg: "#000000", surface: "#1E1E1E", border: "#535353", text: "#FFFFFF", subtle: "#C4C4C4", faint: "#989898",
		accent: "#B6A0FF", accent2: "#00D3D0", red: "#FF5F59", green: "#44BC44", yellow: "#D0BC00", blue: "#2FAFFF", pink: "#FEACD0", teal: "#00D3D0",
		kw: "#B6A0FF", str: "#79A8FF", fn: "#FEACD0", typ: "#6AE4B9", num: "#00BCFF", comment: "#989898"},
	{name: "modus-operandi", desc: "Modus Operandi, high-contrast light",
		bg: "#FFFFFF", surface: "#F0F0F0", border: "#9F9F9F", text: "#000000", subtle: "#595959", faint: "#7F7F7F",
		accent: "#531AB6", accent2: "#005E8B", red: "#A60000", green: "#006800", yellow: "#6F5500", blue: "#0031A9", pink: "#721045", teal: "#005F5F",
		kw: "#531AB6", str: "#3548CF", fn: "#721045", typ: "#005F5F", num: "#0000B0", comment: "#595959"},

	// more favourites
	{name: "night-owl", desc: "Night Owl, deep blue", dark: true,
		bg: "#011627", surface: "#0B253A", border: "#1D3B53", text: "#D6DEEB", subtle: "#8BADC1", faint: "#637777",
		accent: "#82AAFF", accent2: "#7FDBCA", red: "#EF5350", green: "#ADDB67", yellow: "#ECC48D", blue: "#82AAFF", pink: "#C792EA", teal: "#7FDBCA",
		kw: "#C792EA", str: "#ECC48D", fn: "#82AAFF", typ: "#FFCB8B", num: "#F78C6C", comment: "#637777"},
	{name: "palenight", desc: "Material Palenight", dark: true,
		bg: "#292D3E", surface: "#32374D", border: "#444267", text: "#A6ACCD", subtle: "#8796B0", faint: "#676E95",
		accent: "#C792EA", accent2: "#89DDFF", red: "#F07178", green: "#C3E88D", yellow: "#FFCB6B", blue: "#82AAFF", pink: "#FF9CAC", teal: "#89DDFF",
		kw: "#C792EA", str: "#C3E88D", fn: "#82AAFF", typ: "#FFCB6B", num: "#F78C6C", comment: "#676E95"},
	{name: "vesper", desc: "Vesper, minimal pepper and mint", dark: true,
		bg: "#101010", surface: "#1C1C1C", border: "#282828", text: "#FFFFFF", subtle: "#A0A0A0", faint: "#656565",
		accent: "#FFC799", accent2: "#99FFE4", red: "#FF8080", green: "#99FFE4", yellow: "#FFC799", blue: "#82C4D6", pink: "#FFC799", teal: "#99FFE4",
		kw: "#A0A0A0", str: "#99FFE4", fn: "#FFC799", typ: "#FFC799", num: "#FFC799", comment: "#656565"},
	{name: "poimandres", desc: "Poimandres, minimal dark", dark: true,
		bg: "#1B1E28", surface: "#252B37", border: "#303340", text: "#E4F0FB", subtle: "#A6ACCD", faint: "#767C9D",
		accent: "#5DE4C7", accent2: "#ADD7FF", red: "#D0679D", green: "#5DE4C7", yellow: "#FFFAC2", blue: "#89DDFF", pink: "#FCC5E9", teal: "#5FB3A1",
		kw: "#ADD7FF", str: "#5DE4C7", fn: "#ADD7FF", typ: "#89DDFF", num: "#5DE4C7", comment: "#767C9D"},
	{name: "synthwave84", desc: "Synthwave '84, neon retro", dark: true,
		bg: "#262335", surface: "#34294F", border: "#495495", text: "#FFFFFF", subtle: "#B6B1B1", faint: "#848BBD",
		accent: "#FF7EDB", accent2: "#36F9F6", red: "#FE4450", green: "#72F1B8", yellow: "#FEDE5D", blue: "#36F9F6", pink: "#FF7EDB", teal: "#72F1B8",
		kw: "#FEDE5D", str: "#FF8B39", fn: "#36F9F6", typ: "#FE4450", num: "#F97E72", comment: "#848BBD"},
	{name: "cyberdream", desc: "Cyberdream, high-contrast dark", dark: true,
		bg: "#16181A", surface: "#1E2124", border: "#3C4048", text: "#FFFFFF", subtle: "#A0A8B0", faint: "#7B8496",
		accent: "#5EA1FF", accent2: "#5EF1FF", red: "#FF6E5E", green: "#5EFF6C", yellow: "#F1FF5E", blue: "#5EA1FF", pink: "#FF5EF1", teal: "#5EF1FF",
		kw: "#FFBD5E", str: "#5EFF6C", fn: "#5EA1FF", typ: "#BD5EFF", num: "#FF5EA0", comment: "#7B8496"},
	{name: "horizon", desc: "Horizon, warm dark", dark: true,
		bg: "#1C1E26", surface: "#232530", border: "#2E303E", text: "#D5D8DA", subtle: "#9DA0A2", faint: "#6C6F93",
		accent: "#E95678", accent2: "#25B0BC", red: "#E95678", green: "#29D398", yellow: "#FAC29A", blue: "#26BBD9", pink: "#EE64AC", teal: "#59E1E3",
		kw: "#B877DB", str: "#FAB795", fn: "#25B0BC", typ: "#FAC29A", num: "#F09483", comment: "#6C6F93"},

	// Pastellar — https://github.com/cooperspencer/pastellar
	{name: "pastellar", desc: "Pastellar, pastel dream dark", dark: true,
		bg: "#1D1A22", surface: "#2E2A35", border: "#413B49", text: "#F8F8F6", subtle: "#C5C1CE", faint: "#8C8697",
		accent: "#F0D9EF", accent2: "#C4DFE5", red: "#FCDCE1", green: "#CDE9DC", yellow: "#FFE6BB", blue: "#C4DFE5", pink: "#F0D9EF", teal: "#E9ECCE",
		kw: "#C4DFE5", str: "#CDE9DC", fn: "#C4DFE5", typ: "#FFE6BB", num: "#FFE6BB", comment: "#C5C1CE"},

	// Neon Alley — cyberpunk dusk: charcoal infrastructure, coral neon, amber signage, muted teal
	{name: "neon-alley", desc: "Neon Alley, cyberpunk dusk", dark: true,
		bg: "#111A23", surface: "#202F38", border: "#40595B", text: "#DCE2BD", subtle: "#9BA995", faint: "#70827B",
		accent: "#FF5268", accent2: "#66B79B", red: "#FF5268", green: "#9ACB79", yellow: "#E8C56B", blue: "#91B6A1", pink: "#E48BA4", teal: "#66B79B",
		kw: "#66B79B", str: "#9ACB79", fn: "#FF5268", typ: "#C7D89A", num: "#E49A3A", comment: "#70827B"},
}

// Themes lists every theme, the default first.
var Themes = func() []*Theme {
	ts := []*Theme{DefaultTheme}
	for _, p := range palettes {
		ts = append(ts, p.theme())
	}
	return ts
}()

// ThemeByName finds a theme; ok is false for an unknown name, which gets
// the default.
func ThemeByName(name string) (*Theme, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, t := range Themes {
		if t.Name == name {
			return t, true
		}
	}
	return DefaultTheme, name == ""
}

// ThemeNames lists the theme names, for help texts and validation.
func ThemeNames() []string {
	var ns []string
	for _, t := range Themes {
		ns = append(ns, t.Name)
	}
	return ns
}
