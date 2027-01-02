package forge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

type autoEnv struct{ *reviewEnv }

func newAutoEnv(t *testing.T) *autoEnv {
	e := &autoEnv{newReviewEnv(t, config.Default())}
	e.told()
	return e
}

// run starts a pipeline for the pull request's latest commit.
func (e *autoEnv) run(name string) *store.Run {
	e.t.Helper()
	e.reload()
	run, err := e.Store.CreateRun(context.Background(), &store.Run{RepoID: e.r.ID, Pipeline: name, Trigger: "pull_request", PRNumber: e.pr.Number,
		Ref: "refs/pull/1/head", SHA: e.pr.PR.HeadSHA, Status: store.StatusRunning}, e.bob.ID, nil)
	e.must(err)
	return run
}

// end finishes a pipeline, and lets the loop do what it has to.
func (e *autoEnv) end(run *store.Run, status string) {
	e.t.Helper()
	ctx := context.Background()
	e.must(e.Store.SetRunStatus(ctx, run.ID, status, ""))
	run.Status = status
	e.runFinished(ctx, run)
	e.loop()
}

// loop does one round of AutoMergeLoop, for what it was woken for.
func (e *autoEnv) loop() {
	select {
	case <-e.autoMerges.wake:
	default:
		return
	}
	ids := e.autoMerges.ids
	e.autoMerges.ids = map[int64]bool{}
	for id := range ids {
		e.runAutoMerge(context.Background(), id)
	}
}

func (e *autoEnv) set(who *store.User, o MergeOptions) []string {
	e.t.Helper()
	sha, waits, err := e.MergeWhenReady(context.Background(), who, e.r, e.pr, o)
	e.must(err)
	if sha != "" || len(waits) == 0 {
		e.t.Fatalf("merged as %q, waits for %q", sha, waits)
	}
	return waits
}

// is checks the state of the pull request and whether it is set to merge.
func (e *autoEnv) is(when, state string, set bool) {
	e.t.Helper()
	e.reload()
	a, err := e.Store.AutoMerge(context.Background(), e.pr.ID)
	e.must(err)
	if e.pr.State != state || (a != nil) != set {
		e.t.Fatalf("%s: %s, set to merge: %v; want %s, %v", when, e.pr.State, a != nil, state, set)
	}
	if ids, err := e.Store.AutoMerges(context.Background(), ""); err != nil || (len(ids) > 0) != set {
		e.t.Fatalf("%s: requests %v, %v", when, ids, err)
	}
}

func TestAutoMerge(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t)
	ctx := context.Background()
	a, b := e.run("build"), e.run("test")
	if got := e.set(e.carol, MergeOptions{Method: "squash", DeleteBranch: true}); !slices.Equal(got, []string{`pipeline "test" is running`, `pipeline "build" is running`}) {
		t.Errorf("waits for %q", got)
	}
	if got := e.told(); got != "admin:" {
		t.Errorf("set: told %q", got)
	}
	e.end(a, store.StatusSuccess)
	e.is("one of two passed", "open", true)
	e.end(b, store.StatusSuccess)
	e.is("both passed", "merged", false)
	if e.pr.PR.MergedBy != "carol" {
		t.Errorf("merged by %s", e.pr.PR.MergedBy)
	}
	g := e.Git(e.r)
	if c, err := g.Commit(ctx, e.pr.PR.MergeSHA); err != nil || len(c.Parents) != 1 || c.Author != "carol" {
		t.Errorf("not squashed by carol: %+v, %v", c, err)
	}
	if _, err := g.ResolveRef(ctx, "refs/heads/feat"); err == nil {
		t.Error("the branch is still there")
	}
	// carol is told although she did it, and once
	if got := e.told(); !strings.Contains(got, "carol:auto_merge") || strings.Count(got, "carol") != 1 || !strings.Contains(got, "bob:takes_part") {
		t.Errorf("merged: told %q", got)
	}
}

// Nothing merges that whoever asked for it didn't agree to.
func TestAutoMergeCancelled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct {
		do  func(e *autoEnv)
		why string // in carol's inbox ("": not told)
	}{
		"new commits":    {func(e *autoEnv) { e.save("feat", "", "3") }, "it has new commits"},
		"conflict":       {func(e *autoEnv) { e.save("main", "", "9") }, "it conflicts with main"},
		"no more access": {func(e *autoEnv) { e.must(e.SetCollaborator(ctx, e.admin, e.r, "carol", "read")) }, "may not merge any more"},
		"closed": {func(e *autoEnv) {
			e.must(e.SetIssueState(ctx, e.bob, e.r, e.pr, "closed"))
			e.must(e.SetIssueState(ctx, e.bob, e.r, e.pr, "open"))
		}, ""},
		"cancelled by carol": {func(e *autoEnv) { e.must(e.CancelAutoMerge(ctx, e.carol, e.r, e.pr)) }, ""},
		"cancelled by admin": {func(e *autoEnv) { e.must(e.CancelAutoMerge(ctx, e.admin, e.r, e.pr)) }, "admin cancelled the automatic merge of PR #1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newAutoEnv(t)
			run := e.run("ci")
			e.set(e.carol, MergeOptions{})
			e.told()
			c.do(e)
			e.end(run, store.StatusSuccess)
			e.is(name, "open", false)
			if name == "new commits" {
				e.end(e.run("ci"), store.StatusSuccess)
				e.is("the new commits passed", "open", false)
			}
			evs, err := e.Store.Notifications(ctx, e.carol.ID, 100)
			e.must(err)
			var got []string
			for _, ev := range evs {
				if ev.Reason == store.ReasonAutoMerge && !ev.Read {
					got = append(got, ev.Summary)
				}
			}
			if c.why == "" && len(got) != 0 || c.why != "" && (len(got) != 1 || !strings.Contains(got[0], c.why)) {
				t.Errorf("carol was told %q, want %q", got, c.why)
			}
		})
	}
}

