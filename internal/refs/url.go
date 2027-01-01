package refs

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	links = regexp.MustCompile("\\bhttps?://[^\\s<>\"'`()\\[\\]{}|\\\\]+")
	pages = regexp.MustCompile(`^(` + repoName + `)(?:/(?:issues|pulls)/([0-9]{1,9})|/runs/([0-9]{1,9})|/commit/([0-9a-f]{7,40}))?/?$`)
)

// FromURL returns what a URL of the web UI at site refers to: a repository, or
// an issue, pull request, pipeline run or commit in one. URLs that say more,
// such as the line of a file, aren't references.
func FromURL(site, link string) (Ref, bool) {
	s, err := url.Parse(site)
	if err != nil || s.Host == "" {
		return Ref{}, false
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || !strings.EqualFold(u.Host, s.Host) ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return Ref{}, false
	}
	p, ok := strings.CutPrefix(u.Path, strings.TrimRight(s.Path, "/")+"/")
	m := pages.FindStringSubmatch(p)
	if !ok || m == nil {
		return Ref{}, false
	}
	r := Ref{Repo: strings.TrimSuffix(m[1], ".git"), Commit: m[4]}
	r.Number, _ = strconv.ParseInt(m[2], 10, 64)
	r.Run, _ = strconv.ParseInt(m[3], 10, 64)
	if m[2] != "" && r.Number == 0 || m[3] != "" && r.Run == 0 || strings.HasSuffix(r.Repo, "/") {
		return Ref{}, false
	}
	return r, true
}

// findURLs returns where all URLs in a text are, and which are references.
func findURLs(text, site string) (all [][]int, found []Match) {
	if !strings.Contains(text, "://") {
		return nil, nil
	}
	for _, at := range links.FindAllStringIndex(text, -1) {
		// what ends a sentence, or Markdown around it
		u := strings.TrimRight(text[at[0]:at[1]], ".,;:!?*_~")
		at[1] = at[0] + len(u)
		all = append(all, at)
		if r, ok := FromURL(site, u); ok {
			found = append(found, Match{Ref: r, Start: at[0], End: at[1], URL: true})
		}
	}
	return all, found
}
