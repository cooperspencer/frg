package ci

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/store"
)

func controlFixture(t *testing.T) (*Orchestrator, *store.Repo) {
	t.Helper()
	ctx := t.Context()
	s, err := store.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	owner, err := s.CreateUser(ctx, "owner", false, false)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.CreateRepo(ctx, owner.ID, "project", "", true, 0, "main")
	if err != nil {
		t.Fatal(err)
	}
	logs, err := NewLogStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &Orchestrator{Store: s, Logs: logs, Broker: NewBroker()}, repo
}

func TestConcurrencyGroup(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	o, repo := controlFixture(t)
	create := func(ref string, cancel bool) *store.Run {
		t.Helper()
		r, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: ref, Group: "test", Supersede: cancel}, 0, []store.NewJob{{Key: "test", Name: "test", Spec: "{}"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := o.supersede(ctx, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	other := create("refs/heads/other", true)
	first := create("refs/heads/main", false)
	var latest *store.Run
	for range 5 {
		latest = create("refs/heads/main", true)
	}
	active, err := o.Store.ActiveRunIDs(ctx)
	if err != nil || len(active) != 3 {
		t.Fatalf("active runs: %v, %v", active, err)
	}
	queued, err := o.Store.QueuedJobs(ctx, 0, func(*store.QueuedJob) bool { return true })
	if err != nil || len(queued) != 2 || queued[0].RunID != other.ID || queued[1].RunID != first.ID {
		t.Fatalf("queued: %v, %v", queued, err)
	}
	if _, err := o.Store.CreateRunner(ctx, "worker", nil); err != nil {
		t.Fatal(err)
	}
	rn, err := o.Store.RunnerByName(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := o.Store.Jobs(ctx, latest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Assign(ctx, rn.ID, jobs[0].ID); err != store.ErrNotFound {
		t.Fatalf("assigned overlapping job: %v", err)
	}
	if err := o.Cancel(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Assign(ctx, rn.ID, jobs[0].ID); err != nil {
		t.Fatal(err)
	}
	create("refs/heads/main", true)
	if j, err := o.Store.JobByID(ctx, jobs[0].ID); err != nil || !j.CancelReq {
		t.Fatalf("running job was not stopped: %+v, %v", j, err)
	}
}

func TestMatrixControls(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
jobs:
  build:
    image: alpine
    matrix: {os: [linux, mac], arch: [amd64, arm64]}
    exclude: [{os: mac}]
    include: [{os: mac, arch: arm64}]
    fail-fast: true
    steps: [{run: build, timeout: 1m}]
  cleanup:
    image: alpine
    needs: build
    if: failure && event == 'push'
    steps:
      - {run: yes, if: "needs.build.result == 'failure'"}
      - {run: no, if: "ref != 'refs/heads/main'"}
`))
	if err != nil {
		t.Fatal(err)
	}
	specs := p.Expand("ci")
	if len(specs) != 4 || specs[2].Matrix["arch"] != "arm64" || specs[0].Steps[0].Timeout != "1m" || len(p.Warnings) != 0 {
		t.Fatalf("expansion: %+v, %v", specs, p.Warnings)
	}
	ctx := t.Context()
	o, repo := controlFixture(t)
	var jobs []store.NewJob
	for _, s := range specs {
		b, _ := json.Marshal(s)
		jobs = append(jobs, store.NewJob{Key: s.Key, Name: s.Name, Spec: string(b), Needs: s.Needs})
	}
	run, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/main", Trigger: "push"}, 0, jobs)
	if err != nil {
		t.Fatal(err)
	}
	list, _ := o.Store.Jobs(ctx, run.ID)
	if err := o.Store.SetJobStatus(ctx, list[0].ID, store.StatusFailure); err != nil {
		t.Fatal(err)
	}
	if err := o.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	list, _ = o.Store.Jobs(ctx, run.ID)
	if list[1].Status != store.StatusCancelled || list[2].Status != store.StatusCancelled || list[3].Status != store.StatusQueued {
		t.Fatalf("after failure: %s %s %s", list[1].Status, list[2].Status, list[3].Status)
	}
	cleanup := &specs[3]
	if err := o.FilterSteps(ctx, run, cleanup); err != nil || len(cleanup.Steps) != 1 || cleanup.Steps[0].Run != "yes" {
		t.Fatalf("steps: %+v, %v", cleanup.Steps, err)
	}
	if aggregate([]*store.Job{{Status: store.StatusFailure, Spec: `{"allow_failure":true}`}}) != store.StatusSuccess {
		t.Fatal("allowed failure blocked run")
	}
}

func TestInvalidControls(t *testing.T) {
	t.Parallel()

	for _, s := range []string{"if: never", "if: needs.b.result == 'success'", "if: event == 'psuh'", "if: always &&", "if: " + strings.Repeat("x", 513), "matrix: {os: [linux]}\n    exclude: [{os: linux}]", "include: [{os: mac}]"} {
		if _, err := Parse([]byte("jobs:\n  a:\n    image: x\n    steps: [run]\n    " + s)); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
	for _, s := range []string{"if: $(exit)", "timeout: 0s", "timeout: 25h"} {
		if _, err := Parse([]byte("jobs: {a: {image: x, steps: [{run: x, " + s + "}]}}")); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}
