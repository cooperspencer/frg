package e2e

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// An archived repository can be read, but not changed: by nobody, in no
// interface. Its settings can.
func TestArchivedRepository(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, bob := reviewPR(t, e)
	carol, err := f.Store.CreateUser(ctx, "carol", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r.Private = false
	if err := f.UpdateRepo(ctx, e.admin, r); err != nil {
		t.Fatal(err)
	}
	if _, err := f.SaveWikiPage(ctx, e.admin, r, forge.WikiEdit{Name: "Home", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	mine, err := f.CreateIssue(ctx, carol, r, "Carol's", "")
	if err != nil {
		t.Fatal(err)
	}
	pr, err := f.Store.IssueByNumber(ctx, r.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	said := &store.Comment{Body: "hello"}
	if err := f.Comment(ctx, carol, r, mine, said); err != nil {
		t.Fatal(err)
	}
	line := &store.Comment{Body: "why?", Path: "a", Line: 1}
	if err := f.Comment(ctx, carol, r, pr, line); err != nil {
		t.Fatal(err)
	}
	cs, err := f.Store.Comments(ctx, mine.ID)
	if err != nil || len(cs) != 1 {
		t.Fatalf("comments: %+v %v", cs, err)
	}
	threads, err := f.Store.Comments(ctx, pr.ID)
	if err != nil || len(threads) != 1 {
		t.Fatalf("threads: %+v %v", threads, err)
	}

	const at, api = "/admin/app", "/api/v1/repos/admin/app"
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "p", File: "p", Trigger: "push", Ref: "refs/heads/main", SHA: strings.Repeat("a", 40), Status: store.StatusPending}, e.admin.ID,
		[]store.NewJob{{Key: "j", Name: "j"}})
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := e.signIn(t, e.admin), e.signIn(t, bob), e.signIn(t, carol)
	if code, _, _ := b.post(at+"/settings", "do", "archive"); code != 404 && code != 403 {
		t.Errorf("a writer archives: %d", code)
	}
	if err := f.SetArchived(ctx, bob, r, true); !errors.Is(err, forge.ErrForbidden) {
		t.Errorf("a writer archives: %v", err)
	}
	has(t, "settings", a.ok("settings", 200, "")(a.get(at+"/settings")), "Archive</h2>", `value="archive"`)
	page := a.ok("archive", 200, at+"/settings")(a.post(at+"/settings", "do", "archive"))
	has(t, "archived", page, "This repository is archived", "Unarchive</h2>")
	if r, err = f.Store.RepoByID(ctx, r.ID); err != nil || !r.Archived {
		t.Fatalf("not archived: %+v %v", r, err)
	}

	// Whatever somebody tries, even as an admin of the server.
	for _, u := range []*store.User{e.admin, bob, carol} {
		for what, err := range map[string]error{
			"open an issue":     second(f.CreateIssue(ctx, u, r, "x", "")),
			"open a PR":         second(f.OpenPR(ctx, u, r, "main", r, "feat", "x", "")),
			"comment":           f.Comment(ctx, u, r, mine, &store.Comment{Body: "x"}),
			"approve":           f.Comment(ctx, u, r, pr, &store.Comment{Body: "x", Review: "approve"}),
			"edit a comment":    f.EditComment(ctx, u, r, mine, cs[0].ID, "x"),
			"edit an issue":     f.EditIssue(ctx, u, r, mine),
			"close":             f.SetIssueState(ctx, u, r, mine, "closed"),
			"draft":             f.SetDraft(ctx, u, r, pr, true),
			"assign":            second(f.Assign(ctx, u, r, mine, []string{"bob"}, nil)),
			"resolve":           f.ResolveThread(ctx, u, r, pr, threads[0].ID, true),
			"attach a file":     second(f.AddAttachment(ctx, u, r, "a.txt", strings.NewReader("x"))),
			"withdraw a review": f.WithdrawReviewRequest(ctx, u, r, pr, "bob"),
			"ask for a review":  second(f.RequestReviews(ctx, u, r, pr, []string{"bob"})),
			"merge":             second(f.Merge(ctx, u, r, pr, forge.MergeOptions{})),
			"edit a file":       second(f.EditFile(ctx, u, r, forge.FileEdit{Branch: "main", Path: "b", Content: []byte("x")})),
			"delete a branch":   f.DeleteBranch(ctx, u, r, "feat"),
			"edit the wiki":     second(f.SaveWikiPage(ctx, u, r, forge.WikiEdit{Name: "B", Content: "x"})),
			"release":           second(f.CreateRelease(ctx, u, r, "v1", "main", "", "")),
			"run a pipeline":    second(f.TriggerManual(ctx, u, r, "main", "")),
			"change a column":   second(f.AddBoardColumn(ctx, u, r, "x")),
		} {
			if !errors.Is(err, forge.ErrForbidden) {
				t.Errorf("%s: %s: %v", u.Name, what, err)
			}
		}
	}
	if runs, err := f.CI.Dispatch(ctx, r, ci.Trigger{Kind: "schedule", Ref: "refs/heads/main"}); len(runs) != 0 || err != nil {
		t.Errorf("a pipeline started: %v %v", runs, err)
	}

	// web: readable, without offers that don't work
	for _, p := range []string{"", "/issues", "/issues/2", "/pulls", "/pulls/1", "/pulls/1/files", "/board", "/runs", "/releases", "/wiki", "/branches", "/tags", "/blob/main/a", "/blame/main/a", "/commits/main"} {
		for who, x := range map[string]*browser{"admin": a, "carol": c} {
			page := x.ok(who+" "+p, 200, "")(x.get(at + p))
			has(t, who+" "+p, page, "This repository is archived")
			hasNot(t, who+" "+p, page, ">New issue<", ">New pull request<", ">New file<", ">New branch<", "/comment\"", ">Edit<", "issues/new", "pulls/new", ">Review changes<", "Merge pull request")
		}
	}
	for _, p := range []string{"/issues/new", "/pulls/new"} {
		c.ok(p, 200, at+strings.TrimSuffix(p, "/new"))(c.get(at + p))
	}
	if code, body, _ := c.post(at+"/issues/2/comment", "body", "x"); code != 403 || !strings.Contains(body, "archived and read-only") {
		t.Errorf("comment: %d %s", code, body)
	}
	has(t, "the list", a.ok("the list", 200, "")(a.get("/")), ">archived<")

	// what still waits for a runner can be cancelled
	has(t, "a run", b.ok("a run", 200, "")(b.get(at+"/runs/1")), "/runs/1/cancel")
	hasNot(t, "a reader's run", c.ok("a run", 200, "")(c.get(at+"/runs/1")), "/runs/1/cancel")
	if err := f.CancelRun(ctx, carol, r, run); !errors.Is(err, forge.ErrForbidden) {
		t.Errorf("a reader cancels: %v", err)
	}
	b.ok("cancel", 200, "")(b.post(at + "/runs/1/cancel"))
	if run, err = f.Store.RunByID(ctx, run.ID); err != nil || !store.IsTerminal(run.Status) {
		t.Errorf("cancelled: %+v %v", run, err)
	}
	hasNot(t, "the cancelled run", b.ok("a run", 200, "")(b.get(at+"/runs/1")), "/rerun", "/retry")

	// Git, with the reason
	clone := filepath.Join(t.TempDir(), "c")
	url := strings.Replace(e.srv.URL, "http://", "http://admin:"+e.token+"@", 1) + at + ".git"
	git(t, ".", "clone", "-q", url, clone)
	os.WriteFile(filepath.Join(clone, "b"), []byte("x"), 0o644)
	git(t, clone, "add", ".")
	git(t, clone, "commit", "-q", "-m", "x")
	if out, err := exec.Command("git", "-C", clone, "push", "-q", "origin", "HEAD").CombinedOutput(); err == nil {
		t.Errorf("pushed: %s", out)
	}

	// SSH
	if code, out := e.cliAs(carol, "issue", "create", "-t", "x", "admin/app"); code == 0 || !strings.Contains(out, "archived") {
		t.Errorf("issue create: %d %s", code, out)
	}
	if code, out := e.cliAs(e.admin, "ci", "trigger", "admin/app"); code == 0 || !strings.Contains(out, "archived") {
		t.Errorf("ci trigger: %d %s", code, out)
	}
	if code, out := e.cliAs(carol, "repo", "info", "admin/app"); code != 0 || !strings.Contains(out, "archived") {
		t.Errorf("repo info: %d %s", code, out)
	}

	// settings: every section opens, and somebody can lose their access
	for _, s := range []string{"", "/access", "/branches", "/secrets", "/variables", "/environments", "/mirrors", "/hooks"} {
		a.ok("settings"+s, 200, "")(a.get(at + "/settings" + s))
	}
	if err := f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: "x", Push: "write"}); err != nil {
		t.Errorf("protect: %v", err)
	}
	if err := f.RemoveCollaborator(ctx, e.admin, r, bob.ID); err != nil {
		t.Errorf("take access away: %v", err)
	}

	// API: and back
	var d struct{ Archived bool }
	if code := e.api("GET", api, nil, &d); code != 200 || !d.Archived {
		t.Errorf("GET: %d %+v", code, d)
	}
	if code := e.api("POST", api+"/issues", map[string]any{"title": "x"}, nil); code != 403 {
		t.Errorf("POST issues: %d", code)
	}
	if code := e.api("PATCH", api, map[string]any{"description": "still"}, &d); code != 200 || !d.Archived {
		t.Errorf("a change of something else: %d %+v", code, d)
	}
	if code := e.api("PATCH", api, map[string]any{"archived": false}, &d); code != 200 || d.Archived {
		t.Errorf("unarchive: %d %+v", code, d)
	}
	git(t, clone, "push", "-q", "origin", "HEAD")
	c.ok("comment again", 200, "")(c.post(at+"/issues/2/comment", "body", "back"))
	if code, out := e.cliAs(e.admin, "repo", "edit", "--archived", "true", "admin/app"); code != 0 {
		t.Errorf("repo edit: %s", out)
	}
	if r, _ = f.Store.RepoByID(ctx, r.ID); !r.Archived {
		t.Error("repo edit --archived didn't archive")
	}
}

