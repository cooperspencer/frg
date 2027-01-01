package webui

import (
	"bytes"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/refs"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	ghtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"
	xhtml "golang.org/x/net/html"
)

// ---------------------------------------------------------------- code

// maxHighlight bounds how much code one page highlights; the rest is plain.
const maxHighlight = 512 << 10

var tokenClasses = map[chroma.TokenType]string{}

func init() {
	set := func(class string, types ...chroma.TokenType) {
		for _, t := range types {
			tokenClasses[t] = class
		}
	}
	// the same grouping as the TUI (internal/tui/highlight.go)
	set("s-kw", chroma.Keyword, chroma.KeywordNamespace, chroma.KeywordDeclaration, chroma.KeywordReserved,
		chroma.CommentPreproc, chroma.CommentPreprocFile, chroma.OperatorWord, chroma.NameException)
	set("s-typ", chroma.KeywordType, chroma.NameClass, chroma.NameBuiltin, chroma.NameBuiltinPseudo,
		chroma.NameNamespace, chroma.NameEntity)
	set("s-num", chroma.KeywordConstant, chroma.NameConstant, chroma.LiteralNumber, chroma.Literal,
		chroma.NameAttribute, chroma.NameVariableMagic, chroma.LiteralStringSymbol)
	set("s-str", chroma.LiteralString, chroma.LiteralStringEscape, chroma.LiteralStringRegex)
	set("s-com", chroma.Comment, chroma.CommentHashbang, chroma.CommentSpecial)
	set("s-fn", chroma.NameFunction, chroma.NameFunctionMagic, chroma.NameDecorator, chroma.NameLabel)
	set("s-tag", chroma.NameTag)
	set("s-hd", chroma.GenericHeading, chroma.GenericSubheading)
	set("s-b", chroma.GenericStrong)
	set("s-i", chroma.GenericEmph)
	set("s-ins", chroma.GenericInserted)
	set("s-del", chroma.GenericDeleted)
}

func tokenClass(t chroma.TokenType) string {
	for _, k := range []chroma.TokenType{t, t.SubCategory(), t.Category()} {
		if c, ok := tokenClasses[k]; ok {
			return c
		}
	}
	return ""
}

const (
	maxHighlightCacheEntries = 64
	maxHighlightCacheBytes   = 8 << 20 // 8 MiB cap across cached highlighted files
)

type hlKey struct {
	repoID int64
	sha    string
	path   string
}

type hlEntry struct {
	lines []template.HTML
	bytes int
}

// highlightCache is a bounded FIFO cache of syntax-highlighted blob lines
// keyed by immutable (repoID, commitSHA, path).
type highlightCache struct {
	mu    sync.RWMutex
	items map[hlKey]hlEntry
	order []hlKey
	bytes int
}

func (c *highlightCache) get(k hlKey) ([]template.HTML, bool) {
	c.mu.RLock()
	e, ok := c.items[k]
	c.mu.RUnlock()
	return e.lines, ok
}

func (c *highlightCache) put(k hlKey, lines []template.HTML) {
	sz := 0
	for _, l := range lines {
		sz += len(l)
	}
	if sz > maxHighlightCacheBytes/4 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[hlKey]hlEntry, 16)
	}
	if old, ok := c.items[k]; ok {
		c.bytes -= old.bytes
		c.items[k] = hlEntry{lines: lines, bytes: sz}
		c.bytes += sz
		return
	}
	for len(c.order) >= maxHighlightCacheEntries || (len(c.order) > 0 && c.bytes+sz > maxHighlightCacheBytes) {
		evict := c.order[0]
		c.order = c.order[1:]
		if old, ok := c.items[evict]; ok {
			c.bytes -= old.bytes
			delete(c.items, evict)
		}
	}
	c.items[k] = hlEntry{lines: lines, bytes: sz}
	c.bytes += sz
	c.order = append(c.order, k)
}

func writeHTMLEscaped(b *strings.Builder, s string) {
	start := 0
	for i := 0; i < len(s); i++ {
		var esc string
		switch s[i] {
		case '&':
			esc = "&amp;"
		case '<':
			esc = "&lt;"
		case '>':
			esc = "&gt;"
		case '"':
			esc = "&#34;"
		case '\'':
			esc = "&#39;"
		default:
			continue
		}
		b.WriteString(s[start:i])
		b.WriteString(esc)
		start = i + 1
	}
	b.WriteString(s[start:])
}

