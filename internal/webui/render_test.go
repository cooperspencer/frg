package webui

import (
	"encoding/xml"
	"fmt"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/refs"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
)

func TestHighlightLines(t *testing.T) {
	got := highlightFile("a.go", "package a\n/* x\n<y> */\n")
	if len(got) != 3 {
		t.Fatalf("%d lines: %q", len(got), got)
	}
	for i, l := range got { // a comment over two lines is closed on each
		if strings.Count(string(l), "<span") != strings.Count(string(l), "</span>") {
			t.Errorf("line %d has open spans: %s", i+1, l)
		}
	}
	if want := `<span class="s-com">&lt;y&gt; */</span>`; string(got[2]) != want {
		t.Errorf("line 3 = %s, want %s", got[2], want)
	}
}

func TestDiffRows(t *testing.T) {
	d := renderDiff([]gitx.FileDiff{{NewPath: "x", Patch: "@@ -3,2 +3,2 @@ f\n ctx\n-old\n+new\n\\ No newline at end of file\n"}})
	var got []string
	for _, r := range d[0].Rows {
		got = append(got, r.Kind)
	}
	if strings.Join(got, " ") != "hunk ctx del add note" {
		t.Fatalf("rows: %v", got)
	}
	if r := d[0].Rows; r[1].Old != 3 || r[1].New != 3 || r[2].Old != 4 || r[2].New != 0 || r[3].New != 4 || r[3].Old != 0 {
		t.Errorf("line numbers: %+v", r)
	}
	big := renderDiff([]gitx.FileDiff{{NewPath: "x", Patch: "@@ -1 +1 @@\n" + strings.Repeat("+a\n", maxDiffFileLines+1)}})
	if !big[0].Skipped {
		t.Error("a huge diff should be left out")
	}
}

func TestMarkdownLinks(t *testing.T) {
	links := repoLinks("o/r", "feat/x", "docs")
	resolve := resolver{"https://git.example.com", func([]refs.Ref) map[refs.Ref]forge.RefTarget {
		return map[refs.Ref]forge.RefTarget{
			{Number: 12}:                  {Path: "/o/r/issues/12", Title: `a "b" <c>`},
			{Run: 34}:                     {Path: "/o/r/runs/34"},
			{Commit: "1a2b3c4"}:           {Path: "/o/r/commit/1a2b3c4d"},
			{Repo: "acme/api", Number: 3}: {Path: "/acme/api/pulls/3", Title: "<t>", Text: "acme/api#3"},
			{Repo: "acme/api"}:            {Path: "/acme/api", Text: "acme/api"},
		}
	}}
	for src, want := range map[string]string{
		"[a](b.md)":             `href="/o/r/blob/feat/x/docs/b.md"`,
		"[a](../b.md#sec)":      `href="/o/r/blob/feat/x/b.md#sec"`,
		"[a](/LICENSE)":         `href="/o/r/blob/feat/x/LICENSE"`,
		"[a](../../../../etc)":  `href="/o/r/blob/feat/x/etc"`,
		"[a](sub/)":             `href="/o/r/tree/feat/x/docs/sub"`,
		"[a](#sec)":             `href="#sec"`,
		"[a](https://e.org/x)":  `href="https://e.org/x"`,
		"![a](i.png)":           `src="/o/r/raw/feat/x/docs/i.png"`,
		`<img src="i.png">`:     `src="/o/r/raw/feat/x/docs/i.png"`,
		"- [x] done":            `type="checkbox"`,
		"```go\npackage a\n```": `<span class="s-kw">package</span>`,
		"<details>x</details>":  "<details>",
		"see #12.":              `see <a href="/o/r/issues/12" title="a &#34;b&#34; &lt;c&gt;">#12</a>.`,
		"`#12` it&#39;s a#12":   `<code>#12</code> it&#39;s a#12`,
		"#13 & **run #34**":     `<p>#13 &amp; <strong><a href="/o/r/runs/34">run #34</a></strong></p>`,
		"1a2b3c4, 1a2b3c5":      `<a href="/o/r/commit/1a2b3c4d">1a2b3c4</a>, 1a2b3c5`,
		"acme/api#3":            `<a href="/acme/api/pulls/3" title="&lt;t&gt;">acme/api#3</a>`,
		// URLs of this forge become short, if they show as they are
		"see https://git.example.com/acme/api.":                     `<p>see <a href="/acme/api">acme/api</a>.</p>`,
		"**<https://git.example.com/acme/api/issues/3>**, b":        `<strong><a href="/acme/api/pulls/3" title="&lt;t&gt;">acme/api#3</a></strong>, b`,
		"[my api](https://git.example.com/acme/api)":                `<a href="https://git.example.com/acme/api" rel="nofollow">my api</a>`,
		"`https://git.example.com/acme/api`":                        `<code>https://git.example.com/acme/api</code>`,
		"https://git.example.com/acme/gone":                         `>https://git.example.com/acme/gone</a>`,
		"https://git.example.com/acme/api/pulls/3/files":            `>https://git.example.com/acme/api/pulls/3/files</a>`,
		"https://example.com/acme/api":                              `>https://example.com/acme/api</a>`,
		"https://git.example.com/acme/api and https://e.org/a#12 b": `<a href="/acme/api">acme/api</a> and <a href="https://e.org/a#12" rel="nofollow">https://e.org/a#12</a> b`,
		"[#12](https://e.org)":                                      `<a href="https://e.org" rel="nofollow">#12</a>`,
		"| a |\n|---|\n| b |":                                       "<td>b</td>",
	} {
		if got := string(markdown(mdDocs, src, links, resolve)); !strings.Contains(got, want) {
			t.Errorf("%s:\n got %s\nwant %s", src, got, want)
		}
	}
	for _, src := range []string{"<script>x</script>", `<a href="javascript:x">y</a>`, `<img src=x onerror=y>`, `<p style="position:fixed">x</p>`,
		`<span class="top">x</span>`, "<iframe src=x></iframe>", `<form action="/x"><button>y</button></form>`} {
		got := string(markdown(mdDocs, src, links, resolve))
		for _, bad := range []string{"<script", "javascript", "onerror", "style=", `class="top"`, "<iframe", "<form", "<button"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s: %q survived: %s", src, bad, got)
			}
		}
	}
}

