// Package refs finds the issues that the text of a pull request refers to.
package refs

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	xast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

// MaxClosing bounds how many issues one pull request can close.
const MaxClosing = 50

var (
	// The keywords of GitHub, and lists of issues as in GitLab: "Closes #4, #6 and #8".
	closing = regexp.MustCompile(`(?i)(?:^|[^\w-])(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+` +
		`(#[0-9]{1,9}\b(?:(?:\s*,\s*(?:and\s+)?|\s+and\s+)#[0-9]{1,9}\b)*)`)
	number = regexp.MustCompile(`[0-9]+`)
	// maybe is a cheap test for text that isn't worth parsing.
	maybe = regexp.MustCompile(`(?i)close|fix|resolve`)

	md = goldmark.New(goldmark.WithExtensions(extension.GFM))
)

// Closing returns the numbers of the issues that a pull request with this
// description closes, in the order of the text: those after a keyword as in
// "Fixes #12". What is code, a quote, struck out or an HTML comment (such as
// the hints of a template) doesn't count.
func Closing(body string) []int64 {
	if !strings.Contains(body, "#") || !maybe.MatchString(body) {
		return nil
	}
	var out []int64
	for _, m := range closing.FindAllStringSubmatch(prose(body), -1) {
		for _, s := range number.FindAllString(m[1], -1) {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || n == 0 || slices.Contains(out, n) {
				continue
			}
			if out = append(out, n); len(out) == MaxClosing {
				return out
			}
		}
	}
	return out
}

// prose is the plain text of Markdown. A NUL is where something was left out
// or a block ends, so that nothing matches across it.
func prose(body string) string {
	src := []byte(body)
	var b strings.Builder
	ast.Walk(md.Parser().Parse(text.NewReader(src)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		switch n.Kind() {
		case ast.KindCodeBlock, ast.KindFencedCodeBlock, ast.KindHTMLBlock, ast.KindBlockquote,
			ast.KindCodeSpan, ast.KindRawHTML, ast.KindAutoLink, ast.KindImage, xast.KindStrikethrough:
			if entering {
				b.WriteByte(0)
			}
			return ast.WalkSkipChildren, nil
		}
		if t, ok := n.(*ast.Text); ok {
			if entering {
				b.Write(t.Segment.Value(src))
				if t.SoftLineBreak() || t.HardLineBreak() {
					b.WriteByte(' ')
				}
			}
		} else if n.Type() == ast.TypeBlock {
			b.WriteByte(0)
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}
