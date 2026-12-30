package ci

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

func TestPipelineVersionAndTimeout(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
version: 1
timeout: 2h
jobs:
  build:
    image: golang:1.25
    steps: [go test ./...]
`))
	if err != nil {
		t.Fatalf("Parse v1: %v", err)
	}
	if p.Version != 1 || p.TimeoutDuration() != 2*time.Hour {
		t.Fatalf("got version=%d timeout=%v", p.Version, p.TimeoutDuration())
	}
	if _, err := Parse([]byte("version: 2\njobs:\n  a:\n    image: alpine\n    steps: [true]\n")); err == nil {
		t.Fatal("expected unsupported version 2 to fail")
	}
	if _, err := Parse([]byte("timeout: 48h\njobs:\n  a:\n    image: alpine\n    steps: [true]\n")); err == nil {
		t.Fatal("expected timeout > 24h to fail")
	}
}

func TestStagesAndNeedsBypass(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
stages: [build, test, deploy]
jobs:
  compile:
    stage: build
    image: alpine
    steps: [echo build]
  lint:
    stage: build
    image: alpine
    steps: [echo lint]
  unit:
    stage: test
    image: alpine
    steps: [echo unit]
  fast_docs:
    stage: deploy
    needs: []
    image: alpine
    steps: [echo docs]
  ship:
    stage: deploy
    image: alpine
    steps: [echo ship]
  direct:
    stage: deploy
    needs: [compile]
    image: alpine
    steps: [echo direct]
`))
	if err != nil {
		t.Fatalf("Parse stages: %v", err)
	}
	// unit has no explicit needs -> depends on build stage [compile, lint]
	if got := strings.Join(p.Jobs["unit"].Needs, ","); got != "compile,lint" {
		t.Fatalf("unit needs = %q, want compile,lint", got)
	}
	// fast_docs explicitly wrote needs: [] -> bypasses stage barriers
	if len(p.Jobs["fast_docs"].Needs) != 0 {
		t.Fatalf("fast_docs needs = %v, want empty", p.Jobs["fast_docs"].Needs)
	}
	// ship has no explicit needs -> depends on test stage [unit]
	if got := strings.Join(p.Jobs["ship"].Needs, ","); got != "unit" {
		t.Fatalf("ship needs = %q, want unit", got)
	}
	// direct explicitly depends only on [compile]
	if got := strings.Join(p.Jobs["direct"].Needs, ","); got != "compile" {
		t.Fatalf("direct needs = %q, want compile", got)
	}
	// Unknown stage rejected
	if _, err := Parse([]byte("stages: [build]\njobs:\n  a:\n    stage: missing\n    image: alpine\n    steps: [true]\n")); err == nil {
		t.Fatal("expected unknown stage to fail")
	}
	// Stage without stages: rejected
	if _, err := Parse([]byte("jobs:\n  a:\n    stage: build\n    image: alpine\n    steps: [true]\n")); err == nil {
		t.Fatal("expected stage without pipeline stages to fail")
	}
}

