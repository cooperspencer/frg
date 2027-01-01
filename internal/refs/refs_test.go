package refs

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestClosing(t *testing.T) {
	for src, want := range map[string][]int64{
		"":                      nil,
		"see #12":               nil,
		"Closes #12":            {12},
		"closes: #12.":          {12},
		"This FIXES #1, thanks": {1},
		"close #1 closed #2 fix #3 fixed #4 resolve #5 resolves #6 resolved #7": {1, 2, 3, 4, 5, 6, 7},
		"Closes #4, #6, and #8":        {4, 6, 8},
		"Closes #4 and #6. See #9.":    {4, 6},
		"Fixes #4, see #5":             {4},
		"Fixes #4\n\n#5":               {4},
		"Fixes\n#4":                    {4},
		"Fixes #4, fixes #4":           {4},
		"- fixes #1\n- fixes #2":       {1, 2},
		"**Closes** #12":               {12},
		"Closes [#12](/o/r/issues/12)": {12},
		"(fixes #3)":                   {3},
		"Fixes\n\n#4":                  nil,
		"fixes#4":                      nil,
		"prefixes #4, hot-fix #5":      nil,
		"Fixes #4a":                    nil,
		"Fixes #0":                     nil,
		"Fixes other/repo#4":           nil,
		"`Fixes #4`":                   nil,
		"Fixes `#4`":                   nil,
		"```\nFixes #4\n```":           nil,
		"    Fixes #4":                 nil,
		"> Fixes #4":                   nil,
		"~~Fixes #4~~":                 nil,
		"<!-- Fixes #4 -->":            nil,
		"a <!-- Fixes #4 --> b":        nil,
		"<!--\nFixes #4\n\nFixes #5\n-->\nFixes #6":   {6},
		"<!--\nFixes #4\n\nFixes #5\n-->\n\nFixes #6": {6},
	} {
		if got := Closing(src); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", src, got, want)
		}
	}
}

func TestClosingIsBounded(t *testing.T) {
	var b strings.Builder
	for n := 1; n <= 10*MaxClosing; n++ {
		fmt.Fprintf(&b, "fixes #%d\n", n)
	}
	if got := Closing(b.String()); len(got) != MaxClosing {
		t.Errorf("%d issues", len(got))
	}
}
