package ci

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

func TestParseAndExpand(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
name: ci
env: {A: "1"}
jobs:
  lint:
    image: golang:1.23
    steps: ["go vet ./..."]
  test:
    image: golang:${{ matrix.go }}
    needs: lint
    runs-on: [docker, linux]
    matrix:
      go: ["1.22", "1.23"]
      os: [a, b]
    env: {B: "${{ matrix.os }}"}
    steps:
      - name: test ${{ matrix.go }}
        run: go test ./...
`))
	if err != nil {
		t.Fatal(err)
	}
	specs := p.Expand("ci")
	if len(specs) != 5 {
		t.Fatalf("want 1+4 jobs, got %d", len(specs))
	}
	if specs[0].Key != "lint" {
		t.Errorf("declaration order not kept: %s", specs[0].Key)
	}
	s := specs[1]
	if s.Image != "golang:1.22" || s.Env["B"] != "a" || s.Env["A"] != "1" || s.Env["MATRIX_GO"] != "1.22" {
		t.Errorf("interpolation: %+v", s)
	}
	if s.Steps[0].Name != "test 1.22" || !strings.Contains(s.Name, "go=1.22") {
		t.Errorf("names: %q %q", s.Steps[0].Name, s.Name)
	}
	if len(s.Needs) != 1 || s.Needs[0] != "lint" || len(s.Labels) != 2 {
		t.Errorf("needs/labels: %+v", s)
	}
	if specs[0].Steps[0].Name != "go vet ./..." {
		t.Errorf("default step name %q", specs[0].Steps[0].Name)
	}
}

func TestValidation(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"no jobs":          `name: x`,
		"no image":         "jobs:\n  a:\n    steps: [x]",
		"no steps":         "jobs:\n  a:\n    image: x",
		"unknown dep":      "jobs:\n  a:\n    image: x\n    needs: b\n    steps: [x]",
		"cycle":            "jobs:\n  a:\n    image: x\n    needs: b\n    steps: [x]\n  b:\n    image: x\n    needs: a\n    steps: [x]",
		"bad timeout":      "jobs:\n  a:\n    image: x\n    timeout: soon\n    steps: [x]",
		"bad pipe env":     "env:\n  \"BAD=KEY\": \"1\"\njobs:\n  a:\n    image: x\n    steps: [x]",
		"bad job env":      "jobs:\n  a:\n    image: x\n    env:\n      \"1INVALID\": \"1\"\n    steps: [x]",
		"bad job env dash": "jobs:\n  a:\n    image: x\n    env:\n      \"-FLAG\": \"1\"\n    steps: [x]",
		"bad matrix key":   "jobs:\n  a:\n    image: x\n    matrix:\n      \"bad key\": [1]\n    steps: [x]",
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestTriggers(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
on:
  push:
    branches: [main, "release/*"]
    tags: ["v*"]
    paths: ["src/**"]
  pull_request:
    branches: [main]
jobs:
  a: {image: x, steps: [x]}
`))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		ev   Event
		want bool
	}{
		{Event{Kind: "push", Ref: "refs/heads/main"}, true},
		{Event{Kind: "push", Ref: "refs/heads/release/1.0"}, true},
		{Event{Kind: "push", Ref: "refs/heads/dev"}, false},
		{Event{Kind: "tag", Ref: "refs/tags/v1.2"}, true},
		{Event{Kind: "tag", Ref: "refs/tags/nightly"}, false},
		{Event{Kind: "push", Ref: "refs/heads/main", ChangedFiles: []string{"docs/x.md"}}, false},
		{Event{Kind: "push", Ref: "refs/heads/main", ChangedFiles: []string{"src/a/b.go"}}, true},
		{Event{Kind: "pull_request", Ref: "refs/pull/1/head", BaseBranch: "main"}, true},
		{Event{Kind: "pull_request", Ref: "refs/pull/1/head", BaseBranch: "dev"}, false},
		{Event{Kind: "manual", Ref: "refs/heads/main"}, false},
	}
	for _, c := range cases {
		if got := p.Matches(c.ev); got != c.want {
			t.Errorf("%+v: got %v want %v", c.ev, got, c.want)
		}
	}
	all, _ := Parse([]byte("jobs:\n  a: {image: x, steps: [x]}"))
	if !all.Matches(Event{Kind: "manual"}) || !all.Matches(Event{Kind: "push", Ref: "refs/heads/x"}) {
		t.Error("no `on:` should match everything")
	}
}

