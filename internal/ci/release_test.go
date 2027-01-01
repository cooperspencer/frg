package ci

import (
	"slices"
	"strings"
	"testing"
)

func TestReleaseKey(t *testing.T) {
	p, err := Parse([]byte(`
templates:
  publish: {image: a, release: true}
jobs:
  a: {extends: publish, steps: [x], packages: ["dist/*"]}
  b: {image: a, steps: [x]}
`))
	if err != nil {
		t.Fatal(err)
	}
	jobs := p.Expand("ci")
	a, b := jobs[0], jobs[1]
	if !a.Release || b.Release || !a.Deploys() || b.Deploys() {
		t.Errorf("release %v %v, deploys %v %v", a.Release, b.Release, a.Deploys(), b.Deploys())
	}
	if !slices.Contains(a.RequiredFeatures(), FeatureRelease) || len(b.RequiredFeatures()) != 0 {
		t.Errorf("features %v %v", a.RequiredFeatures(), b.RequiredFeatures())
	}
	if m := a.Missing([]string{FeatureCache}); !slices.Equal(m, []string{FeatureRelease}) || len(a.Missing(RunnerFeatures)) != 0 {
		t.Errorf("an old runner lacks %v", m)
	}
	for src, want := range map[string]string{
		"jobs: {a: {image: a, steps: [x], release: true, retry: {max: 1}}}": "cannot be automatically retried",
		"jobs: {a: {trigger: {include: .frg/child.yml}, release: true}}":    "trigger cannot be combined with release",
		"jobs: {a: {image: a, steps: [x], release: {files: [dist/app]}}}\n": "bool",
	} {
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", src, err, want)
		}
	}
}
