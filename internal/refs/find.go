package refs

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Ref is a reference to something in a repository. One of Number, Run,
// Commit and User is set, or none for the repository itself, which only URLs refer to.
type Ref struct {
	Repo   string // owner/name, "" for the repository the text belongs to
	Number int64  // of an issue or pull request: #12, owner/name#12
	Run    int64  // of a pipeline run: run #34, pipeline #34
	Commit string // at least 7 digits of its hash: 1a2b3c4, owner/name@1a2b3c4
	User   string // or organization: @name
}

// Match is a reference in a text, at text[Start:End].
type Match struct {
	Ref
	Start, End int
	URL        bool // it is written as the URL of a page
}

const repoName = `[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}`

var (
	short = regexp.MustCompile(`(?:^|[\s(\[{<>,;:"'*~|])(` +
		`(` + repoName + `)?#([0-9]{1,9})|` +
		`(?i:run|pipeline)\s#([0-9]{1,9})|` +
		`(?:(` + repoName + `)@)?([0-9a-f]{7,40}))\b`)
	digit = regexp.MustCompile(`[0-9]`)
)

// Find returns what looks like a reference in plain text, short or as the URL
// of a page of the web UI at site. Whether it is one depends on what there is:
// a word can look like a commit.
func Find(text, site string) []Match {
	urls, out := findURLs(text, site)
	for _, m := range short.FindAllStringSubmatchIndex(text, -1) {
		if slices.ContainsFunc(urls, func(u []int) bool { return m[2] < u[1] && m[3] > u[0] }) {
			continue // a part of a URL
		}
		group := func(n int) string {
			if m[2*n] < 0 {
				return ""
			}
			return text[m[2*n]:m[2*n+1]]
		}
		num := func(n int) int64 {
			v, _ := strconv.ParseInt(group(n), 10, 64)
			return v
		}
		r := Ref{Repo: group(2) + group(5), Number: num(3), Run: num(4), Commit: group(6)}
		if r.Number == 0 && r.Run == 0 && (r.Commit == "" || len(r.Commit) < 40 && !digit.MatchString(r.Commit)) {
			continue // #0, or a word like "defaced"
		}
		out = append(out, Match{Ref: r, Start: m[2], End: m[3]})
	}
	for _, m := range findMentions(text) {
		if !slices.ContainsFunc(urls, func(u []int) bool { return m[0] < u[1] && m[1] > u[0] }) {
			out = append(out, Match{Ref: Ref{User: text[m[0]+1 : m[1]]}, Start: m[0], End: m[1]})
		}
	}
	slices.SortFunc(out, func(a, b Match) int { return cmp.Compare(a.Start, b.Start) })
	return out
}

// Replace returns text with f of each reference in its place, and rest of what
// is between them.
func Replace(text, site string, f func(Match) string, rest func(string) string) string {
	var b strings.Builder
	at := 0
	for _, m := range Find(text, site) {
		b.WriteString(rest(text[at:m.Start]))
		b.WriteString(f(m))
		at = m.End
	}
	b.WriteString(rest(text[at:]))
	return b.String()
}
