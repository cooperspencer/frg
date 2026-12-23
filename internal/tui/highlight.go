package tui

import (
	"path"
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/charmbracelet/colorprofile"
)

// Syntax highlighting: chroma tokenizes, and tokens are coloured through the
// session's own renderer, so each SSH client gets colours for its terminal
// (true colour, 256, 16 or none; light or dark background).

// maxHighlight bounds the work per file: bigger files are shown plain.
const maxHighlight = 512 << 10

// synStyle holds the escape sequences that switch a token style on; they are
// computed once per session (rendering every token through lipgloss would be
// far too slow for large files).
type synStyle struct{ on string }

type highlighter struct {
	enabled bool
	styles  map[chroma.TokenType]synStyle
	addBg   string // background for added / removed diff lines ("" = no tint)
	delBg   string
}

const sgrReset = "\x1b[0m"

// onSeq returns the escape sequence that style s emits before its text.
func onSeq(s lipgloss.Style) string {
	out := s.Render("\x00")
	if i := strings.IndexByte(out, 0); i > 0 {
		return out[:i]
	}
	return ""
}

func newHighlighter(prof colorprofile.Profile, dark bool, t *Theme) *highlighter {
	h := &highlighter{styles: map[chroma.TokenType]synStyle{}}
	if prof <= colorprofile.Ascii {
		return h
	}
	h.enabled = true
	col := func(c themeColor) lipgloss.Style {
		return lipgloss.NewStyle().Foreground(convertColor(prof, c.resolve(dark)))
	}
	set := func(s lipgloss.Style, types ...chroma.TokenType) {
		for _, t := range types {
			h.styles[t] = synStyle{on: onSeq(s)}
		}
	}
	set(col(t.SynKeyword), chroma.Keyword, chroma.KeywordNamespace, chroma.KeywordDeclaration, chroma.KeywordReserved,
		chroma.CommentPreproc, chroma.CommentPreprocFile, chroma.OperatorWord, chroma.NameException)
	set(col(t.SynType), chroma.KeywordType, chroma.NameClass, chroma.NameBuiltin, chroma.NameBuiltinPseudo,
		chroma.NameNamespace, chroma.NameEntity)
	set(col(t.SynConstant), chroma.KeywordConstant, chroma.NameConstant, chroma.LiteralNumber, chroma.Literal,
		chroma.NameAttribute, chroma.NameVariableMagic, chroma.LiteralStringSymbol)
	set(col(t.SynString), chroma.LiteralString, chroma.LiteralStringEscape, chroma.LiteralStringRegex)
	set(col(t.SynComment).Italic(true), chroma.Comment, chroma.CommentHashbang, chroma.CommentSpecial)
	set(col(t.SynFunction), chroma.NameFunction, chroma.NameFunctionMagic, chroma.NameDecorator, chroma.NameLabel)
	set(col(t.SynTag), chroma.NameTag)
	set(col(t.SynConstant).Bold(true), chroma.GenericHeading, chroma.GenericSubheading)
	set(lipgloss.NewStyle().Bold(true), chroma.GenericStrong)
	set(lipgloss.NewStyle().Italic(true), chroma.GenericEmph)
	set(col(t.Green), chroma.GenericInserted)
	set(col(t.Red), chroma.GenericDeleted)
	// Background tints only where the terminal can show subtle shades;
	// with 16 colours they would become solid green/red blocks.
	if prof == colorprofile.TrueColor || prof == colorprofile.ANSI256 {
		h.addBg = onSeq(lipgloss.NewStyle().Background(convertColor(prof, t.DiffAddBg.resolve(dark))))
		h.delBg = onSeq(lipgloss.NewStyle().Background(convertColor(prof, t.DiffDelBg.resolve(dark))))
	}
	return h
}

// style finds the colour for t, falling back to its sub-category and category
// (e.g. LiteralStringDouble → LiteralString).
func (h *highlighter) style(t chroma.TokenType) (synStyle, bool) {
	if s, ok := h.styles[t]; ok {
		return s, true
	}
	if s, ok := h.styles[t.SubCategory()]; ok {
		return s, true
	}
	s, ok := h.styles[t.Category()]
	return s, ok
}

var lexerCache sync.Map // file name pattern → chroma.Lexer (nil if none)

// lexerFor picks a lexer by file name, then by content (shebangs, modelines).
func lexerFor(name, code string) chroma.Lexer {
	base := path.Base(name)
	if l, ok := lexerCache.Load(base); ok {
		if l == nil {
			return nil
		}
		return l.(chroma.Lexer)
	}
	l := lexers.Match(base)
	if l == nil && code != "" {
		sample := code
		if len(sample) > 4096 {
			sample = sample[:4096]
		}
		l = lexers.Analyse(sample)
		if l != nil {
			return chroma.Coalesce(l) // content-based: don't cache by name
		}
	}
	if l != nil {
		l = chroma.Coalesce(l)
	}
	lexerCache.Store(base, l)
	return l
}

// Highlight colours code according to the language of file name. It returns
// code unchanged if the language is unknown, the file is too big or the
// terminal has no colours.
func (s *Styles) Highlight(name, code string) string {
	code = SanitizeText(code)
	h := s.hl
	if !h.enabled || len(code) > maxHighlight {
		return code
	}
	lx := lexerFor(name, code)
	if lx == nil {
		return code
	}
	it, err := lx.Tokenise(nil, code)
	if err != nil {
		return code
	}
	var b strings.Builder
	b.Grow(len(code) * 2)
	for tok := it(); tok != chroma.EOF; tok = it() {
		h.write(&b, tok, "")
	}
	return b.String()
}

