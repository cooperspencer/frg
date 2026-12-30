package ci

import (
	"slices"
	"strings"
	"testing"
)

func TestCacheParseAndExpand(t *testing.T) {
	t.Parallel()

	yml := `name: ci
jobs:
  build:
    image: golang:1.26
    matrix:
      go: ["1.25", "1.26"]
    cache:
      key: go-${{ matrix.go }}
      files: [go.sum, "sub/*.sum"]
      restore_keys:
        - go-${{ matrix.go }}-
        - go-
      paths:
        - .gomodcache-${{ matrix.go }}
        - build/deps
    steps: [go test ./...]
`
	p, err := Parse([]byte(yml))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(p.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", p.Warnings)
	}
	jobs := p.Expand(p.Name)
	if len(jobs) != 2 {
		t.Fatalf("expanded %d jobs, want 2", len(jobs))
	}
	if jobs[0].Cache == nil || jobs[0].Cache.Key != "go-1.25" {
		t.Fatalf("job 0 cache = %+v", jobs[0].Cache)
	}
	if !slices.Equal(jobs[0].Cache.RestoreKeys, StringList{"go-1.25-", "go-"}) {
		t.Errorf("restore_keys = %v", jobs[0].Cache.RestoreKeys)
	}
	if !slices.Equal(jobs[0].Cache.Paths, StringList{".gomodcache-1.25", "build/deps"}) {
		t.Errorf("paths = %v", jobs[0].Cache.Paths)
	}
	if !slices.Equal(jobs[1].Cache.Paths, StringList{".gomodcache-1.26", "build/deps"}) {
		t.Errorf("job 1 paths = %v", jobs[1].Cache.Paths)
	}
	if missing := jobs[0].Missing(nil); !slices.Equal(missing, []string{FeatureCache}) {
		t.Errorf("Missing(nil) = %v, want [cache]", missing)
	}
	if missing := jobs[0].Missing(RunnerFeatures); len(missing) != 0 {
		t.Errorf("Missing(RunnerFeatures) = %v, want empty", missing)
	}
}

func TestCacheValidation(t *testing.T) {
	t.Parallel()

	job := func(cache string) string {
		return "jobs:\n  a:\n    image: alpine:3\n    steps: [true]\n    cache:\n" + cache
	}
	cases := map[string]struct {
		yaml string
		want string
	}{
		"empty key": {
			yaml: job("      key: \"   \"\n      paths: [deps]\n"),
			want: "cache key",
		},
		"key too long": {
			yaml: job("      key: " + strings.Repeat("a", MaxCacheKey+1) + "\n      paths: [deps]\n"),
			want: "cache key",
		},
		"key newline": {
			yaml: job("      key: \"a\\nb\"\n      paths: [deps]\n"),
			want: "cache key",
		},
		"too many restore keys": {
			yaml: job("      key: k\n      restore_keys: [a,b,c,d,e,f,g,h,i]\n      paths: [deps]\n"),
			want: "at most 8 restore_keys",
		},
		"empty restore key": {
			yaml: job("      key: k\n      restore_keys: [\"\"]\n      paths: [deps]\n"),
			want: "restore_key",
		},
		"missing paths": {
			yaml: job("      key: k\n"),
			want: "1 to 16 paths",
		},
		"too many paths": {
			yaml: job("      key: k\n      paths: [a,b,c,d,e,f,g,h,i,j,k,l,m,n,o,p,q]\n"),
			want: "1 to 16 paths",
		},
		"absolute path": {
			yaml: job("      key: k\n      paths: [/etc/passwd]\n"),
			want: "invalid cache path",
		},
		"parent traversal": {
			yaml: job("      key: k\n      paths: [../outside]\n"),
			want: "invalid cache path",
		},
		"nested parent traversal": {
			yaml: job("      key: k\n      paths: [a/../../outside]\n"),
			want: "invalid cache path",
		},
		"dot path": {
			yaml: job("      key: k\n      paths: [\".\"]\n"),
			want: "invalid cache path",
		},
		"git dir": {
			yaml: job("      key: k\n      paths: [.git]\n"),
			want: "invalid cache path",
		},
		"git hooks": {
			yaml: job("      key: k\n      paths: [.git/hooks]\n"),
			want: "invalid cache path",
		},
		"glob in path": {
			yaml: job("      key: k\n      paths: [deps/*]\n"),
			want: "invalid cache path",
		},
		"backslash in path": {
			yaml: job("      key: k\n      paths: [a\\\\b]\n"),
			want: "invalid cache path",
		},
		"internal staging prefix": {
			yaml: job("      key: k\n      paths: [.frg-cache-1]\n"),
			want: "invalid cache path",
		},
		"overlapping paths": {
			yaml: job("      key: k\n      paths: [build, build/deps]\n"),
			want: "overlapping cache paths",
		},
		"duplicate paths": {
			yaml: job("      key: k\n      paths: [deps, ./deps]\n"),
			want: "overlapping cache paths",
		},
		"files traversal": {
			yaml: job("      key: k\n      files: [../go.sum]\n      paths: [deps]\n"),
			want: "invalid cache files pattern",
		},
		"files bad glob": {
			yaml: job("      key: k\n      files: [\"[bad\"]\n      paths: [deps]\n"),
			want: "invalid cache files pattern",
		},
		"matrix expands to traversal": {
			yaml: "jobs:\n  a:\n    image: alpine:3\n    matrix:\n      dir: [ok, ../escape]\n    cache:\n      key: k\n      paths: [\"${{ matrix.dir }}\"]\n    steps: [true]\n",
			want: "invalid cache path",
		},
		"matrix expands to overlap": {
			yaml: "jobs:\n  a:\n    image: alpine:3\n    matrix:\n      dir: [deps]\n    cache:\n      key: k\n      paths: [deps, \"${{ matrix.dir }}/sub\"]\n    steps: [true]\n",
			want: "overlapping cache paths",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestCacheStrictValidation(t *testing.T) {
	t.Parallel()

	yml := `jobs:
  a:
    image: alpine:3
    matrix: {v: ["1"]}
    cache:
      key: k-${{ matrix.missing }}
      paths: [deps]
      bogus: true
    steps: [true]
`
	_, err := Parse([]byte(yml))
	if err == nil {
		t.Fatal("expected Parse error for invalid cache key and matrix ref")
	}
	got := err.Error()
	for _, want := range []string{`line 8: unknown key "bogus" in jobs.a.cache`, `line 6: job "a": there is no matrix value "missing"`} {
		if !strings.Contains(got, want) {
			t.Errorf("error %q missing %q", got, want)
		}
	}
}

func TestValidCacheScope(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{"0123456789abcdef:protected", "abc:unprotected", "abc:fork-42"} {
		if !ValidCacheScope(ok) {
			t.Errorf("ValidCacheScope(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "../x", "a/b", "a b", "a\nb", strings.Repeat("a", 129)} {
		if ValidCacheScope(bad) {
			t.Errorf("ValidCacheScope(%q) = true", bad)
		}
	}
}
