package ci

import (
	"strings"
	"testing"
	"time"
)

func TestMatchGlobRecursive(t *testing.T) {
	t.Parallel()

	cases := []struct {
		pat, path string
		want      bool
	}{
		{"dist/**", "dist/app", true},
		{"dist/**", "dist/sub/deep/app.bin", true},
		{"dist/**", "other/app", false},
		{"**/*.debug", "app.debug", true},
		{"**/*.debug", "a/b/c.debug", true},
		{"**/*.debug", "a/b/c.bin", false},
		{"pkg/**/go.sum", "pkg/go.sum", true},
		{"pkg/**/go.sum", "pkg/a/b/go.sum", true},
		{"pkg/*/go.sum", "pkg/a/b/go.sum", false},
		{"bin/*.test", "bin/foo.test", true},
	}
	for _, tc := range cases {
		if got := MatchGlob(tc.pat, tc.path); got != tc.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tc.pat, tc.path, got, tc.want)
		}
	}
}

func TestParseExpireIn(t *testing.T) {
	t.Parallel()

	d, never, err := ParseExpireIn("never")
	if err != nil || !never || d != 0 {
		t.Fatalf("never: d=%v never=%v err=%v", d, never, err)
	}
	for s, want := range map[string]time.Duration{
		"30m":     30 * time.Minute,
		"12h":     12 * time.Hour,
		"7d":      7 * 24 * time.Hour,
		"2w":      14 * 24 * time.Hour,
		"14 days": 14 * 24 * time.Hour,
	} {
		got, never, err := ParseExpireIn(s)
		if err != nil || never || got != want {
			t.Errorf("ParseExpireIn(%q) = %v, %v, %v; want %v", s, got, never, err, want)
		}
	}
	for _, bad := range []string{"0d", "-5d", "10s", "99999d", "bogus"} {
		if _, _, err := ParseExpireIn(bad); err == nil {
			t.Errorf("ParseExpireIn(%q) expected error", bad)
		}
	}
}

func TestStructuredArtifactsAndMultiCacheAndDownloads(t *testing.T) {
	t.Parallel()

	yml := `
version: 1
defaults:
  auto_artifacts: true
  artifacts:
    name: default-out
    paths: [out/**]
    when: on_success
    expire_in: 7d
jobs:
  build:
    image: golang:1.26
    matrix:
      arch: [amd64, arm64]
    steps:
      - go build ./...
    artifacts:
      - name: bin-${{ matrix.arch }}
        paths: ["dist/**"]
        exclude: ["**/*.debug"]
        when: on_success
        expire_in: 30d
        compression: zstd
      - name: logs-${{ matrix.arch }}
        paths: ["logs/**"]
        when: on_failure
        expire_in: 3d
    cache:
      - key: gomod-${{ matrix.arch }}
        files: ["**/go.sum"]
        fallback_keys: ["gomod-${{ matrix.arch }}-"]
        paths: [".cache/gomod"]
        policy: pull-push
        when: on_success
        expire_in: 14d
        compression: zstd
      - key: gobuild-${{ matrix.arch }}
        paths: [".cache/gobuild"]
        policy: pull
        when: always
  package:
    image: alpine:3.20
    needs:
      - job: build
        artifacts: true
        path: dist-in
    download:
      - project: acme/shared-libs
        ref: main
        pipeline: release
        job: compile
        artifacts: [lib.tar.zst]
        path: vendor-libs
        optional: true
    steps:
      - ls -la
`
	p, err := Parse([]byte(yml))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	specs := p.Expand("ci")
	if len(specs) != 3 {
		t.Fatalf("expected 3 expanded jobs, got %d", len(specs))
	}
	var buildAMD, pkg JobSpec
	for _, s := range specs {
		if s.Key == "build" && s.Matrix["arch"] == "amd64" {
			buildAMD = s
		}
		if s.Key == "package" {
			pkg = s
		}
	}
	if len(buildAMD.ArtifactSpecs) != 2 {
		t.Fatalf("expected 2 artifact specs, got %+v", buildAMD.ArtifactSpecs)
	}
	if buildAMD.ArtifactSpecs[0].Name != "bin-amd64" || buildAMD.ArtifactSpecs[0].Compression != "zstd" || buildAMD.ArtifactSpecs[0].When != "on_success" {
		t.Fatalf("unexpected spec[0]: %+v", buildAMD.ArtifactSpecs[0])
	}
	if buildAMD.ArtifactSpecs[1].Name != "logs-amd64" || !buildAMD.ArtifactSpecs[1].ShouldUpload("failure") || buildAMD.ArtifactSpecs[1].ShouldUpload("success") {
		t.Fatalf("unexpected spec[1]: %+v", buildAMD.ArtifactSpecs[1])
	}
	allCaches := buildAMD.AllCaches()
	if len(allCaches) != 2 {
		t.Fatalf("expected 2 caches, got %+v", allCaches)
	}
	if allCaches[0].Key != "gomod-amd64" || len(allCaches[0].RestoreKeys) != 1 || allCaches[0].RestoreKeys[0] != "gomod-amd64-" || allCaches[0].Policy != "pull-push" {
		t.Fatalf("unexpected cache[0]: %+v", allCaches[0])
	}
	if allCaches[1].Policy != "pull" || allCaches[1].AllowsPush() || !allCaches[1].AllowsPull() {
		t.Fatalf("unexpected cache[1]: %+v", allCaches[1])
	}
	if len(pkg.Downloads) != 2 {
		t.Fatalf("expected 2 downloads on package (cross-project + needs artifact), got %+v", pkg.Downloads)
	}
	if !pkg.Downloads[0].IsCrossPipeline() || pkg.Downloads[0].Project != "acme/shared-libs" || pkg.Downloads[0].Ref != "main" {
		t.Fatalf("unexpected cross-project download: %+v", pkg.Downloads[0])
	}
	if pkg.Downloads[1].Job != "build" || pkg.Downloads[1].Path != "dist-in" {
		t.Fatalf("unexpected needs artifact download: %+v", pkg.Downloads[1])
	}
}

func TestStructuredArtifactValidationErrors(t *testing.T) {
	t.Parallel()

	badCases := map[string]string{
		"bad when": `
jobs:
  a:
    image: alpine
    steps: ["true"]
    artifacts:
      name: out
      paths: [dist]
      when: bogus
`,
		"bad compression": `
jobs:
  a:
    image: alpine
    steps: ["true"]
    artifacts:
      name: out
      paths: [dist]
      compression: rar
`,
		"traversal path": `
jobs:
  a:
    image: alpine
    steps: ["true"]
    artifacts:
      name: out
      paths: ["../secret"]
`,
		"bad cache policy": `
jobs:
  a:
    image: alpine
    steps: ["true"]
    cache:
      key: k
      paths: [.cache]
      policy: bogus
`,
		"bad cross project": `
jobs:
  a:
    image: alpine
    steps: ["true"]
    download:
      - project: not-owner-repo
        job: build
`,
		"unknown key in artifact object": `
jobs:
  a:
    image: alpine
    steps: ["true"]
    artifacts:
      name: out
      paths: [dist]
      bogus_key: 1
`,
	}
	for name, yml := range badCases {
		if _, err := Parse([]byte(yml)); err == nil {
			t.Errorf("%s: expected validation error, got nil", name)
		} else if name == "unknown key in artifact object" && !strings.Contains(err.Error(), "bogus_key") {
			t.Errorf("%s: expected unknown key error, got %v", name, err)
		}
	}
}
