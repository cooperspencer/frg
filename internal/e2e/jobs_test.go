package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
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
	t.Parallel()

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

// TestRerunReplacesArtifacts: current jobs point to the newest artifacts while
// earlier attempts' artifacts remain preserved and downloadable.
func TestRerunReplacesArtifacts(t *testing.T) {
	t.Parallel()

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
	as, err := e.f.Store.RunArtifacts(ctx, run.ID)
	if err != nil || len(as) != 3 {
		t.Fatalf("expected all three artifacts, got %+v %v", as, err)
	}
	var oldArt *store.Artifact
	for i := range as {
		j, err := e.f.Store.JobByID(ctx, as[i].JobID)
		if err != nil {
			t.Fatal(err)
		}
		if j.Archived {
			oldArt = &as[i]
			if b, err := os.ReadFile(as[i].Path); err != nil || string(b) != "run\n" {
				t.Errorf("old artifact on disk: %q, %v", b, err)
			}
		}
	}
	if oldArt == nil {
		t.Fatal("missing archived attempt artifact")
	}
	resp, err := http.Get(fmt.Sprintf("%s/api/v1/repos/admin/app/artifacts/%d", e.srv.URL, oldArt.ID))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "run\n" {
		t.Errorf("old artifact via API: %d %q", resp.StatusCode, body)
	}
}

// TestDeletedRepoLeavesNothing: a deleted repository's logs and artifacts are
// removed, and nothing of its jobs, tokens included, passes to later jobs.
func TestDeletedRepoLeavesNothing(t *testing.T) {
	t.Parallel()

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
	j, err := e.f.ClaimJob(ctx, x.ID, nil) // now running: its token is valid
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
	t.Parallel()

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
	t.Parallel()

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
	t.Parallel()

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
	// A runner that reports docker-socket without a repo allowlist is refused,
	// and cannot clear that sticky high-risk marker on a later claim.
	sockTok, err := f.Store.CreateRunner(ctx, "sock-runner", nil)
	if err != nil {
		t.Fatal(err)
	}
	postAs := func(token, path, body string, want int) {
		t.Helper()
		req, err := http.NewRequest("POST", e.srv.URL+"/api/v1/runner/"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: got %d want %d", path, resp.StatusCode, want)
		}
	}
	postAs(sockTok, "claim", `{"protocol":2,"labels":["docker-socket"]}`, 400)
	postAs(sockTok, "claim", `{"protocol":2,"labels":["docker"]}`, 400)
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
	if p.Attempt != 2 || p.JobID == old.ID {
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
	base = fmt.Sprintf("jobs/%d/", p.JobID)
	post(base+"finish?attempt=1", `{"status":"success"}`, 400, nil)
	post(base+"finish?attempt=2", `{"status":"success"}`, 204, nil)
}

// TestRetryCell verifies automatic retry:, single-job retry across API and
// authorization, preserving earlier attempt logs & artifacts, and backup/restore.
func TestRetryCell(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.CI.RunnerRepos = map[string][]string{"test-shell": {"admin/app"}} })
	ctx := t.Context()
	defer e.startRunner(t, "shell")()
	r, work, url := pushRepo(t, e)
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": `on: {push: {branches: [x]}}
jobs:
  test:
    image: a
    matrix: {cell: [ok, flaky]}
    retry: 1
    artifacts: [out.txt]
    steps:
      - 'echo attempt-$FRG_ATTEMPT > out.txt; echo attempt-$FRG_ATTEMPT; test "$MATRIX_CELL" = ok || test "$FRG_ATTEMPT" -ge 3'
  check: {image: a, needs: test, steps: ['echo checked']}
