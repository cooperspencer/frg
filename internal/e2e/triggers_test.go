package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
)

type triggerEnv struct {
	t      *testing.T
	f      *forge.Forge
	srv    *httptest.Server
	owner  *store.User
	writer *store.User
	reader *store.User
	tokens map[string]string
}

func newTriggerEnv(t *testing.T, runnerRepos []string) *triggerEnv {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Web.Enabled = true
	cfg.CI.StaleSeconds = 30
	cfg.CI.RunnerRepos = map[string][]string{"test-shell": runnerRepos}
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(web.New(f).Handler())
	cfg.HTTP.PublicURL = srv.URL
	t.Cleanup(func() { srv.Close(); f.Close() })

	ctx := context.Background()
	owner, err := f.Store.CreateUser(ctx, "owner", true, false)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := f.Store.CreateUser(ctx, "writer", false, false)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := f.Store.CreateUser(ctx, "reader", false, false)
	if err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{}
	for _, u := range []*store.User{owner, writer, reader} {
		tok, err := f.Store.CreateAccessToken(ctx, u.ID, "test")
		if err != nil {
			t.Fatal(err)
		}
		tokens[u.Name] = tok
	}
	return &triggerEnv{t: t, f: f, srv: srv, owner: owner, writer: writer, reader: reader, tokens: tokens}
}

func (e *triggerEnv) startShellRunner() {
	e.t.Helper()
	tok, err := e.f.Store.CreateRunner(context.Background(), "test-shell", []string{"shell"})
	if err != nil {
		e.t.Fatal(err)
	}
	r, err := runner.New(runner.Config{
		Server: e.srv.URL, Token: tok, Executor: "shell", Concurrency: 4, WorkDir: e.t.TempDir(), Labels: []string{"shell"},
	}, zerolog.Nop())
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	e.t.Cleanup(func() { cancel(); <-done })
}

func (e *triggerEnv) waitRun(repoID, runID int64) *store.Run {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		r, err := e.f.Store.RunByID(context.Background(), runID)
		if err != nil {
			e.t.Fatal(err)
		}
		if store.IsTerminal(r.Status) {
			return r
		}
		time.Sleep(50 * time.Millisecond)
	}
	r, _ := e.f.Store.RunByID(context.Background(), runID)
	jobs, _ := e.f.Store.Jobs(context.Background(), runID)
	e.t.Fatalf("run #%d (id=%d repo=%d) did not finish in time; status=%v jobs=%+v", r.Number, runID, repoID, r.Status, jobs)
	return nil
}

func (e *triggerEnv) apiGet(user, path string, out any) int {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
	if tok := e.tokens[user]; tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			e.t.Fatalf("GET %s: %v (%s)", path, err, b)
		}
	}
	return resp.StatusCode
}

type triggerRunAPI struct {
	Number          int64  `json:"number"`
	Pipeline        string `json:"pipeline"`
	Status          string `json:"status"`
	Trigger         string `json:"trigger"`
	ParentRunID     int64  `json:"parent_run_id"`
	ParentRepo      string `json:"parent_repo"`
	ParentRunNumber int64  `json:"parent_run_number"`
	Jobs            []struct {
		ID             int64  `json:"id"`
		Key            string `json:"key"`
		Name           string `json:"name"`
		Status         string `json:"status"`
		ChildRunID     int64  `json:"child_run_id"`
		ChildRepo      string `json:"child_repo"`
		ChildRunNumber int64  `json:"child_run_number"`
		ChildStatus    string `json:"child_status"`
	} `json:"jobs"`
}