func TestAutoMergeWaits(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t)
	ctx := context.Background()
	rule := protect.Rule{Pattern: "main", Push: protect.PushWrite, Approvals: 1, Checks: []string{"ci"}, AdminBypass: true}
	e.must(e.SetProtection(ctx, e.admin, e.r, rule))

	// admins can bypass the rule, but not by accident
	if got := strings.Join(e.set(e.admin, MergeOptions{}), "; "); !strings.Contains(got, "approval") || !strings.Contains(got, `"ci" hasn't run`) {
		t.Errorf("waits for %q", got)
	}
	e.told()
	run := e.run("ci")
	e.end(run, store.StatusFailure)
	e.is("failed", "open", true)
	e.end(run, store.StatusSuccess) // retried
	e.is("not approved", "open", true)
	other := e.run("lint") // not required, but it counts
	e.review(e.carol, "approve")
	e.loop()
	e.is("another one runs", "open", true)
	e.end(other, store.StatusSuccess)
	e.is("all there", "merged", false)
}

func TestAutoMergeChangesRequested(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t) // main isn't protected
	run := e.run("ci")
	e.set(e.admin, MergeOptions{})
	e.review(e.carol, "changes")
	e.end(run, store.StatusSuccess)
	e.is("carol wants changes", "open", true)
	e.review(e.carol, "approve")
	e.loop()
	e.is("carol approved", "merged", false)
}

func TestAutoMergeRuleRelaxed(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t)
	ctx := context.Background()
	e.must(e.SetProtection(ctx, e.admin, e.r, protect.Rule{Pattern: "main", Push: protect.PushWrite, Approvals: 1}))
	e.set(e.carol, MergeOptions{})
	e.must(e.RemoveProtection(ctx, e.admin, e.r, "main"))
	e.loop()
	e.is("nothing to wait for any more", "merged", false)
}

func TestAutoMergeRefused(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t)
	ctx := context.Background()
	e.run("ci")
	try := func(who *store.User, o MergeOptions) error {
		_, _, err := e.MergeWhenReady(ctx, who, e.r, e.pr, o)
		return err
	}
	limited := func(scopes string, repos ...string) *store.User {
		u := *e.carol
		g, err := store.ParseScopes(scopes)
		e.must(err)
		g.Repos = repos
		u.Grant = g
		return &u
	}
	for name, u := range map[string]*store.User{"nobody": nil, "guest": e.guest, "reader": e.dave, "token for issues": limited("issues:write"),
		"token for other repositories": limited("code:write issues:write", "admin/other")} {
		if err := try(u, MergeOptions{}); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := try(e.carol, MergeOptions{Head: strings.Repeat("a", 40)}); !errors.Is(err, ErrHeadMoved) {
		t.Errorf("another commit: %v", err)
	}
	if err := try(e.carol, MergeOptions{Method: "rebase"}); err == nil {
		t.Error("unknown method accepted")
	}
	e.must(e.SetProtection(ctx, e.admin, e.r, protect.Rule{Pattern: "main", Push: protect.PushAdmin}))
	if err := try(e.carol, MergeOptions{}); err == nil || !strings.Contains(err.Error(), "only repository admins") {
		t.Errorf("waiting in vain: %v", err)
	}
	e.is("all refused", "open", false)

	// the token's limits still hold when it merges
	e.must(e.RemoveProtection(ctx, e.admin, e.r, "main"))
	e.pr.State = "open"
	e.set(limited("code:write issues:write", "admin/app"), MergeOptions{})
	a, err := e.Store.AutoMerge(ctx, e.pr.ID)
	e.must(err)
	u, err := e.autoMergeActor(ctx, a)
	e.must(err)
	if u.Grant.Full || u.Grant.Allows(store.ScopeAdmin, store.AccessAdmin) || !slices.Equal(u.OnlyRepos(), []string{"admin/app"}) {
		t.Errorf("merges with %s", u.Grant.Summary())
	}
	if err := e.CancelAutoMerge(ctx, e.dave, e.r, e.pr); !errors.Is(err, ErrForbidden) {
		t.Errorf("a reader cancels: %v", err)
	}
	e.is("still set", "open", true)
}

func TestAutoMergeAtOnce(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t)
	e.end(e.run("ci"), store.StatusSuccess)
	sha, waits, err := e.MergeWhenReady(context.Background(), e.bob, e.r, e.pr, MergeOptions{})
	if err != nil || sha == "" || len(waits) != 0 {
		t.Fatalf("%q, %q, %v", sha, waits, err)
	}
	e.is("nothing to wait for", "merged", false)
}

// The loop looks at once at what happened while the server was down.
func TestAutoMergeLoop(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t)
	run := e.run("ci")
	e.set(e.carol, MergeOptions{})
	e.must(e.Store.SetRunStatus(context.Background(), run.ID, store.StatusSuccess, "")) // nobody heard of it
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.AutoMergeLoop(ctx); close(done) }()
	for end := time.Now().Add(15 * time.Second); e.pr.State != "merged" && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		e.reload()
	}
	stop()
	<-done
	e.is("after the start", "merged", false)
}