`})
	run := lastRun(t, e, r, "refs/heads/x")
	e.waitRun("admin/app", run.Number, store.StatusFailure)
	history, err := e.f.Store.JobHistory(ctx, run.ID)
	if err != nil || len(history) != 4 || history[1].Attempt != 2 || history[2].Status != store.StatusSkipped || !history[3].Archived {
		t.Fatalf("history: %+v %v", history, err)
	}
	// Authorization: anonymous and read-only users cannot retry.
	if _, err := e.f.RetryJob(ctx, nil, r, run, history[1].ID); err != forge.ErrForbidden {
		t.Errorf("anonymous retry: %v", err)
	}
	reader, err := e.f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.RetryJob(ctx, reader, r, run, history[1].ID); err != forge.ErrForbidden {
		t.Errorf("non-writer retry: %v", err)
	}

	path := fmt.Sprintf("/api/v1/repos/admin/app/runs/%d", run.Number)
	retry := func(id int64, out any) int {
		return e.api("POST", fmt.Sprintf("%s/jobs/%d/retry", path, id), nil, out)
	}
	if c := retry(history[3].ID, nil); c != 404 {
		t.Errorf("retried archived attempt: %d", c)
	}
	var retried struct {
		ID      int64
		Attempt int
	}
	if c := retry(history[1].ID, &retried); c != 202 || retried.ID == 0 || retried.Attempt != 3 {
		t.Fatalf("retry: %d %+v", c, retried)
	}
	e.waitRun("admin/app", run.Number, store.StatusSuccess)

	var got struct {
		Jobs []struct {
			ID      int64
			Attempt int
		}
		Previous []struct {
			ID     int64
			Runner string
		} `json:"previous_attempts"`
	}
	if c := e.api("GET", path, nil, &got); c != 200 || len(got.Jobs) != 3 || got.Jobs[0].ID != history[0].ID || got.Jobs[1].Attempt != 3 || len(got.Previous) != 3 {
		t.Fatalf("run after retry: %d %+v", c, got)
	}
	// Old attempt log is readable via HTTP API.
	logReq, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/repos/admin/app/jobs/%d/log", e.srv.URL, history[3].ID), nil)
	logReq.Header.Set("Authorization", "Bearer "+e.token)
	logResp, err := http.DefaultClient.Do(logReq)
	if err != nil {
		t.Fatal(err)
	}
	logBody, _ := io.ReadAll(logResp.Body)
	logResp.Body.Close()
	if logResp.StatusCode != 200 || !strings.Contains(string(logBody), "attempt-1") {
		t.Fatalf("old attempt log via API: %d %q", logResp.StatusCode, logBody)
	}

	// Verify SSH CLI reads previous attempts, old logs (by ID and --attempt), and artifacts.
	cli := func(line ...string) string {
		var out bytes.Buffer
		c := &sshd.CLI{F: e.f, User: e.admin, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx}
		if code := c.Run(line); code != 0 {
			t.Fatalf("cli %v: exit %d (%s)", line, code, out.String())
		}
		return out.String()
	}
	has(t, "ci view", cli("ci", "view", "admin/app", fmt.Sprint(run.Number)), "(previous)", "Artifact")
	has(t, "ci logs by old id", cli("ci", "logs", "admin/app", fmt.Sprint(run.Number), fmt.Sprint(history[3].ID)), "attempt-1")
	has(t, "ci logs --attempt 1", cli("ci", "logs", "--attempt", "1", "admin/app", fmt.Sprint(run.Number), "test (cell=flaky)"), "attempt-1")

	// Verify Web UI shows previous attempts, lets users read old attempt logs,
	// and lets a signed-in writer retry a job while blocking non-writers.
	webAdmin := e.signIn(t, e.admin)
	code, body, _ := webAdmin.get(fmt.Sprintf("/admin/app/runs/%d", run.Number))
	if code != 200 {
		t.Fatalf("web run page: %d", code)
	}
	has(t, "web run page", body, "(previous)", "attempt 3", "Retry job")
	code, oldBody, _ := webAdmin.get(fmt.Sprintf("/admin/app/runs/%d?job=%d", run.Number, history[3].ID))
	if code != 200 {
		t.Fatalf("web old attempt page: %d", code)
	}
	has(t, "web old attempt log", oldBody, "attempt-1", "(previous)")
	webReader := e.signIn(t, reader)
	if c, _, _ := webReader.post(fmt.Sprintf("/admin/app/runs/%d/retry", run.Number), "job", fmt.Sprint(retried.ID)); c != 403 {
		t.Errorf("web retry by non-writer: %d", c)
	}

	// Verify TUI lists previous attempts and current retried attempts.
	tc := &tui.Ctx{F: e.f, User: e.admin, St: tui.NewStyles(colorprofile.Ascii, true), Ctx: ctx}
	curRun, _ := e.f.Store.RunByNumber(ctx, r.ID, run.Number)
	app := tui.New(tc, tui.NewRunPage(tc, r, curRun))
	t.Cleanup(app.Close)
	app.Update(tea.WindowSizeMsg{Width: 220, Height: 40})
	app.Init()
	has(t, "TUI previous attempts", app.View().Content, "(previous #", "attempt 2")

	// Verify SSH CLI `ci retry` starts attempt 4 of flaky cell.
	has(t, "ci retry", cli("ci", "retry", "admin/app", fmt.Sprint(run.Number), fmt.Sprint(retried.ID)), "attempt 4")
	e.waitRun("admin/app", run.Number, store.StatusSuccess)
	// Verify Web UI Retry job form starts attempt 5 of flaky cell.
	jobsAfterCLI, _ := e.f.Store.Jobs(ctx, run.ID)
	if c, _, at := webAdmin.post(fmt.Sprintf("/admin/app/runs/%d/retry", run.Number), "job", fmt.Sprint(jobsAfterCLI[1].ID)); c != 200 || !strings.Contains(at, "?job=") {
		t.Fatalf("web retry: %d at %s", c, at)
	}
	e.waitRun("admin/app", run.Number, store.StatusSuccess)

	// Backup and restore must preserve all attempts' logs and artifacts cleanly.
	var archive bytes.Buffer
	res, err := forge.Backup(ctx, e.f.Cfg, zerolog.Nop(), &archive, forge.BackupOptions{Keys: true})
	if err != nil || len(res.Problems) > 0 {
		t.Fatalf("backup: %+v %v", res, err)
	}
	cfg := elsewhere(t)
	rres, err := forge.Restore(ctx, cfg, zerolog.Nop(), bytes.NewReader(archive.Bytes()), forge.RestoreOptions{})
	if err != nil || len(rres.Problems) > 0 {
		t.Fatalf("restore: %+v %v", rres, err)
	}
	vres, err := forge.VerifyData(ctx, cfg, zerolog.Nop())
	if err != nil || len(vres.Problems) > 0 {
		t.Fatalf("verify restored: %+v %v", vres, err)
	}
	restored, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if b, err := restored.Logs.Read(history[3].ID); err != nil || !strings.Contains(string(b), "attempt-1") {
		t.Errorf("restored old attempt log: %q %v", b, err)
	}
	if b, err := restored.Logs.Read(retried.ID); err != nil || !strings.Contains(string(b), "attempt-3") {
		t.Errorf("restored latest attempt log: %q %v", b, err)
	}
	restoredArts, err := restored.Store.RunArtifacts(ctx, run.ID)
	if err != nil || len(restoredArts) < 4 {
		t.Fatalf("restored artifacts: %+v %v", restoredArts, err)
	}
	for _, a := range restoredArts {
		if _, err := os.Stat(restored.ArtifactPath(&a)); err != nil {
			t.Errorf("restored artifact %d (job %d) missing: %v", a.ID, a.JobID, err)
		}
	}
}

func TestManualAndDelayedJobsE2E(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.CI.RunnerRepos = map[string][]string{"test-shell": {"admin/app"}} })
	ctx := t.Context()
	defer e.startRunner(t, "shell")()

	loopCtx, stopLoop := context.WithCancel(ctx)
	loopDone := make(chan struct{})
	go func() { e.f.CI.Loop(loopCtx); close(loopDone) }()
	t.Cleanup(func() { stopLoop(); <-loopDone })

	r, work, url := pushRepo(t, e)
	reader, _ := e.f.Store.CreateUser(ctx, "reader", false, false)
	readerTok, _ := e.f.Store.CreateAccessToken(ctx, reader.ID, "r")
	if err := e.f.Store.SetCollaborator(ctx, r.ID, reader.ID, "read"); err != nil {
		t.Fatal(err)
	}
	readerAPI := &env{t: t, f: e.f, srv: e.srv, token: readerTok}

	pushFiles(t, work, url, "x", map[string]string{".frg.yml": `name: deploy-flow