// highlightLines renders lines of code, each on its own: spans never cross
// a line break. A nil lexer escapes only.
func highlightLines(lx chroma.Lexer, lines []string) []template.HTML {
	out := make([]template.HTML, len(lines))
	plain := func() []template.HTML {
		for i, l := range lines {
			out[i] = template.HTML(html.EscapeString(l))
		}
		return out
	}
	if lx == nil || len(lines) == 0 {
		return plain()
	}
	it, err := lx.Tokenise(nil, strings.Join(lines, "\n"))
	if err != nil {
		return plain()
	}
	var b strings.Builder
	li := 0
	for tok := it(); tok != chroma.EOF; tok = it() {
		class := tokenClass(tok.Type)
		val := tok.Value
		for {
			nl := strings.IndexByte(val, '\n')
			part := val
			if nl >= 0 {
				part = val[:nl]
			}
			if part != "" {
				if class == "" {
					writeHTMLEscaped(&b, part)
				} else {
					b.WriteString(`<span class="`)
					b.WriteString(class)
					b.WriteString(`">`)
					writeHTMLEscaped(&b, part)
					b.WriteString(`</span>`)
				}
			}
			if nl < 0 {
				break
			}
			if li < len(lines) {
				out[li] = template.HTML(b.String())
			}
			b.Reset()
			li++
			val = val[nl+1:]
		}
	}
	if li < len(lines) {
		out[li] = template.HTML(b.String())
	}
	return out
}

func splitLines(s string) []string {
	s = strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	return strings.Split(s, "\n")
}

func highlightFile(name, code string) []template.HTML {
	var lx chroma.Lexer
	if len(code) <= maxHighlight {
		lx = tui.LexerFor(name, code)
	}
	return highlightLines(lx, splitLines(code))
}

// ---------------------------------------------------------------- diffs

const (
	maxDiffLines     = 20000 // per page
	maxDiffFileLines = 3000  // per file
)

type diffRow struct {
	Kind        string // add | del | ctx | hunk | note
	Old, New    int    // line numbers, 0 = none
	Code        template.HTML
	Comments    []comment            // review comments on this line
	Annotations []forge.PRAnnotation // CI report annotations on this line
}

type diffFile struct {
	gitx.FileDiff
	ID       string // anchor
	Rows     []diffRow
	Skipped  bool      // too large to show
	Outdated []comment // review comments whose line isn't part of the diff
}

var hunkRe = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

func renderDiff(files []gitx.FileDiff) []diffFile {
	out := make([]diffFile, 0, len(files))
	lines, bytesLeft := maxDiffLines, maxHighlight
	for i, f := range files {
		d := diffFile{FileDiff: f, ID: fmt.Sprintf("f%d", i+1)}
		n := strings.Count(f.Patch, "\n")
		if n > maxDiffFileLines || n > lines {
			d.Skipped = true
		} else {
			lines -= n
			var lx chroma.Lexer
			if len(f.Patch) <= bytesLeft {
				lx = tui.LexerFor(f.NewPath, "")
				bytesLeft -= len(f.Patch)
			}
			d.Rows = diffRows(lx, f.Patch)
		}
		out = append(out, d)
	}
	return out
}

// diffRows highlights the old and the new side as a whole, so that tokens
// spanning lines (comments, strings) come out right.
func diffRows(lx chroma.Lexer, patch string) []diffRow {
	if patch == "" {
		return nil
	}
	raw := splitLines(patch)
	var oldL, newL []string
	for _, l := range raw {
		switch {
		case strings.HasPrefix(l, "+"):
			newL = append(newL, l[1:])
		case strings.HasPrefix(l, "-"):
			oldL = append(oldL, l[1:])
		case strings.HasPrefix(l, " "):
			newL = append(newL, l[1:])
		}
	}
	oldH, newH := highlightLines(lx, oldL), highlightLines(lx, newL)
	rows := make([]diffRow, 0, len(raw))
	var oi, ni, on, nn int
	for _, l := range raw {
		switch {
		case strings.HasPrefix(l, "@@"):
			if m := hunkRe.FindStringSubmatch(l); m != nil {
				on, _ = strconv.Atoi(m[1])
				nn, _ = strconv.Atoi(m[2])
			}
			rows = append(rows, diffRow{Kind: "hunk", Code: template.HTML(html.EscapeString(l))})
		case strings.HasPrefix(l, "+"):
			rows = append(rows, diffRow{Kind: "add", New: nn, Code: newH[ni]})
			ni, nn = ni+1, nn+1
		case strings.HasPrefix(l, "-"):
			rows = append(rows, diffRow{Kind: "del", Old: on, Code: oldH[oi]})
			oi, on = oi+1, on+1
		case strings.HasPrefix(l, " "):
			rows = append(rows, diffRow{Kind: "ctx", Old: on, New: nn, Code: newH[ni]})
			ni, on, nn = ni+1, on+1, nn+1
		default: // "\ No newline at end of file"
			rows = append(rows, diffRow{Kind: "note", Code: template.HTML(html.EscapeString(l))})
		}
	}
	return rows
}

