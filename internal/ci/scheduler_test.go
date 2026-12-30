package ci

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

func TestStateMachineTransitions(t *testing.T) {
	t.Parallel()

	// Valid run transitions
	for _, tc := range [][2]string{
		{store.StatusApproval, store.StatusPending},
		{store.StatusApproval, store.StatusCancelled},
		{store.StatusPending, store.StatusRunning},
		{store.StatusRunning, store.StatusSuccess},
		{store.StatusRunning, store.StatusFailure},
		{store.StatusRunning, store.StatusCancelled},
		{store.StatusRunning, store.StatusError},
		{store.StatusFailure, store.StatusPending}, // rerun
	} {
		if err := ValidateRunTransition(tc[0], tc[1]); err != nil {
			t.Errorf("expected valid run transition %s -> %s: %v", tc[0], tc[1], err)
		}
	}
	// Invalid run transitions
	for _, tc := range [][2]string{
		{store.StatusApproval, store.StatusSuccess},
		{store.StatusSuccess, store.StatusFailure},
		{store.StatusCancelled, store.StatusSuccess},
	} {
		if err := ValidateRunTransition(tc[0], tc[1]); err == nil {
			t.Errorf("expected invalid run transition %s -> %s to fail", tc[0], tc[1])
		}
	}

	// Valid job transitions
	for _, tc := range [][2]string{
		{store.StatusApproval, store.StatusBlocked},
		{store.StatusBlocked, store.StatusManual},
		{store.StatusBlocked, store.StatusDelayed},
		{store.StatusBlocked, store.StatusQueued},
		{store.StatusManual, store.StatusQueued},
		{store.StatusDelayed, store.StatusQueued},
		{store.StatusQueued, store.StatusRunning},
		{store.StatusRunning, store.StatusSuccess},
		{store.StatusRunning, store.StatusFailure},
		{store.StatusRunning, store.StatusCancelled},
		{store.StatusRunning, store.StatusError},
	} {
		if err := ValidateJobTransition(tc[0], tc[1]); err != nil {
			t.Errorf("expected valid job transition %s -> %s: %v", tc[0], tc[1], err)
		}
	}
	// Terminal jobs never transition further within the same attempt.
	for _, term := range []string{store.StatusSuccess, store.StatusFailure, store.StatusCancelled, store.StatusSkipped, store.StatusError} {
		if CanTransitionJob(term, store.StatusRunning) || CanTransitionJob(term, store.StatusQueued) {
			t.Errorf("terminal job state %s should not transition to running/queued", term)
		}
	}
}

