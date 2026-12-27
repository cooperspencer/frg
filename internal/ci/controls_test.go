package ci

import (
	"path/filepath"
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
