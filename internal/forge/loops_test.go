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
	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		ctx := t.Context()
		for _, tc := range []struct {
			name, spec string
		}{
			{"deployment", `{"deployment":true}`},
			{"packages", `{"packages":[{"files":["dist/*"]}]}`},
			{"retry-zero", `{"retry":{"max":0}}`},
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
