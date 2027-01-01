package forge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

type runnerEnv struct {
	*testing.T
	f     *Forge
	ctx   context.Context
	admin *store.User
	app   *store.Repo
	other *store.Repo
	sha   string
}

func newRunnerEnv(t *testing.T) *runnerEnv {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.CI.RunnerRepos = map[string][]string{}
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	e := &runnerEnv{T: t, f: f, ctx: context.Background()}
	e.admin, _ = f.Store.CreateUser(e.ctx, "admin", true, false)
	for _, r := range []struct {
		name string
		to   **store.Repo
	}{{"app", &e.app}, {"other", &e.other}} {
		*r.to, err = f.CreateRepo(e.ctx, e.admin, "admin", r.name, "", false)
		e.must(err)
	}
	e.sha, err = f.Git(e.app).WriteFiles(e.ctx, "main", map[string][]byte{"a": []byte("1")}, "init", gitx.Signature{Name: "x", Email: "x@frg"}, "")
	e.must(err)
	return e
}

func (e *runnerEnv) must(err error) {
	e.Helper()
	if err != nil {
		e.Fatal(err)
	}
}

func (e *runnerEnv) runner(name string, a RunnerAccess, labels ...string) *store.Runner {
	e.Helper()
	tok, err := e.f.CreateRunner(e.ctx, e.admin, name, labels, a)
	e.must(err)
	rn, err := e.f.Store.RunnerByToken(e.ctx, tok)
	e.must(err)
	e.f.Store.RunnerSeen(e.ctx, rn.ID, "1", nil)
	return rn
}

// queue adds a run with one job.
func (e *runnerEnv) queue(r *store.Repo, run store.Run, labels ...string) *store.Run {
	e.Helper()
	run.RepoID, run.Pipeline, run.Trigger, run.SHA = r.ID, "ci", "push", e.sha
	if run.Ref == "" {
		run.Ref = "refs/heads/main"
	}
	x, err := e.f.Store.CreateRun(e.ctx, &run, e.admin.ID, []store.NewJob{{Key: "j", Name: "j", Spec: "{}", Labels: labels}})
	e.must(err)
	return x
}

// claims checks that the runner gets the job of want, or none if it is nil,
// and queues the job again.
func (e *runnerEnv) claims(what string, rn *store.Runner, want *store.Run) {
	e.Helper()
	j, err := e.f.ClaimJob(e.ctx, rn.ID, nil)
	switch {
	case want == nil && !errors.Is(err, store.ErrNotFound):
		e.Errorf("%s: got %+v %v, want no job", what, j, err)
	case want != nil && (err != nil || j.RunID != want.ID):
		e.Errorf("%s: got %+v %v, want the job of run %d", what, j, err, want.Number)
	}
	if j != nil {
		e.must(e.f.Store.FinishJob(e.ctx, j, store.StatusFailure, 1, false))
		e.must(e.f.Store.ResetJobsForRetry(e.ctx, j.RunID, false))
	}
}

