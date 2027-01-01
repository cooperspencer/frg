package tui

import (
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/refs"
)

// TestMarkdownRefs: references that lead somewhere look different, and the
// text stays the same.
func TestMarkdownRefs(t *testing.T) {
	st := NewStyles(colorprofile.TrueColor, true)
	with := st.withRefs(textRefs{targets: map[refs.Ref]forge.RefTarget{{Number: 12}: {}, {Run: 34}: {}}})
	for src, marked := range map[string]bool{
		"see #12 please":    true,
		"**run #34** is ok": true,
		"see #13 please":    false,
		"see `#12` please":  false,
	} {
		plain, got := st.Markdown(src, 60), with.Markdown(src, 60)
		if ansi.Strip(plain) != ansi.Strip(got) {
			t.Errorf("%q became %q", src, ansi.Strip(got))
		}
		if (plain != got) != marked {
			t.Errorf("%q: highlighted %v, want %v", src, plain != got, marked)
		}
	}
}

// TestMarkdownURLs: URLs of this forge that lead somewhere become short.
func TestMarkdownURLs(t *testing.T) {
	const at = "https://git.example.com"
	st := NewStyles(colorprofile.TrueColor, true).withRefs(textRefs{at, map[refs.Ref]forge.RefTarget{
		{Repo: "acme/my_api"}: {Text: "acme/my_api"}, {Repo: "o/r", Number: 12}: {Text: "#12"}}})
	for src, want := range map[string]string{
		"see " + at + "/acme/my_api.":         "see acme/my_api.",
		"**" + at + "/o/r/issues/12** & #1":   "#12 & #1",
		"<" + at + "/o/r/pulls/12>":           "#12",
		"`" + at + "/acme/my_api`":            at + "/acme/my_api",
		at + "/acme/gone":                     at + "/acme/gone",
		"[x](" + at + "/acme/my_api)":         "x (" + at + "/acme/my_api)",
		"https://example.com/acme/my_api now": "https://example.com/acme/my_api now",
	} {
		if got := ansi.Strip(st.Markdown(src, 80)); got != want {
			t.Errorf("%q: got %q, want %q", src, got, want)
		}
	}
}
