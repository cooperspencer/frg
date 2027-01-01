package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// TestPipelineAnalytics: a job that fails and passes when it is repeated, as
// the web UI, the API and the CLI show it.
func TestPipelineAnalytics(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", true)
	must(err)
	bob, err := e.f.Store.CreateUser(ctx, "bob", false, false)
	must(err)
	b := e.signIn(t, e.admin)
	const page, api = "/admin/app/runs/analytics", "/api/v1/repos/admin/app/runs/analytics"
	if got := b.ok("without runs", 200, page)(b.get(page)); !strings.Contains(got, "No pipeline finished in the last 30 days.") {
		t.Errorf("without runs:\n%s", got)
	}

	tok, err := e.f.Store.CreateRunner(ctx, "r", nil)
	must(err)
	rn, err := e.f.Store.RunnerByToken(ctx, tok)
	must(err)
	run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "<ci>", File: ".frg.yml", Trigger: "push", Ref: "refs/heads/main", SHA: "x"},
		e.admin.ID, []store.NewJob{{Key: "test", Name: "test", Spec: "{}"}})
	must(err)
	finish := func(status string) *store.Job {
		t.Helper()
		j, err := e.f.ClaimJob(ctx, rn.ID, nil)
		must(err)
		must(e.f.CI.JobFinished(ctx, j, status, 0))
		return j
	}
	j := finish(store.StatusFailure)
	_, err = e.f.RetryJob(ctx, e.admin, r, run, j.ID)
	must(err)
	finish(store.StatusSuccess)

	got := b.ok("analytics", 200, page+"?days=7&ref=main")(b.get(page + "?days=7&ref=main"))
	for _, want := range []string{"<dd>100%</dd>", `href="?days=7&amp;pipeline=%3Cci%3E&amp;ref=main">&lt;ci&gt;</a>`, "1 (50%)", `<span class="warn-t">1</span>`, `href="?days=90&amp;ref=main"`, "1 passed, 0 failed"} {
		if !strings.Contains(got, want) {
			t.Errorf("web UI: no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "ZgotmplZ") || strings.Contains(got, " style=") {
		t.Error("web UI: something that the browser or the template refuses")
	}
	if got := b.ok("filtered", 200, "")(b.get(page + "?ref=other&days=x")); !strings.Contains(got, "in the last 30 days that matches the filter") {
		t.Errorf("filtered:\n%s", got)
	}

	code, body := apiJSON(t, "GET", e.srv.URL+api+"?days=1", e.token, nil)
	var a forge.PipelineAnalytics
	if code != 200 || json.Unmarshal(body, &a) != nil || a.Total.Passed != 1 || len(a.Jobs) != 1 || a.Jobs[0].Flaky != 1 || a.Jobs[0].Attempts != 2 || len(a.Daily) != 1 {
		t.Errorf("API: %d %s", code, body)
	}
	for _, days := range []string{"0", "-1", "366", "x"} {
		if code, body := apiJSON(t, "GET", e.srv.URL+api+"?days="+days, e.token, nil); code != 400 || !strings.Contains(string(body), "days must be 1 to 365") {
			t.Errorf("API, %s days: %d %s", days, code, body)
		}
	}

	if code, out := e.cliAs(e.admin, "ci", "analytics", "admin/app", "--days", "7"); code != 0 || !strings.Contains(out, "1 runs in 7 day(s): 1 passed") || !strings.Contains(out, "<ci> / test") {
		t.Errorf("CLI: %d %s", code, out)
	}
	if code, out := e.cliAs(e.admin, "ci", "analytics", "admin/app", "--days", "0"); code == 0 || !strings.Contains(out, "days must be 1 to 365") {
		t.Errorf("CLI, 0 days: %d %s", code, out)
	}

	// the repository is private
	if code, out := e.cliAs(bob, "ci", "analytics", "admin/app"); code == 0 || strings.Contains(out, "passed") {
		t.Errorf("CLI as a stranger: %d %s", code, out)
	}
	if code, _ := apiJSON(t, "GET", e.srv.URL+api, "", nil); code == 200 {
		t.Error("API: strangers can see it")
	}
	if code, _, _ := e.page(page); code != 404 {
		t.Errorf("web UI as a stranger: %d, want 404", code)
	}
}