on:
  push:
    branches: [x]
jobs:
  build:
    image: alpine:3
    steps: ["echo built"]
  deploy:
    image: alpine:3
    needs: [build]
    when: manual
    steps: ["echo deployed"]
  cooldown:
    image: alpine:3
    needs: [deploy]
    delay: 1s
    steps: ["echo cooled"]
  verify:
    image: alpine:3
    needs: [cooldown]
    steps: ["echo verified"]
`})

	run := lastRun(t, e, r, "refs/heads/x")
	// Wait until build finishes and deploy enters manual state.
	var jobs []*store.Job
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var err error
		jobs, err = e.f.Store.Jobs(ctx, run.ID)
		if err == nil && len(jobs) == 4 && jobs[0].Status == store.StatusSuccess && jobs[1].Status == store.StatusManual {
			break
		}
	}
	if len(jobs) != 4 || jobs[0].Status != store.StatusSuccess || jobs[1].Status != store.StatusManual || jobs[2].Status != store.StatusBlocked || jobs[3].Status != store.StatusBlocked {
		t.Fatalf("unexpected jobs while waiting: %+v", jobs)
	}
	curRun, _ := e.f.Store.RunByID(ctx, run.ID)
	if curRun.Status != store.StatusRunning {
		t.Fatalf("run status while manual job waits = %q, want running", curRun.Status)
	}

	// API GET run reports manual status and waiting message.
	var apiRun struct {
		Status string `json:"status"`
		Jobs   []struct {
			ID       int64      `json:"id"`
			Key      string     `json:"key"`
			Status   string     `json:"status"`
			ManualBy string     `json:"manual_by"`
			DueAt    *time.Time `json:"due_at"`
			Waiting  string     `json:"waiting"`
		} `json:"jobs"`
	}
	if c := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d", run.Number), nil, &apiRun); c != 200 {
		t.Fatalf("GET run: %d", c)
	}
	if apiRun.Status != store.StatusRunning || len(apiRun.Jobs) != 4 || apiRun.Jobs[1].Status != store.StatusManual || !strings.Contains(apiRun.Jobs[1].Waiting, "Waiting for a writer") {
		t.Fatalf("api run while manual waits: %+v", apiRun)
	}

	// Read-only user cannot start manual job via API, Web UI, or SSH CLI.
	startPath := fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/start", run.Number, jobs[1].ID)
	if c := readerAPI.api("POST", startPath, nil, nil); c != 403 {
		t.Errorf("reader API start: %d, want 403", c)
	}
	webReader := e.signIn(t, reader)
	if c, _, _ := webReader.post(fmt.Sprintf("/admin/app/runs/%d/start", run.Number), "job", fmt.Sprint(jobs[1].ID)); c != 403 {
		t.Errorf("reader web start: %d, want 403", c)
	}
	cliRun := func(u *store.User, args ...string) (string, int) {
		var out bytes.Buffer
		c := &sshd.CLI{F: e.f, User: u, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx}
		code := c.Run(args)
		return out.String(), code
	}
	if out, code := cliRun(reader, "ci", "start", "admin/app", fmt.Sprint(run.Number), "deploy"); code == 0 {
		t.Errorf("reader SSH CLI start succeeded: %s", out)
	}

	// Web UI shows manual status and Start job button for writer, not for reader.
	webAdmin := e.signIn(t, e.admin)
	code, adminBody, _ := webAdmin.get(fmt.Sprintf("/admin/app/runs/%d?job=%d", run.Number, jobs[1].ID))
	if code != 200 {
		t.Fatalf("web run page: %d", code)
	}
	has(t, "web manual run page (writer)", adminBody, "manual", "Waiting for a writer to start this job.", "Start job")
	_, readerBody, _ := webReader.get(fmt.Sprintf("/admin/app/runs/%d?job=%d", run.Number, jobs[1].ID))
	if strings.Contains(readerBody, "Start job") {
		t.Error("read-only user saw Start job button")
	}

	// SSH CLI ci view shows manual waiting reason.
	viewOut, viewCode := cliRun(e.admin, "ci", "view", "admin/app", fmt.Sprint(run.Number))
	if viewCode != 0 {
		t.Fatalf("ci view exit %d: %s", viewCode, viewOut)
	}
	has(t, "ci view waiting", viewOut, "manual", "Waiting for a writer to start this job.")

	// TUI displays manual waiting status.
	tc := &tui.Ctx{F: e.f, User: e.admin, St: tui.NewStyles(colorprofile.Ascii, true), Ctx: ctx}
	app := tui.New(tc, tui.NewRunPage(tc, r, curRun))
	t.Cleanup(app.Close)
	app.Update(tea.WindowSizeMsg{Width: 200, Height: 35})
	app.Init()
	has(t, "TUI manual job", app.View().Content, "manual", "start job")

	// Start manual job via REST API; verify 202 + manual_by recorded, then delayed job fires via timer and unblocks verify.
	var startedDTO struct {
		Status   string `json:"status"`
		ManualBy string `json:"manual_by"`
	}
	if c := e.api("POST", startPath, nil, &startedDTO); c != 202 {
		t.Fatalf("API start: %d", c)
	}
	if startedDTO.ManualBy != "admin" {
		t.Fatalf("started DTO: %+v", startedDTO)
	}

	e.waitRun("admin/app", run.Number, store.StatusSuccess)

	// Verify API, Web UI, SSH CLI, and audit events all record who started the job and due_at on delayed job.
	if c := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d", run.Number), nil, &apiRun); c != 200 {
		t.Fatalf("GET finished run: %d", c)
	}
	if apiRun.Jobs[1].ManualBy != "admin" || apiRun.Jobs[2].DueAt == nil || apiRun.Jobs[3].Status != store.StatusSuccess {
		t.Fatalf("finished API jobs: %+v", apiRun.Jobs)
	}
	_, doneBody, _ := webAdmin.get(fmt.Sprintf("/admin/app/runs/%d?job=%d", run.Number, jobs[1].ID))
	has(t, "web started by", doneBody, "started by admin")
	viewDone, viewDoneCode := cliRun(e.admin, "ci", "view", "admin/app", fmt.Sprint(run.Number))
	if viewDoneCode != 0 {
		t.Fatalf("ci view finished exit %d: %s", viewDoneCode, viewDone)
	}
	has(t, "ci view started by", viewDone, "started by admin")

	// Rerun: start manual job via SSH CLI `ci start` by key name, then let delayed job run to completion.
	if err := e.f.RerunRun(ctx, e.admin, r, curRun, false); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		js, _ := e.f.Store.Jobs(ctx, run.ID)
		if len(js) == 4 && js[1].Status == store.StatusManual {
			break
		}
	}
	startOut, startCode := cliRun(e.admin, "ci", "start", "admin/app", fmt.Sprint(run.Number), "deploy")
	if startCode != 0 {
		t.Fatalf("ci start exit %d: %s", startCode, startOut)
	}
	has(t, "ci start output", startOut, "deploy", "queued")
	e.waitRun("admin/app", run.Number, store.StatusSuccess)

	// Rerun again: start manual job via Web UI form.
	if err := e.f.RerunRun(ctx, e.admin, r, curRun, false); err != nil {
		t.Fatal(err)
	}
	var jsWeb []*store.Job
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		jsWeb, _ = e.f.Store.Jobs(ctx, run.ID)
		if len(jsWeb) == 4 && jsWeb[1].Status == store.StatusManual {
			break
		}
	}
	if c, _, at := webAdmin.post(fmt.Sprintf("/admin/app/runs/%d/start", run.Number), "job", fmt.Sprint(jsWeb[1].ID)); c != 200 || !strings.Contains(at, "?job=") {
		t.Fatalf("web start: %d at %s", c, at)
	}
	e.waitRun("admin/app", run.Number, store.StatusSuccess)

	// Fork PR with manual job cannot bypass approval.
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := e.f.Store.CreateAccessToken(ctx, bob.ID, "b")
	fork, err := e.f.Fork(ctx, bob, r, "bob")
	if err != nil {
		t.Fatal(err)
	}
	git(t, work, "checkout", "-q", "-b", "fork-pr")
	os.WriteFile(filepath.Join(work, ".frg.yml"), []byte("name: pr-gate\non: {pull_request: {}}\njobs: {gate: {image: alpine:3, when: manual, steps: ['echo ok']}}\n"), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "fork pr")
	e.pushAs(t, work, "bob", bobTok, "bob/app", "fork-pr")
	if _, err := e.f.OpenPR(ctx, bob, r, "x", fork, "fork-pr", "fork pr", ""); err != nil {
		t.Fatal(err)
	}
	held := e.waitRun("admin/app", run.Number+1, store.StatusApproval)
	// Cannot start manual job before approving the fork PR run.
	if c := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/start", run.Number+1, held.Jobs[0].ID), nil, nil); c < 400 {
		t.Fatalf("started manual job on unapproved fork PR: %d", c)
	}
	// Approve PR run -> enters manual -> start -> completes without secrets (fork: true).
	if c := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/approve", run.Number+1), nil, nil); c != 202 {
		t.Fatalf("approve fork PR: %d", c)
	}
	if j, err := e.f.Store.JobByID(ctx, held.Jobs[0].ID); err != nil || j.Status != store.StatusManual {
		t.Fatalf("after approve: %+v %v", j, err)
	}
	if c := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/start", run.Number+1, held.Jobs[0].ID), nil, nil); c != 202 {
		t.Fatalf("start approved fork manual job: %d", c)
	}
	e.finishFork(r, run.Number+1)
	e.waitRun("admin/app", run.Number+1, store.StatusSuccess)
	jFork, _ := e.f.Store.JobByID(ctx, held.Jobs[0].ID)
	if !strings.Contains(jFork.Spec, `"fork":true`) || jFork.ManualBy != "admin" {
		t.Fatalf("fork manual job lost fork flag or starter: %+v", jFork)
	}
}