func TestMatrixAndResourceLimits(t *testing.T) {
	t.Parallel()

	// 10 x 10 x 10 = 1000 cells > MaxMatrixCells (128)
	bomb := `
jobs:
  boom:
    image: alpine
    matrix:
      a: [1, 2, 3, 4, 5, 6, 7, 8, 9, 10]
      b: [1, 2, 3, 4, 5, 6, 7, 8, 9, 10]
      c: [1, 2, 3, 4, 5, 6, 7, 8, 9, 10]
    steps: ["true"]
`
	if _, err := Parse([]byte(bomb)); err == nil || !strings.Contains(err.Error(), "matrix expands beyond") {
		t.Errorf("matrix bomb error = %v, want matrix limit error", err)
	}

	// 3 jobs each with 100 cells = 300 > MaxPipelineJobs (256)
	var b strings.Builder
	b.WriteString("jobs:\n")
	for _, j := range []string{"j1", "j2", "j3"} {
		b.WriteString("  " + j + ":\n    image: alpine\n    matrix:\n      a: [1,2,3,4,5,6,7,8,9,10]\n      b: [1,2,3,4,5,6,7,8,9,10]\n    steps: [\"true\"]\n")
	}
	if _, err := Parse([]byte(b.String())); err == nil || !strings.Contains(err.Error(), "expands to more than") {
		t.Errorf("total jobs limit error = %v", err)
	}

	// Excessive timeout (> 24h) or non-positive timeout
	for _, bad := range []string{"48h", "0s", "-5m"} {
		y := "jobs:\n  a:\n    image: alpine\n    timeout: " + bad + "\n    steps: [\"true\"]\n"
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("timeout %q should be rejected", bad)
		}
	}
}

