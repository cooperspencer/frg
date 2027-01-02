package webui

import (
	"fmt"
	"hash/fnv"
	"html"
	"html/template"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

var funcs = template.FuncMap{
	"dict":     dict,
	"pipewarn": func() string { return ci.WarningNote },
	"digest":   func(d string) string { return shortSHA(strings.TrimPrefix(d, "sha256:")) },
	"expiry":   forge.ExpiryText,
	"wikigit":  func(u string) string { return strings.TrimSuffix(u, ".git") + ".wiki.git" },
	"interval": intervalText,
	"plural64": func(n int64, what string) string { return plural(int(n), what) },
	"event":    eventHTML,
	"join":     strings.Join,
	"has":      slices.Contains[[]string],
	"ago":      ago,
	"iso":      func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"date":     func(t time.Time) string { return t.UTC().Format("Jan 2, 2006 15:04 UTC") },
	"plural":   plural,
	"bytes":    byteSize,
	"sha":      shortSHA,
	"version":  shortVersion,
	"ref":      shortRef,
	"path":     escapePath,
	"hue":      hue,
	"initial":  initial,
	"clip":     clip,
	"took":     took,
	"secs": func(s any) string {
		if n, ok := s.(int64); ok {
			return forge.SecondsText(&n)
		}
		return forge.SecondsText(s.(*int64))
	},
	"terminal": store.IsTerminal,
	"add":      func(a, b int) int { return a + b },
	"pct": func(a, b int64) float64 {
		if b <= 0 {
			return 0
		}
		return 100 * float64(a) / float64(b)
	},
	"lower": strings.ToLower,
	"base":  func(p string) string { return p[strings.LastIndexByte(p, '/')+1:] },
}

// dict passes several values to a template: dict "Name" value ….
func dict(kv ...any) (map[string]any, error) {
	if len(kv)%2 != 0 {
		return nil, fmt.Errorf("dict needs pairs")
	}
	m := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict: %v is no name", kv[i])
		}
		m[k] = kv[i+1]
	}
	return m, nil
}

// intervalText spells out forge.FormatInterval.
func intervalText(s string) string {
	n, err := strconv.Atoi(s[:max(len(s)-1, 0)])
	unit := map[byte]string{'m': "minute", 'h': "hour", 'd': "day"}[s[max(len(s)-1, 0)]]
	switch {
	case err != nil || unit == "":
		return s
	case n == 1:
		return unit
	}
	return plural(n, unit)
}

var eventRef = regexp.MustCompile(`#([0-9]+)`)

// eventHTML is an event's summary with its issue, pull request or run linked.
func eventHTML(e store.Event) template.HTML {
	to := "issues"
	if e.Kind == "pipeline" {
		to = "runs"
	}
	// only the first number: titles may contain others
	m := eventRef.FindStringSubmatchIndex(e.Summary)
	if m == nil || e.Repo == "" {
		return template.HTML(html.EscapeString(e.Summary))
	}
	return template.HTML(html.EscapeString(e.Summary[:m[0]]) + `<a href="` + escapePath("/"+e.Repo+"/"+to+"/"+e.Summary[m[2]:m[3]]) + `">` +
		e.Summary[m[0]:m[1]] + `</a>` + html.EscapeString(e.Summary[m[1]:]))
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	if strings.HasSuffix(what, "ch") {
		what += "e"
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// pageLink is the current page's query with another page number, "" for none.
func pageLink(r *http.Request, n int) string {
	if n < 1 {
		return ""
	}
	q := r.URL.Query()
	q.Set("page", strconv.Itoa(n))
	return "?" + q.Encode()
}

func ago(t time.Time) string {
	if t.Unix() <= 0 {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute") + " ago"
	case d < 24*time.Hour:
		return plural(int(d.Hours()), "hour") + " ago"
	case d < 30*24*time.Hour:
		return plural(int(d.Hours()/24), "day") + " ago"
	case d < 365*24*time.Hour:
		return plural(int(d.Hours()/24/30), "month") + " ago"
	}
	return plural(int(d.Hours()/24/365), "year") + " ago"
}

// took is how long a run or job took so far, "" before it started.
func took(from, to time.Time) string {
	if from.Unix() <= 0 {
		return ""
	}
	if to.Unix() <= 0 {
		to = time.Now()
	}
	return to.Sub(from).Round(time.Second).String()
}

func byteSize(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

// hue gives a name (label, user) one of the theme's colours, always the same.
func hue(s string) string {
	if strings.EqualFold(s, "bug") {
		return "c-bug"
	}
	h := fnv.New32a()
	h.Write([]byte(strings.ToLower(s)))
	return fmt.Sprintf("c%d", h.Sum32()%6)
}

func initial(s string) string {
	r, _ := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return "?"
	}
	return strings.ToUpper(string(r))
}

// clip shortens s to at most n characters.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