func TestChildPipelineDependPassFailRetryAndUI(t *testing.T) {
	t.Parallel()

	e := newTriggerEnv(t, []string{"owner/app"})
	ctx := context.Background()
	repo, err := e.f.CreateRepo(ctx, e.owner, "", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	sig := gitx.Signature{Name: "owner", Email: "owner@example.org"}
	sha, err := e.f.Git(repo).WriteFiles(ctx, "main", map[string][]byte{
		".frg.yml": []byte(`
name: main-ci
jobs:
  build:
    image: shell
    runs-on: shell
    steps:
      - echo "building"
  child:
    needs: [build]
    trigger:
      include: ci/child.yml
      strategy: depend
      inputs:
        TARGET: linux
  after:
    needs: [child]
    image: shell
    runs-on: shell
    steps:
      - echo "after child succeeded"
`),
		"ci/child.yml": []byte(`
name: child-ci
jobs:
  verify:
    image: shell
    runs-on: shell
    steps:
      - echo "TARGET=$INPUT_TARGET UPSTREAM=$FRG_UPSTREAM_REPO#$FRG_UPSTREAM_RUN@$FRG_UPSTREAM_SHA"
`),
	}, "initial child pipeline", sig, "")
	if err != nil {
		t.Fatal(err)
	}

	e.startShellRunner()

	// Trigger parent run.
	runs, err := e.f.TriggerManual(ctx, e.owner, repo, "main", "main-ci")
	if err != nil || len(runs) != 1 {
		t.Fatalf("TriggerManual: %v %v", runs, err)
	}
	parent := e.waitRun(repo.ID, runs[0].ID)
	if parent.Status != store.StatusSuccess {
		t.Fatalf("parent status = %s, want success", parent.Status)
	}
	parentJobs, _ := e.f.Store.Jobs(ctx, parent.ID)
	var childJob, afterJob *store.Job
	for _, j := range parentJobs {
		switch j.Key {
		case "child":
			childJob = j
		case "after":
			afterJob = j
		}
	}
	if childJob == nil || childJob.Status != store.StatusSuccess || childJob.ChildRunID == 0 {
		t.Fatalf("child trigger job = %+v", childJob)
	}
	if afterJob == nil || afterJob.Status != store.StatusSuccess {
		t.Fatalf("after job = %+v", afterJob)
	}

	childRun, err := e.f.Store.RunByID(ctx, childJob.ChildRunID)
	if err != nil {
		t.Fatal(err)
	}
	if childRun.Status != store.StatusSuccess || childRun.ParentRunID != parent.ID || childRun.ParentJobID != childJob.ID || childRun.Depth != 1 || childRun.SHA != sha {
		t.Fatalf("unexpected child run: %+v", childRun)
	}
	childJobs, _ := e.f.Store.Jobs(ctx, childRun.ID)
	if len(childJobs) != 1 {
		t.Fatalf("child jobs = %+v", childJobs)
	}
	logBytes, _ := e.f.Logs.Read(childJobs[0].ID)
	wantLog := fmt.Sprintf("TARGET=linux UPSTREAM=owner/app#%d@%s", parent.Number, sha)
	if !strings.Contains(string(logBytes), wantLog) {
		t.Fatalf("child log missing %q:\n%s", wantLog, logBytes)
	}

	// Verify REST API exposes parent & child fields.
	var parentDTO triggerRunAPI
	if code := e.apiGet("owner", fmt.Sprintf("/api/v1/repos/owner/app/runs/%d", parent.Number), &parentDTO); code != 200 {
		t.Fatalf("GET parent run: %d", code)
	}
	foundChildDTO := false
	for _, j := range parentDTO.Jobs {
		if j.Key == "child" {
			foundChildDTO = true
			if j.ChildRunID != childRun.ID || j.ChildRepo != "owner/app" || j.ChildRunNumber != childRun.Number || j.ChildStatus != store.StatusSuccess {
				t.Fatalf("parent job DTO child fields = %+v", j)
			}
		}
	}
	if !foundChildDTO {
		t.Fatalf("child job missing in parent DTO: %+v", parentDTO)
	}
	var childDTO triggerRunAPI
	if code := e.apiGet("owner", fmt.Sprintf("/api/v1/repos/owner/app/runs/%d", childRun.Number), &childDTO); code != 200 {
		t.Fatalf("GET child run: %d", code)
	}
	if childDTO.ParentRunID != parent.ID || childDTO.ParentRepo != "owner/app" || childDTO.ParentRunNumber != parent.Number {
		t.Fatalf("child run DTO parent fields = %+v", childDTO)
	}

	// Verify SSH CLI ci view shows parent & child links.
	var out bytes.Buffer
	cli := sshd.CLI{Ctx: ctx, F: e.f, User: e.owner, Out: &out, Err: &out}
	if code := cli.Run([]string{"ci", "view", "owner/app", fmt.Sprint(parent.Number)}); code != 0 {
		t.Fatalf("ci view parent exit=%d:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), fmt.Sprintf("triggered owner/app #%d (child-ci, success)", childRun.Number)) {
		t.Fatalf("ci view parent missing child link:\n%s", out.String())
	}
	out.Reset()
	if code := cli.Run([]string{"ci", "view", "owner/app", fmt.Sprint(childRun.Number)}); code != 0 {
		t.Fatalf("ci view child exit=%d:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), fmt.Sprintf("parent: owner/app #%d (main-ci, success)", parent.Number)) {
		t.Fatalf("ci view child missing parent link:\n%s", out.String())
	}

	// Verify Web UI renders parent banner & clickable child link.
	e.f.Cfg.AnonymousRead = true
	resp, err := http.Get(fmt.Sprintf("%s/owner/app/runs/%d?job=%d", e.srv.URL, parent.Number, childJob.ID))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), fmt.Sprintf("/owner/app/runs/%d", childRun.Number)) {
		t.Fatalf("Web UI parent run missing child link (%d):\n%s", resp.StatusCode, body)
	}
	resp, err = http.Get(fmt.Sprintf("%s/owner/app/runs/%d", e.srv.URL, childRun.Number))
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Triggered by parent run") || !strings.Contains(string(body), fmt.Sprintf("/owner/app/runs/%d", parent.Number)) {
		t.Fatalf("Web UI child run missing parent banner (%d):\n%s", resp.StatusCode, body)
	}

	// Verify TUI RunPage renders parent and child run info.
	st := tui.NewStyles(colorprofile.Ascii, true)
	t.Cleanup(st.Close)
	tctx := &tui.Ctx{F: e.f, User: e.owner, St: st, Ctx: ctx}
	pPage := tui.NewRunPage(tctx, repo, parent)
	t.Cleanup(pPage.Close)
	pPage.SetSize(140, 24)
	pPage.Init()
	if v := ansi.Strip(pPage.View()); !strings.Contains(v, fmt.Sprintf("#%d", childRun.Number)) {
		t.Fatalf("TUI parent run view missing child link:\n%s", v)
	}
	cPage := tui.NewRunPage(tctx, repo, childRun)
	t.Cleanup(cPage.Close)
	cPage.SetSize(140, 24)
	cPage.Init()
	if v := ansi.Strip(cPage.View()); !strings.Contains(v, fmt.Sprintf("parent #%d", parent.Number)) {
		t.Fatalf("TUI child run view missing parent link:\n%s", v)
	}

	// Now test failure propagation: failing child fails parent trigger job & skips downstream job.
	sha2, err := e.f.Git(repo).WriteFiles(ctx, "main", map[string][]byte{
		".frg.yml": []byte(`
name: main-ci
jobs:
  child:
    trigger:
      include: ci/fail.yml
      strategy: depend
  after:
    needs: [child]
    image: shell
    runs-on: shell
    steps: [echo should-not-run]
`),
		"ci/fail.yml": []byte(`
name: fail-ci
jobs:
  boom:
    image: shell
    runs-on: shell
    steps: [exit 1]
`),
	}, "failing child", sig, sha)
	if err != nil {
		t.Fatal(err)
	}
	runs2, err := e.f.TriggerManual(ctx, e.owner, repo, sha2, "main-ci")
	if err != nil || len(runs2) != 1 {
		t.Fatalf("TriggerManual fail: %v %v", runs2, err)
	}
	parent2 := e.waitRun(repo.ID, runs2[0].ID)
	if parent2.Status != store.StatusFailure {
		t.Fatalf("parent2 status = %s, want failure", parent2.Status)
	}
	p2Jobs, _ := e.f.Store.Jobs(ctx, parent2.ID)
	var p2Child, p2After *store.Job
	for _, j := range p2Jobs {
		if j.Key == "child" {
			p2Child = j
		} else if j.Key == "after" {
			p2After = j
		}
	}
	if p2Child == nil || p2Child.Status != store.StatusFailure || p2After == nil || p2After.Status != store.StatusSkipped {
		t.Fatalf("expected child=failure after=skipped, got child=%+v after=%+v", p2Child, p2After)
	}
	oldChildRunID := p2Child.ChildRunID

	// Retrying the failed trigger job launches a fresh child run attempt cleanly.
	retried, err := e.f.RetryJob(ctx, e.owner, repo, parent2, p2Child.ID)
	if err != nil {
		t.Fatalf("RetryJob: %v", err)
	}
	parent2After := e.waitRun(repo.ID, parent2.ID)
	if parent2After.Status != store.StatusFailure {
		t.Fatalf("retried parent2 status = %s, want failure", parent2After.Status)
	}
	retriedNow, _ := e.f.Store.JobByID(ctx, retried.ID)
	if retriedNow.Attempt != 2 || retriedNow.ChildRunID == 0 || retriedNow.ChildRunID == oldChildRunID {
		t.Fatalf("retried trigger job should create fresh child run: old=%d now=%+v", oldChildRunID, retriedNow)
	}

	// Verify ci lint catches syntax error inside local trigger.include target!
	sha3, err := e.f.Git(repo).WriteFiles(ctx, "main", map[string][]byte{
		".frg.yml": []byte(`
jobs:
  child:
    trigger:
      include: ci/broken.yml
      strategy: depend
`),
		"ci/broken.yml": []byte(`
jobs:
  bad:
    image: alpine
    unknown_field: 123
    steps: [echo hi]
`),
	}, "broken child syntax", sig, sha2)
	if err != nil {
		t.Fatal(err)
	}
	_, lintErrs := e.f.CI.LintPipelines(ctx, e.f.Git(repo), sha3)
	if err := lintErrs["ci/broken.yml"]; err == nil || !strings.Contains(err.Error(), "unknown key") {
		t.Fatalf("LintPipelines should report syntax error in ci/broken.yml, got: %v", lintErrs)
	}
}