// TestPlainText: what isn't Markdown, such as a commit message.
func TestPlainText(t *testing.T) {
	r := resolver{"https://git.example.com", func(rs []refs.Ref) map[refs.Ref]forge.RefTarget {
		return map[refs.Ref]forge.RefTarget{{Repo: "acme/api", Run: 3}: {Path: "/acme/api/runs/3", Text: "acme/api run #3"}}
	}}
	got := string(plainText("<b> https://git.example.com/acme/api/runs/3, https://git.example.com/acme/x", r))
	if want := `&lt;b&gt; <a href="/acme/api/runs/3">acme/api run #3</a>, https://git.example.com/acme/x`; got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}

func TestANSI(t *testing.T) {
	for in, want := range map[string]string{
		"\x1b[31mred\x1b[0m <b>":          `<span class="a-1">red</span> &lt;b&gt;`,
		"\x1b[1;32mok\x1b[m.":             `<span class="a-2 a-b">ok</span>.`,
		"10%\r50%\r100%\r\nnext":          "100%\nnext",
		"\x1b[38;5;196mx\x1b[0m":          "x",
		"\x1b]0;title\x07a\x1b[2Kb\x1b[3": "ab",
	} {
		if got := string(ansiHTML([]byte(in))); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
}

func TestThemeCSS(t *testing.T) {
	css := tui.ThemeCSS()
	for _, n := range tui.ThemeNames() {
		if !strings.Contains(css, `[data-theme="`+n+`"]{`) {
			t.Errorf("no CSS for theme %s", n)
		}
	}
	if strings.Contains(css, "transparent") {
		t.Error("a theme colour is missing")
	}
}

// TestLogo: the logo is inline in the page, where it takes the theme's colours,
// and the favicon has them built in, for every theme.
func TestLogo(t *testing.T) {
	u := New(&forge.Forge{Cfg: &config.Config{Name: "frg"}})
	for _, theme := range tui.Themes {
		w := httptest.NewRecorder()
		if err := u.render(w, 200, "error", errorPage{page: page{Site: "frg", Theme: theme.Name, Ver: u.ver}}); err != nil {
			t.Fatal(err)
		}
		body, href := w.Body.String(), "/-/assets/icon-"+theme.Name+".svg?v="+u.ver
		if !strings.Contains(body, `<link rel="icon" href="`+href+`"`) || !strings.Contains(body, `fill="var(--accent,#FA570B)"`) {
			t.Fatalf("%s: no logo or favicon in the page: %s", theme.Name, body)
		}
		w = httptest.NewRecorder()
		u.ServeHTTP(w, httptest.NewRequest("GET", href, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), theme.LogoCSS()) {
			t.Errorf("%s: favicon: %d %s", theme.Name, w.Code, w.Body)
		}
		if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "style-src 'unsafe-inline'") || strings.Contains(csp, "script-src") {
			t.Errorf("%s: favicon policy %q", theme.Name, csp)
		}
		if err := xml.Unmarshal(w.Body.Bytes(), new(struct{})); err != nil {
			t.Errorf("%s: favicon: %v", theme.Name, err)
		}
	}
	if css := tui.DefaultTheme.LogoCSS(); !strings.Contains(css, "prefers-color-scheme:dark") {
		t.Errorf("the default favicon doesn't follow the browser: %s", css)
	}
}

