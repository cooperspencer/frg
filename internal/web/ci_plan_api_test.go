package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

func TestCILintPlanSchedulesQueueAndCancelJobAPI(t *testing.T) {
	t.Parallel()

	srv, f := metricsServer(t, false)
	ctx := context.Background()
	u, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := f.Store.CreateToken(ctx, u.ID, store.NewToken{Name: "api", Grant: &store.Grant{Scopes: map[string]store.Access{store.ScopeCI: store.AccessWrite, store.ScopeCode: store.AccessRead}}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, u, u.Name, "ci-demo", "", false)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	do := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. POST raw YAML lint (valid + invalid)
	validYAML := `version: 1
stages: [build, test]
inputs:
  env:
    type: choice
    options: [staging, prod]
    default: staging
jobs:
  build:
    stage: build
    image: golang:1.25
    steps: [go build ./...]
  test:
    stage: test
    image: golang:1.25
    steps: [go test ./...]
`
	rec := do("POST", "/api/v1/repos/admin/ci-demo/ci/lint", map[string]string{"yaml": validYAML})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST ci/lint status=%d body=%s", rec.Code, rec.Body.String())
	}
	var lintResp struct {
		Valid  bool     `json:"valid"`
		Stages []string `json:"stages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &lintResp); err != nil || !lintResp.Valid || len(lintResp.Stages) != 2 {
		t.Fatalf("unexpected lintResp: %+v (%s)", lintResp, rec.Body.String())
	}

	recBad := do("POST", "/api/v1/repos/admin/ci-demo/ci/lint", map[string]string{"yaml": "version: 99\njobs:\n  a:\n    image: x\n    steps: [true]\n"})
	var badResp struct {
		Valid bool   `json:"valid"`
		Error string `json:"error"`
	}
	if recBad.Code != http.StatusOK || json.Unmarshal(recBad.Body.Bytes(), &badResp) != nil || badResp.Valid || badResp.Error == "" {
		t.Fatalf("expected invalid lint response, got %d %s", recBad.Code, recBad.Body.String())
	}

	// 2. POST dry-run plan on raw YAML
	recPlan := do("POST", "/api/v1/repos/admin/ci-demo/ci/plan", ci.PlanRequest{
		Event: "push",
		Ref:   "main",
		YAML:  validYAML,
	})
	if recPlan.Code != http.StatusOK {
		t.Fatalf("POST ci/plan status=%d body=%s", recPlan.Code, recPlan.Body.String())
	}
	var plans []ci.PipelinePlan
	if err := json.Unmarshal(recPlan.Body.Bytes(), &plans); err != nil || len(plans) != 1 || !plans[0].Matched || len(plans[0].Jobs) != 2 {
		t.Fatalf("unexpected plan: %+v (%s)", plans, recPlan.Body.String())
	}

	// 3. GET ci/schedules (empty slice)
	recSched := do("GET", "/api/v1/repos/admin/ci-demo/ci/schedules", nil)
	if recSched.Code != http.StatusOK {
		t.Fatalf("GET ci/schedules status=%d body=%s", recSched.Code, recSched.Body.String())
	}

	// 4. Create a run, verify GET /api/v1/ci/queue sees active jobs, and cancel a single job via API.
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "ci", Trigger: "manual", Ref: "refs/heads/main",
		SHA: "0123456789012345678901234567890123456789",
	}, u.ID, []store.NewJob{
		{Key: "a", Name: "a", Stage: "build", Labels: []string{"linux"}, Spec: `{"allow_failure":true}`, AllowFailure: true},
		{Key: "b", Name: "b", Stage: "build", Labels: []string{"linux"}, Spec: "{}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	recQ := do("GET", "/api/v1/ci/queue", nil)
	if recQ.Code != http.StatusOK || !bytes.Contains(recQ.Body.Bytes(), []byte(`"admin/ci-demo"`)) {
		t.Fatalf("GET ci/queue status=%d body=%s", recQ.Code, recQ.Body.String())
	}

	jobs, _ := f.Store.Jobs(ctx, run.ID)
	recCancel := do("POST", fmt.Sprintf("/api/v1/repos/admin/ci-demo/runs/%d/jobs/%d/cancel", run.Number, jobs[0].ID), nil)
	if recCancel.Code != http.StatusAccepted {
		t.Fatalf("POST cancel job status=%d body=%s", recCancel.Code, recCancel.Body.String())
	}
	recRun := do("GET", fmt.Sprintf("/api/v1/repos/admin/ci-demo/runs/%d", run.Number), nil)
	if recRun.Code != http.StatusOK {
		t.Fatalf("GET run status=%d body=%s", recRun.Code, recRun.Body.String())
	}
	var rd runDTO
	if err := json.Unmarshal(recRun.Body.Bytes(), &rd); err != nil || len(rd.Jobs) != 2 {
		t.Fatalf("decode runDTO: %v (%s)", err, recRun.Body.String())
	}
	if rd.Jobs[0].Status != store.StatusCancelled || rd.Jobs[0].Stage != "build" || !rd.Jobs[0].AllowFailure || rd.Jobs[1].Status != store.StatusQueued {
		t.Fatalf("unexpected jobs after single-job cancel: %+v", rd.Jobs)
	}
}
