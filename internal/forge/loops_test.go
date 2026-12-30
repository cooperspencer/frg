package forge

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// The tests in this file run on synctest's clock: waiting takes no time.

type loopEnv struct {
	*testing.T
	f      *Forge
	admin  *store.User
	r      *store.Repo
	runner *store.Runner
}

func newLoopEnv(t *testing.T) *loopEnv {
	t.Helper()
	f, admin, r := pushForge(t)
	ctx := context.Background()
	if _, err := f.Store.CreateRunner(ctx, "box", nil); err != nil {
		t.Fatal(err)
	}
	rn, err := f.Store.RunnerByName(ctx, "box")
	if err != nil {
		t.Fatal(err)
	}
	return &loopEnv{t, f, admin, r, rn}
}

// start creates a run whose first job is running; the others need it.
func (e *loopEnv) start(keys ...string) (*store.Run, *store.Job) {
	e.Helper()
	ctx := context.Background()
	var jobs []store.NewJob
	for i, k := range keys {
		j := store.NewJob{Key: k, Name: k, Spec: "{}"}
		if i > 0 {
			j.Needs = keys[:1]
		}
		jobs = append(jobs, j)
	}
	run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: e.r.ID, Pipeline: "p", Trigger: "push"}, e.admin.ID, jobs)
	if err != nil {
		e.Fatal(err)
	}
	js, err := e.f.Store.Jobs(ctx, run.ID)
	if err != nil {
		e.Fatal(err)
	}
	return run, e.assign(js[0].ID)
}

func (e *loopEnv) assign(id int64) *store.Job {
	e.Helper()
	j, err := e.f.CI.Assign(context.Background(), e.runner.ID, id)
	if err != nil {
		e.Fatal(err)
	}
	return j
}

// states is "run: key=status …".
func (e *loopEnv) states(run *store.Run) string {
	e.Helper()
	ctx := context.Background()
	r, err := e.f.Store.RunByID(ctx, run.ID)
	if err != nil {
		e.Fatal(err)
	}
	js, err := e.f.Store.Jobs(ctx, run.ID)
	if err != nil {
		e.Fatal(err)
	}
	s := r.Status + ":"
	for _, j := range js {
		s += " " + j.Key + "=" + j.Status
	}
	return s
}

func (e *loopEnv) want(run *store.Run, want string) {
	e.Helper()
	if got := e.states(run); got != want {
		e.Errorf("%s, want %s", got, want)
	}
}

// TestStaleJobs: a job whose runner vanished gets one new attempt, one whose
// runner reports goes on, and the vanished runner can't change it any more.
func TestStaleJobs(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		f := e.f
		f.CI.StaleAfter = 90 * time.Second
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		gone, goneJob := e.start("build", "deploy")
		alive, aliveJob := e.start("build", "deploy")
		asked, _ := e.start("build")
		if err := f.CancelRun(ctx, e.admin, e.r, asked); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { f.CI.Loop(ctx); close(done) }()
		beat := func(d time.Duration) {
			t.Helper()
			for end := time.Now().Add(d); time.Now().Before(end); {
				time.Sleep(5 * time.Second)
				if _, err := f.Store.Heartbeat(ctx, aliveJob); err != nil {
					t.Fatal(err)
				}
			}
		}
		beat(80 * time.Second)
		e.want(gone, "running: build=running deploy=blocked")
		beat(40 * time.Second)
		e.want(gone, "pending: build=queued deploy=blocked")
		js, err := f.Store.Jobs(ctx, gone.ID)
		if err != nil || len(js) != 2 || js[0].Attempt != 2 || js[0].RetryReason != store.RetryRequeue {
			t.Fatalf("second attempt: %+v %v", js, err)
		}
		// late result from attempt 1 must not affect attempt 2
		if err := f.CI.JobFinished(ctx, goneJob, store.StatusSuccess, 0); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("late result during attempt 2: %v", err)
		}
		e.assign(js[0].ID)
		beat(120 * time.Second)
		e.want(gone, "error: build=error deploy=skipped")
		e.want(alive, "running: build=running deploy=blocked")
		e.want(asked, "cancelled: build=cancelled")
		if b, _ := f.Logs.Read(goneJob.ID); !strings.Contains(string(b), `runner "box" stopped responding`) {
			t.Errorf("the log doesn't say why: %q", b)
		}

		// it was only slow: too late
		if err := f.CI.JobFinished(ctx, goneJob, store.StatusSuccess, 0); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("late result: %v", err)
		}
		if _, err := f.Store.Heartbeat(ctx, goneJob); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("late heartbeat: %v", err)
		}
		e.want(gone, "error: build=error deploy=skipped")

		// started again, the next attempt has nothing to do with the old one
		gone, _ = f.Store.RunByID(ctx, gone.ID)
		if err := f.RerunRun(ctx, e.admin, e.r, gone, true); err != nil {
			t.Fatal(err)
		}
		js, err = f.Store.Jobs(ctx, gone.ID)
		if err != nil || len(js) != 2 || js[0].Attempt != 3 {
			t.Fatalf("third attempt: %+v %v", js, err)
		}
		again := e.assign(js[0].ID)
		if err := f.CI.JobFinished(ctx, goneJob, store.StatusFailure, 1); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("result of the first attempt: %v", err)
		}
		if err := f.CI.JobFinished(ctx, again, store.StatusSuccess, 0); err != nil {
			t.Fatal(err)
		}
		e.want(gone, "running: build=success deploy=queued")

		stop()
		<-done
	})
}

