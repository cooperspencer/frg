package forge

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestBranchProtectionReviewHardening(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	writer, _ := f.Store.CreateUser(ctx, "bob", false, false)
	outsider, _ := f.Store.CreateUser(ctx, "eve", false, false)

	r, err := f.CreateRepo(ctx, admin, "admin", "pub", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, writer.ID, "write"); err != nil {
		t.Fatal(err)
	}

	g := f.Git(r)
	sig := gitx.Signature{Name: "admin", Email: "admin@forge"}
	baseSHA, err := g.WriteFiles(ctx, "main", map[string][]byte{"a.txt": []byte("v1\n")}, "init", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, "refs/heads/feat", baseSHA, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	shaA, err := g.WriteFiles(ctx, "feat", map[string][]byte{"a.txt": []byte("v2\n")}, "commit A", sig, baseSHA)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.SetProtection(ctx, admin, r, protect.Rule{
		Pattern:        "main",
		Push:           protect.PushNone,
		Approvals:      1,
		BlockOnChanges: true,
	}); err != nil {
		t.Fatal(err)
	}

	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "feature", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Read-only outsider cannot approve or request changes (can still comment).
	if err := f.Comment(ctx, outsider, r, pr, &store.Comment{Review: "approve", Body: "lgtm"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("outsider approve = %v, want ErrForbidden", err)
	}
	if err := f.Comment(ctx, outsider, r, pr, &store.Comment{Review: "changes", Body: "block"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("outsider changes = %v, want ErrForbidden", err)
	}
	if err := f.Comment(ctx, outsider, r, pr, &store.Comment{Body: "just a comment"}); err != nil {
		t.Errorf("outsider regular comment failed: %v", err)
	}

	// A review with no recorded head cannot authorize any revision.
	if err := f.Store.AddComment(ctx, &store.Comment{IssueID: pr.ID, AuthorID: writer.ID, Review: "approve"}); err != nil {
		t.Fatal(err)
	}
	if st, err := f.PRStatus(ctx, r, pr); err != nil || len(st.Approvals) != 0 {
		t.Fatalf("unbound approval counted: %+v, %v", st, err)
	}

	// 2. Writer approves commit A, then author pushes commit B -> approval becomes stale.
	if err := f.Comment(ctx, writer, r, pr, &store.Comment{Review: "approve", Body: "ok for A"}); err != nil {
		t.Fatalf("writer approve: %v", err)
	}
	st, err := f.PRStatus(ctx, r, pr)
	if err != nil || len(st.Approvals) != 1 || st.Approvals[0] != "bob" {
		t.Fatalf("after approval of A: err=%v approvals=%v", err, st.Approvals)
	}

	shaB, err := g.WriteFiles(ctx, "feat", map[string][]byte{"a.txt": []byte("v3\n")}, "commit B", sig, shaA)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.syncPR(ctx, r, pr, r, shaB, store.RefChange{ActorID: admin.ID}); err != nil {
		t.Fatal(err)
	}
	pr, _ = f.Store.IssueByNumber(ctx, r.ID, pr.Number)

	if _, err := f.MergePR(ctx, admin, r, pr, "merge"); err == nil || !strings.Contains(err.Error(), "needs 1 approval(s), has 0") {
		t.Fatalf("stale approval allowed merge: %v", err)
	}

	// 3. Writer re-approves commit B -> counted once (no duplicate), then revoking collaborator drops approval.
	if err := f.Comment(ctx, writer, r, pr, &store.Comment{Review: "approve", Body: "ok for B"}); err != nil {
		t.Fatalf("writer re-approve: %v", err)
	}
	st, err = f.PRStatus(ctx, r, pr)
	if err != nil || len(st.Approvals) != 1 || st.Approvals[0] != "bob" {
		t.Fatalf("after re-approval of B: err=%v approvals=%v", err, st.Approvals)
	}
	if err := f.Store.RemoveCollaborator(ctx, r.ID, writer.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.MergePR(ctx, admin, r, pr, "merge"); err == nil || !strings.Contains(err.Error(), "needs 1 approval(s), has 0") {
		t.Fatalf("revoked collaborator approval still counted: %v", err)
	}

	// Restore collaborator and verify fail-closed when PRStatus errors (missing head ref).
	if err := f.Store.SetCollaborator(ctx, r.ID, writer.ID, "write"); err != nil {
		t.Fatal(err)
	}
	if err := g.DeleteRef(ctx, "refs/pull/1/head"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.MergePR(ctx, admin, r, pr, "merge"); err == nil || !strings.Contains(err.Error(), "cannot verify branch protection") {
		t.Fatalf("MergePR should fail closed when PRStatus errors: %v", err)
	}
}

// TestApprovalOfOwnCommits: a writer who pushes to somebody else's pull
// request can't be the one who approves it, until others push again.
func TestApprovalOfOwnCommits(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	carol, _ := f.Store.CreateUser(ctx, "carol", false, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	must(err)
	must(f.SetCollaborator(ctx, admin, r, "bob", "write"))
	must(f.SetCollaborator(ctx, admin, r, "carol", "write"))
	g := f.Git(r)
	sig := gitx.Signature{Name: "x", Email: "x@forge"}
	head, err := g.WriteFiles(ctx, "main", map[string][]byte{"a": []byte("0")}, "init", sig, "")
	must(err)
	must(g.UpdateRef(ctx, "refs/heads/feat", head, gitx.ZeroSHA))
	commit := func(content string) {
		t.Helper()
		old := head
		head, err = g.WriteFiles(ctx, "feat", map[string][]byte{"a": []byte(content)}, content, sig, old)
		must(err)
	}
	commit("1")
	must(f.SetProtection(ctx, admin, r, protect.Rule{Pattern: "main", Push: protect.PushNone, Approvals: 1}))
	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "feature", "")
	must(err)

	push := func(who *store.User, content string) {
		t.Helper()
		old := head
		commit(content)
		must(f.syncPRs(ctx, r, store.RefChange{Ref: "refs/heads/feat", Old: old, New: head, ActorID: who.ID}))
		pr, err = f.Store.IssueByNumber(ctx, r.ID, pr.Number)
		must(err)
	}
	approve := func(who *store.User) {
		t.Helper()
		must(f.Comment(ctx, who, r, pr, &store.Comment{Review: "approve"}))
	}
	refused := func(what, why string) {
		t.Helper()
		if _, err := f.MergePR(ctx, bob, r, pr, "merge"); err == nil || !strings.Contains(err.Error(), why) {
			t.Fatalf("%s: %v, want %q", what, err, why)
		}
	}
	blockers := func() []string {
		t.Helper()
		st, err := f.PRStatus(ctx, r, pr)
		must(err)
		return f.MergeBlockers(ctx, bob, r, pr, st)
	}

	push(bob, "bob's own")
	approve(bob)
	refused("his own commits", "needs 1 approval(s), has 0 (bob pushed the latest commits")
	approve(carol)
	if b := blockers(); len(b) != 0 {
		t.Errorf("approved by carol: %v", b)
	}

	// Even after the author pushes another commit on top of bob's commit, bob's
	// commit is still part of the PR so bob's approval must NOT count (preventing
	// multi-pusher self-approval); an independent reviewer (carol) must approve.
	push(admin, "the author's")
	refused("no approval of the new version", "needs 1 approval(s), has 0")
	approve(bob)
	refused("bob still pushed earlier commits to this PR", "bob pushed commits to this pull request")
	approve(carol)
	if b := blockers(); len(b) != 0 {
		t.Errorf("approved by carol after the author's push: %v", b)
	}

	// a head whose push wasn't recorded
	commit("unrecorded")
	must(g.UpdateRef(ctx, "refs/pull/1/head", head, ""))
	must(f.Store.SetPRHead(ctx, pr.ID, head))
	pr, err = f.Store.IssueByNumber(ctx, r.ID, pr.Number)
	must(err)
	approve(carol)
	refused("an unrecorded push", "isn't recorded who pushed")

	push(admin, "final")
	approve(carol)
	if _, err := f.MergePR(ctx, bob, r, pr, "merge"); err != nil {
		t.Errorf("merge: %v", err)
	}
}

// TestMergeResultStaleBaseBlocksMerge verifies that a passing merge-result run
// for an older base commit does not satisfy required checks once the target
// branch moves, even before a new run is dispatched or completed.
func TestMergeResultStaleBaseBlocksMerge(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "mr", "", false)
	if err != nil {
		t.Fatal(err)
	}
	g := f.Git(r)
	sig := gitx.Signature{Name: "admin", Email: "admin@forge"}
	base0, err := g.WriteFiles(ctx, "main", map[string][]byte{"a.txt": []byte("1\n")}, "init", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, "refs/heads/feat", base0, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	headSHA, err := g.WriteFiles(ctx, "feat", map[string][]byte{"b.txt": []byte("2\n")}, "feat", sig, base0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, admin, r, protect.Rule{
		Pattern:     "main",
		Push:        protect.PushNone,
		Checks:      []string{"ci"},
		MergeResult: true,
	}); err != nil {
		t.Fatal(err)
	}
	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "feature", "")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a passing merge-result run for (headSHA, base0).
	mergeSHA, err := g.ResolveRef(ctx, mergeRef(pr.Number))
	if err != nil {
		t.Fatalf("refs/pull/1/merge not created: %v", err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "ci", File: ".frg.yml", Trigger: "pull_request",
		Ref: mergeRef(pr.Number), SHA: mergeSHA, HeadSHA: headSHA, BaseSHA: base0,
		PRNumber: pr.Number, Status: store.StatusSuccess,
	}, admin.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetRunStatus(ctx, run.ID, store.StatusSuccess, ""); err != nil {
		t.Fatal(err)
	}

	// On base0, PR has zero merge blockers.
	st, err := f.PRStatus(ctx, r, pr)
	if err != nil {
		t.Fatal(err)
	}
	if b := f.MergeBlockers(ctx, admin, r, pr, st); len(b) != 0 {
		t.Fatalf("unexpected blockers on base0: %v", b)
	}

	// Move main to base1 without dispatching a new run: old run must be stale and block merge.
	base1, err := g.WriteFiles(ctx, "main", map[string][]byte{"c.txt": []byte("3\n")}, "other change", sig, base0)
	if err != nil || base1 == base0 {
		t.Fatalf("advance main: %v", err)
	}
	st, err = f.PRStatus(ctx, r, pr)
	if err != nil {
		t.Fatal(err)
	}
	if !st.MergeResultStale || st.BaseSHA != base1 || len(st.Checks) != 0 {
		t.Fatalf("expected stale merge-result status on base1: %+v", st)
	}
	if _, err := f.MergePR(ctx, admin, r, pr, "merge"); err == nil || !strings.Contains(err.Error(), "outdated") {
		t.Fatalf("merge should be blocked by outdated merge-result check, got: %v", err)
	}
}

func TestManualDelayRequiredChecks(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	writer, _ := f.Store.CreateUser(ctx, "bob", false, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "checks", "", false)
	must(err)
	must(f.Store.SetCollaborator(ctx, r.ID, writer.ID, "write"))
	_, err = f.Store.CreateRunner(ctx, "box", nil)
	must(err)
	rn, err := f.Store.RunnerByName(ctx, "box")
	must(err)

	g := f.Git(r)
	sig := gitx.Signature{Name: "admin", Email: "admin@forge"}
	baseSHA, err := g.WriteFiles(ctx, "main", map[string][]byte{"a.txt": []byte("v1\n")}, "init", sig, "")
	must(err)
	must(g.UpdateRef(ctx, "refs/heads/feat", baseSHA, gitx.ZeroSHA))
	headSHA, err := g.WriteFiles(ctx, "feat", map[string][]byte{"a.txt": []byte("v2\n")}, "change", sig, baseSHA)
	must(err)

	pr, err := f.OpenPR(ctx, writer, r, "main", r, "feat", "feature", "")
	must(err)

	// Require all checks ("*") first, then also test a named check ("ci").
	must(f.SetProtection(ctx, admin, r, protect.Rule{
		Pattern: "main",
		Push:    protect.PushNone,
		Checks:  []string{"*"},
	}))

	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "ci", Trigger: "pull_request",
		Ref: "refs/pull/1/head", SHA: headSHA, PRNumber: pr.Number,
	}, writer.ID, []store.NewJob{
		{Key: "gate", Name: "gate", Spec: `{"when":"manual"}`, Blocked: true},
		{Key: "wait", Name: "wait", Needs: []string{"gate"}, Spec: `{"delay":5000000000}`, Blocked: true},
	})
	must(err)
	must(f.CI.Advance(ctx, run.ID))

	checkBlockers := func(wantSubstr string) {
		t.Helper()
		st, err := f.PRStatus(ctx, r, pr)
		must(err)
		bs := f.MergeBlockers(ctx, writer, r, pr, st)
		if wantSubstr == "" {
			if len(bs) != 0 || !st.ChecksDone || !st.ChecksOK {
				t.Fatalf("expected checks to pass cleanly: blockers=%v done=%v ok=%v", bs, st.ChecksDone, st.ChecksOK)
			}
			return
		}
		if st.ChecksDone || st.ChecksOK {
			t.Fatalf("expected checks still waiting: done=%v ok=%v", st.ChecksDone, st.ChecksOK)
		}
		if len(bs) == 0 || !strings.Contains(strings.Join(bs, "; "), wantSubstr) {
			t.Fatalf("blockers = %v, want substring %q", bs, wantSubstr)
		}
	}

	// While manual job is waiting: run is pending, required checks ("*") block merge.
	checkBlockers("required checks are still running")

	// Also verify named required check blocks while waiting.
	must(f.SetProtection(ctx, admin, r, protect.Rule{
		Pattern: "main",
		Push:    protect.PushNone,
		Checks:  []string{"ci"},
	}))
	checkBlockers(`required check "ci" is pending`)

	// Start and complete manual job -> delayed job now waits -> run is running -> still blocks merge!
	jobs, err := f.Store.Jobs(ctx, run.ID)
	must(err)
	_, err = f.StartJob(ctx, writer, r, run, jobs[0].ID)
	must(err)
	j0, err := f.CI.Assign(ctx, rn.ID, jobs[0].ID)
	must(err)
	must(f.CI.JobFinished(ctx, j0, store.StatusSuccess, 0))
	checkBlockers(`required check "ci" is running`)

	// Start delayed job early and finish it -> run succeeds -> merge blockers clear!
	_, err = f.StartJob(ctx, writer, r, run, jobs[1].ID)
	must(err)
	j1, err := f.CI.Assign(ctx, rn.ID, jobs[1].ID)
	must(err)
	must(f.CI.JobFinished(ctx, j1, store.StatusSuccess, 0))
	checkBlockers("")
}
