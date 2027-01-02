package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

func TestMergeWhenChecksPass(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	r, bob := reviewPR(t, e)
	pr, err := e.f.Store.IssueByNumber(ctx, r.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "ci", Trigger: "pull_request", PRNumber: 1, Ref: "refs/pull/1/head",
		SHA: pr.PR.HeadSHA, Status: store.StatusPending}, e.admin.ID, []store.NewJob{{Key: "j", Name: "j", Spec: "{}"}})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := e.f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	const at, pull = "/admin/app/pulls/1", "/api/v1/repos/admin/app/pulls/1"
	a := e.signIn(t, e.admin)
	type auto struct {
		User, Method string
		Delete       bool     `json:"delete_branch"`
		Waits        []string `json:"waiting_for"`
	}
	set := func() *auto {
		t.Helper()
		var d struct {
			Auto *auto `json:"auto_merge"`
		}
		if code := e.apiAs(tok, "GET", pull, nil, &d); code != 200 {
			t.Fatalf("pull request: %d", code)
		}
		return d.Auto
	}

	// web
	page := a.ok("the pull request", 200, at)(a.get(at))
	has(t, "before", page, "Merge when checks pass", "Merge pull request")
	page = a.ok("setting it", 200, at)(a.post(at+"/merge", "method", "squash", "when", "ready", "delete", "1", "head", pr.PR.HeadSHA))
	has(t, "set", page, "Merges automatically when its checks pass", "squash into one commit, then delete feat", "pipeline &#34;ci&#34; is pending", "Cancel automatic merge")
	hasNot(t, "set", page, "Merge pull request<")
	if s := set(); s == nil || s.User != "admin" || s.Method != "squash" || !s.Delete || len(s.Waits) != 1 {
		t.Errorf("API: %+v", s)
	}
	has(t, "cancelled", a.ok("cancelling", 200, at)(a.post(at+"/cancel-merge")), "Merge when checks pass")

	// API
	var res struct {
		Merged bool
		Waits  []string `json:"waiting_for"`
	}
	if code := e.apiAs(tok, "PUT", pull+"/auto-merge", map[string]any{"head_sha": pr.PR.HeadSHA}, &res); code != 200 || res.Merged || len(res.Waits) != 1 {
		t.Errorf("PUT: %d %+v", code, res)
	}
	if code := e.apiAs("", "DELETE", pull+"/auto-merge", nil, nil); code/100 != 4 || set() == nil {
		t.Errorf("anonymous DELETE: %d", code)
	}
	if code := e.apiAs(tok, "DELETE", pull+"/auto-merge", nil, nil); code != 204 || set() != nil {
		t.Errorf("DELETE: %d", code)
	}

	// SSH
	if code, out := e.cliAs(bob, "pr", "merge", "--auto", "--cancel", "admin/app", "1"); code == 0 {
		t.Errorf("both flags: %s", out)
	}
	if code, out := e.cliAs(bob, "pr", "merge", "--auto", "admin/app", "1"); code != 0 || !strings.Contains(out, `pipeline "ci" is pending`) {
		t.Errorf("--auto: %d %s", code, out)
	}
	if _, out := e.cliAs(bob, "pr", "view", "admin/app", "1"); !strings.Contains(out, "merges automatically (merge) when its checks pass, asked for by bob") {
		t.Errorf("pr view:\n%s", out)
	}

	// TUI
	st := tui.NewStyles(colorprofile.Ascii, false)
	defer st.Close()
	p := tui.NewIssuePage(&tui.Ctx{F: e.f, User: bob, St: st, Ctx: ctx}, r, pr)
	p.Init()
	p.SetSize(140, 40)
	if got := ansi.Strip(p.View()); !strings.Contains(got, "merges automatically when its checks pass") || !strings.Contains(got, `waits: pipeline "ci" is pending`) {
		t.Errorf("TUI:\n%s", got)
	}

	// a real end of the pipeline, with the loop of the server
	lctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { e.f.AutoMergeLoop(lctx); close(done) }()
	defer func() { stop(); <-done }()
	jobs, err := e.f.Store.Jobs(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	rtok, err := e.f.Store.CreateRunner(ctx, "r", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := e.f.Store.RunnerByToken(ctx, rtok)
	if err != nil {
		t.Fatal(err)
	}
	j, err := e.f.CI.Assign(ctx, rn.ID, jobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.CI.JobFinished(ctx, j, store.StatusSuccess, 0); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the merge", func() bool {
		i, err := e.f.Store.IssueByID(ctx, pr.ID)
		return err == nil && i.State == "merged" && i.PR.MergedBy == "bob"
	})
	page = a.ok("merged", 200, at)(a.get(at))
	hasNot(t, "merged", page, "Merges automatically", "Merge when checks pass")
	if _, out := e.cliAs(bob, "pr", "merge", "--cancel", "admin/app", "1"); !strings.Contains(out, "isn't set to merge") {
		t.Errorf("--cancel after the merge: %s", out)
	}
}
