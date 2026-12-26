package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// pushFiles commits files in work and pushes it to branch.
func pushFiles(t *testing.T, work, url, branch string, files map[string]string) {
	t.Helper()
	for name, s := range files {
		p := filepath.Join(work, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "change")
	git(t, work, "push", "-q", url, "HEAD:"+branch)
}

func lastRun(t *testing.T, e *env, r *store.Repo, ref string) *store.Run {
	t.Helper()
	runs, err := e.f.Store.Runs(context.Background(), r.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range runs {
		if x.Ref == ref {
			return x
		}
	}
	t.Fatalf("no run for %s", ref)
	return nil
}

// TestRunnerSurvivesServerErrors: output and result of a job arrive although
// the server fails for a moment.
func TestRunnerSurvivesServerErrors(t *testing.T) {
	e := setup(t)
	var logs, finishes atomic.Int32
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		switch {
		case strings.HasSuffix(q.URL.Path, "/log") && logs.Add(1) <= 2,
			strings.HasSuffix(q.URL.Path, "/finish") && finishes.Add(1) <= 2:
			http.Error(w, "restarting", http.StatusServiceUnavailable)
		default:
			e.srv.Config.Handler.ServeHTTP(w, q)
		}
	}))
	defer px.Close()
	tok, err := e.f.Store.CreateRunner(context.Background(), "flaky", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := runner.New(runner.Config{Server: px.URL, Token: tok, Executor: "shell", WorkDir: t.TempDir()}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rn.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	r, work, url := pushRepo(t, e)
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": "on: {push: {branches: [x]}}\njobs: {t: {image: a, steps: ['echo first-line; sleep 1; echo last-line']}}\n"})
	run := lastRun(t, e, r, "refs/heads/x")
	e.waitRun("admin/app", run.Number, store.StatusSuccess)
	jobs, _ := e.f.Store.Jobs(ctx, run.ID)
	b, _ := e.f.Logs.Read(jobs[0].ID)
	// each line once as output (and once in the echoed command)
	for _, want := range []string{"checkout complete", "\nfirst-line\n", "\nlast-line\n", "job finished: success"} {
		if n := strings.Count(string(b), want); n != 1 {
			t.Errorf("%q is %d times in the log:\n%s", want, n, b)
		}
	}
}

// TestRerunReplacesArtifacts: a rerun's artifacts take the place of the old
// ones; jobs that aren't run again keep theirs.
func TestRerunReplacesArtifacts(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	defer e.startRunner(t, "shell")()
	r, work, url := pushRepo(t, e)
	count := filepath.Join(t.TempDir(), "count")
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": `on: {push: {branches: [x]}}
jobs:
  good: {image: a, steps: ['echo good > good.txt'], artifacts: [good.txt]}
  bad: {image: a, steps: ['echo run >> ` + count + `; cp ` + count + ` out.txt; test $(wc -l < out.txt) -ge 2'], artifacts: [out.txt]}
`})
	run := lastRun(t, e, r, "refs/heads/x")
	e.waitRun("admin/app", run.Number, store.StatusFailure)
	check := func(want string) {
		t.Helper()
		jobs, _ := e.f.Store.Jobs(ctx, run.ID)
		var got []string
		for _, j := range jobs {
			as, err := e.f.Store.RunArtifacts(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range as {
				if a.JobID == j.ID {
					b, err := os.ReadFile(a.Path)
					if err != nil {
						t.Error(err)
					}
					got = append(got, a.Name+"="+strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", "+"))
				}
			}
		}
		if s := strings.Join(got, " "); s != want {
			t.Errorf("artifacts %q, want %q", s, want)
		}
	}
	check("good.txt=good out.txt=run")
	run, _ = e.f.Store.RunByID(ctx, run.ID)
	if err := e.f.RerunRun(ctx, e.admin, r, run, true); err != nil {
		t.Fatal(err)
	}
	e.waitRun("admin/app", run.Number, store.StatusSuccess)
	check("good.txt=good out.txt=run+run")
}

// TestDeletedRepoLeavesNothing: a deleted repository's logs and artifacts are
// removed, and nothing of its jobs, tokens included, passes to later jobs.
func TestDeletedRepoLeavesNothing(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	newJob := func(owner *store.User, name string) (*store.Repo, int64) {
		t.Helper()
		r, err := e.f.CreateRepo(ctx, owner, owner.Name, name, "", true)
		if err != nil {
			t.Fatal(err)
		}
		run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "p"}, 0, []store.NewJob{{Key: "j", Name: "j", Spec: "{}"}})
		if err != nil {
			t.Fatal(err)
		}
		jobs, _ := e.f.Store.Jobs(ctx, run.ID)
		id := jobs[0].ID
		e.f.Logs.Append(id, []byte("private output"))
		os.MkdirAll(e.f.ArtifactDir(id), 0o755)
		os.WriteFile(filepath.Join(e.f.ArtifactDir(id), "a"), []byte("private"), 0o644)
		return r, id
	}
	gone := func(what string, id int64) {
		t.Helper()
		if b, _ := e.f.Logs.Read(id); len(b) > 0 {
			t.Errorf("%s: log left: %q", what, b)
		}
		if _, err := os.Stat(e.f.ArtifactDir(id)); !os.IsNotExist(err) {
			t.Errorf("%s: artifacts left: %v", what, err)
		}
	}
	mallory, _ := e.f.Store.CreateUser(ctx, "mallory", false, false)
	r, old := newJob(mallory, "bait")
	token := e.f.JobToken(old, 1)
	if err := e.f.DeleteRepo(ctx, mallory, r); err != nil {
		t.Fatal(err)
	}
	gone("deleted repository", old)

	victim, _, _ := pushRepo(t, e)
	victim.Private = true
	if err := e.f.Store.UpdateRepo(ctx, victim); err != nil {
		t.Fatal(err)
	}
	rn, _ := e.f.Store.CreateRunner(ctx, "r", nil)
	x, _ := e.f.Store.RunnerByToken(ctx, rn)
	j, err := e.f.Store.ClaimJob(ctx, x.ID, nil) // now running: its token is valid
	if err != nil {
		t.Fatal(err)
	}
	fetch := func(tok string) int {
		q, _ := http.NewRequest("GET", e.srv.URL+"/admin/app.git/info/refs?service=git-upload-pack", nil)
		q.SetBasicAuth("frg-job", tok)
		resp, err := http.DefaultClient.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := fetch(e.f.JobToken(j.ID, 1)); c != 200 {
		t.Errorf("the job's own token: %d", c)
	}
	if c := fetch(token); c == 200 {
		t.Error("a token of a deleted repository's job reads another private repository")
	}

	_, id := newJob(mallory, "more")
	if err := e.f.DeleteUser(ctx, e.admin, mallory); err != nil {
		t.Fatal(err)
	}
	gone("deleted user", id)

	// files left behind by older versions aren't picked up either
	e.f.Logs.Append(5000, []byte("leftover"))
	f2, err := forge.New(e.f.Cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if _, id := newJob(e.admin, "last"); id != 5001 {
		t.Errorf("job id %d, want 5001", id)
	}
}

// TestPullRequestPaths: `paths` of pull_request looks at the whole pull
// request, not at the last push.
func TestPullRequestPaths(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r, work, url := pushRepo(t, e)
	pushFiles(t, work, url, "main", map[string]string{"src/a.go": "1", "docs/b.md": "1",
		".frg.yml": "on: {pull_request: {paths: ['src/**']}}\njobs: {t: {image: a, steps: ['true']}}\n"})
	base := git(t, work, "rev-parse", "HEAD")
	runs := func(n int64) (c int) {
		rs, _ := e.f.Store.Runs(ctx, r.ID, 100)
		for _, x := range rs {
			if x.PRNumber == n {
				c++
			}
		}
		return c
	}
	open := func(branch string) int64 {
		t.Helper()
		pr, err := e.f.OpenPR(ctx, e.admin, r, "main", r, branch, branch, "")
		if err != nil {
			t.Fatal(err)
		}
		return pr.Number
	}
	pushFiles(t, work, url, "docs", map[string]string{"docs/b.md": "2"})
	docs := open("docs")
	if n := runs(docs); n != 0 {
		t.Errorf("a pull request outside of paths started %d runs", n)
	}
	git(t, work, "reset", "-q", "--hard", base)
	pushFiles(t, work, url, "code", map[string]string{"src/a.go": "2"})
	code := open("code")
	pushFiles(t, work, url, "code", map[string]string{"docs/b.md": "3"})
	if n := runs(code); n != 2 {
		t.Errorf("a pull request that changes src/ started %d runs for 2 versions", n)
	}
	// moving a file out of src/ is a change in src/
	git(t, work, "reset", "-q", "--hard", base)
	git(t, work, "mv", "src/a.go", "a.go")
	git(t, work, "commit", "-q", "-m", "move")
	git(t, work, "push", "-q", url, "HEAD:move")
	if n := runs(open("move")); n != 1 {
		t.Errorf("moving a file out of src/ started %d runs", n)
	}
}

// TestArtifactFailureFailsJob: a job whose artifacts didn't all arrive isn't
// shown as successful (here: two files of the same name).
func TestArtifactFailureFailsJob(t *testing.T) {
	e := setup(t)
	defer e.startRunner(t, "shell")()
	r, work, url := pushRepo(t, e)
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": "on: {push: {branches: [x]}}\njobs: {t: {image: a, steps: ['mkdir a b; echo 1 > a/f; echo 2 > b/f'], artifacts: ['*/f']}}\n"})
	run := lastRun(t, e, r, "refs/heads/x")
	e.waitRun("admin/app", run.Number, store.StatusFailure)
	jobs, _ := e.f.Store.Jobs(context.Background(), run.ID)
	if b, _ := e.f.Logs.Read(jobs[0].ID); !strings.Contains(string(b), "already exists") {
		t.Errorf("the log doesn't say why:\n%s", b)
	}
}

func TestRunnerAttemptProtocol(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	f := e.f
	repo, err := f.CreateRepo(ctx, e.admin, "", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := f.Store.CreateRunner(ctx, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "ci", Trigger: "push"}, e.admin.ID, []store.NewJob{{Key: "build", Spec: "{}"}})
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, body string, want int, out any) {
		t.Helper()
		req, err := http.NewRequest("POST", e.srv.URL+"/api/v1/runner/"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: got %d want %d", path, resp.StatusCode, want)
		}
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
	post("claim", "{}", 400, nil)
	post("claim", `{"protocol":2,"labels":["docker-socket"]}`, 400, nil)
	var p ci.JobPayload
	post("claim", `{"protocol":2,"labels":["docker"]}`, 200, &p)
	if p.Attempt != 1 {
		t.Fatalf("first attempt: %d", p.Attempt)
	}
	base := fmt.Sprintf("jobs/%d/", p.JobID)
	old, err := f.Store.JobByID(ctx, p.JobID)
	if err != nil {
		t.Fatal(err)
	}
	post(base+"finish?attempt=1", `{"status":"failure"}`, 204, nil)
	if err := f.CI.Rerun(ctx, run.ID, false); err != nil {
		t.Fatal(err)
	}
	post("claim", `{"protocol":2,"labels":["docker"]}`, 200, &p)
	if p.Attempt != 2 || p.JobID != old.ID {
		t.Fatalf("retry: %d %d", p.JobID, p.Attempt)
	}
	post(base+"log", "missing", 400, nil)
	post(base+"log?attempt=1", "old", 400, nil)
	post(base+"artifacts?attempt=1&name=old", "old", 400, nil)
	post(base+"finish?attempt=1", `{"status":"success"}`, 400, nil)
	var hb struct{ Cancel bool }
	post(base+"heartbeat?attempt=1", "", 200, &hb)
	if !hb.Cancel {
		t.Fatal("old runner wasn't stopped")
	}
	if err := f.CI.PublishJobFile(ctx, old, func() error { t.Fatal("late upload accepted"); return nil }); err != store.ErrNotFound {
		t.Fatal(err)
	}
	post(base+"finish?attempt=2", `{"status":"success"}`, 204, nil)
}
