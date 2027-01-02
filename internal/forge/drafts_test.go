package forge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

func TestDrafts(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t)
	ctx := context.Background()
	e.must(e.SetProtection(ctx, e.admin, e.r, protect.Rule{Pattern: "main", Push: protect.PushWrite, AdminBypass: true}))
	if e.pr.PR.Draft || e.pr.Status() != "open" {
		t.Error("a pull request is a draft without anybody saying so")
	}
	run := e.run("ci")
	e.set(e.carol, MergeOptions{})
	e.told()

	// nobody merges it: not by hand, not later, not admins who bypass the rule
	e.must(e.SetDraft(ctx, e.bob, e.r, e.pr, true))
	if got := e.told(); got != "admin: carol:auto_merge" {
		t.Errorf("turned into a draft: told %q", got)
	}
	e.end(run, store.StatusSuccess)
	e.is("a draft whose checks pass", "open", false)
	if e.pr.Status() != "draft" {
		t.Errorf("status %q", e.pr.Status())
	}
	if _, err := e.MergePR(ctx, e.admin, e.r, e.pr, "merge"); !errors.Is(err, ErrDraft) {
		t.Errorf("merged by an admin: %v", err)
	}
	if _, _, err := e.MergeWhenReady(ctx, e.admin, e.r, e.pr, MergeOptions{}); !errors.Is(err, ErrDraft) {
		t.Errorf("set to merge: %v", err)
	}
	st, err := e.PRStatus(ctx, e.r, e.pr)
	e.must(err)
	if b := e.MergeBlockers(ctx, e.admin, e.r, e.pr, st); !slices.Equal(b, []string{"it is a draft"}) {
		t.Errorf("blockers %q", b)
	}
	if a, err := e.AutoMergeState(ctx, e.admin, e.r, e.pr, st); err != nil || a.Offer {
		t.Errorf("offers to merge a draft later: %+v, %v", a, err)
	}

	// who can change it
	for name, u := range map[string]*store.User{"reader": e.dave, "guest": e.guest, "nobody": nil} {
		if err := e.SetDraft(ctx, u, e.r, e.pr, false); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	e.told()
	if err := e.SetDraft(ctx, e.carol, e.r, e.pr, true); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("a draft again: %v", err)
	}
	e.must(e.SetDraft(ctx, e.carol, e.r, e.pr, false))
	if got := e.told(); got != "admin: bob:takes_part" {
		t.Errorf("ready: told %q", got)
	}
	e.reload()
	_, err = e.MergePR(ctx, e.admin, e.r, e.pr, "merge")
	e.must(err)
	if err := e.SetDraft(ctx, e.bob, e.r, e.pr, true); err == nil || !strings.Contains(err.Error(), "is merged") {
		t.Errorf("a merged draft: %v", err)
	}
	i, err := e.CreateIssue(ctx, e.bob, e.r, "An issue", "")
	e.must(err)
	if err := e.SetDraft(ctx, e.bob, e.r, i, true); err == nil {
		t.Error("an issue is a draft")
	}
}
