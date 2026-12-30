package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func apiJSON(t *testing.T, method, url, bearer string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

func TestDistributedRunnerManagementAPI(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()

	// Create an org with an owner and a repository.
	org, err := e.f.CreateOrg(ctx, e.admin, "acme")
	if err != nil {
		t.Fatal(err)
	}
	orgAdmin, err := e.f.Store.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetOrgMember(ctx, e.admin, org, orgAdmin.Name, "owner"); err != nil {
		t.Fatal(err)
	}
	aliceTok, err := e.f.Store.CreateAccessToken(ctx, orgAdmin.ID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := e.f.CreateRepo(ctx, orgAdmin, "acme", "svc", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Org owner creates an org-scoped registration token and registers a runner.
	code, body := apiJSON(t, "POST", e.srv.URL+"/api/v1/orgs/acme/runners/registration-token", aliceTok, map[string]any{
		"labels":    []string{"arm64"},
		"protected": true,
		"ttl":       "30m",
	})
	if code != 201 {
		t.Fatalf("create org reg-token: %d %s", code, body)
	}
	var regResp struct {
		Token string `json:"token"`
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(body, &regResp); err != nil || regResp.Token == "" || regResp.Scope != "org" {
		t.Fatalf("unexpected reg-token resp: %s", body)
	}

	regRes, err := runner.Register(ctx, e.srv.URL, regResp.Token, "acme-arm-1", []string{"docker"})
	if err != nil {
		t.Fatalf("runner.Register: %v", err)
	}
	if regRes.Scope != "org" || regRes.Token == "" {
		t.Fatalf("unexpected register result: %+v", regRes)
	}
	// Reusing a single-use registration token must fail.
	if _, err := runner.Register(ctx, e.srv.URL, regResp.Token, "acme-arm-2", nil); err == nil {
		t.Fatalf("reusing single-use registration token unexpectedly succeeded")
	}

	// 2. Repo admin creates a project-scoped runner.
	code, body = apiJSON(t, "POST", e.srv.URL+"/api/v1/repos/acme/svc/runners", aliceTok, map[string]any{
		"name":   "svc-runner-1",
		"labels": []string{"gpu"},
	})
	if code != 201 {
		t.Fatalf("create repo runner: %d %s", code, body)
	}
	var repoRunnerResp struct {
		Token string `json:"token"`
		Scope string `json:"scope"`
	}
	_ = json.Unmarshal(body, &repoRunnerResp)
	if repoRunnerResp.Scope != "repo" || repoRunnerResp.Token == "" {
		t.Fatalf("unexpected repo runner resp: %s", body)
	}

	// Runner reports rich capability metadata on claim.
	code, _ = apiJSON(t, "POST", e.srv.URL+"/api/v1/runner/claim", repoRunnerResp.Token, map[string]any{
		"protocol":    2,
		"labels":      []string{"podman", "linux", "arm64"},
		"features":    []string{"services", "download", "cache"},
		"version":     "1.2.3",
		"os":          "linux",
		"arch":        "arm64",
		"executor":    "podman",
		"concurrency": 4,
		"max_memory":  "4g",
		"max_cpus":    "2",
	})
	if code != 204 {
		t.Fatalf("initial claim: %d", code)
	}

	// Verify GET /api/v1/repos/acme/svc/runners returns persisted metadata.
	code, body = apiJSON(t, "GET", e.srv.URL+"/api/v1/repos/acme/svc/runners", aliceTok, nil)
	if code != 200 {
		t.Fatalf("list repo runners: %d %s", code, body)
	}
	var listed []map[string]any
	if err := json.Unmarshal(body, &listed); err != nil || len(listed) != 1 {
		t.Fatalf("list repo runners body: %s", body)
	}
	if listed[0]["executor"] != "podman" || listed[0]["arch"] != "arm64" || listed[0]["scope"] != "repo" {
		t.Fatalf("missing persisted metadata in runner DTO: %v", listed[0])
	}

	// 3. Drain repo runner, queue a job, verify draining runner gets no job; undrain -> claims it.
	code, body = apiJSON(t, "POST", e.srv.URL+"/api/v1/runners/svc-runner-1/drain", aliceTok, map[string]any{"draining": true})
	if code != 200 {
		t.Fatalf("drain runner: %d %s", code, body)
	}
	spec, _ := json.Marshal(ci.JobSpec{Key: "j", Name: "j", Image: "alpine:3.20"})
	run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main", SHA: "deadbeef"}, orgAdmin.ID,
		[]store.NewJob{{Key: "j", Name: "j", Spec: string(spec), Labels: []string{"podman"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = e.f.CI.Advance(ctx, run.ID)

	code, _ = apiJSON(t, "POST", e.srv.URL+"/api/v1/runner/claim", repoRunnerResp.Token, map[string]any{
		"protocol": 2,
		"labels":   []string{"podman"},
	})
	if code != 204 {
		t.Fatalf("draining runner should not claim job, got %d", code)
	}

	// Undrain and claim.
	code, body = apiJSON(t, "POST", e.srv.URL+"/api/v1/runners/svc-runner-1/drain", aliceTok, map[string]any{"draining": false})
	if code != 200 {
		t.Fatalf("undrain runner: %d %s", code, body)
	}
	code, body = apiJSON(t, "POST", e.srv.URL+"/api/v1/runner/claim", repoRunnerResp.Token, map[string]any{
		"protocol": 2,
		"labels":   []string{"podman"},
	})
	if code != 200 {
		t.Fatalf("undrained runner should claim job, got %d %s", code, body)
	}
	var claimed ci.JobPayload
	_ = json.Unmarshal(body, &claimed)

	// Re-enter drain mode while job is running and check heartbeat reports draining: true.
	code, _ = apiJSON(t, "POST", e.srv.URL+"/api/v1/runners/svc-runner-1/drain", aliceTok, map[string]any{"draining": true})
	if code != 200 {
		t.Fatalf("re-drain runner: %d", code)
	}
	code, body = apiJSON(t, "POST", fmt.Sprintf("%s/api/v1/runner/jobs/%d/heartbeat?attempt=%d", e.srv.URL, claimed.JobID, claimed.Attempt), repoRunnerResp.Token, nil)
	var hbResp struct {
		Cancel   bool `json:"cancel"`
		Draining bool `json:"draining"`
	}
	if code != 200 || json.Unmarshal(body, &hbResp) != nil || !hbResp.Draining {
		t.Fatalf("heartbeat while draining: %d %s", code, body)
	}

	// 4. Token rotation revokes old token immediately and activates new token.
	code, body = apiJSON(t, "POST", e.srv.URL+"/api/v1/runners/svc-runner-1/rotate", aliceTok, nil)
	if code != 200 {
		t.Fatalf("rotate token: %d %s", code, body)
	}
	var rotResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(body, &rotResp)
	if rotResp.Token == "" || rotResp.Token == repoRunnerResp.Token {
		t.Fatalf("rotate did not return a new token: %s", body)
	}
	code, _ = apiJSON(t, "POST", e.srv.URL+"/api/v1/runner/claim", repoRunnerResp.Token, map[string]any{"protocol": 2})
	if code != 401 {
		t.Fatalf("old token after rotate: got %d, want 401", code)
	}
	code, _ = apiJSON(t, "POST", e.srv.URL+"/api/v1/runner/claim", rotResp.Token, map[string]any{"protocol": 2})
	if code != 204 {
		t.Fatalf("new token after rotate: got %d, want 204", code)
	}
}

func TestRunnerGracefulDrainAndRedactionE2E(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()

	repo, err := e.f.CreateRepo(ctx, e.admin, "admin", "drainapp", "", false)
	if err != nil {
		t.Fatal(err)
	}
	secretVal := "TopSecretToken987654"
	b64Val := base64.StdEncoding.EncodeToString([]byte(secretVal))
	if err := e.f.SetRepoSecret(ctx, e.admin, repo, "API_KEY", secretVal, nil); err != nil {
		t.Fatal(err)
	}

	// Create a project-scoped shell runner (bound strictly to admin/drainapp).
	tok, err := e.f.CreateRepoRunner(ctx, e.admin, repo, "drain-shell", nil, false)
	if err != nil {
		t.Fatal(err)
	}

	// Push a real commit so git checkout succeeds in the shell runner.
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("drain test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	e.pushAs(t, work, "admin", e.token, "admin/drainapp", "main")
	sha := strings.TrimSpace(git(t, work, "rev-parse", "HEAD"))

	// Queue two jobs: the first prints raw+base64 secret and sleeps briefly;
	// while it is running we call r.Drain() and expect job 1 to finish cleanly
	// while job 2 remains queued.
	spec1, _ := json.Marshal(ci.JobSpec{
		Key:     "first",
		Name:    "first",
		Secrets: []string{"API_KEY"},
		Steps: []ci.Step{
			{Name: "leak-check", Run: fmt.Sprintf("echo raw=$API_KEY; echo b64=%s; sleep 1.5", b64Val)},
		},
	})
	spec2, _ := json.Marshal(ci.JobSpec{
		Key:   "second",
		Name:  "second",
		Steps: []ci.Step{{Name: "never-run", Run: "echo should-not-run"}},
	})
	run1, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main", SHA: sha}, e.admin.ID,
		[]store.NewJob{{Key: "first", Name: "first", Spec: string(spec1), Labels: []string{"shell"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = e.f.CI.Advance(ctx, run1.ID)

	r, err := runner.New(runner.Config{
		Server:            e.srv.URL,
		Token:             tok,
		Executor:          "shell",
		WorkDir:           t.TempDir(),
		Concurrency:       1,
		DrainTimeout:      10 * time.Second,
		HeartbeatInterval: 100 * time.Millisecond,
	}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- r.Run(runCtx) }()

	// Wait until the runner has actually started executing job 1 (not merely
	// assigned on the server, so cancelling claimCtx cannot interrupt the claim
	// HTTP response before r.execute starts).
	jobs1, err := e.f.Store.Jobs(ctx, run1.ID)
	if err != nil || len(jobs1) != 1 {
		t.Fatalf("jobs1: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		lb, _ := e.f.Logs.Read(jobs1[0].ID)
		if bytes.Contains(lb, []byte("leak-check")) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	run2, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main", SHA: sha}, e.admin.ID,
		[]store.NewJob{{Key: "second", Name: "second", Spec: string(spec2), Labels: []string{"shell"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = e.f.CI.Advance(ctx, run2.ID)

	r.Drain()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runner Run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("runner did not finish draining in time")
	}

	j1, _ := e.f.Store.JobByID(ctx, jobs1[0].ID)
	logBytes, _ := e.f.Logs.Read(j1.ID)
	logText := string(logBytes)
	if j1.Status != store.StatusSuccess {
		t.Fatalf("in-flight job 1 status = %q, want success (log=%q)", j1.Status, logText)
	}
	if strings.Contains(logText, secretVal) || strings.Contains(logText, b64Val) {
		t.Fatalf("job 1 log leaked raw or base64 secret:\n%s", logText)
	}
	if !strings.Contains(logText, "***") {
		t.Fatalf("job 1 log did not contain redaction marker:\n%s", logText)
	}

	jobs2, _ := e.f.Store.Jobs(ctx, run2.ID)
	if len(jobs2) != 1 || jobs2[0].Status != store.StatusQueued {
		t.Fatalf("draining runner should not have claimed job 2; got status %q", jobs2[0].Status)
	}
}
