package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// reviewPR has a pull request by admin in admin/app, where bob may write.
func reviewPR(t *testing.T, e *env) (r *store.Repo, bob *store.User) {
	t.Helper()
	ctx := context.Background()
	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if bob, err = e.f.Store.CreateUser(ctx, "bob", false, false); err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetCollaborator(ctx, e.admin, r, "bob", "write"); err != nil {
		t.Fatal(err)
	}
	for _, x := range []forge.FileEdit{{Branch: "main", Path: "a", Content: []byte("1")}, {Branch: "main", NewBranch: "feat", OldPath: "a", Path: "a", Content: []byte("2")}} {
		if _, err := e.f.EditFile(ctx, e.admin, r, x); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.f.OpenPR(ctx, e.admin, r, "main", r, "feat", "Add <b>", ""); err != nil {
		t.Fatal(err)
	}
	return r, bob
}

func TestWebReviewRequests(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	_, bob := reviewPR(t, e)
	const at = "/admin/app/pulls/1"
	a, b := e.signIn(t, e.admin), e.signIn(t, bob)

	page := a.ok("the pull request", 200, at)(a.get(at))
	has(t, "the pull request", page, "None yet.", "Ask for review", `<option value="bob">`)
	hasNot(t, "the inbox at first", b.ok("inbox", 200, "")(b.get("/-/inbox")), "Waiting for your review")

	page = a.ok("asking", 200, at)(a.post(at+"/ask-review", "reviewers", "bob"))
	has(t, "after asking", page, "Waiting for <b>bob</b>", "Withdraw")
	hasNot(t, "after asking", page, "None yet.")
	inbox := b.ok("inbox", 200, "")(b.get("/-/inbox"))
	has(t, "bob's inbox", inbox, "Waiting for your review", `href="/admin/app/pulls/1"`, "Add &lt;b&gt;", "admin asked bob to review PR ")
	if code, body, _ := a.post(at+"/ask-review", "reviewers", "bob"); code != 422 || !strings.Contains(body, "already asked") {
		t.Errorf("asking twice: %d", code)
	}
	if code, _, _ := a.post(at+"/ask-review", "reviewers", "nobody"); code != 422 {
		t.Errorf("asking nobody: %d", code)
	}

	head := field(t, b.ok("files", 200, "")(b.get(at+"/files")), "head")
	b.ok("reviewing", 200, "")(b.post(at+"/review", "event", "changes", "head", head, "body", "no"))
	hasNot(t, "the inbox after the review", b.ok("inbox", 200, "")(b.get("/-/inbox")), "Waiting for your review")
	page = a.ok("the pull request", 200, at)(a.get(at))
	has(t, "after the review", page, "requested changes", "Ask again")
	hasNot(t, "after the review", page, "Waiting for <b>")
	page = a.ok("asking again", 200, at)(a.post(at+"/ask-review", "reviewers", "bob"))
	has(t, "asked again", page, "requested changes", "Waiting for <b>bob</b>")
	hasNot(t, "asked again", page, "Ask again")

	page = a.ok("withdrawing", 200, at)(a.post(at+"/withdraw-review", "user", "bob"))
	hasNot(t, "withdrawn", page, "Waiting for <b>")

	// closed and merged: who was asked is no longer waited for
	a.ok("asking", 200, at)(a.post(at+"/ask-review", "reviewers", "bob"))
	page = a.ok("closing", 200, "")(a.post(at+"/comment", "state", "closed"))
	has(t, "closed", page, "requested changes")
	hasNot(t, "closed", page, "Waiting for <b>", "Ask for review", "Ask again")
	a.ok("reopening", 200, "")(a.post(at+"/comment", "state", "open"))
	a.ok("merging", 200, at)(a.post(at+"/merge", "method", "merge", "head", head))
	hasNot(t, "merged", a.ok("the merged one", 200, at)(a.get(at)), "Waiting for <b>", "Ask for review")
}

func TestReviewRequestsAPIAndCLI(t *testing.T) {
	t.Parallel()

	e := setup(t)
	r, bob := reviewPR(t, e)
	ctx := context.Background()
	tok, err := e.f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	const pulls = "/api/v1/repos/admin/app/pulls/1"
	type request struct {
		User, State string
		By          string `json:"requested_by"`
	}
	requests := func() []request {
		t.Helper()
		var d struct {
			Requests []request `json:"review_requests"`
		}
		if code := e.api("GET", pulls, nil, &d); code != 200 || d.Requests == nil {
			t.Fatalf("pull request: %d, %v", code, d.Requests)
		}
		return d.Requests
	}
	wanted := func() (out []struct {
		Repo, Title string
		Number      int64
	}) {
		t.Helper()
		if code := e.apiAs(tok, "GET", "/api/v1/user/review-requests", nil, &out); code != 200 || out == nil {
			t.Fatalf("wanted: %d, %v", code, out)
		}
		return out
	}

	if len(requests()) != 0 || len(wanted()) != 0 {
		t.Error("somebody was asked already")
	}
	var res struct{ Asked []string }
	if code := e.api("POST", pulls+"/review-requests", map[string]any{"reviewers": []string{"bob"}}, &res); code != 201 || len(res.Asked) != 1 || res.Asked[0] != "bob" {
		t.Fatalf("asking: %d, %v", code, res)
	}
	if got := requests(); len(got) != 1 || got[0] != (request{"bob", "waiting", "admin"}) {
		t.Errorf("asked: %+v", got)
	}
	if got := wanted(); len(got) != 1 || got[0].Repo != "admin/app" || got[0].Number != 1 || got[0].Title != "Add <b>" {
		t.Errorf("wanted: %+v", got)
	}
	if code := e.apiAs("", "GET", "/api/v1/user/review-requests", nil, nil); code != 401 {
		t.Errorf("anonymous: %d", code)
	}
	if code, out := e.cliAs(bob, "pr", "to-review"); code != 0 || !strings.Contains(out, "admin/app") || !strings.Contains(out, "Add <b>") {
		t.Errorf("to-review: %d\n%s", code, out)
	}
	if code, out := e.cliAs(bob, "pr", "view", "admin/app", "1"); code != 0 || !strings.Contains(out, "waiting for a review by: bob") {
		t.Errorf("view: %d\n%s", code, out)
	}
	if code, out := e.cliAs(bob, "pr", "approve", "admin/app", "1"); code != 0 {
		t.Fatalf("approve: %s", out)
	}
	if got := requests(); len(got) != 1 || got[0].State != "approved" {
		t.Errorf("approved: %+v", got)
	}
	if len(wanted()) != 0 {
		t.Error("still wanted")
	}

	// new commits, asked again over SSH
	if _, err := e.f.EditFile(ctx, e.admin, r, forge.FileEdit{Branch: "feat", OldPath: "a", Path: "a", Content: []byte("3")}); err != nil {
		t.Fatal(err)
	}
	if code, out := e.cliAs(e.admin, "pr", "request-review", "admin/app", "1", "bob"); code != 0 || !strings.Contains(out, "asked bob to review #1") {
		t.Errorf("request-review: %d\n%s", code, out)
	}
	if code, _ := e.cliAs(e.admin, "pr", "request-review", "admin/app", "1", "bob"); code == 0 {
		t.Error("asked twice over SSH")
	}
	if code := e.api("DELETE", pulls+"/review-requests/bob", nil, nil); code != 204 {
		t.Errorf("withdrawing: %d", code)
	}
	if code := e.api("POST", pulls+"/review-requests", map[string]any{"reviewers": []string{"bob"}}, nil); code != 201 {
		t.Errorf("asking after withdrawing: %d", code)
	}
	if code, out := e.cliAs(e.admin, "pr", "request-review", "--withdraw", "admin/app", "1", "bob"); code != 0 || len(requests()) != 0 {
		t.Errorf("withdrawing over SSH: %d\n%s", code, out)
	}
}