// write emits one token; bg (an escape sequence or "") is re-applied after
// every reset so diff line tints stay continuous.
func (h *highlighter) write(b *strings.Builder, tok chroma.Token, bg string) {
	st, ok := h.style(tok.Type)
	if !ok && bg == "" {
		b.WriteString(tok.Value)
		return
	}
	// Styles must not span lines: the viewer wraps and prefixes lines.
	for i, part := range strings.Split(tok.Value, "\n") {
		if i > 0 {
			b.WriteByte('\n')
		}
		if part == "" {
			continue
		}
		b.WriteString(bg)
		b.WriteString(st.on)
		b.WriteString(part)
		b.WriteString(sgrReset)
	}
}

// highlightLines colours lines of code in a single Chroma Tokenise call,
// applying bgs[i] as the background tint for line i.
func (h *highlighter) highlightLines(lx chroma.Lexer, lines, bgs []string) []string {
	out := make([]string, len(lines))
	if len(lines) == 0 {
		return out
	}
	if lx == nil {
		for i, l := range lines {
			if bgs[i] == "" || l == "" {
				out[i] = l
			} else {
				out[i] = bgs[i] + l + sgrReset
			}
		}
		return out
	}
	it, err := lx.Tokenise(nil, strings.Join(lines, "\n"))
	if err != nil {
		for i, l := range lines {
			if bgs[i] == "" || l == "" {
				out[i] = l
			} else {
				out[i] = bgs[i] + l + sgrReset
			}
		}
		return out
	}
	var b strings.Builder
	li := 0
	for tok := it(); tok != chroma.EOF && li < len(lines); tok = it() {
		st, ok := h.style(tok.Type)
		val := tok.Value
		for len(val) > 0 && li < len(lines) {
			nl := strings.IndexByte(val, '\n')
			part := val
			if nl >= 0 {
				part = val[:nl]
			}
			if part != "" {
				bg := bgs[li]
				if !ok && bg == "" {
					b.WriteString(part)
				} else {
					b.WriteString(bg)
					b.WriteString(st.on)
					b.WriteString(part)
					b.WriteString(sgrReset)
				}
			}
			if nl < 0 {
				break
			}
			out[li] = b.String()
			b.Reset()
			li++
			val = val[nl+1:]
		}
	}
	if li < len(lines) {
		out[li] = b.String()
	}
	return out
}

// HighlightDiff renders a unified diff of file name: hunk headers in blue,
// +/- markers in green/red with a tinted background, and the code itself
// syntax-highlighted. Without colour support it falls back to colorDiff.
func (s *Styles) HighlightDiff(name, patch string) string {
	patch = SanitizeText(patch)
	h := s.hl
	if !h.enabled || h.addBg == "" || len(patch) > maxHighlight {
		return s.colorDiff(patch, 0)
	}
	lx := lexerFor(name, "")
	rawLines := strings.Split(strings.TrimRight(patch, "\n"), "\n")

	// Batch context + added lines (new file) and deleted lines (old file) so
	// Chroma runs at most twice per file instead of once per line.
	var newLines, newBgs []string
	var oldLines, oldBgs []string
	expanded := make([]string, len(rawLines))
	for i, l := range rawLines {
		l = expandTabs(l)
		expanded[i] = l
		switch {
		case strings.HasPrefix(l, "+"):
			newLines = append(newLines, l[1:])
			newBgs = append(newBgs, h.addBg)
		case strings.HasPrefix(l, " "):
			newLines = append(newLines, l[1:])
			newBgs = append(newBgs, "")
		case strings.HasPrefix(l, "-"):
			oldLines = append(oldLines, l[1:])
			oldBgs = append(oldBgs, h.delBg)
		}
	}
	newOut := h.highlightLines(lx, newLines, newBgs)
	oldOut := h.highlightLines(lx, oldLines, oldBgs)

	addSign := h.addBg + s.Add.Render("+")
	delSign := h.delBg + s.Del.Render("-")
	var b strings.Builder
	b.Grow(len(patch) * 3)
	ni, oi := 0, 0
	for _, l := range expanded {
		switch {
		case strings.HasPrefix(l, "@@"):
			b.WriteString(s.Hunk.Render(l))
		case strings.HasPrefix(l, `\`): // "\ No newline at end of file"
			b.WriteString(s.Faint.Render(l))
		case strings.HasPrefix(l, "+"):
			b.WriteString(addSign)
			b.WriteString(newOut[ni])
			ni++
		case strings.HasPrefix(l, "-"):
			b.WriteString(delSign)
			b.WriteString(oldOut[oi])
			oi++
		case strings.HasPrefix(l, " "):
			b.WriteByte(' ')
			b.WriteString(newOut[ni])
			ni++
		default:
			b.WriteString(l)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// HighlightLang colours code in a named language (a Markdown fence's info
// string such as "go" or "yaml"); unknown languages are shown plain.
func (s *Styles) HighlightLang(lang, code string) string {
	code = SanitizeText(code)
	h := s.hl
	if !h.enabled || lang == "" || len(code) > maxHighlight {
		return code
	}
	l := lexers.Get(strings.ToLower(lang))
	if l == nil {
		return code
	}
	it, err := chroma.Coalesce(l).Tokenise(nil, code)
	if err != nil {
		return code
	}
	var b strings.Builder
	for tok := it(); tok != chroma.EOF; tok = it() {
		h.write(&b, tok, "")
	}
	return b.String()
}
