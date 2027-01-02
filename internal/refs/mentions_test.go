package refs

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestMentions(t *testing.T) {
	long := strings.Repeat("a", 64)
	for src, want := range map[string][]string{
		"@bob":                         {"bob"},
		"@bob, @carol and (@dave).":    {"bob", "carol", "dave"},
		"@bob @Bob\n@bob's":            {"bob"},
		"ask @a.b-c_d.":                {"a.b-c_d"},
		"cc:@bob/@carol":               {"bob"},
		"**@bob** and *@carol*":        {"bob", "carol"},
		"- @bob\n- @carol":             {"bob", "carol"},
		"# @bob\n\n| @carol | x |\n":   {"bob", "carol"},
		"@" + long:                     {long},
		"@" + long + "a":               nil,
		"bob@example.com":              nil,
		"@bob@example.com":             nil,
		"npm i @types/node":            nil,
		"`@bob` and\n\n```\n@bob\n```": nil,
		"> @bob said":                  nil,
		"~~@bob~~ <!-- @carol -->":     nil,
		`\@bob`:                        nil,
		"@ bob @-bob @":                nil,
		"no one":                       nil,
	} {
		if got := Mentions(src); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", src, got, want)
		}
	}
	var many strings.Builder
	for i := range 50 {
		fmt.Fprintf(&many, "@user%d ", i)
	}
	if n := len(Mentions(many.String())); n != MaxMentions {
		t.Errorf("%d people in one text, want %d", n, MaxMentions)
	}
}