// TestHeartbeatBeatsReaping: a runner that reports between the look at old
// jobs and their end keeps its job.
func TestHeartbeatBeatsReaping(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		ctx := context.Background()
		run, job := e.start("build")
		time.Sleep(time.Hour)
		stale, err := e.f.Store.StaleJobs(ctx, time.Minute)
		if err != nil || len(stale) != 1 || stale[0].ID != job.ID {
			t.Fatalf("stale: %+v, %v", stale, err)
		}
		if _, err := e.f.Store.Heartbeat(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := e.f.Store.FinishJob(ctx, stale[0], store.StatusError, -1, true); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("reaped in spite of the heartbeat: %v", err)
		}
		e.want(run, "running: build=running")
	})
}

// TestServerDownForLong: runners get time to report after a start, however
// long the server was away.
func TestServerDownForLong(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		ctx, stop := context.WithCancel(context.Background())
		run, job := e.start("build")
		time.Sleep(time.Hour) // no loop, no heartbeats
		done := make(chan struct{})
		go func() { e.f.CI.Loop(ctx); close(done) }()
		time.Sleep(10 * time.Second) // the runner reports every 5
		if _, err := e.f.Store.Heartbeat(ctx, job); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Second)
		e.want(run, "running: build=running")
		stop()
		<-done
	})
}

// TestExpireLoop deletes at once what is old enough, looks again every hour,
// and ends with its context.
func TestExpireLoop(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		f := e.f
		f.Cfg.CI.KeepLogDays, f.Cfg.CI.KeepArtifactDays = 1, 0
		ctx, stop := context.WithCancel(context.Background())
		finish := func() int64 {
			t.Helper()
			_, job := e.start("build")
			if err := f.Logs.Append(job.ID, []byte("output")); err != nil {
				t.Fatal(err)
			}
			if err := f.CI.JobFinished(ctx, job, store.StatusSuccess, 0); err != nil {
				t.Fatal(err)
			}
			return job.ID
		}
		kept := func(id int64) bool { b, _ := f.Logs.Read(id); return len(b) > 0 }
		old := finish()
		time.Sleep(30 * time.Hour)
		recent := finish()

		done := make(chan struct{})
		go func() { f.ExpireLoop(ctx); close(done) }()
		time.Sleep(time.Second)
		if kept(old) || !kept(recent) {
			t.Errorf("at the start: old kept %v, recent kept %v", kept(old), kept(recent))
		}
		time.Sleep(23 * time.Hour)
		if !kept(recent) {
			t.Error("deleted too early")
		}
		time.Sleep(2 * time.Hour)
		if kept(recent) {
			t.Error("not deleted after a day")
		}
		stop()
		<-done
	})
}

