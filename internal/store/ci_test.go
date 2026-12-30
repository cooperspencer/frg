package store

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

func TestQueuedJobsNoStarvationPast100(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	u, err := st.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := st.CreateRepo(ctx, u.ID, "app", "", false, 0, "main")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateRunner(ctx, "linux-1", []string{"linux"})
	if err != nil {
		t.Fatal(err)
	}
	rn, err := st.RunnerByToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}

	// Queue 120 unmatchable jobs followed by 1 matchable job.
	jobs := make([]NewJob, 0, 121)
	for i := 0; i < 120; i++ {
		jobs = append(jobs, NewJob{
			Key:    fmt.Sprintf("gpu-%d", i),
			Name:   fmt.Sprintf("gpu-%d", i),
			Spec:   `{}`,
			Labels: []string{"gpu"},
		})
	}
	jobs = append(jobs, NewJob{
		Key:    "linux-job",
		Name:   "linux-job",
		Spec:   `{}`,
		Labels: []string{"linux"},
	})
	if _, err := st.CreateRun(ctx, &Run{RepoID: r.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main", SHA: "deadbeef"}, u.ID, jobs); err != nil {
		t.Fatal(err)
	}

	queued, err := st.QueuedJobs(ctx, 1, func(q *QueuedJob) bool { return slices.Equal(q.Labels, []string{"linux"}) })
	if err != nil || len(queued) != 1 {
		t.Fatalf("queued: %+v %v", queued, err)
	}
	claimed, err := st.AssignJob(ctx, rn.ID, queued[0].ID)
	if err != nil {
		t.Fatalf("starved behind 120 unmatchable jobs: %v", err)
	}
	if claimed.Key != "linux-job" {
		t.Errorf("claimed = %q, want linux-job", claimed.Key)
	}
}

func TestAssignAndStaleUpdates(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "frg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u, err := st.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateRunner(ctx, "runner", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := st.RunnerByToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	var run *Run
	for _, name := range []string{"other", "app"} {
		repo, err := st.CreateRepo(ctx, u.ID, name, "", false, 0, "main")
		if err != nil {
			t.Fatal(err)
		}
		run, err = st.CreateRun(ctx, &Run{RepoID: repo.ID, Pipeline: "test", Trigger: "push"}, u.ID, []NewJob{{Key: "build", Spec: "{}"}, {Key: "test", Spec: "{}", Needs: []string{"build"}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	claim := func() *Job {
		t.Helper()
		q, err := st.QueuedJobs(ctx, 0, func(q *QueuedJob) bool { return q.Repo == "alice/app" })
		if err != nil || len(q) != 1 || q[0].RunID != run.ID {
			t.Fatalf("queued: %+v %v", q, err)
		}
		j, err := st.AssignJob(ctx, rn.ID, q[0].ID)
		if err != nil || j.RunID != run.ID {
			t.Fatalf("wrong assignment %v %v", j, err)
		}
		if _, err := st.AssignJob(ctx, rn.ID, q[0].ID); err != ErrNotFound {
			t.Fatalf("assigned twice: %v", err)
		}
		return j
	}
	old := claim()
	jobs, err := st.Jobs(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CancelRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.UnblockJob(ctx, jobs[1], StatusQueued); err != nil || ok {
		t.Fatalf("unblocked cancelled job %v %v", ok, err)
	}
	if err := st.FinishJob(ctx, old, StatusSuccess, 0, false); err != nil {
		t.Fatal(err)
	}
	if j, err := st.JobByID(ctx, old.ID); err != nil || j.Status != StatusCancelled {
		t.Fatalf("lost cancellation %v %v", j, err)
	}
	if err := st.ResetJobsForRetry(ctx, run.ID, false); err != nil {
		t.Fatal(err)
	}
	current := claim()
	if _, err := st.Heartbeat(ctx, old); err != ErrNotFound {
		t.Fatalf("stale heartbeat: %v", err)
	}
	if err := st.FinishJob(ctx, old, StatusFailure, 1, false); err != ErrNotFound {
		t.Fatalf("stale finish: %v", err)
	}
	if err := st.FinishJob(ctx, current, StatusSuccess, 0, false); err != nil {
		t.Fatal(err)
	}
}

func TestJobAttemptHistoryAndBounds(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "frg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u, err := st.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := st.CreateRepo(ctx, u.ID, "app", "", false, 0, "main")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateRunner(ctx, "box-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := st.RunnerByToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, &Run{RepoID: repo.ID, Pipeline: "ci", Trigger: "push"}, u.ID, []NewJob{
		{Key: "first", Name: "first", Spec: "{}"},
		{Key: "second", Name: "second", Spec: "{}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := st.Jobs(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Assign first job, request cancel, then FinishAttempt with retryReason:
	// cancellation must win and no new attempt may be created.
	j1, err := st.AssignJob(ctx, rn.ID, jobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CancelRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	nextID, err := st.FinishAttempt(ctx, j1, StatusFailure, 1, false, RetryAuto)
	if err != nil || nextID != 0 {
		t.Fatalf("cancelled job retried: nextID=%d err=%v", nextID, err)
	}
	// Delete runner; historical attempt must keep its runner name.
	if err := st.DeleteRunner(ctx, rn.ID); err != nil {
		t.Fatal(err)
	}
	got, err := st.JobByID(ctx, j1.ID)
	if err != nil || got.Runner != "box-1" || got.Status != StatusCancelled {
		t.Fatalf("runner name lost: %+v %v", got, err)
	}
	// Retry only the first job; declaration order (first before second) must be preserved.
	newIDs, err := st.RetryJobs(ctx, run.ID, []int64{j1.ID}, RetryManual)
	if err != nil || len(newIDs) != 1 || newIDs[0] == j1.ID {
		t.Fatalf("RetryJobs: %v %v", newIDs, err)
	}
	cur, err := st.Jobs(ctx, run.ID)
	if err != nil || len(cur) != 2 || cur[0].Key != "first" || cur[0].Attempt != 2 || cur[0].RetryReason != RetryManual || cur[1].Key != "second" {
		t.Fatalf("current jobs order/state: %+v %v", cur, err)
	}
	// Exhaust MaxAttempts and verify the bound is enforced.
	curID := newIDs[0]
	for a := 2; a < MaxAttempts; a++ {
		if err := st.SetJobStatus(ctx, curID, StatusFailure); err != nil {
			t.Fatal(err)
		}
		ids, err := st.RetryJobs(ctx, run.ID, []int64{curID}, RetryManual)
		if err != nil {
			t.Fatalf("attempt %d: %v", a+1, err)
		}
		curID = ids[0]
	}
	if err := st.SetJobStatus(ctx, curID, StatusFailure); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RetryJobs(ctx, run.ID, []int64{curID}, RetryManual); err == nil {
		t.Fatal("exceeded MaxAttempts")
	}
}
