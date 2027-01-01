package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// TestDisabledRunnerWaits: a disabled runner's claim is held open, gives it no
// job, and gets one soon after the runner is enabled.
func TestDisabledRunnerWaits(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	repo, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := e.f.Store.CreateRunner(ctx, "r", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := e.f.Store.RunnerByName(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetRunnerEnabled(ctx, e.admin, rn.ID, false); err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(ci.JobSpec{Key: "j", Name: "j", Image: "x"})
	if _, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "p", Trigger: "push", Ref: "refs/heads/main", SHA: "abc"}, e.admin.ID,
		[]store.NewJob{{Key: "j", Name: "j", Spec: string(spec), Labels: []string{"docker"}}}); err != nil {
		t.Fatal(err)
	}

	code := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/runner/claim", strings.NewReader(`{"protocol":2,"labels":["docker"],"wait":true}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			code <- 0
			return
		}
		resp.Body.Close()
		code <- resp.StatusCode
	}()
	select {
	case c := <-code:
		t.Fatalf("claim of a disabled runner answered %d instead of waiting", c)
	case <-time.After(time.Second):
	}
	if err := e.f.SetRunnerEnabled(ctx, e.admin, rn.ID, true); err != nil { // wakes it
		t.Fatal(err)
	}
	select {
	case c := <-code:
		if c != 200 {
			t.Errorf("claim after enabling the runner: %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Error("an enabled runner got no job")
	}
}

func claim(t *testing.T, url, tok string, wait bool) int {
	t.Helper()
	body := `{"protocol":2,"labels":["docker"],"version":"v1"}`
	if wait {
		body = `{"protocol":2,"labels":["docker"],"version":"v1","wait":true}`
	}
	req, _ := http.NewRequest("POST", url+"/api/v1/runner/claim", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// TestIdleRunnerWritesRarely checks that repeated claims from an idle runner
// write last_seen only once within store.RunnerSeenEvery.
func TestIdleRunnerWritesRarely(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	tok, err := e.f.Store.CreateRunner(ctx, "idle", nil)
	if err != nil {
		t.Fatal(err)
	}
	before, err := e.f.Store.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if c := claim(t, e.srv.URL, tok, false); c != http.StatusNoContent {
			t.Fatalf("claim: %d", c)
		}
	}
	after, err := e.f.Store.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := after - before; n != 1 {
		t.Errorf("10 claims within %s changed %d rows, want 1", store.RunnerSeenEvery, n)
	}
	rn, err := e.f.Store.RunnerByName(ctx, "idle")
	if err != nil {
		t.Fatal(err)
	}
	if !rn.Online() || rn.Version != "v1" {
		t.Errorf("runner after claims: online %v, version %q", rn.Online(), rn.Version)
	}
}

// TestWaitingRunnerWokenByNewJob checks that a waiting runner gets a matching
// job immediately when queued instead of waiting for its next poll.
func TestWaitingRunnerWokenByNewJob(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	repo, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := e.f.Store.CreateRunner(ctx, "r", nil)
	if err != nil {
		t.Fatal(err)
	}
	code := make(chan int, 1)
	go func() { code <- claim(t, e.srv.URL, tok, true) }()
	deadline := time.Now().Add(5 * time.Second)
	for e.f.CI.Runners.Waiting() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	spec, _ := json.Marshal(ci.JobSpec{Key: "j", Name: "j", Image: "x"})
	run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "p", Trigger: "push", Ref: "refs/heads/main", SHA: "abc"}, e.admin.ID,
		[]store.NewJob{{Key: "j", Name: "j", Spec: string(spec), Labels: []string{"docker"}}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := e.f.CI.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-code:
		if c != 200 {
			t.Errorf("claim: %d", c)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("the runner got the job after %s", d)
		}
	case <-time.After(5 * time.Second):
		t.Error("the waiting runner was not woken")
	}
}

func TestRunnerRotationRevokesPendingClaim(t *testing.T) {
	t.Parallel()
	e := setup(t)
	ctx := t.Context()
	tok, err := e.f.Store.CreateRunner(ctx, "poller", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := e.f.Store.RunnerByToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan int, 1)
	go func() { result <- claim(t, e.srv.URL, tok, true) }()
	until := time.Now().Add(5 * time.Second)
	for e.f.CI.Runners.Waiting() != 1 {
		if time.Now().After(until) {
			t.Fatal("no poller")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := e.f.RotateRunnerToken(ctx, e.admin, rn.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-result:
		if code != http.StatusUnauthorized {
			t.Fatalf("rotated poll got %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rotated credential still waiting for jobs")
	}
}
