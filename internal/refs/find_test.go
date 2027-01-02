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
		"#1 by @bob, 1a2b3c4":     {{Number: 1}, {User: "bob"}, {Commit: "1a2b3c4"}},
		"@1a2b3c4":                {{User: "1a2b3c4"}},
		"acme@1a2b3c4":            nil,
		"1A2B3C4":                 nil,
		"x1a2b3c4":                nil,
		"/o/r/commit/1a2b3c4":     nil,
	} {
		var got []Ref
		for _, m := range Find(src, "") {
			got = append(got, m.Ref)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %+v, want %+v", src, got, want)
		}
	}
	got := Replace("a #1, run #2.", "", func(m Match) string { return "<" + "ref" + ">" }, strings.ToUpper)
	if got != "A <ref>, <ref>." {
		t.Error(got)
	}
}

func TestFromURL(t *testing.T) {
	sha := strings.Repeat("1a2b3c4d", 5)
	for link, want := range map[string]Ref{
		"https://git.example.com/acme/api":                {Repo: "acme/api"},
		"http://GIT.example.com/acme/api/":                {Repo: "acme/api"},
		"https://git.example.com/acme/api.git":            {Repo: "acme/api"},
		"https://git.example.com/acme/api/issues/12":      {Repo: "acme/api", Number: 12},
		"https://git.example.com/acme/api/pulls/12":       {Repo: "acme/api", Number: 12},
		"https://git.example.com/acme/api/runs/34":        {Repo: "acme/api", Run: 34},
		"https://git.example.com/acme/api/commit/" + sha:  {Repo: "acme/api", Commit: sha},
		"https://git.example.com/acme/api/commit/1a2b3c4": {Repo: "acme/api", Commit: "1a2b3c4"},
		// more than a reference says
		"https://git.example.com/acme/api/issues":             {},
		"https://git.example.com/acme/api/pulls/12/files":     {},
		"https://git.example.com/acme/api/runs/34?job=5":      {},
		"https://git.example.com/acme/api/blob/main/a.go#L12": {},
		"https://git.example.com/acme/api#readme":             {},
		// something else, or somewhere else
		"https://git.example.com/acme":              {},
		"https://git.example.com/-/inbox":           {},
		"https://git.example.com/acme/api/issues/0": {},
		"https://git.example.com.evil.org/acme/api": {},
		"https://git.example.com@evil.org/acme/api": {},
		"https://user@git.example.com/acme/api":     {},
		"https://git.example.com:8443/acme/api":     {},
		"ssh://git.example.com/acme/api":            {},
		"javascript://git.example.com/acme/api":     {},
		"https://git.example.com/../acme/api":       {},
		"/acme/api":                                 {},
	} {
		if got, ok := FromURL("https://git.example.com", link); got != want || ok != (want != Ref{}) {
			t.Errorf("%s: %+v %v, want %+v", link, got, ok, want)
		}
	}
	if got, ok := FromURL("https://example.com/git/", "https://example.com/git/acme/api"); !ok || got.Repo != "acme/api" {
		t.Errorf("a site below a path: %+v", got)
	}
	for _, site := range []string{"", "git.example.com", "://"} {
		if _, ok := FromURL(site, "https:///acme/api"); ok {
			t.Errorf("site %q has pages", site)
		}
	}
}

func TestFindURLs(t *testing.T) {
	const at = "https://git.example.com"
	text := "#1 (" + at + "/a/b), " + at + "/a/b/issues/2. https://e.org/?x,1a2b3c4 run #3 x" + at + "/a/b"
	var got []string
	for _, m := range Find(text, at) {
		s := text[m.Start:m.End]
		if m.URL != strings.HasPrefix(s, at) {
			t.Errorf("%s: URL is %v", s, m.URL)
		}
		got = append(got, s)
	}
	if want := []string{"#1", at + "/a/b", at + "/a/b/issues/2", "run #3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}
