package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/tui"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

func TestMentionsAndWatching(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	_, bob := reviewPR(t, e)
	tok, err := e.f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	const at, pull = "/admin/app/pulls/1", "/api/v1/repos/admin/app/pulls/1"
	a, b := e.signIn(t, e.admin), e.signIn(t, bob)
	watching := func() bool {
		t.Helper()
		var d struct{ Watching *bool }
		if code := e.apiAs(tok, "GET", pull, nil, &d); code != 200 || d.Watching == nil {
			t.Fatalf("pull request: %d, %v", code, d.Watching)
		}
		return *d.Watching
	}

	// web: a mention is a link, and is in the inbox
	has(t, "bob's view", b.ok("the pull request", 200, at)(b.get(at)), "You're only notified when mentioned.")
	page := a.ok("commenting", 200, "")(a.post(at+"/comment", "body", "@Bob and @nobody: `@bob`"))
	has(t, "the comment", page, `<a href="/bob">@Bob</a> and @nobody: <code>@bob</code>`, "You're notified of activity here.")
	has(t, "bob's inbox", b.ok("inbox", 200, "")(b.get("/-/inbox")), "mentioned you", "admin commented on PR ")
	if !watching() {
		t.Error("bob was mentioned and doesn't watch it")
	}
	has(t, "unwatched", b.ok("unwatching", 200, at)(b.post(at+"/watch")), "You're only notified when mentioned.")
	if watching() {
		t.Error("bob still watches it")
	}
	has(t, "watched", b.ok("watching", 200, at)(b.post(at+"/watch", "on", "1")), "You're notified of activity here.")

	// API
	var ns []struct{ Reason string }
	if code := e.apiAs(tok, "GET", "/api/v1/notifications", nil, &ns); code != 200 || len(ns) != 1 || ns[0].Reason != "mentioned" {
		t.Errorf("notifications: %d, %+v", code, ns)
	}
	for _, method := range []string{"DELETE", "PUT"} {
		if code := e.apiAs(tok, method, pull+"/watch", nil, nil); code != 204 || watching() != (method == "PUT") {
			t.Errorf("%s: %d, watching: %v", method, code, watching())
		}
	}
	if code := e.apiAs("", "PUT", pull+"/watch", nil, nil); code/100 != 4 {
		t.Errorf("anonymous: %d", code)
	}

	// SSH
	if code, out := e.cliAs(bob, "pr", "watch", "admin/app", "1", "off"); code != 0 || watching() {
		t.Errorf("pr watch off: %d %s", code, out)
	}
	if code, out := e.cliAs(bob, "issue", "watch", "admin/app", "1"); code != 0 || !watching() {
		t.Errorf("issue watch: %d %s", code, out)
	}
	if _, out := e.cliAs(bob, "notifications", "list"); !strings.Contains(out, "(mentions you)") {
		t.Errorf("notifications:\n%s", out)
	}

	// TUI
	st := tui.NewStyles(colorprofile.Ascii, false)
	defer st.Close()
	r, _ := e.f.Store.RepoByName(ctx, "admin", "app")
	pr, err := e.f.Store.IssueByNumber(ctx, r.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	view := func() string {
		p := tui.NewIssuePage(&tui.Ctx{F: e.f, User: bob, St: st, Ctx: ctx}, r, pr)
		p.Init()
		p.SetSize(140, 40)
		return ansi.Strip(p.View())
	}
	if got := view(); !strings.Contains(got, "· watching") {
		t.Errorf("TUI, watching:\n%s", got)
	}
	if err := e.f.WatchIssue(ctx, bob, r, pr, false); err != nil {
		t.Fatal(err)
	}
	if got := view(); strings.Contains(got, "· watching") {
		t.Errorf("TUI, not watching:\n%s", got)
	}
}
