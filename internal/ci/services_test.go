package ci

import (
	"strings"
	"testing"
	"time"
)

func TestServices(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
jobs:
  test:
    image: golang:1
    matrix: {pg: ["16", "17"]}
    services:
      db:
        image: postgres:${{ matrix.pg }}
        env: {POSTGRES_PASSWORD: pw, V: "${{ matrix.pg }}"}
        ready: pg_isready -h 127.0.0.1
        ready_timeout: 30s
      cache: {image: redis:7}
    steps: ["true"]
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Warnings) > 0 {
		t.Errorf("warnings: %v", p.Warnings)
	}
	specs := p.Expand("ci")
	if len(specs) != 2 {
		t.Fatalf("%d jobs", len(specs))
	}
	s := specs[1].Services
	if len(s) != 2 || s[0].Name != "cache" || s[1].Name != "db" || s[1].Image != "postgres:17" || s[1].Env["V"] != "17" ||
		s[1].Ready != "pg_isready -h 127.0.0.1" || s[1].ReadyWithin() != 30*time.Second || s[0].ReadyWithin() != DefaultReadyTimeout {
		t.Errorf("services: %+v", s)
	}
	if m := specs[1].Missing(nil); len(m) != 1 || m[0] != FeatureServices {
		t.Errorf("missing %v", m)
	}
	if m := specs[1].Missing(RunnerFeatures); len(m) != 0 {
		t.Errorf("missing %v", m)
	}

	if _, err := Parse([]byte("jobs:\n  t:\n    image: a\n    services: {db: {image: b, bogus: x}}\n    steps: ['true']\n")); err == nil || !strings.Contains(err.Error(), `line 4: unknown key "bogus" in jobs.t.services.db`) {
		t.Errorf("expected unknown key error, got %v", err)
	}

	for yml, want := range map[string]string{
		"{DB: {image: b}}":                              "must be a host name",
		"{-db: {image: b}}":                             "must be a host name",
		"{db: }":                                        "is empty",
		"{db: {env: {A: b}}}":                           "image is missing",
		"{db: {image: -v}}":                             "image is missing or invalid",
		"{db: {image: b, env: {1A: b}}}":                "env",
		`{db: {image: b, env: {A: "x\ny"}}}`:            "one line",
		"{db: {image: b, ready_timeout: 5s}}":           "needs a ready command",
		"{db: {image: b, ready: x, ready_timeout: 1h}}": "between 1s and 30m",
		"{a: {image: b}, b: {image: b}, c: {image: b}, d: {image: b}, e: {image: b}, f: {image: b}, g: {image: b}, h: {image: b}, i: {image: b}}": "too many services",
	} {
		_, err := Parse([]byte("jobs:\n  t:\n    image: a\n    services: " + yml + "\n    steps: ['true']\n"))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", yml, err, want)
		}
	}
}