func TestLostNonRetriableJobs(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		ctx := t.Context()
		for _, tc := range []struct {
			name, spec string
		}{
			{"deployment", `{"deployment":true}`},
			{"packages", `{"packages":[{"files":["dist/*"]}]}`},
			{"retry-zero", `{"retry":{"max":0}}`},
			{"manual", `{"when":"manual"}`},
		} {
			run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: e.r.ID, Pipeline: "p"}, e.admin.ID, []store.NewJob{{Key: tc.name, Name: tc.name, Spec: tc.spec}})
			if err != nil {
				t.Fatal(err)
			}
			js, err := e.f.Store.Jobs(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			e.assign(js[0].ID)
			time.Sleep(time.Hour)
			e.f.CI.Reap(ctx)
			e.want(run, "error: "+tc.name+"=error")
		}
	})
}

func TestJobWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		f := e.f
		ctx := t.Context()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		reader, err := f.Store.CreateUser(ctx, "reader", false, false)
		must(err)
		must(f.Store.SetCollaborator(ctx, e.r.ID, reader.ID, "read"))

		run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: e.r.ID, Pipeline: "p", Status: store.StatusApproval}, e.admin.ID, []store.NewJob{
			{Key: "start", Name: "start", Spec: `{"when":"manual"}`, Blocked: true},
			{Key: "after", Name: "after", Needs: []string{"start"}, Spec: `{"delay":5000000000}`, Blocked: true},
			{Key: "final", Name: "final", Needs: []string{"after"}, Spec: `{}`},
		})
		must(err)
		jobs, err := f.Store.Jobs(ctx, run.ID)
		must(err)

		// Unapproved fork run cannot be bypassed by StartJob.
		if _, err := f.StartJob(ctx, e.admin, e.r, run, jobs[0].ID); err == nil {
			t.Fatal("started manual job while run awaited fork approval")
		}
		e.want(run, "approval: start=approval after=approval final=approval")

		must(f.ApproveRun(ctx, e.admin, e.r, run))
		run, err = f.Store.RunByID(ctx, run.ID)
		must(err)
		e.want(run, "pending: start=manual after=blocked final=blocked")

		// Waiting manual job occupies no runner.
		if j, err := f.ClaimJob(ctx, e.runner.ID, nil); !errors.Is(err, store.ErrNotFound) || j != nil {
			t.Fatalf("runner claimed waiting manual job: %+v %v", j, err)
		}

		// Anonymous and read-only users cannot start manual jobs.
		if _, err := f.StartJob(ctx, nil, e.r, run, jobs[0].ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("anonymous start: %v", err)
		}
		if _, err := f.StartJob(ctx, reader, e.r, run, jobs[0].ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("reader start: %v", err)
		}
		// Blocked downstream job cannot be started before its needs pass.
		if _, err := f.StartJob(ctx, e.admin, e.r, run, jobs[1].ID); err == nil {
			t.Error("started blocked downstream job")
		}

		// Writer starts manual job; starter is recorded on job and in activity events.
		started, err := f.StartJob(ctx, e.admin, e.r, run, jobs[0].ID)
		must(err)
		if started.Status != store.StatusQueued || started.ManualBy != e.admin.Name {
			t.Fatalf("started job: %+v", started)
		}
		if _, err := f.StartJob(ctx, e.admin, e.r, run, jobs[0].ID); err == nil {
			t.Error("started manual job twice")
		}
		events, err := f.Store.RepoEvents(ctx, e.r.ID, 10)
		must(err)
		if len(events) == 0 || !strings.Contains(events[0].Summary, "admin started job start") {
			t.Errorf("missing audit event for manual start: %+v", events)
		}

		j := e.assign(jobs[0].ID)
		if j.ManualBy != e.admin.Name {
			t.Error("missing starter on assigned job")
		}
		must(f.CI.JobFinished(ctx, j, store.StatusSuccess, 0))
		e.want(run, "running: start=success after=delayed final=blocked")

		// Waiting delayed job occupies no runner.
		if claimed, err := f.ClaimJob(ctx, e.runner.ID, nil); !errors.Is(err, store.ErrNotFound) || claimed != nil {
			t.Fatalf("runner claimed waiting delayed job: %+v %v", claimed, err)
		}

		// A fresh server reconstructs the single timer from SQLite, preserving elapsed time.
		time.Sleep(3 * time.Second)
		f2, err := New(f.Cfg, f.Log)
		must(err)
		defer f2.Close()
		loop, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { f2.CI.Loop(loop); close(done) }()
		defer func() { stop(); <-done }()

		time.Sleep(time.Second)
		e.want(run, "running: start=success after=delayed final=blocked")
		time.Sleep(2 * time.Second)
		e.want(run, "running: start=success after=queued final=blocked")

		// Completing delayed job unblocks downstream final job.
		afterJob := e.assign(jobs[1].ID)
		must(f2.CI.JobFinished(ctx, afterJob, store.StatusSuccess, 0))
		e.want(run, "running: start=success after=success final=queued")
		finalJob := e.assign(jobs[2].ID)
		must(f2.CI.JobFinished(ctx, finalJob, store.StatusSuccess, 0))
		e.want(run, "success: start=success after=success final=success")

		// Rerun resets manual and delayed state; starting a delayed job early records starter and runs immediately.
		must(f2.RerunRun(ctx, e.admin, e.r, run, false))
		e.want(run, "pending: start=manual after=blocked final=blocked")
		jobs2, err := f2.Store.Jobs(ctx, run.ID)
		must(err)
		_, err = f2.StartJob(ctx, e.admin, e.r, run, jobs2[0].ID)
		must(err)
		j2, err := f2.CI.Assign(ctx, e.runner.ID, jobs2[0].ID)
		must(err)
		must(f2.CI.JobFinished(ctx, j2, store.StatusSuccess, 0))
		e.want(run, "running: start=success after=delayed final=blocked")
		early, err := f2.StartJob(ctx, e.admin, e.r, run, jobs2[1].ID)
		must(err)
		if early.Status != store.StatusQueued || early.ManualBy != e.admin.Name {
			t.Fatalf("early started delayed job: %+v", early)
		}
		e.want(run, "running: start=success after=queued final=blocked")

		// Cancelling while waiting cancels manual/delayed jobs.
		must(f2.CancelRun(ctx, e.admin, e.r, run))
		e.want(run, "cancelled: start=success after=cancelled final=cancelled")
		must(f2.RerunRun(ctx, e.admin, e.r, run, false))
		e.want(run, "pending: start=manual after=blocked final=blocked")
		must(f2.CancelRun(ctx, e.admin, e.r, run))
		e.want(run, "cancelled: start=cancelled after=cancelled final=cancelled")
	})
}