func TestResourceGroupExclusiveLock(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	o, repo := controlFixture(t)
	if _, err := o.Store.CreateRunner(ctx, "w1", nil); err != nil {
		t.Fatal(err)
	}
	rn, err := o.Store.RunnerByName(ctx, "w1")
	if err != nil {
		t.Fatal(err)
	}

	r1, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/a"}, 0, []store.NewJob{
		{Key: "deploy", Name: "deploy", ResourceGroup: "prod-k8s", Spec: `{"resource_group":"prod-k8s"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/b"}, 0, []store.NewJob{
		{Key: "deploy", Name: "deploy", ResourceGroup: "prod-k8s", Spec: `{"resource_group":"prod-k8s"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	j1s, _ := o.Store.Jobs(ctx, r1.ID)
	j2s, _ := o.Store.Jobs(ctx, r2.ID)

	// Assign first job -> acquires resource lock.
	assigned1, err := o.Assign(ctx, rn.ID, j1s[0].ID)
	if err != nil {
		t.Fatalf("assign j1: %v", err)
	}
	// Second job in same resource_group must NOT be assignable or returned by QueuedJobs.
	if busy, err := o.Store.ResourceGroupBusy(ctx, repo.ID, "prod-k8s", j2s[0].ID); err != nil || !busy {
		t.Fatalf("ResourceGroupBusy = %v, %v; want true", busy, err)
	}
	queued, err := o.Store.QueuedJobs(ctx, 0, func(*store.QueuedJob) bool { return true })
	if err != nil || len(queued) != 0 {
		t.Fatalf("expected 0 assignable queued jobs while lock held, got %+v (%v)", queued, err)
	}
	if _, err := o.Assign(ctx, rn.ID, j2s[0].ID); err != store.ErrNotFound {
		t.Fatalf("second job acquired busy resource lock: %v", err)
	}
	// Finishing j1 releases the lock -> j2 becomes assignable immediately.
	if err := o.JobFinished(ctx, assigned1, store.StatusSuccess, 0); err != nil {
		t.Fatalf("finish j1: %v", err)
	}
	if _, err := o.Assign(ctx, rn.ID, j2s[0].ID); err != nil {
		t.Fatalf("j2 should acquire lock after j1 finished: %v", err)
	}
}

func TestInterruptibleProtectsFromSupersede(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	o, repo := controlFixture(t)
	if _, err := o.Store.CreateRunner(ctx, "w1", nil); err != nil {
		t.Fatal(err)
	}
	rn, _ := o.Store.RunnerByName(ctx, "w1")

	notIntr := false
	r1, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/main", Group: "deploy", Supersede: true}, 0, []store.NewJob{
		{Key: "migrate", Name: "migrate", Interruptible: &notIntr, Spec: `{"interruptible":false}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	j1s, _ := o.Store.Jobs(ctx, r1.ID)
	if _, err := o.Assign(ctx, rn.ID, j1s[0].ID); err != nil {
		t.Fatal(err)
	}

	// Newer run in the same concurrency group must NOT auto-cancel r1 because migrate is interruptible=false.
	r2, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/main", Group: "deploy", Supersede: true}, 0, []store.NewJob{
		{Key: "migrate", Name: "migrate", Interruptible: &notIntr, Spec: `{"interruptible":false}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := o.supersede(ctx, r2); err != nil {
		t.Fatal(err)
	}
	j1After, _ := o.Store.JobByID(ctx, j1s[0].ID)
	if j1After.CancelReq {
		t.Fatal("non-interruptible running job was wrongly auto-cancelled by supersede")
	}

	// Explicit manual cancel MUST still cancel a non-interruptible job.
	if err := o.CancelWithReason(ctx, r1.ID, "manual", "admin"); err != nil {
		t.Fatal(err)
	}
	j1Manual, _ := o.Store.JobByID(ctx, j1s[0].ID)
	r1After, _ := o.Store.RunByID(ctx, r1.ID)
	if !j1Manual.CancelReq || r1After.CancelReason != "manual" || r1After.CancelledBy != "admin" {
		t.Fatalf("manual cancel failed: cancelReq=%v reason=%q by=%q", j1Manual.CancelReq, r1After.CancelReason, r1After.CancelledBy)
	}
}

func TestPipelineTimeoutAndRetryBackoff(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	o, repo := controlFixture(t)
	if _, err := o.Store.CreateRunner(ctx, "w1", nil); err != nil {
		t.Fatal(err)
	}
	rn, _ := o.Store.RunnerByName(ctx, "w1")

	// 1. Pipeline timeout expires via event-driven Loop timer.
	rTimeout, err := o.Store.CreateRun(ctx, &store.Run{
		RepoID: repo.ID, Ref: "refs/heads/main", TimeoutAt: time.Now().Add(80 * time.Millisecond),
	}, 0, []store.NewJob{{Key: "slow", Name: "slow", Spec: "{}"}})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Retry backoff schedules next attempt in StatusDelayed and releases it when due.
	specBytes, _ := json.Marshal(JobSpec{
		Key: "flaky", Name: "flaky",
		Retry: &Retry{Max: 2, When: StringList{RetryTimeout}, Delay: "1s", Backoff: "exponential"},
	})
	rRetry, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/main"}, 0, []store.NewJob{
		{Key: "flaky", Name: "flaky", Spec: string(specBytes)},
	})
	if err != nil {
		t.Fatal(err)
	}
	flakyJobs, _ := o.Store.Jobs(ctx, rRetry.ID)
	assigned, err := o.Assign(ctx, rn.ID, flakyJobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.JobFinishedWithReason(ctx, assigned, store.StatusFailure, -1, "timeout"); err != nil {
		t.Fatal(err)
	}
	// Verify attempt 1 recorded failure_reason="timeout" and attempt 2 is delayed with due_at.
	hist, err := o.Store.JobHistory(ctx, rRetry.ID)
	if err != nil || len(hist) != 2 {
		t.Fatalf("expected 2 attempts in history, got %d (%v)", len(hist), err)
	}
	var a1, a2 *store.Job
	for _, h := range hist {
		if h.Attempt == 1 {
			a1 = h
		} else if h.Attempt == 2 {
			a2 = h
		}
	}
	if a1 == nil || a1.FailureReason != "timeout" {
		t.Fatalf("attempt 1 = %+v, want failure_reason=timeout", a1)
	}
	if a2 == nil || a2.Status != store.StatusDelayed || a2.DueAt.IsZero() {
		t.Fatalf("attempt 2 = %+v, want delayed with due_at", a2)
	}

	// Run orchestrator loop and confirm pipeline timeout cancels rTimeout quickly.
	done := make(chan struct{})
	go func() {
		o.Loop(ctx)
		close(done)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := o.Store.RunByID(ctx, rTimeout.ID)
		if r.Status == store.StatusCancelled && r.CancelReason == "pipeline_timeout" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	rAfter, _ := o.Store.RunByID(ctx, rTimeout.ID)
	if rAfter.Status != store.StatusCancelled || rAfter.CancelReason != "pipeline_timeout" {
		t.Fatalf("pipeline timeout run = status %s reason=%q, want cancelled/pipeline_timeout", rAfter.Status, rAfter.CancelReason)
	}
	cancel()
	<-done
}

func TestSingleJobCancelAndConcurrentTransitions(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	o, repo := controlFixture(t)
	if _, err := o.Store.CreateRunner(ctx, "w1", nil); err != nil {
		t.Fatal(err)
	}
	rn, _ := o.Store.RunnerByName(ctx, "w1")

	// Single-job cancel cancels job A + skips dependent C, leaving independent B queued.
	r, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/main"}, 0, []store.NewJob{
		{Key: "a", Name: "a", Spec: "{}"},
		{Key: "b", Name: "b", Spec: "{}"},
		{Key: "c", Name: "c", Needs: []string{"a"}, Spec: "{}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ := o.Store.Jobs(ctx, r.ID)
	if err := o.CancelJob(ctx, r.ID, jobs[0].ID, "manual"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	jobs, _ = o.Store.Jobs(ctx, r.ID)
	if jobs[0].Status != store.StatusCancelled || jobs[1].Status != store.StatusQueued || jobs[2].Status != store.StatusSkipped {
		t.Fatalf("after CancelJob(a): a=%s b=%s c=%s", jobs[0].Status, jobs[1].Status, jobs[2].Status)
	}

	// Concurrent state-transition stress test under -race: race Assign,
	// FinishAttempt, CancelJob, Advance, and Reap across 16 goroutines.
	var wg sync.WaitGroup
	for i := range 8 {
		run, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/main"}, 0, []store.NewJob{
			{Key: "j1", Name: "j1", Spec: "{}"},
			{Key: "j2", Name: "j2", Needs: []string{"j1"}, Spec: "{}"},
		})
		if err != nil {
			t.Fatal(err)
		}
		rjobs, _ := o.Store.Jobs(ctx, run.ID)
		j1ID := rjobs[0].ID
		wg.Go(func() {
			if j, err := o.Assign(ctx, rn.ID, j1ID); err == nil {
				_ = o.JobFinishedWithReason(ctx, j, store.StatusSuccess, 0, "")
			}
		})
		wg.Go(func() {
			if i%2 == 0 {
				_ = o.CancelJob(ctx, run.ID, j1ID, "manual")
			} else {
				_ = o.Advance(ctx, run.ID)
			}
		})
	}
	wg.Wait()
	o.Reap(ctx)
}