func second[T any](_ T, err error) error { return err }

// A private archived repository doesn't tell strangers that it is there.
func TestArchivedStaysHidden(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	r, _ := reviewPR(t, e)
	eve, err := e.f.Store.CreateUser(ctx, "eve", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetArchived(ctx, e.admin, r, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.CreateIssue(ctx, eve, r, "x", ""); err != forge.ErrForbidden {
		t.Errorf("issue: %v", err)
	}
	if _, _, err := e.f.ResolveRepo(ctx, eve, "admin/app", store.AccessWrite); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("resolve: %v", err)
	}
}

func TestArchivedMirrorPauses(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	r, _ := reviewPR(t, e)
	m := &store.Mirror{RepoID: r.ID, Direction: forge.MirrorPush, URL: "https://example.com/x.git", NextSync: time.Now().Add(-time.Hour)}
	if err := e.f.Store.CreateMirror(ctx, m); err != nil {
		t.Fatal(err)
	}
	due := func() int {
		ms, err := e.f.Store.DueMirrors(ctx, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		_, next, err := e.f.Store.NextMirrorAt(ctx)
		if err != nil || next != (len(ms) > 0) {
			t.Errorf("due %d, next %v %v", len(ms), next, err)
		}
		return len(ms)
	}
	if due() != 1 {
		t.Fatal("the mirror isn't due")
	}
	if err := e.f.SetArchived(ctx, e.admin, r, true); err != nil {
		t.Fatal(err)
	}
	if due() != 0 {
		t.Error("the mirror of an archived repository is due")
	}
	if err := e.f.SyncMirror(ctx, m.ID); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Errorf("sync: %v", err)
	}
	if err := e.f.SyncMirrorNow(ctx, e.admin, r, m.ID); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Errorf("sync now: %v", err)
	}
	if err := e.f.SetArchived(ctx, e.admin, r, false); err != nil {
		t.Fatal(err)
	}
	if due() != 1 {
		t.Error("the mirror doesn't go on")
	}
}

// A merge that waits for its checks doesn't happen after archiving, and isn't
// left behind either.
func TestArchivedCancelsAutoMerge(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.f.AutoMergeLoop(ctx); close(done) }()
	defer func() { stop(); <-done }()
	r, _ := reviewPR(t, e)
	if err := e.f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: "main", Push: "write", Approvals: 1}); err != nil {
		t.Fatal(err)
	}
	pr, err := e.f.Store.IssueByNumber(ctx, r.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, waits, err := e.f.MergeWhenReady(ctx, e.admin, r, pr, forge.MergeOptions{}); err != nil || len(waits) == 0 {
		t.Fatalf("waits: %v %v", waits, err)
	}
	if err := e.f.SetArchived(ctx, e.admin, r, true); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if am, err := e.f.Store.AutoMerge(ctx, pr.ID); err != nil {
			t.Fatal(err)
		} else if am == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("still to be merged")
		}
	}
	if pr, err = e.f.Store.IssueByID(ctx, pr.ID); err != nil || pr.State != "open" {
		t.Errorf("the pull request: %+v %v", pr, err)
	}
}
