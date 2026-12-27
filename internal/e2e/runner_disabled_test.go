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
	if err := e.f.Store.SetRunnerEnabled(ctx, rn.ID, false); err != nil {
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
	if err := e.f.Store.SetRunnerEnabled(ctx, rn.ID, true); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-code:
		if c != 200 {
			t.Errorf("claim after enabling the runner: %d", c)
		}
	case <-time.After(10 * time.Second):
		t.Error("an enabled runner got no job")
	}
}
