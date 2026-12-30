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
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
)

func (e *env) apiAs(tok, method, path string, body any, out any) int {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, r)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			e.t.Fatalf("%s %s: decode %q: %v", method, path, b, err)
		}
	}
	return resp.StatusCode
}

func (e *env) cliAs(u *store.User, args ...string) (int, string) {
	var out bytes.Buffer
	c := &sshd.CLI{F: e.f, User: u, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: context.Background(), Local: true}
	return c.Run(args), out.String()
}

func waitJobStatus(t *testing.T, f *forge.Forge, runID int64, key, want string) *store.Job {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		jobs, err := f.Store.Jobs(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs {
			if j.Key == key && j.Status == want {
				return j
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	jobs, _ := f.Store.Jobs(context.Background(), runID)
	t.Fatalf("timed out waiting for job %s to reach %s; got %+v", key, want, jobs)
	return nil
}

// TestEnvironmentApprovalSecretsAndBinding verifies the full deployment
// approval lifecycle: waiting in review without releasing secrets, refusing
// unauthorized users and self-approvers, delivering environment secrets only
// after approval, binding approvals to exact commit & attempt, rejecting
// deployments, and consistent CLI/API/Web views.
func TestEnvironmentApprovalSecretsAndBinding(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	alice, err := e.f.Store.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := e.f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	aliceTok, err := e.f.Store.CreateAccessToken(ctx, alice.ID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	bobTok, err := e.f.Store.CreateAccessToken(ctx, bob.ID, "bob")
	if err != nil {
		t.Fatal(err)
	}

	r, work, url := pushRepo(t, e)
	if err := e.f.Store.SetCollaborator(ctx, r.ID, alice.ID, "write"); err != nil {
		t.Fatal(err)
	}
	if err := e.f.Store.SetCollaborator(ctx, r.ID, bob.ID, "write"); err != nil {
		t.Fatal(err)
	}

	// Configure production environment and secret via REST API.
	if code := e.api("PUT", "/api/v1/repos/admin/app/environments/production", map[string]any{
		"url":       "https://prod.example.com",
		"refs":      []string{"refs/heads/main"},
		"approvers": []string{"admin", "alice"},
	}, nil); code != 200 {
		t.Fatalf("PUT environment: %d", code)
	}
	if code := e.api("PUT", "/api/v1/repos/admin/app/environments/production/secrets/PROD_KEY", map[string]string{
		"value": "super-secret-prod-value",
	}, nil); code != 204 {
		t.Fatalf("PUT env secret: %d", code)
	}
	// Non-admin cannot configure environments or secrets.
	if code := e.apiAs(aliceTok, "PUT", "/api/v1/repos/admin/app/environments/staging", map[string]any{}, nil); code != 403 {
		t.Fatalf("non-admin PUT environment: want 403, got %d", code)
	}

	// Start a runner and verify it NEVER receives the job or secrets before approval.
	defer e.startRunner(t, "shell")()

	outFile := filepath.Join(t.TempDir(), "deployed.txt")
	yml := fmt.Sprintf(`on: {push: {branches: [main]}}
jobs:
  deploy:
    image: alpine
    environment:
      name: production
      url: https://prod.example.com
    secrets: [PROD_KEY]
    steps:
      - printf '%%s|%%s|%%s\n' "$PROD_KEY" "$FRG_ENVIRONMENT" "$FRG_ENVIRONMENT_URL" > %s
`, outFile)
	pushFiles(t, work, url, "main", map[string]string{".frg.yml": yml})
	run1 := lastRun(t, e, r, "refs/heads/main")
	j1 := waitJobStatus(t, e.f, run1.ID, "deploy", store.StatusReview)

	// Give runner a moment to poll; job MUST remain in review and outFile must not exist.
	time.Sleep(400 * time.Millisecond)
	if _, err := os.Stat(outFile); !os.IsNotExist(err) {
		t.Fatalf("deploy ran before approval!")
	}
	// Direct runner claim API returns 204 (no work, no secrets leaked).
	rnTok, err := e.f.Store.CreateRunner(ctx, "probe", []string{"shell"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetRunnerRepos(ctx, e.admin, func() int64 { rn, _ := e.f.Store.RunnerByName(ctx, "probe"); return rn.ID }(), []string{"admin/app"}); err != nil {
		t.Fatal(err)
	}
	if code := e.apiAs(rnTok, "POST", "/api/v1/runner/claim", map[string]any{"protocol": ci.RunnerProtocol, "labels": []string{"shell"}, "wait": false}, nil); code != 204 {
		t.Fatalf("probe claim while in review: want 204, got %d", code)
	}

	// SSH CLI ci view and env list show review status.
	if code, out := e.cliAs(e.admin, "ci", "view", "admin/app", fmt.Sprint(run1.Number)); code != 0 || !strings.Contains(out, "production") || !strings.Contains(out, "Waiting for deployment approval") {
		t.Fatalf("ci view (%d):\n%s", code, out)
	}
	if code, out := e.cliAs(e.admin, "env", "list", "admin/app"); code != 0 || !strings.Contains(out, "production") {
		t.Fatalf("env list (%d):\n%s", code, out)
	}

	// Unauthorized writer bob is refused.
	if code := e.apiAs(bobTok, "POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/approve", run1.Number, j1.ID), nil, nil); code != 403 {
		t.Fatalf("unauthorized approver bob: want 403, got %d", code)
	}
	if code, _ := e.cliAs(bob, "env", "approve", "admin/app", fmt.Sprint(run1.Number), "deploy"); code == 0 {
		t.Fatal("CLI should refuse unauthorized approver bob")
	}

	// Self-approver admin (who pushed the commit) is refused by default.
	if code := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/approve", run1.Number, j1.ID), nil, nil); code != 403 {
		t.Fatalf("self-approval by pusher admin: want 403, got %d", code)
	}

	// Configured approver alice approves -> job runs with environment secrets!
	if code := e.apiAs(aliceTok, "POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/approve", run1.Number, j1.ID), nil, nil); code != 202 {
		t.Fatalf("alice approve: want 202, got %d", code)
	}
	e.waitRun("admin/app", run1.Number, store.StatusSuccess)

	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("reading deploy output: %v", err)
	}
	if want := "super-secret-prod-value|production|https://prod.example.com\n"; string(got) != want {
		t.Fatalf("deploy output %q, want %q", string(got), want)
	}

	// Verify approval recorded in DB, deployment history, and audit events.
	dep, err := e.f.Store.DeploymentByJob(ctx, j1.ID)
	if err != nil || dep.Approver != "alice" || dep.ApprovedAt.IsZero() || dep.Status != store.StatusSuccess || dep.SHA != run1.SHA {
		t.Fatalf("deployment record: %+v %v", dep, err)
	}
	evs, _ := e.f.Store.RepoEvents(ctx, r.ID, 20)
	foundAudit := false
	for _, ev := range evs {
		if strings.Contains(ev.Summary, "alice approved deployment") {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("missing approval audit event: %+v", evs)
	}

	// Approval is bound to commit: a new commit MUST wait for fresh approval.
	pushFiles(t, work, url, "main", map[string]string{"change.txt": "commit-2\n"})
	run2 := lastRun(t, e, r, "refs/heads/main")
	j2 := waitJobStatus(t, e.f, run2.ID, "deploy", store.StatusReview)
	if j2.ApprovedBy != "" {
		t.Fatalf("approval leaked to new commit: %+v", j2)
	}
	// Reject run2 via REST API.
	if code := e.apiAs(aliceTok, "POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/reject", run2.Number, j2.ID), map[string]string{"comment": "hold release"}, nil); code != 202 {
		t.Fatalf("reject deployment: want 202, got %d", code)
	}
	e.waitRun("admin/app", run2.Number, store.StatusCancelled)
	dep2, err := e.f.Store.DeploymentByJob(ctx, j2.ID)
	if err != nil || dep2.Status != "rejected" || dep2.RejectedBy != "alice" || dep2.RejectComment != "hold release" {
		t.Fatalf("rejected deployment: %+v %v", dep2, err)
	}

	// Approval is bound to attempt: retrying run1's job MUST wait for fresh approval.
	if code := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/retry", run1.Number, j1.ID), nil, nil); code != 202 {
		t.Fatalf("retry deploy job: want 202, got %d", code)
	}
	j1Attempt2 := waitJobStatus(t, e.f, run1.ID, "deploy", store.StatusReview)
	if j1Attempt2.ID == j1.ID || j1Attempt2.Attempt != 2 || j1Attempt2.ApprovedBy != "" {
		t.Fatalf("retry attempt should require fresh approval: %+v", j1Attempt2)
	}
}

// TestEnvironmentDisallowedBranchAndForkPR verifies that disallowed branches
// and fork PRs fail closed and never receive environment secrets.
func TestEnvironmentDisallowedBranchAndForkPR(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	outsider, err := e.f.Store.CreateUser(ctx, "outsider", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r, work, url := pushRepo(t, e)
	if _, err := e.f.SetEnvironment(ctx, e.admin, r, store.Environment{
		Name: "production",
		Refs: []string{"refs/heads/main"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetEnvironmentSecret(ctx, e.admin, r, "production", "PROD_KEY", "never-leak-this"); err != nil {
		t.Fatal(err)
	}
	defer e.startRunner(t, "shell")()

	leakFile := filepath.Join(t.TempDir(), "leak.txt")
	yml := fmt.Sprintf(`on:
  push: {}
  pull_request: {}
jobs:
  deploy:
    image: alpine
    environment: production
    secrets: [PROD_KEY]
    steps:
      - printf '%%s' "$PROD_KEY" > %s
`, leakFile)
	// First push to main so base branch exists.
	pushFiles(t, work, url, "main", map[string]string{"README.md": "hi\n"})

	// 1. Disallowed branch "feature" fails closed without running or leaking secrets.
	pushFiles(t, work, url, "feature", map[string]string{".frg.yml": yml})
	featRun := lastRun(t, e, r, "refs/heads/feature")
	e.waitRun("admin/app", featRun.Number, store.StatusError)
	if _, err := os.Stat(leakFile); !os.IsNotExist(err) {
		t.Fatal("disallowed branch ran deploy job!")
	}
	jobs, _ := e.f.Store.Jobs(ctx, featRun.ID)
	logBytes, _ := e.f.Logs.Read(jobs[0].ID)
	if !strings.Contains(string(logBytes), "does not allow deployments from refs/heads/feature") {
		t.Fatalf("expected clear refusal in log, got: %s", logBytes)
	}

	// 2. Fork PR fails closed even after ApproveRun, and never gets environment secrets.
	forkRepo, err := e.f.Fork(ctx, outsider, r, "outsider")
	if err != nil {
		t.Fatal(err)
	}
	forkWork := t.TempDir()
	forkURL := strings.Replace(url, "/admin/app.git", "/outsider/app.git", 1)
	outsiderTok, _ := e.f.Store.CreateAccessToken(ctx, outsider.ID, "out")
	forkURL = strings.Replace(forkURL, e.token, outsiderTok, 1)
	git(t, forkWork, "clone", "-q", forkURL, ".")
	git(t, forkWork, "checkout", "-q", "-b", "evil-pr")
	pushFiles(t, forkWork, forkURL, "evil-pr", map[string]string{".frg.yml": yml})

	pr, err := e.f.OpenPR(ctx, outsider, r, "main", forkRepo, "evil-pr", "try deploy", "")
	if err != nil {
		t.Fatal(err)
	}
	prRun := lastRun(t, e, r, fmt.Sprintf("refs/pull/%d/head", pr.Number))
	if prRun.Status != store.StatusApproval {
		t.Fatalf("expected fork PR run held for approval, got %s", prRun.Status)
	}
	if err := e.f.ApproveRun(ctx, e.admin, r, prRun); err != nil {
		t.Fatal(err)
	}
	e.waitRun("admin/app", prRun.Number, store.StatusError)
	if _, err := os.Stat(leakFile); !os.IsNotExist(err) {
		t.Fatal("fork PR ran deploy job or received secrets!")
	}
}

// TestEnvironmentSerializedDeployments verifies that only one deployment runs
// at a time for an environment even when multiple concurrent runners exist.
func TestEnvironmentSerializedDeployments(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	r, work, url := pushRepo(t, e)
	if _, err := e.f.SetEnvironment(ctx, e.admin, r, store.Environment{
		Name: "staging",
		Refs: []string{"refs/heads/*"},
	}); err != nil {
		t.Fatal(err)
	}

	// Start two runners (each with concurrency > 1) serving admin/app.
	for i := range 2 {
		name := fmt.Sprintf("serial-%d", i)
		tok, err := e.f.Store.CreateRunner(ctx, name, []string{"shell"})
		if err != nil {
			t.Fatal(err)
		}
		rn, _ := e.f.Store.RunnerByName(ctx, name)
		if err := e.f.SetRunnerRepos(ctx, e.admin, rn.ID, []string{"admin/app"}); err != nil {
			t.Fatal(err)
		}
		rnr, err := runner.New(runner.Config{Server: e.srv.URL, Token: tok, Executor: "shell", Concurrency: 2, WorkDir: t.TempDir(), Labels: []string{"shell"}}, zerolog.Nop())
		if err != nil {
			t.Fatal(err)
		}
		rctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { rnr.Run(rctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
	}

	lockDir := filepath.Join(t.TempDir(), "active.lock")
	traceFile := filepath.Join(t.TempDir(), "trace.txt")
	yml := fmt.Sprintf(`on: {manual: true}
jobs:
  deploy:
    image: alpine
    environment: staging
    steps:
      - |
        if ! mkdir %s; then
          echo "OVERLAP DETECTED" >> %s
          exit 1
        fi
        echo "start $FRG_RUN_NUMBER" >> %s
        sleep 1
        echo "end $FRG_RUN_NUMBER" >> %s
        rmdir %s
`, lockDir, traceFile, traceFile, traceFile, lockDir)
	pushFiles(t, work, url, "main", map[string]string{".frg.yml": yml})

	runs1, err := e.f.TriggerManual(ctx, e.admin, r, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	runs2, err := e.f.TriggerManual(ctx, e.admin, r, "main", "")
	if err != nil {
		t.Fatal(err)
	}

	// Wait for run1 to start running, then verify run2 is waiting on active deployment.
	waitJobStatus(t, e.f, runs1[0].ID, "deploy", store.StatusRunning)
	j2s, _ := e.f.Store.Jobs(ctx, runs2[0].ID)
	if j2s[0].Status != store.StatusQueued {
		t.Fatalf("second deployment should remain queued while first runs, got %s", j2s[0].Status)
	}
	if note := e.f.WaitingFor(ctx, r, runs2[0], j2s)[j2s[0].ID]; !strings.Contains(note, "active deployment to staging") {
		t.Fatalf("expected active deployment waiting message, got %q", note)
	}

	e.waitRun("admin/app", runs1[0].Number, store.StatusSuccess)
	e.waitRun("admin/app", runs2[0].Number, store.StatusSuccess)

	trace, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(trace)), "\n")
	if len(lines) != 4 || strings.Contains(string(trace), "OVERLAP") {
		t.Fatalf("unexpected serialization trace:\n%s", trace)
	}
	if !strings.HasPrefix(lines[0], "start ") || !strings.HasPrefix(lines[1], "end ") ||
		!strings.HasPrefix(lines[2], "start ") || !strings.HasPrefix(lines[3], "end ") {
		t.Fatalf("deployments overlapped:\n%s", trace)
	}
}

// TestEnvironmentHistoryAndRollback verifies deployment history persistence
// and rolling back an environment to a previous successful deployment with
// full approval and self-approval enforcement.
func TestEnvironmentHistoryAndRollback(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	alice, _ := e.f.Store.CreateUser(ctx, "alice", false, false)
	carol, _ := e.f.Store.CreateUser(ctx, "carol", false, false)
	aliceTok, _ := e.f.Store.CreateAccessToken(ctx, alice.ID, "alice")
	carolTok, _ := e.f.Store.CreateAccessToken(ctx, carol.ID, "carol")

	r, work, url := pushRepo(t, e)
	e.f.Store.SetCollaborator(ctx, r.ID, alice.ID, "write")
	e.f.Store.SetCollaborator(ctx, r.ID, carol.ID, "write")

	if _, err := e.f.SetEnvironment(ctx, e.admin, r, store.Environment{
		Name:      "production",
		URL:       "https://app.example.com",
		Refs:      []string{"refs/heads/main"},
		Approvers: []string{"admin", "alice", "carol"},
	}); err != nil {
		t.Fatal(err)
	}
	defer e.startRunner(t, "shell")()

	deployedFile := filepath.Join(t.TempDir(), "current_version.txt")
	yml := fmt.Sprintf(`on: {push: {branches: [main]}}
jobs:
  deploy:
    image: alpine
    environment: production
    steps:
      - cat VERSION > %s
`, deployedFile)

	// Deploy v1 (commit C1).
	pushFiles(t, work, url, "main", map[string]string{".frg.yml": yml, "VERSION": "v1\n"})
	run1 := lastRun(t, e, r, "refs/heads/main")
	j1 := waitJobStatus(t, e.f, run1.ID, "deploy", store.StatusReview)
	if code := e.apiAs(aliceTok, "POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/approve", run1.Number, j1.ID), nil, nil); code != 202 {
		t.Fatalf("approve v1: %d", code)
	}
	e.waitRun("admin/app", run1.Number, store.StatusSuccess)
	if b, _ := os.ReadFile(deployedFile); string(b) != "v1\n" {
		t.Fatalf("after v1 deploy: %q", b)
	}
	dep1, err := e.f.Store.DeploymentByJob(ctx, j1.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Deploy v2 (commit C2).
	pushFiles(t, work, url, "main", map[string]string{"VERSION": "v2\n"})
	run2 := lastRun(t, e, r, "refs/heads/main")
	j2 := waitJobStatus(t, e.f, run2.ID, "deploy", store.StatusReview)
	if code := e.apiAs(aliceTok, "POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/approve", run2.Number, j2.ID), nil, nil); code != 202 {
		t.Fatalf("approve v2: %d", code)
	}
	e.waitRun("admin/app", run2.Number, store.StatusSuccess)
	if b, _ := os.ReadFile(deployedFile); string(b) != "v2\n" {
		t.Fatalf("after v2 deploy: %q", b)
	}

	// Alice triggers rollback to Deployment #1 (v1) via REST API.
	var rbDep struct {
		ID         int64  `json:"id"`
		Run        int64  `json:"run"`
		JobID      int64  `json:"job_id"`
		SHA        string `json:"sha"`
		Actor      string `json:"actor"`
		RollbackOf int64  `json:"rollback_of"`
		Status     string `json:"status"`
	}
	if code := e.apiAs(aliceTok, "POST", fmt.Sprintf("/api/v1/repos/admin/app/environments/production/deployments/%d/rollback", dep1.ID), nil, &rbDep); code != 202 {
		t.Fatalf("rollback API: want 202, got %d", code)
	}
	if rbDep.RollbackOf != dep1.ID || rbDep.SHA != run1.SHA || rbDep.Actor != "alice" || rbDep.Status != store.StatusReview {
		t.Fatalf("rollback deployment mismatch: %+v", rbDep)
	}

	// Alice cannot self-approve her own rollback.
	if code := e.apiAs(aliceTok, "POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/approve", rbDep.Run, rbDep.JobID), nil, nil); code != 403 {
		t.Fatalf("alice self-approving rollback: want 403, got %d", code)
	}
	// Carol approves the rollback -> runner checks out C1 and deploys v1!
	if code := e.apiAs(carolTok, "POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/jobs/%d/approve", rbDep.Run, rbDep.JobID), nil, nil); code != 202 {
		t.Fatalf("carol approve rollback: want 202, got %d", code)
	}
	e.waitRun("admin/app", rbDep.Run, store.StatusSuccess)
	if b, _ := os.ReadFile(deployedFile); string(b) != "v1\n" {
		t.Fatalf("after rollback expected v1, got %q", b)
	}

	// Verify deployment history via REST API and SSH CLI.
	var history []struct {
		ID         int64  `json:"id"`
		SHA        string `json:"sha"`
		Actor      string `json:"actor"`
		Approver   string `json:"approver"`
		RollbackOf int64  `json:"rollback_of"`
		Status     string `json:"status"`
	}
	if code := e.api("GET", "/api/v1/repos/admin/app/environments/production/deployments", nil, &history); code != 200 || len(history) != 3 {
		t.Fatalf("deployments history (%d): %+v", code, history)
	}
	if history[0].RollbackOf != dep1.ID || history[0].Actor != "alice" || history[0].Approver != "carol" || history[0].Status != store.StatusSuccess {
		t.Fatalf("newest deployment record: %+v", history[0])
	}
	if code, out := e.cliAs(e.admin, "env", "deployments", "admin/app", "production"); code != 0 || !strings.Contains(out, "carol") {
		t.Fatalf("env deployments CLI (%d):\n%s", code, out)
	}
}

// TestEnvironmentApprovalSurvivesRestart verifies that a deployment waiting
// for approval survives a full server restart and runs cleanly once approved.
func TestEnvironmentApprovalSurvivesRestart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataDir := t.TempDir()
	newCfg := func() *config.Config {
		cfg := config.Default()
		cfg.DataDir = dataDir
		cfg.CI.StaleSeconds = 30
		cfg.CI.RunnerRepos = map[string][]string{"restart-runner": {"admin/app"}}
		return cfg
	}

	// Boot 1: create repo, environment, secret, push commit -> job enters review.
	cfg1 := newCfg()
	f1, err := forge.New(cfg1, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv1 := httptest.NewServer(web.New(f1).Handler())
	cfg1.HTTP.PublicURL = srv1.URL

	admin, _ := f1.Store.CreateUser(ctx, "admin", true, false)
	alice, _ := f1.Store.CreateUser(ctx, "alice", false, false)
	adminTok, _ := f1.Store.CreateAccessToken(ctx, admin.ID, "admin")
	r, err := f1.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	f1.Store.SetCollaborator(ctx, r.ID, alice.ID, "write")
	if _, err := f1.SetEnvironment(ctx, admin, r, store.Environment{
		Name:      "production",
		Refs:      []string{"refs/heads/main"},
		Approvers: []string{"alice"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f1.SetEnvironmentSecret(ctx, admin, r, "production", "PROD_KEY", "survived-restart"); err != nil {
		t.Fatal(err)
	}
	rnTok, err := f1.Store.CreateRunner(ctx, "restart-runner", []string{"shell"})
	if err != nil {
		t.Fatal(err)
	}

	work := t.TempDir()
	outFile := filepath.Join(t.TempDir(), "restart_out.txt")
	cloneURL := strings.Replace(srv1.URL, "://", "://admin:"+adminTok+"@", 1) + "/admin/app.git"
	git(t, work, "init", "-q", "-b", "main")
	pushFiles(t, work, cloneURL, "main", map[string]string{
		".frg.yml": fmt.Sprintf("on: {push: {branches: [main]}}\njobs:\n  deploy:\n    image: alpine\n    environment: production\n    secrets: [PROD_KEY]\n    steps: [\"printf '%%s' \\\"$PROD_KEY\\\" > %s\"]\n", outFile),
	})
	runs, _ := f1.Store.Runs(ctx, r.ID, 10)
	if len(runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(runs))
	}
	runID, runNum := runs[0].ID, runs[0].Number
	j := waitJobStatus(t, f1, runID, "deploy", store.StatusReview)

	// Shut down server 1 completely.
	srv1.Close()
	f1.Close()

	// Boot 2 on the same data directory.
	cfg2 := newCfg()
	f2, err := forge.New(cfg2, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	srv2 := httptest.NewServer(web.New(f2).Handler())
	defer srv2.Close()
	cfg2.HTTP.PublicURL = srv2.URL

	// Job must still be in review after restart.
	jAfter, err := f2.Store.JobByID(ctx, j.ID)
	if err != nil || jAfter.Status != store.StatusReview {
		t.Fatalf("after restart expected review, got %+v %v", jAfter, err)
	}

	// Start runner against server 2; nothing runs until approved.
	rnr, err := runner.New(runner.Config{Server: srv2.URL, Token: rnTok, Executor: "shell", WorkDir: t.TempDir(), Labels: []string{"shell"}}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rnr.Run(rctx); close(done) }()
	defer func() { cancel(); <-done }()

	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(outFile); !os.IsNotExist(err) {
		t.Fatal("job ran after restart before approval")
	}

	// Approve after restart -> runner runs with environment secret!
	r2, _ := f2.Store.RepoByID(ctx, r.ID)
	run2, _ := f2.Store.RunByNumber(ctx, r.ID, runNum)
	alice2, _ := f2.Store.UserByName(ctx, "alice")
	if _, err := f2.ApproveDeployment(ctx, alice2, r2, run2, j.ID); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, f2, runID, "deploy", store.StatusSuccess)
	if b, err := os.ReadFile(outFile); err != nil || string(b) != "survived-restart" {
		t.Fatalf("after restart output: %q %v", b, err)
	}
}

// TestEnvironmentSecretsBackupRestoreAndRekey verifies that environment
// secrets are included in backup, verification, restore, and key rotation.
func TestEnvironmentSecretsBackupRestoreAndRekey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	e := setup(t)
	alice, _ := e.f.Store.CreateUser(ctx, "alice", false, false)
	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	e.f.Store.SetCollaborator(ctx, r.ID, alice.ID, "write")
	if _, err := e.f.SetEnvironment(ctx, e.admin, r, store.Environment{
		Name:      "production",
		Refs:      []string{"refs/heads/main"},
		Approvers: []string{"alice"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetEnvironmentSecret(ctx, e.admin, r, "production", "PROD_KEY", "backup-rekey-secret"); err != nil {
		t.Fatal(err)
	}

	// Backup with keys and restore into a fresh data directory.
	var buf bytes.Buffer
	if _, err := forge.Backup(ctx, e.f.Cfg, zerolog.Nop(), &buf, forge.BackupOptions{Keys: true}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dstCfg := config.Default()
	dstCfg.DataDir = t.TempDir()
	if _, err := forge.Restore(ctx, dstCfg, zerolog.Nop(), bytes.NewReader(buf.Bytes()), forge.RestoreOptions{}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	ver, err := forge.VerifyData(ctx, dstCfg, zerolog.Nop())
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if len(ver.Problems) > 0 || ver.Secrets < 1 {
		t.Fatalf("verify problems or missing env secret: %+v", ver)
	}

	// Rekey restored data directory to a brand new secret key and confirm
	// environment secret decrypts AND does not invalidate an approved deployment.
	oldKey, err := os.ReadFile(filepath.Join(dstCfg.DataDir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	newKeyPath := filepath.Join(t.TempDir(), "new.key")
	if err := os.WriteFile(newKeyPath, []byte("brand-new-secret-key-material-32bytes!"), 0o600); err != nil {
		t.Fatal(err)
	}
	dstCfg.SecretKeyFile = newKeyPath
	f2, err := forge.New(dstCfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()

	// Create and approve a deployment BEFORE rekey, then rekey and verify the
	// approval remains valid (Rekey doesn't bump environment revision).
	r2, _ := f2.Store.RepoByName(ctx, "admin", "app")
	admin2, _ := f2.Store.UserByName(ctx, "admin")
	alice2, _ := f2.Store.UserByName(ctx, "alice")
	run, err := f2.Store.CreateRun(ctx, &store.Run{RepoID: r2.ID, Pipeline: "deploy", Ref: "refs/heads/main", SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, admin2.ID, []store.NewJob{
		{Key: "deploy", Name: "deploy", Spec: `{"environment":"production","secrets":["PROD_KEY"]}`, Blocked: true, Environment: "production"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f2.CI.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	js, _ := f2.Store.Jobs(ctx, run.ID)
	if _, err := f2.ApproveDeployment(ctx, alice2, r2, run, js[0].ID); err != nil {
		t.Fatal(err)
	}

	rekeyed, err := f2.Rekey(ctx, oldKey)
	if err != nil || rekeyed < 1 {
		t.Fatalf("Rekey: count=%d err=%v", rekeyed, err)
	}
	if _, err := f2.Store.CreateRunner(ctx, "rk", nil); err != nil {
		t.Fatal(err)
	}
	rn, _ := f2.Store.RunnerByName(ctx, "rk")
	claimed, err := f2.ClaimJob(ctx, rn.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f2.AssignmentSecrets(ctx, r2, run, claimed, ci.JobSpec{Environment: "production", Secrets: []string{"PROD_KEY"}})
	if err != nil {
		t.Fatalf("AssignmentSecrets after rekey: %v", err)
	}
	if got.Values["PROD_KEY"] != "backup-rekey-secret" {
		t.Fatalf("rekeyed env secret mismatch: %+v", got.Values)
	}
}

// TestEnvironmentWebUI exercises the Web UI environment settings, environment
// secrets, run page approve/reject buttons, and deployments history + rollback.
func TestEnvironmentWebUI(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	alice, err := e.f.Store.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	adminB := e.signIn(t, e.admin)
	aliceB := e.signIn(t, alice)

	adminB.ok("create repo", 200, "/admin/app")(adminB.post("/-/new", "owner", "admin", "name", "app"))
	r, _ := e.f.Store.RepoByName(ctx, "admin", "app")
	if err := e.f.Store.SetCollaborator(ctx, r.ID, alice.ID, "write"); err != nil {
		t.Fatal(err)
	}

	// Create environment and secret through Settings > Environments.
	const envSettings = "/admin/app/settings/environments"
	body := adminB.ok("create env", 200, envSettings)(adminB.post(envSettings,
		"do", "set", "name", "production", "url", "https://prod.example.com", "refs", "refs/heads/main", "approvers", "alice"))
	has(t, "env settings page", body, "production", "refs/heads/main", "alice")

	body = adminB.ok("set env secret", 200, envSettings)(adminB.post(envSettings,
		"do", "secret-set", "env", "production", "name", "PROD_KEY", "value", "web-secret"))
	has(t, "env secret listed", body, "PROD_KEY")
	hasNot(t, "secret value never echoed", body, "web-secret")

	// Start a run targeting production; alice sees Approve/Reject on run page.
	run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "deploy", Trigger: "push", Ref: "refs/heads/main", SHA: "1234567890abcdef1234567890abcdef12345678"}, e.admin.ID, []store.NewJob{
		{Key: "deploy", Name: "deploy", Spec: `{"environment":"production"}`, Blocked: true, Environment: "production"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.CI.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	jobs, _ := e.f.Store.Jobs(ctx, run.ID)
	runURL := fmt.Sprintf("/admin/app/runs/%d", run.Number)
	runBody := aliceB.ok("run review page", 200, runURL)(aliceB.get(runURL))
	has(t, "run page", runBody, "production", "Approve deployment", "Reject deployment")

	// Alice approves via web form.
	approvedBody := aliceB.ok("approve deployment", 200, "")(aliceB.post(runURL+"/approve-deployment", "job", fmt.Sprint(jobs[0].ID)))
	has(t, "approved run page", approvedBody, "approved by alice")

	// Mark job finished as success so Rollback button appears on /deployments.
	if _, err := e.f.Store.CreateRunner(ctx, "web-rn", nil); err != nil {
		t.Fatal(err)
	}
	rn, _ := e.f.Store.RunnerByName(ctx, "web-rn")
	claimed, err := e.f.ClaimJob(ctx, rn.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.CI.JobFinished(ctx, claimed, store.StatusSuccess, 0); err != nil {
		t.Fatal(err)
	}
	dep, err := e.f.Store.DeploymentByJob(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}

	depBody := aliceB.ok("deployments page", 200, "/admin/app/deployments")(aliceB.get("/admin/app/deployments"))
	has(t, "deployments page", depBody, "production", "approved by alice", "Rollback")

	// Trigger rollback via web form -> redirects to run page with new job in review.
	rbBody := aliceB.ok("web rollback", 200, "")(aliceB.post("/admin/app/deployments/rollback", "env", "production", "id", fmt.Sprint(dep.ID)))
	has(t, "rollback run page", rbBody, "Waiting for deployment approval for production")

	// Remove environment secret via settings.
	body = adminB.ok("remove env secret", 200, envSettings)(adminB.post(envSettings,
		"do", "secret-remove", "file", "production", "id", "PROD_KEY"))
	hasNot(t, "removed env secret", body, "PROD_KEY")
}