// ---------------------------------------------------------------- Markdown

// codeBlocks renders fenced code with the UI's own syntax classes.
type codeBlocks struct{}

func (codeBlocks) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindFencedCodeBlock, func(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		b := n.(*ast.FencedCodeBlock)
		var code strings.Builder
		for i := range b.Lines().Len() {
			seg := b.Lines().At(i)
			code.Write(seg.Value(src))
		}
		var lx chroma.Lexer
		if lang := string(b.Language(src)); lang != "" && code.Len() <= maxHighlight {
			if lx = lexers.Get(lang); lx != nil {
				lx = chroma.Coalesce(lx)
			}
		}
		w.WriteString("<pre><code>")
		for i, l := range highlightLines(lx, splitLines(code.String())) {
			if i > 0 {
				w.WriteByte('\n')
			}
			w.WriteString(string(l))
		}
		w.WriteString("</code></pre>\n")
		return ast.WalkSkipChildren, nil
	})
}

func newMarkdown(opts ...renderer.Option) goldmark.Markdown {
	// Raw HTML passes through here and is cleaned by the sanitizer below.
	opts = append(opts, ghtml.WithUnsafe(), renderer.WithNodeRenderers(util.Prioritized(codeBlocks{}, 100)))
	return goldmark.New(goldmark.WithExtensions(extension.GFM),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()), goldmark.WithRendererOptions(opts...))
}

var (
	mdDocs     = newMarkdown()                      // files: line breaks are soft
	mdComments = newMarkdown(ghtml.WithHardWraps()) // comments: line breaks count
	sanitizer  = func() *bluemonday.Policy {
		p := bluemonday.UGCPolicy()
		p.AllowAttrs("class").Matching(regexp.MustCompile(`^s-[a-z]+$`)).OnElements("span")
		p.AllowAttrs("align").Matching(regexp.MustCompile(`^(left|right|center)$`)).OnElements("p", "div", "h1", "h2", "h3", "img", "td", "th")
		p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
		p.AllowAttrs("checked", "disabled").OnElements("input")
		return p
	}()
)

// linkBase says where the relative links of a Markdown document lead.
type linkBase func(p string, image bool) string

// repoLinks resolves links relative to dir in the tree at ref.
func repoLinks(repo, ref, dir string) linkBase {
	return func(p string, image bool) string {
		isDir := strings.HasSuffix(p, "/")
		if !strings.HasPrefix(p, "/") {
			p = "/" + dir + "/" + p
		}
		p = strings.TrimPrefix(path.Clean(p), "/")
		switch {
		case image:
			return "/" + repo + "/raw/" + ref + "/" + p
		case p == "" || isDir:
			return "/" + repo + "/tree/" + ref + "/" + p
		}
		return "/" + repo + "/blob/" + ref + "/" + p
	}
}

// resolver finds what references such as #12 lead to (nil find = link none).
type resolver struct {
	site string // URL of the web UI, whose pages URLs can refer to
	find func([]refs.Ref) map[refs.Ref]forge.RefTarget
}

// resolver is for texts of repository rp, shown to the viewer of r.
func (u *UI) resolver(r *http.Request, rp *store.Repo) resolver {
	return resolver{u.F.Cfg.HTTP.PublicURL, func(rs []refs.Ref) map[refs.Ref]forge.RefTarget {
		found, err := u.F.ResolveRefs(r.Context(), viewer(r), rp, rs)
		if err != nil { // the text is worth showing without links, too
			u.F.Log.Warn().Err(err).Str("repo", rp.FullName()).Msg("web ui: references")
		}
		return found
	}}
}

// comments renders what people write in issues, reviews and releases. All of a
// page at once, so that its references are looked up together.
func comments(resolve resolver, srcs ...string) []template.HTML {
	return markdowns(mdComments, nil, resolve, srcs...)
}