func TestChildPipelineFireAndForget(t *testing.T) {
	t.Parallel()

	e := newTriggerEnv(t, []string{"owner/app"})
	ctx := context.Background()
	repo, err := e.f.CreateRepo(ctx, e.owner, "", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	sig := gitx.Signature{Name: "owner", Email: "owner@example.org"}
	if _, err := e.f.Git(repo).WriteFiles(ctx, "main", map[string][]byte{
		".frg.yml": []byte(`
name: parent
jobs:
  fire:
    trigger:
      include: ci/child.yml
      strategy: fire
  after:
    needs: [fire]
    image: shell
    runs-on: shell
    steps: [echo parent-done]
`),
		"ci/child.yml": []byte(`
name: child
jobs:
  never_claimed:
    image: shell
    runs-on: [nonexistent-runner-label]
    steps: [echo never]
`),
	}, "fire and forget", sig, ""); err != nil {
		t.Fatal(err)
	}
	e.startShellRunner()

	runs, err := e.f.TriggerManual(ctx, e.owner, repo, "main", "parent")
	if err != nil || len(runs) != 1 {
		t.Fatalf("TriggerManual: %v %v", runs, err)
	}
	// Parent finishes even though child's job is still queued (no matching runner)!
	parent := e.waitRun(repo.ID, runs[0].ID)
	if parent.Status != store.StatusSuccess {
		t.Fatalf("fire-and-forget parent status = %s, want success", parent.Status)
	}
	pJobs, _ := e.f.Store.Jobs(ctx, parent.ID)
	var fireJob *store.Job
	for _, j := range pJobs {
		if j.Key == "fire" {
			fireJob = j
		}
	}
	if fireJob == nil || fireJob.ChildRunID == 0 {
		t.Fatalf("fire job missing child run: %+v", fireJob)
	}
	childRun, _ := e.f.Store.RunByID(ctx, fireJob.ChildRunID)
	if childRun.Status != store.StatusPending {
		t.Fatalf("child run should still be pending (unclaimed), got %s", childRun.Status)
	}
}

func TestChildPipelineCancelCascadeAndReapSafety(t *testing.T) {
	t.Parallel()

	e := newTriggerEnv(t, []string{"owner/app"})
	ctx := context.Background()
	repo, err := e.f.CreateRepo(ctx, e.owner, "", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	sig := gitx.Signature{Name: "owner", Email: "owner@example.org"}
	if _, err := e.f.Git(repo).WriteFiles(ctx, "main", map[string][]byte{
		".frg.yml": []byte(`
name: parent
jobs:
  child:
    trigger:
      include: ci/child.yml
      strategy: depend
`),
		"ci/child.yml": []byte(`
name: child
jobs:
  wait:
    image: shell
    runs-on: [no-such-runner]
    steps: [echo wait]
`),
	}, "depend cancel test", sig, ""); err != nil {
		t.Fatal(err)
	}

	runs, err := e.f.TriggerManual(ctx, e.owner, repo, "main", "parent")
	if err != nil || len(runs) != 1 {
		t.Fatalf("TriggerManual: %v %v", runs, err)
	}
	parent, _ := e.f.Store.RunByID(ctx, runs[0].ID)
	if parent.Status != store.StatusRunning {
		t.Fatalf("parent status = %s, want running", parent.Status)
	}
	pJobs, _ := e.f.Store.Jobs(ctx, parent.ID)
	if len(pJobs) != 1 || pJobs[0].Status != store.StatusRunning || pJobs[0].ChildRunID == 0 {
		t.Fatalf("parent jobs = %+v", pJobs)
	}
	childRunID := pJobs[0].ChildRunID

	// Reap with a tiny StaleAfter MUST NOT reap the waiting depend trigger job!
	e.f.CI.StaleAfter = time.Millisecond
	time.Sleep(10 * time.Millisecond)
	e.f.CI.Reap(ctx)
	pAfterReap, _ := e.f.Store.RunByID(ctx, parent.ID)
	if pAfterReap.Status != store.StatusRunning {
		t.Fatalf("Reap incorrectly terminated waiting depend trigger run: %s", pAfterReap.Status)
	}

	// Cancel parent -> must cascade cancellation to active depend child run!
	if err := e.f.CancelRun(ctx, e.owner, repo, parent); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	childAfter, _ := e.f.Store.RunByID(ctx, childRunID)
	if childAfter.Status != store.StatusCancelled {
		t.Fatalf("child run status after parent cancel = %s, want cancelled", childAfter.Status)
	}
	parentAfter, _ := e.f.Store.RunByID(ctx, parent.ID)
	if parentAfter.Status != store.StatusCancelled {
		t.Fatalf("parent run status after cancel = %s, want cancelled", parentAfter.Status)
	}
}

func TestTriggerDepthLimitAndCycleRejection(t *testing.T) {
	t.Parallel()

	e := newTriggerEnv(t, []string{"owner/app"})
	ctx := context.Background()
	repo, err := e.f.CreateRepo(ctx, e.owner, "", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	sig := gitx.Signature{Name: "owner", Email: "owner@example.org"}

	// 1. Self-trigger cycle: .frg.yml triggers .frg.yml.
	sha1, err := e.f.Git(repo).WriteFiles(ctx, "main", map[string][]byte{
		".frg.yml": []byte(`
name: self
jobs:
  loop:
    trigger:
      include: .frg.yml
      strategy: depend
`),
	}, "self cycle", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := e.f.TriggerManual(ctx, e.owner, repo, sha1, "self")
	if err != nil || len(runs) != 1 {
		t.Fatalf("TriggerManual self: %v %v", runs, err)
	}
	r := e.waitRun(repo.ID, runs[0].ID)
	if r.Status != store.StatusFailure {
		t.Fatalf("self cycle status = %s, want failure", r.Status)
	}
	jobs, _ := e.f.Store.Jobs(ctx, r.ID)
	logBytes, _ := e.f.Logs.Read(jobs[0].ID)
	if !strings.Contains(string(logBytes), "cycle") {
		t.Fatalf("expected cycle error in log, got:\n%s", logBytes)
	}

	// 2. Mutual cycle: .frg.yml -> a.yml -> b.yml -> a.yml.
	sha2, err := e.f.Git(repo).WriteFiles(ctx, "main", map[string][]byte{
		".frg.yml": []byte("name: root\njobs:\n  go:\n    trigger: {include: a.yml, strategy: depend}\n"),
		"a.yml":    []byte("name: a\njobs:\n  go:\n    trigger: {include: b.yml, strategy: depend}\n"),
		"b.yml":    []byte("name: b\njobs:\n  go:\n    trigger: {include: a.yml, strategy: depend}\n"),
	}, "mutual cycle", sig, sha1)
	if err != nil {
		t.Fatal(err)
	}
	runs2, err := e.f.TriggerManual(ctx, e.owner, repo, sha2, "root")
	if err != nil || len(runs2) != 1 {
		t.Fatalf("TriggerManual mutual: %v %v", runs2, err)
	}
	r2 := e.waitRun(repo.ID, runs2[0].ID)
	if r2.Status != store.StatusFailure {
		t.Fatalf("mutual cycle status = %s, want failure", r2.Status)
	}

	// 3. Depth cap: depth 0 -> 1 -> 2 -> 3 allowed; depth 3 -> 4 rejected!
	sha3, err := e.f.Git(repo).WriteFiles(ctx, "main", map[string][]byte{
		".frg.yml": []byte("name: d0\njobs:\n  go:\n    trigger: {include: d1.yml, strategy: depend}\n"),
		"d1.yml":   []byte("name: d1\njobs:\n  go:\n    trigger: {include: d2.yml, strategy: depend}\n"),
		"d2.yml":   []byte("name: d2\njobs:\n  go:\n    trigger: {include: d3.yml, strategy: depend}\n"),
		"d3.yml":   []byte("name: d3\njobs:\n  go:\n    trigger: {include: d4.yml, strategy: depend}\n"),
		"d4.yml":   []byte("name: d4\njobs:\n  leaf:\n    image: shell\n    runs-on: shell\n    steps: [echo leaf]\n"),
	}, "depth 4 chain", sig, sha2)
	if err != nil {
		t.Fatal(err)
	}
	runs3, err := e.f.TriggerManual(ctx, e.owner, repo, sha3, "d0")
	if err != nil || len(runs3) != 1 {
		t.Fatalf("TriggerManual depth: %v %v", runs3, err)
	}
	r3 := e.waitRun(repo.ID, runs3[0].ID)
	if r3.Status != store.StatusFailure {
		t.Fatalf("depth 4 status = %s, want failure", r3.Status)
	}
	// Walk down to depth 3 run and verify its trigger job failed with depth error.
	cur := r3
	for depth := 0; depth < ci.MaxTriggerDepth; depth++ {
		cjobs, _ := e.f.Store.Jobs(ctx, cur.ID)
		if len(cjobs) != 1 || cjobs[0].ChildRunID == 0 {
			t.Fatalf("expected child run at depth %d, got jobs=%+v", depth, cjobs)
		}
		cur, err = e.f.Store.RunByID(ctx, cjobs[0].ChildRunID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Depth != depth+1 {
			t.Fatalf("got depth %d, want %d", cur.Depth, depth+1)
		}
	}
	d3Jobs, _ := e.f.Store.Jobs(ctx, cur.ID)
	if len(d3Jobs) != 1 || d3Jobs[0].Status != store.StatusFailure || d3Jobs[0].ChildRunID != 0 {
		t.Fatalf("depth 3 job should fail without creating depth 4 run: %+v", d3Jobs)
	}
	d3Log, _ := e.f.Logs.Read(d3Jobs[0].ID)
	if !strings.Contains(string(d3Log), fmt.Sprintf("maximum trigger nesting depth (%d) exceeded", ci.MaxTriggerDepth)) {
		t.Fatalf("expected depth limit error in log, got:\n%s", d3Log)
	}
}

func TestCrossProjectTriggersAuthForkAndSecrets(t *testing.T) {
	t.Parallel()

	e := newTriggerEnv(t, []string{"owner/upstream", "owner/downstream"})
	ctx := context.Background()

	upstream, err := e.f.CreateRepo(ctx, e.owner, "", "upstream", "", true) // private upstream
	if err != nil {
		t.Fatal(err)
	}
	downstream, err := e.f.CreateRepo(ctx, e.owner, "", "downstream", "", false) // public downstream
	if err != nil {
		t.Fatal(err)
	}
	// writer has write on upstream, but only read on downstream!
	if err := e.f.Store.SetCollaborator(ctx, upstream.ID, e.writer.ID, "write"); err != nil {
		t.Fatal(err)
	}
	if err := e.f.Store.SetCollaborator(ctx, downstream.ID, e.writer.ID, "read"); err != nil {
		t.Fatal(err)
	}
	// reader has read on downstream, no access on private upstream.
	if err := e.f.Store.SetCollaborator(ctx, downstream.ID, e.reader.ID, "read"); err != nil {
		t.Fatal(err)
	}

	// Set secrets: upstream has UPSTREAM_SECRET; downstream has DOWNSTREAM_SECRET.
	if err := e.f.SetRepoSecret(ctx, e.owner, upstream, "UPSTREAM_SECRET", "top-secret-upstream", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetRepoSecret(ctx, e.owner, downstream, "DOWNSTREAM_SECRET", "downstream-val", nil); err != nil {
		t.Fatal(err)
	}
	prot := true
	if err := e.f.SetRepoSecret(ctx, e.owner, downstream, "PROD_SECRET", "prod-only-val", &prot); err != nil {
		t.Fatal(err)
	}
	// Protect downstream's main branch so only admin pushes count as protected.
	if err := e.f.SetProtection(ctx, e.owner, downstream, protect.Rule{Pattern: "main", Push: "admin"}); err != nil {
		t.Fatal(err)
	}

	sig := gitx.Signature{Name: "owner", Email: "owner@example.org"}
	if _, err := e.f.Git(downstream).WriteFiles(ctx, "main", map[string][]byte{
		".frg/pipelines/deploy.yml": []byte(`
name: deploy
jobs:
  run:
    image: shell
    runs-on: shell
    secrets: [UPSTREAM_SECRET, DOWNSTREAM_SECRET, PROD_SECRET]
    steps:
      - echo "VER=$INPUT_VERSION UP=$FRG_UPSTREAM_REPO#$FRG_UPSTREAM_RUN@$FRG_UPSTREAM_SHA"
      - test -z "$UPSTREAM_SECRET" && test "$DOWNSTREAM_SECRET" = "downstream-val" && test "$PROD_SECRET" = "prod-only-val" && echo "SECRETS_OK"
`),
	}, "downstream deploy", sig, ""); err != nil {
		t.Fatal(err)
	}
	upSHA, err := e.f.Git(upstream).WriteFiles(ctx, "main", map[string][]byte{
		".frg.yml": []byte(`
name: up
jobs:
  trigger_down:
    trigger:
      project: owner/downstream
      branch: main
      pipeline: deploy.yml
      strategy: depend
      inputs:
        VERSION: "1.2.3"
`),
	}, "upstream trigger", sig, "")
	if err != nil {
		t.Fatal(err)
	}

	e.startShellRunner()

	// 1. Authorized actor (owner has write on both repos): succeeds!
	runs, err := e.f.TriggerManual(ctx, e.owner, upstream, "main", "up")
	if err != nil || len(runs) != 1 {
		t.Fatalf("TriggerManual owner: %v %v", runs, err)
	}
	upRun := e.waitRun(upstream.ID, runs[0].ID)
	if upRun.Status != store.StatusSuccess {
		t.Fatalf("authorized cross-project parent status = %s, want success", upRun.Status)
	}
	upJobs, _ := e.f.Store.Jobs(ctx, upRun.ID)
	if len(upJobs) != 1 || upJobs[0].ChildRunID == 0 {
		t.Fatalf("upstream trigger job missing child: %+v", upJobs)
	}
	downRun, err := e.f.Store.RunByID(ctx, upJobs[0].ChildRunID)
	if err != nil {
		t.Fatal(err)
	}
	if downRun.RepoID != downstream.ID || downRun.Status != store.StatusSuccess || !downRun.Protected {
		t.Fatalf("downstream run = %+v (want protected=true, status=success)", downRun)
	}
	downJobs, _ := e.f.Store.Jobs(ctx, downRun.ID)
	downLog, _ := e.f.Logs.Read(downJobs[0].ID)
	logStr := string(downLog)
	if !strings.Contains(logStr, fmt.Sprintf("VER=1.2.3 UP=owner/upstream#%d@%s", upRun.Number, upSHA)) {
		t.Fatalf("downstream log missing inputs/upstream metadata:\n%s", logStr)
	}
	// Verify NO cross-repo secret leakage (UPSTREAM_SECRET empty), while downstream's own secrets work!
	if strings.Contains(logStr, "top-secret-upstream") {
		t.Fatalf("SECURITY FAILURE: upstream secret leaked into downstream job!\n%s", logStr)
	}
	if !strings.Contains(logStr, "SECRETS_OK") {
		t.Fatalf("unexpected secrets output:\n%s", logStr)
	}

	// Verify privacy: reader can read public downstream, CANNOT read private upstream -> parent_repo MUST be omitted!
	var downForReader triggerRunAPI
	if code := e.apiGet("reader", fmt.Sprintf("/api/v1/repos/owner/downstream/runs/%d", downRun.Number), &downForReader); code != 200 {
		t.Fatalf("GET downstream as reader: %d", code)
	}
	if downForReader.ParentRunID != 0 || downForReader.ParentRepo != "" || downForReader.ParentRunNumber != 0 {
		t.Fatalf("PRIVACY FAILURE: private parent repo leaked to reader: %+v", downForReader)
	}
	// Owner CAN see parent_repo!
	var downForOwner triggerRunAPI
	if code := e.apiGet("owner", fmt.Sprintf("/api/v1/repos/owner/downstream/runs/%d", downRun.Number), &downForOwner); code != 200 {
		t.Fatalf("GET downstream as owner: %d", code)
	}
	if downForOwner.ParentRunID != upRun.ID || downForOwner.ParentRepo != "owner/upstream" || downForOwner.ParentRunNumber != upRun.Number {
		t.Fatalf("owner should see parent link: %+v", downForOwner)
	}

	// 2. Unauthorized actor (writer has write on upstream, only read on downstream): MUST FAIL!
	beforeDownRuns, _ := e.f.Store.Runs(ctx, downstream.ID, 50)
	runsUnauth, err := e.f.TriggerManual(ctx, e.writer, upstream, "main", "up")
	if err != nil || len(runsUnauth) != 1 {
		t.Fatalf("TriggerManual writer: %v %v", runsUnauth, err)
	}
	unauthRun := e.waitRun(upstream.ID, runsUnauth[0].ID)
	if unauthRun.Status != store.StatusFailure {
		t.Fatalf("unauthorized cross-project trigger status = %s, want failure", unauthRun.Status)
	}
	unauthJobs, _ := e.f.Store.Jobs(ctx, unauthRun.ID)
	unauthLog, _ := e.f.Logs.Read(unauthJobs[0].ID)
	if !strings.Contains(string(unauthLog), "permission denied") {
		t.Fatalf("expected permission denied in log, got:\n%s", unauthLog)
	}
	afterDownRuns, _ := e.f.Store.Runs(ctx, downstream.ID, 50)
	if len(afterDownRuns) != len(beforeDownRuns) {
		t.Fatalf("unauthorized user created a downstream run! before=%d after=%d", len(beforeDownRuns), len(afterDownRuns))
	}

	// 3. Fork PR: cross-project trigger MUST be rejected, and local child pipeline MUST NOT get secrets!
	// Even if owner (who HAS write access on downstream) opens/approves a fork PR run,
	// FromFork == true must STILL block cross-project triggers and withhold secrets on child pipelines!
	forkRuns, err := e.f.CI.Dispatch(ctx, upstream, ci.Trigger{
		Kind:     "pull_request",
		Ref:      "refs/pull/1/head",
		SHA:      upSHA,
		PRNumber: 1,
		FromFork: true,
		ActorID:  e.owner.ID,
	})
	if err != nil || len(forkRuns) != 1 {
		t.Fatalf("Dispatch fork cross-project: %v %v", forkRuns, err)
	}
	forkRun := e.waitRun(upstream.ID, forkRuns[0].ID)
	if forkRun.Status != store.StatusFailure {
		t.Fatalf("fork PR cross-project status = %s, want failure", forkRun.Status)
	}
	forkJobs, _ := e.f.Store.Jobs(ctx, forkRun.ID)
	forkLog, _ := e.f.Logs.Read(forkJobs[0].ID)
	if !strings.Contains(string(forkLog), "fork pull requests") {
		t.Fatalf("expected fork PR rejection in log, got:\n%s", forkLog)
	}
	afterForkDownRuns, _ := e.f.Store.Runs(ctx, downstream.ID, 50)
	if len(afterForkDownRuns) != len(beforeDownRuns) {
		t.Fatalf("fork PR created a downstream run!")
	}

	// Also verify fork PR local child pipeline inherits IsFork and receives NO secrets!
	forkChildSHA, err := e.f.Git(upstream).WriteFiles(ctx, "fork-branch", map[string][]byte{
		".frg.yml": []byte(`
name: fork-child
jobs:
  go:
    trigger:
      include: ci/child.yml
      strategy: depend
`),
		"ci/child.yml": []byte(`
name: child
jobs:
  check:
    image: shell
    runs-on: shell
    secrets: [UPSTREAM_SECRET]
    steps:
      - echo "SECRET=[$UPSTREAM_SECRET]"
`),
	}, "fork child test", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	fcRuns, err := e.f.CI.Dispatch(ctx, upstream, ci.Trigger{
		Kind:     "pull_request",
		Ref:      "refs/pull/2/head",
		SHA:      forkChildSHA,
		PRNumber: 2,
		FromFork: true,
		ActorID:  e.owner.ID,
	})
	if err != nil || len(fcRuns) != 1 {
		t.Fatalf("Dispatch fork child: %v %v", fcRuns, err)
	}
	fcParent := e.waitRun(upstream.ID, fcRuns[0].ID)
	if fcParent.Status != store.StatusSuccess {
		t.Fatalf("fork child parent status = %s, want success", fcParent.Status)
	}
	fcParentJobs, _ := e.f.Store.Jobs(ctx, fcParent.ID)
	fcChildRun, _ := e.f.Store.RunByID(ctx, fcParentJobs[0].ChildRunID)
	if !fcChildRun.IsFork || fcChildRun.PRNumber != 2 {
		t.Fatalf("fork child did not inherit fork/PR metadata: %+v", fcChildRun)
	}
	fcChildJobs, _ := e.f.Store.Jobs(ctx, fcChildRun.ID)
	fcLog, _ := e.f.Logs.Read(fcChildJobs[0].ID)
	if strings.Contains(string(fcLog), "top-secret-upstream") || !strings.Contains(string(fcLog), "SECRET=[]") {
		t.Fatalf("SECURITY FAILURE: fork PR child pipeline received secrets!\n%s", fcLog)
	}
}
