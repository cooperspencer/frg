package ci

import (
	"testing"

	"github.com/cooperspencer/frg/internal/store"
)

func TestDryRunExecutionPlan(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
version: 1
name: build-and-deploy
stages: [build, test, deploy]
on:
  push:
    branches: [main]
inputs:
  deploy:
    type: bool
    default: false
jobs:
  compile:
    stage: build
    image: golang:1.25
    steps: [go build ./...]
  backend:
    stage: test
    paths: ["internal/**"]
    image: golang:1.25
    steps: [go test ./internal/...]
  docs:
    stage: test
    needs: []
    image: alpine
    steps: [echo docs]
  ship:
    stage: deploy
    when: manual
    interruptible: false
    resource_group: prod
    if: "inputs.deploy == 'true'"
    image: alpine
    steps: [echo ship]
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	// 1. Non-matching branch -> skipped pipeline
	skipPlan := Plan(".frg.yml", p, PlanRequest{Event: "push", Ref: "feature/x"})
	if skipPlan.Matched || skipPlan.SkipReason == "" {
		t.Fatalf("expected non-matching push on feature/x to skip: %+v", skipPlan)
	}

	// 2. Push to main with only docs/README.md changed and deploy=true:
	//    compile (depth 0, queued), docs (depth 0, queued via needs:[] bypass),
	//    backend (depth 1, skipped by paths), ship (depth 2, skipped because dep backend skipped!)
	plan := Plan(".frg.yml", p, PlanRequest{
		Event:        "push",
		Ref:          "main",
		ChangedFiles: []string{"docs/README.md"},
		Inputs:       map[string]string{"deploy": "true"},
	})
	if !plan.Matched || plan.Error != "" {
		t.Fatalf("unexpected plan result: %+v", plan)
	}
	byKey := map[string]PlannedJob{}
	for _, j := range plan.Jobs {
		byKey[j.Key] = j
	}
	if byKey["compile"].Status != store.StatusQueued || byKey["compile"].Depth != 0 || byKey["compile"].Stage != "build" {
		t.Fatalf("compile = %+v", byKey["compile"])
	}
	if byKey["docs"].Status != store.StatusQueued || byKey["docs"].Depth != 0 {
		t.Fatalf("docs (needs:[] bypass) = %+v", byKey["docs"])
	}
	if byKey["backend"].Status != store.StatusSkipped {
		t.Fatalf("backend should be skipped by paths: %+v", byKey["backend"])
	}
	if byKey["ship"].Status != store.StatusSkipped || byKey["ship"].Interruptible || byKey["ship"].ResourceGroup != "prod" {
		t.Fatalf("ship should cascade skip and preserve metadata: %+v", byKey["ship"])
	}

	// 3. Push to main with internal/app.go changed and deploy=true -> ship becomes manual!
	plan2 := Plan(".frg.yml", p, PlanRequest{
		Event:        "push",
		Ref:          "main",
		ChangedFiles: []string{"internal/app.go"},
		Inputs:       map[string]string{"deploy": "true"},
	})
	byKey2 := map[string]PlannedJob{}
	for _, j := range plan2.Jobs {
		byKey2[j.Key] = j
	}
	if byKey2["backend"].Status != store.StatusBlocked || byKey2["ship"].Status != store.StatusManual {
		t.Fatalf("expected backend=blocked, ship=manual; got backend=%s ship=%s", byKey2["backend"].Status, byKey2["ship"].Status)
	}
}