// TestRunnerRepos: the list on the server and the one in the config both
// apply, a list never turns into "every repository" by itself, and shell and
// Docker socket runners get nothing without one.
func TestRunnerRepos(t *testing.T) {
	t.Parallel()

	e := newRunnerEnv(t)
	f, conf := e.f, e.f.Cfg.CI.RunnerRepos
	other, app := e.queue(e.other, store.Run{}), e.queue(e.app, store.Run{})

	rn := e.runner("box", RunnerAccess{})
	e.claims("no list: the oldest job", rn, other)
	e.must(f.SetRunnerRepos(e.ctx, e.admin, rn.ID, []string{"Admin/App"}))
	e.claims("a list", rn, app)
	conf["box"] = []string{"admin/other"}
	e.claims("two lists with nothing in common", rn, nil)
	conf["box"] = []string{"ADMIN/app", "admin/other"}
	e.claims("two lists", rn, app)
	e.must(f.SetRunnerRepos(e.ctx, e.admin, rn.ID, []string{"*"}))
	e.claims("all, and the config's list", rn, other)
	e.must(f.SetRunnerRepos(e.ctx, e.admin, rn.ID, nil))
	conf["box"] = []string{"admin/app"}
	e.claims("only the config's list", rn, app)
	delete(conf, "box")

	if err := f.SetRunnerRepos(e.ctx, e.admin, rn.ID, []string{"admin/app", "admin/nope"}); err == nil {
		t.Error("a repository that doesn't exist")
	}
	eve, _ := f.Store.CreateUser(e.ctx, "eve", false, false)
	if err := f.SetRunnerRepos(e.ctx, eve, rn.ID, []string{"*"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("eve: %v", err)
	}
	if err := f.SetRunnerProtected(e.ctx, eve, rn.ID, false); !errors.Is(err, ErrForbidden) {
		t.Errorf("eve: %v", err)
	}

	for _, label := range []string{"shell", "docker-socket"} {
		p := e.runner("p-"+label, RunnerAccess{}, label)
		if _, err := f.ClaimJob(e.ctx, p.ID, nil); err == nil || !strings.Contains(err.Error(), "need a list of repositories") {
			t.Errorf("%s without a list: %v", label, err)
		}
		if s := f.RunnerRepos(p); !strings.HasPrefix(s, "none yet") {
			t.Errorf("%s: %s", label, s)
		}
		e.must(f.SetRunnerRepos(e.ctx, e.admin, p.ID, []string{"admin/app"}))
		e.claims(label+" with a list", p, app)
	}
	// the labels a runner reports count, whatever was stored before
	if _, err := f.ClaimJob(e.ctx, rn.ID, []string{"shell"}); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Errorf("a runner that reports shell: %v", err)
	}

	// the listed repository goes: the list stays, and saving the form keeps it
	e.must(f.SetRunnerRepos(e.ctx, e.admin, rn.ID, []string{"admin/other"}))
	e.must(f.DeleteRepo(e.ctx, e.admin, e.other))
	e.claims("its repository was deleted", rn, nil)
	e.must(f.SetRunnerAccess(e.ctx, e.admin, rn.ID, RunnerAccess{Protected: true}))
	e.must(f.SetRunnerAccess(e.ctx, e.admin, rn.ID, RunnerAccess{}))
	e.claims("the form was saved", rn, nil)
	rn, _ = f.Store.RunnerByID(e.ctx, rn.ID)
	if s := f.RunnerRepos(rn); !strings.HasPrefix(s, "none") {
		t.Errorf("serves %s", s)
	}
	e.must(f.SetRunnerRepos(e.ctx, e.admin, rn.ID, nil))
	e.claims("the list is removed", rn, app)
}

// TestProtectedRunner: only runs that started on a protected branch and are
// still on one get the runner, and the others say what they wait for.
func TestProtectedRunner(t *testing.T) {
	t.Parallel()

	e := newRunnerEnv(t)
	f := e.f
	rn := e.runner("deploy", RunnerAccess{Protected: true}, "deploy")
	waits := func(run *store.Run, want string) {
		t.Helper()
		jobs, err := f.Store.Jobs(e.ctx, run.ID)
		e.must(err)
		got := f.WaitingFor(e.ctx, e.app, run, jobs)[jobs[0].ID]
		if !strings.Contains(got, want) {
			t.Errorf("waiting: %q, want %q", got, want)
		}
	}

	good := store.Run{Protected: true}
	first := e.queue(e.app, good, "deploy")
	ordinary := e.runner("ordinary", RunnerAccess{}, "deploy")
	e.claims("unprotected runner with identical labels", ordinary, nil)
	e.must(f.DeleteRunner(e.ctx, e.admin, ordinary.ID))
	e.claims("no rule", rn, nil)
	waits(first, "only for protected branches and tags: people with write access can change branch main by themselves")
	e.must(f.SetProtection(e.ctx, e.admin, e.app, protect.Rule{Pattern: "main", Push: protect.PushAdmin}))
	e.claims("on main", rn, first)
	waits(first, "Waiting for a runner to pick up this job…")
	e.must(f.CI.Cancel(e.ctx, first.ID))

	e.queue(e.app, store.Run{}, "deploy")
	e.queue(e.app, store.Run{Protected: true, PRNumber: 1, Ref: "refs/pull/1/head"}, "deploy")
	branch := e.queue(e.app, store.Run{Protected: true, Ref: "refs/heads/feature"}, "deploy")
	e.claims("before the protection, a pull request, another branch", rn, nil)
	waits(branch, "can change branch feature by themselves")
	last := e.queue(e.app, good, "deploy")
	e.claims("behind jobs it may not take", rn, last)
	e.must(f.SetRunnerProtected(e.ctx, e.admin, rn.ID, false))
	if j, err := f.ClaimJob(e.ctx, rn.ID, nil); err != nil || j.RunID == last.ID {
		t.Errorf("not protected any more: %+v %v", j, err)
	}

	// what else a job can wait for
	waits(e.queue(e.app, store.Run{}, "gpu", "deploy"), "no runner has the labels it needs: gpu, deploy")
	x := e.queue(e.app, store.Run{}, "deploy")
	e.must(f.SetRunnerRepos(e.ctx, e.admin, rn.ID, []string{"admin/other"}))
	waits(x, "don't serve this repository")
	e.must(f.SetRunnerRepos(e.ctx, e.admin, rn.ID, []string{"admin/app", "admin/other"}))
	e.must(f.SetRunnerEnabled(e.ctx, e.admin, rn.ID, false))
	waits(x, "are disabled")
	e.claims("disabled", rn, nil)
	e.must(f.DeleteRunner(e.ctx, e.admin, rn.ID))
	waits(x, "there are no runners")
	e.runner("new", RunnerAccess{}, "deploy")
	waits(x, "Waiting for a runner")

	if _, err := f.CreateRunner(e.ctx, e.admin, "bad", nil, RunnerAccess{Repos: []string{"nope"}}); err == nil {
		t.Error("created with an unknown repository")
	}
	if rs, _ := f.Store.Runners(e.ctx); slices.ContainsFunc(rs, func(r *store.Runner) bool { return r.Name == "bad" }) {
		t.Error("a runner is left behind")
	}
}

