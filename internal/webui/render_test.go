package webui

import (
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/gitx"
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
		"see #12.":              `see <a href="/o/r/issues/12">#12</a>.`,
		"`#12` it&#39;s a#12":   `<code>#12</code> it&#39;s a#12`,
		"| a |\n|---|\n| b |":   "<td>b</td>",
	} {
		if got := string(markdown(mdDocs, src, links, "o/r")); !strings.Contains(got, want) {
			t.Errorf("%s:\n got %s\nwant %s", src, got, want)
		}
	}
	for _, src := range []string{"<script>x</script>", `<a href="javascript:x">y</a>`, `<img src=x onerror=y>`, `<p style="position:fixed">x</p>`,
		`<span class="top">x</span>`, "<iframe src=x></iframe>", `<form action="/x"><button>y</button></form>`} {
		got := string(markdown(mdDocs, src, links, "o/r"))
		for _, bad := range []string{"<script", "javascript", "onerror", "style=", `class="top"`, "<iframe", "<form", "<button"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s: %q survived: %s", src, bad, got)
			}
		}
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