// markdown renders src. base resolves relative links (nil = leave them), and
// resolve the references to issues, pipelines and commits.
func markdown(md goldmark.Markdown, src string, base linkBase, resolve resolver) template.HTML {
	return markdowns(md, base, resolve, src)[0]
}

func markdowns(md goldmark.Markdown, base linkBase, resolve resolver, srcs ...string) []template.HTML {
	docs := make([][]byte, len(srcs))
	out := make([]template.HTML, len(srcs))
	var found []refs.Ref
	collect := func(raw string) string {
		if resolve.find != nil {
			for _, m := range refs.Find(html.UnescapeString(raw), resolve.site) {
				found = append(found, m.Ref)
			}
		}
		return raw
	}
	collectURL := func(link string) string {
		if ref, ok := refs.FromURL(resolve.site, link); ok && resolve.find != nil {
			found = append(found, ref)
		}
		return ""
	}
	for i, src := range srcs {
		var b bytes.Buffer
		if err := md.Convert([]byte(strings.ToValidUTF8(src, "\uFFFD")), &b); err != nil {
			out[i] = template.HTML("<pre>" + html.EscapeString(src) + "</pre>")
			continue
		}
		docs[i] = sanitizer.SanitizeBytes(b.Bytes())
		out[i] = template.HTML(rewriteLinks(docs[i], base, collect, collectURL))
	}
	if len(found) == 0 {
		return out
	}
	targets := resolve.find(found)
	if len(targets) == 0 {
		return out
	}
	for i, doc := range docs {
		if doc != nil {
			out[i] = template.HTML(rewriteLinks(doc, base, func(raw string) string {
				return linkRefs(html.UnescapeString(raw), resolve.site, targets)
			}, func(link string) string {
				if ref, ok := refs.FromURL(resolve.site, link); ok {
					if to, ok := targets[ref]; ok {
						return refLink(to, to.Text)
					}
				}
				return ""
			}))
		}
	}
	return out
}

// plainText escapes text that isn't Markdown, such as a commit message, and
// links its references.
func plainText(text string, resolve resolver) template.HTML {
	var found []refs.Ref
	for _, m := range refs.Find(text, resolve.site) {
		found = append(found, m.Ref)
	}
	var targets map[refs.Ref]forge.RefTarget
	if len(found) > 0 {
		targets = resolve.find(found)
	}
	return template.HTML(linkRefs(text, resolve.site, targets))
}

// linkRefs escapes text and links the references in it that have a target.
// Those that are URLs become short.
func linkRefs(text, site string, targets map[refs.Ref]forge.RefTarget) string {
	return refs.Replace(text, site, func(m refs.Match) string {
		s := text[m.Start:m.End]
		to, ok := targets[m.Ref]
		switch {
		case !ok:
			return html.EscapeString(s)
		case m.URL:
			s = to.Text
		}
		return refLink(to, s)
	}, html.EscapeString)
}

func refLink(to forge.RefTarget, text string) string {
	title := ""
	if to.Title != "" {
		title = ` title="` + html.EscapeString(to.Title) + `"`
	}
	return `<a href="` + html.EscapeString(escapePath(to.Path)) + `"` + title + `>` + html.EscapeString(text) + `</a>`
}

// rewriteLinks points the relative href and src attributes of (already
// sanitized) HTML into the repository, and replaces its text (escaped, without
// that of links and code). Absolute URLs and #anchors stay, but link can replace
// a link that shows just its URL ("" = leave it).
func rewriteLinks(doc []byte, base linkBase, text, link func(string) string) string {
	var b bytes.Buffer
	opened, href := -1, "" // the link that starts right before this token, and where
	verbatim := 0          // inside of links and code
	z := xhtml.NewTokenizer(bytes.NewReader(doc))
	for {
		tt := z.Next()
		if tt == xhtml.ErrorToken {
			return b.String()
		}
		raw := string(z.Raw())
		start := opened
		opened = -1
		if start >= 0 && tt == xhtml.TextToken && html.UnescapeString(raw) == href {
			if s := link(href); s != "" {
				b.Truncate(start)
				b.WriteString(strings.TrimSuffix(s, "</a>"))
				continue
			}
		}
		if tt == xhtml.TextToken && verbatim == 0 {
			b.WriteString(text(raw))
			continue
		}
		t := z.Token()
		if t.Data == "a" || t.Data == "code" || t.Data == "pre" {
			switch tt {
			case xhtml.StartTagToken:
				for _, a := range t.Attr {
					if verbatim == 0 && t.Data == "a" && a.Key == "href" {
						opened, href = b.Len(), a.Val
					}
				}
				verbatim++
			case xhtml.EndTagToken:
				verbatim = max(0, verbatim-1)
			}
		}
		if tt != xhtml.StartTagToken && tt != xhtml.SelfClosingTagToken {
			b.WriteString(raw)
			continue
		}
		changed := false
		for i, a := range t.Attr {
			if base == nil || a.Key != "href" && a.Key != "src" {
				continue
			}
			u, err := url.Parse(a.Val)
			if err != nil || u.Scheme != "" || u.Host != "" || u.Path == "" {
				continue
			}
			nu := url.URL{Path: base(u.Path, a.Key == "src"), Fragment: u.Fragment}
			t.Attr[i].Val, changed = nu.String(), true
		}
		if changed {
			b.WriteString(t.String())
		} else {
			b.WriteString(raw)
		}
	}
}