func TestTemplatesExtendsAndDefaults(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
stages: [test, deploy]
variables:
  GLOBAL_VAR: "1"
defaults:
  image: golang:1.25
  timeout: 15m
  runs-on: [linux]
  env:
    FROM_DEFAULTS: "yes"
templates:
  go_base:
    stage: test
    env:
      BASE: "a"
      SHARED: "from_base"
    steps: [go test ./...]
jobs:
  .hidden_mixin:
    env:
      MIXIN: "m"
      SHARED: "from_mixin"
    retry:
      max: 2
      when: [timeout, runner_lost]
      delay: 10s
      backoff: exponential
  unit:
    extends: [go_base, .hidden_mixin]
    env:
      OWN: "u"
  deploy:
    stage: deploy
    interruptible: false
    resource_group: prod-cluster
    steps: [echo deploy]
`))
	if err != nil {
		t.Fatalf("Parse templates/defaults: %v", err)
	}
	if _, ok := p.Jobs[".hidden_mixin"]; ok {
		t.Fatal("hidden template should not remain in runnable jobs")
	}
	specs := p.Expand("ci")
	if len(specs) != 2 {
		t.Fatalf("got %d specs, want 2", len(specs))
	}
	unit := specs[0]
	if unit.Image != "golang:1.25" || unit.Timeout != 15*time.Minute || unit.Stage != "test" {
		t.Fatalf("unit defaults/template failed: %+v", unit)
	}
	if unit.Env["GLOBAL_VAR"] != "1" || unit.Env["FROM_DEFAULTS"] != "yes" || unit.Env["BASE"] != "a" || unit.Env["MIXIN"] != "m" || unit.Env["SHARED"] != "from_mixin" || unit.Env["OWN"] != "u" {
		t.Fatalf("unit env merge failed: %+v", unit.Env)
	}
	if unit.Retry == nil || unit.Retry.NextDelay(0) != 10*time.Second || unit.Retry.NextDelay(1) != 20*time.Second || unit.Retry.NextDelay(2) != 40*time.Second {
		t.Fatalf("unit retry backoff failed: %+v", unit.Retry)
	}
	dep := specs[1]
	if dep.Interruptible || dep.ResourceGroup != "prod-cluster" || len(dep.Needs) != 1 || dep.Needs[0] != "unit" {
		t.Fatalf("deploy spec unexpected: %+v", dep)
	}
	// Cycle detection in extends
	if _, err := Parse([]byte(`
templates:
  a: { extends: b }
  b: { extends: a }
jobs:
  j: { extends: a, image: alpine, steps: [true] }
`)); err == nil {
		t.Fatal("expected extends cycle error")
	}
}

func TestParallelShardingAndTypedInputs(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
inputs:
  target:
    type: choice
    options: [staging, production]
    default: staging
    description: Deployment target
  retries:
    type: int
    default: 2
  dry_run:
    type: bool
    default: false
jobs:
  test:
    image: alpine
    parallel: 3
    steps: [echo shard]
`))
	if err != nil {
		t.Fatalf("Parse parallel/inputs: %v", err)
	}
	specs := p.Expand("ci")
	if len(specs) != 3 {
		t.Fatalf("parallel=3 expanded to %d specs", len(specs))
	}
	for i, s := range specs {
		if s.ParallelIndex != i+1 || s.ParallelTotal != 3 || s.Env["CI_NODE_INDEX"] != string(rune('1'+i)) || s.Env["CI_NODE_TOTAL"] != "3" {
			t.Fatalf("shard %d env/meta wrong: %+v", i, s)
		}
	}
	// Defaults applied when omitted
	resolved, err := p.ResolveInputStrings(nil)
	if err != nil {
		t.Fatalf("ResolveInputStrings defaults: %v", err)
	}
	if resolved["target"] != "staging" || resolved["retries"] != "2" || resolved["dry_run"] != "false" {
		t.Fatalf("unexpected resolved defaults: %+v", resolved)
	}
	// Invalid choice rejected
	if _, err := p.ResolveInputStrings(map[string]string{"target": "dev"}); err == nil {
		t.Fatal("expected invalid choice input to fail")
	}
	// Invalid int rejected
	if _, err := p.ResolveInputStrings(map[string]string{"retries": "abc"}); err == nil {
		t.Fatal("expected invalid int input to fail")
	}
}

func TestRichConditionsWhenAndPaths(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
inputs:
  deploy:
    type: bool
    default: false
env:
  MODE: fast
jobs:
  backend:
    image: alpine
    paths: ["internal/**", "go.mod"]
    steps: [go test ./...]
  delayed_job:
    image: alpine
    when: delayed
    delay: 2m
    steps: [echo later]
  never_job:
    image: alpine
    when: never
    steps: [echo never]
  cleanup:
    image: alpine
    needs: [backend]
    when: on_failure
    steps: [echo cleanup]
  release:
    image: alpine
    if: "(branch == 'main' || tag ~= 'v*') && env.MODE == 'fast' && !(inputs.deploy == 'false')"
    steps: [echo release]
`))
	if err != nil {
		t.Fatalf("Parse rich conditions: %v", err)
	}
	ctx := t.Context()
	o, repo := controlFixture(t)
	// Dispatch with only README.md changed and deploy=true -> backend skipped by paths, never_job skipped, release queued!
	r, err := o.createPipelineRun(ctx, repo, Trigger{
		Kind:         "push",
		Ref:          "refs/heads/main",
		SHA:          "0123456789012345678901234567890123456789",
		ChangedFiles: []string{"README.md"},
		Inputs:       map[string]string{"deploy": "true"},
	}, ".frg.yml", p)
	if err != nil {
		t.Fatalf("createPipelineRun: %v", err)
	}
	jobs, err := o.Store.Jobs(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]*store.Job{}
	for _, j := range jobs {
		byKey[j.Key] = j
	}
	if byKey["backend"].Status != store.StatusSkipped {
		t.Fatalf("backend status = %s, want skipped (paths mismatch)", byKey["backend"].Status)
	}
	if byKey["never_job"].Status != store.StatusSkipped {
		t.Fatalf("never_job status = %s, want skipped", byKey["never_job"].Status)
	}
	if byKey["delayed_job"].Status != store.StatusDelayed {
		t.Fatalf("delayed_job status = %s, want delayed", byKey["delayed_job"].Status)
	}
	if byKey["cleanup"].Status != store.StatusSkipped {
		t.Fatalf("cleanup status = %s, want skipped (backend was skipped, not failed)", byKey["cleanup"].Status)
	}
	if byKey["release"].Status != store.StatusQueued {
		var sp JobSpec
		_ = json.Unmarshal([]byte(byKey["release"].Spec), &sp)
		t.Fatalf("release status = %s, want queued (spec=%+v inputs=%s)", byKey["release"].Status, sp.Env, r.InputsJSON)
	}
}
