package refs

import (
	"reflect"
	"strings"
	"testing"
)

func TestFind(t *testing.T) {
	sha := strings.Repeat("1a2b3c4d", 5)
	for src, want := range map[string][]Ref{
		"#12":                     {{Number: 12}},
		"see #12, #13 and (#14).": {{Number: 12}, {Number: 13}, {Number: 14}},
		"#1 #2,#3":                {{Number: 1}, {Number: 2}, {Number: 3}},
		"acme/api#12":             {{Repo: "acme/api", Number: 12}},
		"run #34":                 {{Run: 34}},
		"Pipeline #34 and #35":    {{Run: 34}, {Number: 35}},
		"rerun #34":               {{Number: 34}},
		"fixed in 1a2b3c4.":       {{Commit: "1a2b3c4"}},
		sha:                       {{Commit: sha}},
		"acme/api@1a2b3c4":        {{Repo: "acme/api", Commit: "1a2b3c4"}},
		"**#12**":                 {{Number: 12}},
		"it's a#12":               nil,
		"#12a":                    nil,
		"#0":                      nil,
		"a/b/c#12":                nil,
		"1a2b3c":                  nil,
		sha + "1":                 nil,
		"defaced":                 nil,
		"1A2B3C4":                 nil,
		"x1a2b3c4":                nil,
		"/o/r/commit/1a2b3c4":     nil,
	} {
		var got []Ref
		for _, m := range Find(src) {
			got = append(got, m.Ref)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %+v, want %+v", src, got, want)
		}
	}
	got := Replace("a #1, run #2.", func(m Match) string { return "<" + "ref" + ">" }, strings.ToUpper)
	if got != "A <ref>, <ref>." {
		t.Error(got)
	}
}
