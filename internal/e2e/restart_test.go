package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
)

func shellRunner(t *testing.T, e *env, url string) {
	t.Helper()
	tok, err := e.f.Store.CreateRunner(context.Background(), "flaky", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := runner.New(runner.Config{Server: url, Token: tok, Executor: "shell", WorkDir: t.TempDir()}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rn.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// TestServerRestartsDuringJob: a job goes on while the server is replaced by a
// new one, and its result and whole output arrive there.
func TestServerRestartsDuringJob(t *testing.T) {
	e := setup(t)
	var cur atomic.Pointer[http.Handler]
	use := func(h http.Handler) { cur.Store(&h) }
	use(e.srv.Config.Handler)
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*cur.Load()).ServeHTTP(w, r) }))
	t.Cleanup(px.Close) // after the runner has stopped asking
	shellRunner(t, e, px.URL)
	r, work, url := pushRepo(t, e)
	dir := t.TempDir()
	started, goOn := filepath.Join(dir, "started"), filepath.Join(dir, "go")
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": "on: {push: {branches: [x]}}\njobs: {t: {image: a, steps: ['echo first-line; touch " + started +
		"; while [ ! -e " + goOn + " ]; do sleep 0.05; done; echo last-line']}}\n"})
	run := lastRun(t, e, r, "refs/heads/x")
	waitFor(t, "the job to start", func() bool { _, err := os.Stat(started); return err == nil })

	use(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusBadGateway) }))
	if err := os.WriteFile(goOn, nil, 0o644); err != nil { // it ends while nobody listens
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if err := e.f.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := forge.New(e.f.Cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.Recover(context.Background())()
	use(web.New(f).Handler())

	ctx := context.Background()
	waitFor(t, "the result", func() bool { x, err := f.Store.RunByID(ctx, run.ID); return err == nil && store.IsTerminal(x.Status) })
	x, err := f.Store.RunByID(ctx, run.ID)
	jobs, jerr := f.Store.Jobs(ctx, run.ID)
	if err != nil || jerr != nil || x.Status != store.StatusSuccess || len(jobs) != 1 || jobs[0].Attempt != 1 {
		t.Fatalf("%+v, %+v, %v, %v", x, jobs, err, jerr)
	}
	b, _ := f.Logs.Read(jobs[0].ID)
	for _, want := range []string{"\nfirst-line\n", "\nlast-line\n"} {
		if n := strings.Count(string(b), want); n != 1 {
			t.Errorf("%q is %d times in the log:\n%s", want, n, b)
		}
	}
}

// TestLostClaim: the server gave a job away, but the runner never heard of it.
// The job must not stay "running" for ever, and the runner must go on.
func TestLostClaim(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var lost atomic.Bool
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if strings.HasSuffix(q.URL.Path, "/runner/claim") && !lost.Load() {
			rec := httptest.NewRecorder()
			e.srv.Config.Handler.ServeHTTP(rec, q)
			if rec.Code == http.StatusOK {
				lost.Store(true)
				panic(http.ErrAbortHandler) // the connection breaks
			}
			w.WriteHeader(rec.Code)
			return
		}
		e.srv.Config.Handler.ServeHTTP(w, q)
	}))
	t.Cleanup(px.Close) // after the runner has stopped asking
	shellRunner(t, e, px.URL)
	r, work, url := pushRepo(t, e)
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": "on: {push: {branches: [x]}}\njobs: {t: {image: a, steps: ['true']}}\n"})
	// pushRepo's own run for main may have been the lost one
	waitFor(t, "a lost claim", lost.Load)
	waitFor(t, "the other run", func() bool {
		runs, err := e.f.Store.Runs(ctx, r.ID, 10)
		n := 0
		for _, x := range runs {
			if x.Status == store.StatusSuccess {
				n++
			}
		}
		return err == nil && len(runs) == 2 && n == 1
	})
	runs, err := e.f.Store.Runs(ctx, r.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	stuck := runs[0]
	if stuck.Status == store.StatusSuccess {
		stuck = runs[1]
	}
	if stuck.Status != store.StatusRunning {
		t.Fatalf("%+v", stuck)
	}
	e.f.CI.Reap(ctx)
	if x, _ := e.f.Store.RunByID(ctx, stuck.ID); x.Status != store.StatusRunning {
		t.Errorf("given up at once: %s", x.Status)
	}
	e.f.CI.StaleAfter = time.Second
	waitFor(t, "the server to give up on it", func() bool {
		e.f.CI.Reap(ctx)
		x, err := e.f.Store.RunByID(ctx, stuck.ID)
		return err == nil && x.Status == store.StatusError
	})
	stuck, _ = e.f.Store.RunByID(ctx, stuck.ID)
	if err := e.f.RerunRun(ctx, e.admin, r, stuck, true); err != nil {
		t.Fatal(err)
	}
	e.waitRun("admin/app", stuck.Number, store.StatusSuccess)
}