func TestLogStoreMaxBytes(t *testing.T) {
	t.Parallel()

	ls, err := NewLogStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ls.MaxBytes = 32

	if err := ls.Append(1, []byte("0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	if err := ls.Append(1, []byte("0123456789abcdefOVERFLOW")); err != nil {
		t.Fatal(err)
	}
	if err := ls.Append(1, []byte("more bytes that must be dropped")); err != nil {
		t.Fatal(err)
	}
	got, err := ls.Read(1)
	if err != nil {
		t.Fatal(err)
	}
	want := "0123456789abcdef0123456789abcdef" + logTruncatedNotice
	if string(got) != want {
		t.Errorf("log = %q, want %q", string(got), want)
	}
}

func TestGlobAnyDoubleStar(t *testing.T) {
	t.Parallel()

	cases := []struct {
		pat  string
		name string
		want bool
	}{
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/b/c/main.go", true},
		{"**/*.go", "README.md", false},
		{"**/*.go", "a/b/main.txt", false},
		{"src/**", "src/a.go", true},
		{"src/**", "src/a/b/c.go", true},
		{"src/**", "docs/a.go", false},
		{"src/**", "src2/a.go", false},
		{"src/**/test/*.go", "src/test/a.go", true},
		{"src/**/test/*.go", "src/x/y/test/a.go", true},
		{"src/**/test/*.go", "src/x/test/sub/a.go", false},
		{"src/**/test/*.go", "src/atest/a.go", false},
		{"a/**/b/**/c.txt", "a/b/c.txt", true},
		{"a/**/b/**/c.txt", "a/1/2/b/3/4/c.txt", true},
		{"a/**/b/**/c.txt", "a/1/2/b/3/4/d.txt", false},
		{"src/**/[a-z].go", "src/x/y/a.go", true},
		{"src/**/[a-z].go", "src/x/y/1.go", false},
		{"**", "anything/at/all", true},
		{"release/**", "release/v1/hotfix", true},
		{"release/**", "release-v1", false},
	}
	for _, tc := range cases {
		if got := globAny([]string{tc.pat}, tc.name); got != tc.want {
			t.Errorf("globAny(%q, %q) = %v, want %v", tc.pat, tc.name, got, tc.want)
		}
	}
}

func TestAdvanceDeepDAG(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	u, _ := st.CreateUser(ctx, "alice", true, false)
	r, _ := st.CreateRepo(ctx, u.ID, "app", "", false, 0, "main")

	// Build a 12-stage chain j0 -> j1 -> ... -> j11 (> old 8-pass limit).
	const depth = 12
	var jobs []store.NewJob
	for i := 0; i < depth; i++ {
		var needs []string
		if i > 0 {
			needs = []string{fmt.Sprintf("j%d", i-1)}
		}
		jobs = append(jobs, store.NewJob{
			Key:   fmt.Sprintf("j%d", i),
			Name:  fmt.Sprintf("j%d", i),
			Spec:  `{}`,
			Needs: needs,
		})
	}
	run, err := st.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "deep", Trigger: "push", Ref: "refs/heads/main", SHA: "abc"}, u.ID, jobs)
	if err != nil {
		t.Fatal(err)
	}
	created, _ := st.Jobs(ctx, run.ID)
	logs, err := NewLogStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	o := &Orchestrator{Store: st, Logs: logs, Broker: NewBroker()}
	if err := st.SetJobStatus(ctx, created[0].ID, store.StatusFailure); err != nil {
		t.Fatal(err)
	}
	if err := o.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	after, _ := st.Jobs(ctx, run.ID)
	for i := 1; i < depth; i++ {
		if after[i].Status != store.StatusSkipped {
			t.Errorf("job j%d status = %q, want skipped", i, after[i].Status)
		}
	}
	gotRun, _ := st.RunByID(ctx, run.ID)
	if gotRun.Status != store.StatusFailure {
		t.Errorf("run status = %q, want failure", gotRun.Status)
	}
}