// TestReadmeLogo: the README shows the logo in the colours of the default
// theme. FRG_UPDATE_LOGO=1 writes the file again after either has changed.
func TestReadmeLogo(t *testing.T) {
	const file = "../../docs/images/logo.svg"
	// without support for the style, it has the theme's light colours
	light := regexp.MustCompile(`--accent:(#\w+);--bar:(#\w+)`).FindStringSubmatch(tui.DefaultTheme.LogoCSS())
	want := strings.NewReplacer("#FA570B", light[1], "#202630", light[2], `class="logo"`, `width="96" height="96"`).
		Replace(string(favicon(mustRead("assets/logo.svg"), tui.DefaultTheme)))
	if os.Getenv("FRG_UPDATE_LOGO") != "" {
		if err := os.WriteFile(file, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s isn't the logo of the default theme: run this test with FRG_UPDATE_LOGO=1", file)
	}
}

func TestPaginate(t *testing.T) {
	req := func(target string) (int, int, pager) {
		return paginate(httptest.NewRequest("GET", target, nil), 250, 25)
	}

	// empty and single-page lists produce no pager controls
	if f, to, pg := paginate(httptest.NewRequest("GET", "/", nil), 0, 25); f != 0 || to != 0 || pg.Prev != "" || pg.Next != "" || len(pg.Items) != 0 {
		t.Fatalf("empty = (%d,%d,%+v)", f, to, pg)
	}
	if f, to, pg := paginate(httptest.NewRequest("GET", "/", nil), 25, 25); f != 0 || to != 25 || pg.Prev != "" || pg.Next != "" || len(pg.Items) != 0 {
		t.Fatalf("single page = (%d,%d,%+v)", f, to, pg)
	}

	formatItems := func(items []pageItem) string {
		var parts []string
		for _, it := range items {
			switch {
			case it.Num == 0:
				parts = append(parts, "...")
			case it.Href == "":
				parts = append(parts, fmt.Sprintf("[%d]", it.Num))
			default:
				parts = append(parts, fmt.Sprintf("%d", it.Num))
			}
		}
		return strings.Join(parts, " ")
	}

	// 10 pages of 25
	for _, tc := range []struct {
		url        string
		from, to   int
		prev, next string
		items      string
	}{
		{"/", 0, 25, "", "?page=2", "[1] 2 3 4 ... 10"},
		{"/?page=3", 50, 75, "?page=2", "?page=4", "1 2 [3] 4 ... 10"},
		{"/?page=4", 75, 100, "?page=3", "?page=5", "1 2 3 [4] 5 ... 10"},
		{"/?page=5", 100, 125, "?page=4", "?page=6", "1 ... 4 [5] 6 ... 10"},
		{"/?page=7", 150, 175, "?page=6", "?page=8", "1 ... 6 [7] 8 9 10"},
		{"/?page=10", 225, 250, "?page=9", "", "1 ... 7 8 9 [10]"},
		{"/?page=99&q=go", 225, 250, "?page=9&q=go", "", "1 ... 7 8 9 [10]"},
	} {
		from, to, pg := req(tc.url)
		if from != tc.from || to != tc.to || pg.Prev != tc.prev || pg.Next != tc.next {
			t.Errorf("%s: got (%d,%d, prev=%q, next=%q), want (%d,%d, prev=%q, next=%q)",
				tc.url, from, to, pg.Prev, pg.Next, tc.from, tc.to, tc.prev, tc.next)
		}
		if got := formatItems(pg.Items); got != tc.items {
			t.Errorf("%s: items = %q, want %q", tc.url, got, tc.items)
		}
	}
}

func TestFilterRepos(t *testing.T) {
	rs := []*store.Repo{
		{Owner: "alice", Name: "nib", Description: "Fedora RPM tool"},
		{Owner: "alice", Name: "frg", Description: "Lightweight git forge"},
		{Owner: "bob", Name: "notes", Description: "Personal wiki"},
	}
	if got := filterRepos(rs, "  "); len(got) != 3 {
		t.Fatalf("blank query returned %d repos, want 3", len(got))
	}
	if got := filterRepos(rs, "ALICE rpm"); len(got) != 1 || got[0].Name != "nib" {
		t.Fatalf("multi-word query returned %v, want [alice/nib]", got)
	}
	if got := filterRepos(rs, "bob wiki"); len(got) != 1 || got[0].Name != "notes" {
		t.Fatalf("owner+desc query returned %v, want [bob/notes]", got)
	}
	if got := filterRepos(rs, "missing"); len(got) != 0 {
		t.Fatalf("missing query returned %d repos, want 0", len(got))
	}
}

func TestByName(t *testing.T) {
	rs := []*store.Repo{
		{Owner: "bob", Name: "notes", Description: "about frg"},
		{Owner: "frg", Name: "site"},
		{Owner: "bob", Name: "my-frg"},
		{Owner: "bob", Name: "frg-docs"},
		{Owner: "alice", Name: "FRG"},
	}
	names := func() string {
		var out []string
		for _, rp := range rs {
			out = append(out, rp.FullName())
		}
		return strings.Join(out, " ")
	}
	was := names()
	if byName(rs, ""); names() != was {
		t.Errorf("without a query: %s, want the order kept", names())
	}
	byName(rs, "frg")
	if got, want := names(), "alice/FRG frg/site bob/frg-docs bob/my-frg bob/notes"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	byName(rs, "bob/my-frg")
	if rs[0].Name != "my-frg" {
		t.Errorf("a full name: %s is first", rs[0].FullName())
	}
}

func TestSummarizeRuns(t *testing.T) {
	if ci := summarizeRuns(nil); ci != nil {
		t.Errorf("no runs: %+v", ci)
	}
	for _, tt := range []struct{ runs, status, title string }{ // newest first
		{"test success", "success", "test: success"},
		{"test success,test failure", "success", "test: success"}, // run again
		{"test success,docs running", "running", "test: success, docs: running"},
		{"test running,docs failure", "failure", "test: running, docs: failure"},
		{"test success,docs queued,lint running", "running", "test: success, docs: queued, lint: running"},
		{"test skipped,docs success", "success", "test: skipped, docs: success"},
		{"test success,docs cancelled", "cancelled", "test: success, docs: cancelled"},
		{"test success,docs approval", "approval", "test: success, docs: approval"},
	} {
		var runs []*store.Run
		for _, s := range strings.Split(tt.runs, ",") {
			name, status, _ := strings.Cut(s, " ")
			runs = append(runs, &store.Run{Pipeline: name, Status: status})
		}
		if ci := summarizeRuns(runs); ci == nil || ci.Status != tt.status || ci.Title != tt.title {
			t.Errorf("%s: %+v", tt.runs, ci)
		}
	}
}

func TestShortVersion(t *testing.T) {
	for v, want := range map[string]string{
		"307e00ba502744aa0a6a54a2f966d288bbd75c41": "307e00ba",
		"v1.4.0":                   "v1.4.0",
		"v1.4.0-12-g307e00b-dirty": "v1.4.0-12-g307e00b-dirty",
		"dev":                      "dev",
	} {
		if got := shortVersion(v); got != want {
			t.Errorf("%s: %q, want %q", v, got, want)
		}
	}
}