var wikiLinkRe = regexp.MustCompile(`\[\[([^\[\]|\n]+)(?:\|([^\[\]\n]+))?\]\]`)

// wikiLinks turns [[Page]] and [[Page|text]] into Markdown links.
func wikiLinks(src string) string {
	return wikiLinkRe.ReplaceAllStringFunc(src, func(s string) string {
		m := wikiLinkRe.FindStringSubmatch(s)
		text := m[2]
		if text == "" {
			text = m[1]
		}
		return "[" + text + "](<" + strings.NewReplacer("<", "", ">", "").Replace(strings.TrimSpace(m[1])) + ">)"
	})
}

func isMarkdown(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown":
		return true
	}
	return false
}

// ---------------------------------------------------------------- CI logs

// ansiHTML renders a job log: SGR colours become spans, every other escape
// sequence is dropped, and a carriage return restarts its line (progress bars).
func ansiHTML(b []byte) template.HTML {
	var norm strings.Builder
	norm.Grow(len(b))
	rest := b
	for len(rest) > 0 {
		nl := bytes.IndexByte(rest, '\n')
		var line []byte
		if nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			line = rest
			rest = nil
		}
		line = bytes.TrimRight(line, "\r")
		if j := bytes.LastIndexByte(line, '\r'); j >= 0 {
			line = line[j+1:]
		}
		norm.Write(line)
		if nl >= 0 {
			norm.WriteByte('\n')
		}
	}
	s := tui.SanitizeSGR(strings.ToValidUTF8(norm.String(), "\uFFFD"))
	var out strings.Builder
	out.Grow(len(s) + len(s)/8)
	var fg string
	var bold, dim bool
	emit := func(t string) {
		if t == "" {
			return
		}
		if fg == "" && !bold && !dim {
			writeHTMLEscaped(&out, t)
			return
		}
		out.WriteString(`<span class="`)
		needSpace := false
		if fg != "" {
			out.WriteString(fg)
			needSpace = true
		}
		if bold {
			if needSpace {
				out.WriteByte(' ')
			}
			out.WriteString("a-b")
			needSpace = true
		}
		if dim {
			if needSpace {
				out.WriteByte(' ')
			}
			out.WriteString("a-dim")
		}
		out.WriteString(`">`)
		writeHTMLEscaped(&out, t)
		out.WriteString(`</span>`)
	}
	for {
		i := strings.Index(s, "\x1b[")
		if i < 0 {
			emit(s)
			return template.HTML(out.String())
		}
		emit(s[:i])
		s = s[i+2:]
		j := strings.IndexByte(s, 'm')
		if j < 0 {
			return template.HTML(out.String())
		}
		ps := strings.FieldsFunc(s[:j], func(r rune) bool { return r == ';' || r == ':' })
		s = s[j+1:]
		if len(ps) == 0 {
			ps = []string{"0"}
		}
	params:
		for k := 0; k < len(ps); k++ {
			n, _ := strconv.Atoi(ps[k])
			switch {
			case n == 0:
				fg, bold, dim = "", false, false
			case n == 1:
				bold = true
			case n == 2:
				dim = true
			case n == 22:
				bold, dim = false, false
			case n >= 30 && n <= 37:
				fg = "a-" + strconv.Itoa(n-30)
			case n >= 90 && n <= 97:
				fg = "a-" + strconv.Itoa(n-90)
			case n == 39:
				fg = ""
			case n == 38 || n == 48: // 256 and true colours: skip their arguments
				break params
			}
		}
	}
}