func TestPackagesAndRunsOnMatrix(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
name: release
jobs:
  build:
    image: rust:1-bookworm
    matrix:
      arch: [amd64, arm64]
    runs-on: [docker, linux, "${{ matrix.arch }}"]
    steps: ["echo build"]
    packages:
      - dist/*.deb
      - dist/*.rpm
      - type: generic
        files: [dist/*.tar.gz, "dist/SHA256SUMS-${{ matrix.arch }}"]
        replace: true
`))
	if err != nil {
		t.Fatal(err)
	}
	specs := p.Expand("release")
	if len(specs) != 2 {
		t.Fatalf("want 2 expanded jobs, got %d", len(specs))
	}
	if len(specs[0].Labels) != 3 || specs[0].Labels[2] != "amd64" {
		t.Errorf("specs[0].Labels = %v, want [docker linux amd64]", specs[0].Labels)
	}
	if len(specs[1].Labels) != 3 || specs[1].Labels[2] != "arm64" {
		t.Errorf("specs[1].Labels = %v, want [docker linux arm64]", specs[1].Labels)
	}
	if len(specs[0].Packages) != 3 {
		t.Fatalf("specs[0].Packages len = %d, want 3", len(specs[0].Packages))
	}
	if specs[0].Packages[0].Type != "" || len(specs[0].Packages[0].Files) != 1 || specs[0].Packages[0].Files[0] != "dist/*.deb" {
		t.Errorf("shorthand package = %+v", specs[0].Packages[0])
	}
	if specs[0].Packages[2].Type != "generic" || !specs[0].Packages[2].Replace || specs[0].Packages[2].Files[1] != "dist/SHA256SUMS-amd64" {
		t.Errorf("explicit generic package = %+v", specs[0].Packages[2])
	}
	if specs[1].Packages[2].Files[1] != "dist/SHA256SUMS-arm64" {
		t.Errorf("arm64 generic package files = %v", specs[1].Packages[2].Files)
	}

	// Validation errors
	for name, y := range map[string]string{
		"empty files": "jobs:\n  a:\n    image: x\n    steps: [x]\n    packages:\n      - type: debian\n",
		"bad type":    "jobs:\n  a:\n    image: x\n    steps: [x]\n    packages:\n      - type: bogus\n        files: [dist/*]\n",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestRetryValidation(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"retry: 4",
		"retry: -1",
		"retry: {max: 4}",
		"retry: {max: -1}",
		"retry: {max: 0, when: failure}",
		"retry: {max: 1, when: bogus}",
		"retry: 1, deployment: true",
		"retry: {max: 2, when: runner_lost}, deployment: true",
		"retry: 1, packages: [app]",
	} {
		if _, err := Parse([]byte("jobs: {a: {image: a, steps: [ok], " + bad + "}}")); err == nil {
			t.Errorf("accepted invalid %q", bad)
		}
	}
	for _, good := range []string{
		"retry: 0",
		"retry: 3",
		"retry: {max: 2, when: runner_lost}",
		"retry: {max: 2, when: [failure, error]}",
		"deployment: true",
		"deployment: true, retry: 0",
		"packages: [app], retry: 0",
	} {
		p, err := Parse([]byte("jobs: {a: {image: a, steps: [ok], " + good + "}}"))
		if err != nil {
			t.Errorf("rejected valid %q: %v", good, err)
			continue
		}
		if len(p.Warnings) != 0 {
			t.Errorf("unexpected warnings for %q: %v", good, p.Warnings)
		}
	}
	if _, err := Parse([]byte("jobs: {a: {image: a, steps: [ok], retry: {max: 1, typo: true}}}")); err == nil || !strings.Contains(err.Error(), `line 1: unknown key "typo"`) {
		t.Errorf("expected unknown key error, got %v", err)
	}
}

func TestAutoRetry(t *testing.T) {
	t.Parallel()

	def := JobSpec{}
	if !def.AutoRetry(store.StatusError, true, 0) {
		t.Error("default should requeue once when runner is lost")
	}
	if def.AutoRetry(store.StatusError, true, 1) {
		t.Error("default should not requeue twice")
	}
	if def.AutoRetry(store.StatusFailure, false, 0) || def.AutoRetry(store.StatusError, false, 0) {
		t.Error("default should not retry non-stale failure/error")
	}
	zero := JobSpec{Retry: &Retry{Max: 0}}
	if zero.AutoRetry(store.StatusError, true, 0) {
		t.Error("retry: 0 should disable lost-runner requeue")
	}
	dep := JobSpec{Deployment: true}
	if dep.AutoRetry(store.StatusError, true, 0) {
		t.Error("deployment job must never auto-requeue")
	}
	pkg := JobSpec{Packages: []PackagePublish{{Files: StringList{"a"}}}}
	if pkg.AutoRetry(store.StatusError, true, 0) {
		t.Error("package job must never auto-requeue")
	}
	man := JobSpec{When: "manual"}
	if man.AutoRetry(store.StatusError, true, 0) || man.AutoRetry(store.StatusFailure, false, 0) {
		t.Error("manual job must never auto-retry or auto-requeue")
	}
	two := JobSpec{Retry: &Retry{Max: 2}}
	if !two.AutoRetry(store.StatusFailure, false, 0) || !two.AutoRetry(store.StatusError, true, 1) || two.AutoRetry(store.StatusFailure, false, 2) {
		t.Error("retry: 2 budget mismatch")
	}
	if two.AutoRetry(store.StatusCancelled, false, 0) || two.AutoRetry(store.StatusSuccess, false, 0) {
		t.Error("cancelled/success must never auto-retry")
	}
	onlyLost := JobSpec{Retry: &Retry{Max: 2, When: StringList{RetryRunnerLost}}}
	if onlyLost.AutoRetry(store.StatusFailure, false, 0) || !onlyLost.AutoRetry(store.StatusError, true, 1) {
		t.Error("when: runner_lost mismatch")
	}
}

func TestManualDelayValidation(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"when: someday",
		"when: manual, retry: 1",
		"when: manual, retry: {max: 1, when: runner_lost}",
		"when: manual, delay: 5s",
		"delay: 0",
		"delay: 0s",
		"delay: -5s",
		"delay: 500ms",
		"delay: 168h1s",
		"delay: 169h",
		"delay: soon",
	} {
		if _, err := Parse([]byte("jobs: {a: {image: a, steps: [ok], " + bad + "}}")); err == nil {
			t.Errorf("accepted invalid %q", bad)
		}
	}
	for _, good := range []string{
		"when: manual",
		"when: manual, retry: 0",
		"when: manual, if: ref == 'refs/heads/main'",
		"delay: 1s",
		"delay: 5m",
		"delay: 168h",
		"delay: 10s, retry: 1",
		"delay: 10s, if: always",
	} {
		p, err := Parse([]byte("jobs: {a: {image: a, steps: [ok], " + good + "}}"))
		if err != nil {
			t.Errorf("rejected valid %q: %v", good, err)
			continue
		}
		if len(p.Warnings) != 0 {
			t.Errorf("unexpected warnings for %q: %v", good, p.Warnings)
		}
	}
	p, err := Parse([]byte("jobs:\n  m: {image: a, steps: [ok], when: manual}\n  d: {image: a, steps: [ok], delay: 5m, needs: [m]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	specs := p.Expand("ci")
	if len(specs) != 2 || specs[0].When != "manual" || specs[0].Delay != 0 || specs[1].When != "" || specs[1].Delay != 5*time.Minute {
		t.Fatalf("expanded specs: %+v", specs)
	}
}

func TestEnvironmentSpecValidationAndDeploys(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		`environment: ""`,
		`environment: "bad//name"`,
		`environment: "bad/sub/name"`,
		`environment: "bad name"`,
		`environment: "-leading"`,
		`environment: {name: ""}`,
		`environment: {name: prod, url: "ftp://example.com"}`,
		`environment: {name: prod, url: "https://example.com/with space"}`,
		`environment: prod, retry: 1`,
		`environment: prod, retry: {max: 1, when: runner_lost}`,
	} {
		if _, err := Parse([]byte("jobs: {a: {image: a, steps: [ok], " + bad + "}}")); err == nil {
			t.Errorf("accepted invalid %q", bad)
		}
	}
	p, err := Parse([]byte(`
jobs:
  simple:
    image: alpine
    environment: production
    steps: [echo hi]
  mapped:
    image: alpine
    matrix: {env: [staging, prod]}
    environment:
      name: ${{ matrix.env }}
      url: https://${{ matrix.env }}.example.com
    steps: [echo hi]
`))
	if err != nil {
		t.Fatalf("valid environment spec failed: %v", err)
	}
	if len(p.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", p.Warnings)
	}
	specs := p.Expand("deploy")
	if len(specs) != 3 {
		t.Fatalf("want 3 expanded specs, got %d", len(specs))
	}
	if specs[0].Environment != "production" || specs[0].EnvironmentURL != "" {
		t.Fatalf("simple spec: %+v", specs[0])
	}
	if !specs[0].Deploys() {
		t.Error("environment job must report Deploys() == true")
	}
	if specs[0].AutoRetry(store.StatusError, true, 0) || specs[0].AutoRetry(store.StatusFailure, false, 0) {
		t.Error("environment job must never auto-retry or auto-requeue")
	}
	if specs[1].Environment != "staging" || specs[1].EnvironmentURL != "https://staging.example.com" {
		t.Fatalf("matrix cell 1: %+v", specs[1])
	}
	if specs[2].Environment != "prod" || specs[2].EnvironmentURL != "https://prod.example.com" {
		t.Fatalf("matrix cell 2: %+v", specs[2])
	}
}
