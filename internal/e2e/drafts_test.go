package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/tui"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

func TestDraftPullRequests(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	r, bob := reviewPR(t, e)
	for _, b := range []string{"two", "three", "four"} {
		if err := e.f.CreateBranch(ctx, e.admin, r, b, "feat"); err != nil {
			t.Fatal(err)
		}
	}
	tok, err := e.f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	const pulls, api = "/admin/app/pulls", "/api/v1/repos/admin/app/pulls"
	a := e.signIn(t, e.admin)
	type pull struct {
		State string
		PR    struct{ Draft bool } `json:"pull_request"`
	}
	draft := func(n string) bool {
		t.Helper()
		var d struct{ Pull pull }
		if code := e.apiAs(tok, "GET", api+"/"+n, nil, &d); code != 200 || d.Pull.State == "" {
			t.Fatalf("pull request: %d", code)
		}
		return d.Pull.PR.Draft
	}

	// web
	page := a.ok("the form", 200, "")(a.get(pulls + "/new?head=two"))
	// enter in the title presses the first button
	if first, draft := strings.Index(page, ">Create pull request<"), strings.Index(page, ">Create draft<"); first < 0 || draft < first {
		t.Errorf("the buttons: %d, %d", first, draft)
	}
	page = a.ok("opening a draft", 200, pulls+"/2")(a.post(pulls+"/new", "base", "main", "head", "two", "title", "Two", "draft", "1"))
	has(t, "a draft", page, `state-draft">draft<`, "This is a draft", "Ready for review")
	hasNot(t, "a draft", page, "Merge pull request<", "Turn into a draft")
	has(t, "the list", a.ok("the list", 200, "")(a.get(pulls)), "dot-draft", `<span class="pill">draft</span>`)
	page = a.ok("marking it as ready", 200, pulls+"/2")(a.post(pulls + "/2/draft"))
	has(t, "ready", page, `state-open">open<`, "Merge pull request<", "Turn into a draft")
	a.ok("and back", 200, pulls+"/2")(a.post(pulls+"/2/draft", "on", "1"))
	if !draft("2") || draft("1") {
		t.Error("API: 2 should be a draft, and 1 not")
	}
	page = a.ok("closing", 200, "")(a.post(pulls+"/2/comment", "body", "", "state", "closed"))
	has(t, "a closed draft", page, `state-closed">closed<`)
	hasNot(t, "a closed draft", page, "This is a draft", "Turn into a draft")

	// API
	var p pull
	if code := e.apiAs(tok, "POST", api, map[string]any{"head": "three", "title": "Three", "draft": true}, &p); code != 201 || !p.PR.Draft || p.State != "open" {
		t.Errorf("POST: %d %+v", code, p)
	}
	if code := e.apiAs(tok, "POST", api+"/3/merge", map[string]any{}, nil); code/100 != 4 {
		t.Errorf("merged a draft: %d", code)
	}
	if code := e.apiAs(tok, "PATCH", api+"/3", map[string]any{"draft": false}, &p); code != 200 || p.PR.Draft {
		t.Errorf("PATCH: %d %+v", code, p)
	}

	// SSH
	if code, out := e.cliAs(bob, "pr", "create", "--draft", "-t", "Four", "admin/app", "four"); code != 0 {
		t.Errorf("pr create: %s", out)
	}
	if _, out := e.cliAs(bob, "pr", "list", "admin/app"); !strings.Contains(out, "4  draft") {
		t.Errorf("pr list:\n%s", out)
	}
	if code, out := e.cliAs(bob, "pr", "merge", "admin/app", "4"); code == 0 || !strings.Contains(out, "is a draft") {
		t.Errorf("pr merge: %d %s", code, out)
	}
	if _, out := e.cliAs(bob, "pr", "view", "admin/app", "4"); !strings.Contains(out, "[draft]") || !strings.Contains(out, "blocked: it is a draft") {
		t.Errorf("pr view:\n%s", out)
	}

	// TUI
	st := tui.NewStyles(colorprofile.Ascii, false)
	defer st.Close()
	view := func() string {
		i, err := e.f.Store.IssueByNumber(ctx, r.ID, 4)
		if err != nil {
			t.Fatal(err)
		}
		p := tui.NewIssuePage(&tui.Ctx{F: e.f, User: bob, St: st, Ctx: ctx}, r, i)
		p.Init()
		p.SetSize(140, 40)
		return ansi.Strip(p.View())
	}
	if got := view(); !strings.Contains(got, "press D when it is ready") || strings.Contains(got, "press m to merge") {
		t.Errorf("TUI, a draft:\n%s", got)
	}
	if code, out := e.cliAs(bob, "pr", "ready", "admin/app", "4"); code != 0 || draft("4") {
		t.Errorf("pr ready: %d %s", code, out)
	}
	if got := view(); strings.Contains(got, "draft and can't") || !strings.Contains(got, "press m to merge") {
		t.Errorf("TUI, ready:\n%s", got)
	}
	if code, out := e.cliAs(bob, "pr", "ready", "--undo", "admin/app", "4"); code != 0 || !draft("4") {
		t.Errorf("pr ready --undo: %d %s", code, out)
	}
}