// TestWaitForJobFiltering verifies that waiting runners are only woken for
// queued jobs matching their labels, repository scope, and protected scope.
func TestWaitForJobFiltering(t *testing.T) {
	t.Parallel()

	e := newRunnerEnv(t)
	rn := e.runner("worker", RunnerAccess{Repos: []string{e.app.FullName()}, Protected: true}, "arm")
	wake, stop, err := e.f.WaitForJob(e.ctx, rn.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	for _, c := range []struct {
		name      string
		repo      *store.Repo
		run       store.Run
		label     string
		wantWoken bool
	}{
		{"unprotected", e.app, store.Run{Protected: false}, "arm", false},
		{"pr on protected", e.app, store.Run{Protected: true, PRNumber: 1, Ref: "refs/pull/1/head"}, "arm", false},
		{"wrong repo", e.other, store.Run{Protected: true}, "arm", false},
		{"wrong label", e.app, store.Run{Protected: true}, "amd", false},
		{"matching", e.app, store.Run{Protected: true}, "arm", true},
	} {
		run := e.queue(c.repo, c.run, c.label)
		e.must(e.f.CI.Advance(e.ctx, run.ID))
		select {
		case <-wake:
			if !c.wantWoken {
				t.Errorf("%s: runner woken unexpectedly", c.name)
			}
		default:
			if c.wantWoken {
				t.Errorf("%s: matching runner stayed asleep", c.name)
			}
		}
	}
}

func TestSecurityForkRunnerIsolation(t *testing.T) {
	t.Parallel()
	e := newRunnerEnv(t)
	run := e.queue(e.app, store.Run{IsFork: true, PRNumber: 3, Ref: "refs/pull/3/head"})
	a := RunnerAccess{Repos: []string{"admin/app"}}
	for _, kind := range []string{"shell", "docker-socket", "unknown"} {
		rn := e.runner(kind, a, kind)
		e.must(e.f.Store.RunnerSeenMeta(e.ctx, rn.ID, store.RunnerMeta{Executor: map[string]string{"docker-socket": "docker", "shell": "shell"}[kind]}))
		e.claims(kind, rn, nil)
	}
	rn := e.runner("isolated", a)
	e.must(e.f.Store.RunnerSeenMeta(e.ctx, rn.ID, store.RunnerMeta{Executor: "docker"}))
	e.claims("container", rn, run)
	j, err := e.f.ClaimJob(e.ctx, rn.ID, nil)
	e.must(err)
	rn, err = e.f.Store.RunnerByID(e.ctx, rn.ID)
	e.must(err)
	if !e.f.CanDeliverJob(e.ctx, rn, j, true) {
		t.Fatal("valid fork claim rejected")
	}
	rn.Repos = []string{"admin/other"}
	if e.f.CanDeliverJob(e.ctx, rn, j, true) {
		t.Fatal("revoked runner permission ignored at delivery")
	}
	e.must(e.f.SetRepoSecret(e.ctx, e.admin, e.app, "UNPROTECTED", "hidden", new(bool)))
	ss, err := e.f.JobSecrets(e.ctx, e.app, run, []string{"UNPROTECTED"})
	if err != nil || len(ss.Values) != 0 {
		t.Fatalf("fork secret policy: %v", err)
	}
}
