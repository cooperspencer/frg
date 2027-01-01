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
	with := st.withRefs(map[refs.Ref]forge.RefTarget{{Number: 12}: {}, {Run: 34}: {}})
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