func TestManualDelayConditions(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		ctx := t.Context()
		// Manual job with false if: skips immediately instead of waiting.
		r1, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: e.r.ID, Pipeline: "p", Ref: "refs/heads/feat"}, e.admin.ID, []store.NewJob{
			{Key: "deploy", Name: "deploy", Spec: `{"when":"manual","condition":"ref == 'refs/heads/main'"}`, Blocked: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.f.CI.Advance(ctx, r1.ID); err != nil {
			t.Fatal(err)
		}
		e.want(r1, "success: deploy=skipped")

		// Delayed job whose dependency fails skips instead of scheduling a delay.
		r2, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: e.r.ID, Pipeline: "p", Ref: "refs/heads/main"}, e.admin.ID, []store.NewJob{
			{Key: "build", Name: "build", Spec: `{}`},
			{Key: "after", Name: "after", Needs: []string{"build"}, Spec: `{"delay":60000000000}`, Blocked: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		js, _ := e.f.Store.Jobs(ctx, r2.ID)
		b := e.assign(js[0].ID)
		if err := e.f.CI.JobFinished(ctx, b, store.StatusFailure, 1); err != nil {
			t.Fatal(err)
		}
		e.want(r2, "failure: build=failure after=skipped")
		if id, _, _, err := e.f.Store.NextDelayed(ctx); err != nil || id != 0 {
			t.Errorf("skipped job scheduled delay: id=%d err=%v", id, err)
		}
	})
}
