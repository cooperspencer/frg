package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/webui"
)

const prPipeline = `name: ci
on:
  push:
    branches: ["**"]
  pull_request: {}
jobs:
  compile:
    image: alpine
    steps:
      - run: echo ok
`

// TestWebPullRequestPipelines: a pull request shows its pipelines, also those
// of earlier versions, and every page of a repository those that are at work.
func TestWebPullRequestPipelines(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	b := e.signIn(t, e.admin)
	const active = "/admin/app/runs/active"
	if page := b.ok("idle", 200, "")(b.get(active)); strings.TrimSpace(page) != "" {
		t.Errorf("nothing runs, but: %q", page)
	}

	dir := e.push(t, "admin/app", map[string]string{".frg.yml": prPipeline})
	git(t, dir, "checkout", "-q", "-b", "feature")
	commit := func(text string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-qm", text)
		git(t, dir, "push", "-q", "origin", "feature")
		return git(t, dir, "rev-parse", "HEAD")
	}
	first := commit("one")
	pr, err := f.OpenPR(ctx, e.admin, r, "main", r, "feature", "A change", "")
	if err != nil {
		t.Fatal(err)
	}
	second := commit("two")

	runs := func() (out []*store.Run) {
		t.Helper()
		pr, err = f.Store.IssueByNumber(ctx, r.ID, pr.Number)
		if err != nil {
			t.Fatal(err)
		}
		list, err := f.PRRuns(ctx, e.admin, r, pr)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range list {
			if x.Current != (x.SHA == second) || len(x.Jobs) != 1 {
				t.Errorf("run #%d of %s: current %v, %d jobs", x.Number, x.SHA, x.Current, len(x.Jobs))
			}
			out = append(out, x.Run)
		}
		return out
	}
	// a push and a pull request run of each version, but not the one of main
	var rs []*store.Run
	waitFor(t, "the pipelines of both versions", func() bool { rs = runs(); return len(rs) == 4 })
	seen := map[string]int{}
	for _, x := range rs {
		seen[x.SHA+" "+x.Trigger]++
	}
	for _, x := range rs {
		if x.Error != "" {
			t.Fatalf("run #%d: %s", x.Number, x.Error)
		}
	}
	for _, sha := range []string{first, second} {
		if seen[sha+" push"] != 1 || seen[sha+" pull_request"] != 1 {
			t.Errorf("runs of %s: %v", sha, seen)
		}
	}

	at := fmt.Sprintf("/admin/app/pulls/%d", pr.Number)
	page := b.ok("pipelines", 200, "")(b.get(at + "/pipelines"))
	for _, x := range rs {
		has(t, "pipelines", page, fmt.Sprintf(`href="/admin/app/runs/%d"`, x.Number))
	}
	has(t, "pipelines", page, `aria-current="page">Pipelines</a>`, "compile", "latest version", `data-live="1"`)
	has(t, "live part", b.ok("live part", 200, "")(b.get(at+"/pipelines?part")), `data-live="1"`, "compile")
	has(t, "conversation", b.ok("conversation", 200, "")(b.get(at)), at+`/pipelines"`, `data-ci="`+second+`"`)
	issue, err := f.CreateIssue(ctx, e.admin, r, "An issue", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.PRRuns(ctx, e.admin, r, issue); err == nil {
		t.Error("an issue has pipelines")
	}

	// who sees what
	webVersion := "frg " + webui.Version
	has(t, "footer", page, "<span>"+webVersion+"</span>")
	code, body, _ := e.page(at + "/pipelines")
	if code != http.StatusOK {
		t.Errorf("anonymous: %d", code)
	}
	has(t, "anonymous", body, "compile", "waiting for a runner")
	hasNot(t, "anonymous", body, "<span>"+webVersion+"</span>")

	// the API and the command line list the same
	var list []struct{ Number int64 }
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/runs?pr=%d", pr.Number), nil, &list); code != 200 || len(list) != 4 {
		s, _ := json.Marshal(list)
		t.Errorf("API: %d %s", code, s)
	}
	for q, want := range map[string]int{"x": 400, "99": 404, fmt.Sprint(issue.Number): 404} {
		if code := e.api("GET", "/api/v1/repos/admin/app/runs?pr="+q, nil, nil); code != want {
			t.Errorf("API pr=%s: %d, want %d", q, code, want)
		}
	}

	// the count in the tab follows the jobs, like the status of the latest commit
	page = b.ok("queued", 200, "")(b.get("/admin/app"))
	has(t, "queued", page, `>Pipelines<span class="active" data-active="`+active+`"><b class="st-queued"`, "waiting for a runner",
		`id="last-ci" data-ci="`+git(t, dir, "rev-parse", "main")+`" title="ci: pending"><span class="st st-pending">`)
	has(t, "status of a branch", b.ok("branch", 200, "")(b.get("/admin/app/tree/feature")), `id="last-ci" data-ci="`+second+`" title="ci: pending"`)
	all, err := f.Store.Runs(ctx, r.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	set := func(run *store.Run, status string) {
		t.Helper()
		jobs, err := f.Store.Jobs(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs {
			if err := f.Store.SetJobStatus(ctx, j.ID, status); err != nil {
				t.Fatal(err)
			}
		}
	}
	for n, x := range all {
		status := store.StatusManual // waits for a person: nothing is at work
		if n == 0 {
			status = store.StatusRunning
		}
		set(x, status)
	}
	page = b.ok("running", 200, "")(b.get(active))
	has(t, "running", page, `title="1 pipeline running"`)
	hasNot(t, "running", page, "waiting")
	set(all[0], store.StatusManual)
	if page := b.ok("manual", 200, "")(b.get(active)); strings.TrimSpace(page) != "" {
		t.Errorf("only manual jobs are left, but: %q", page)
	}

	// a private repository tells strangers nothing
	r.Private = true
	if err := f.UpdateRepo(ctx, e.admin, r); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{active, at + "/pipelines", at + "/pipelines?part"} {
		if code, _, _ := e.page(p); code != http.StatusNotFound {
			t.Errorf("anonymous at %s of a private repository: %d", p, code)
		}
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	if _, err := f.PRRuns(ctx, bob, r, pr); err != forge.ErrNotFound {
		t.Errorf("a stranger's pipelines: %v", err)
	}
	if _, err := f.PRRunList(ctx, bob, r, pr.Number, 10); err != forge.ErrNotFound {
		t.Errorf("a stranger's pipelines: %v", err)
	}
}
