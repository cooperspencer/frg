package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
)

type prDetailResp struct {
	Pull struct {
		Number int64  `json:"number"`
		State  string `json:"state"`
	} `json:"pull"`
	Mergeable            bool     `json:"mergeable"`
	Conflicts            []string `json:"conflicts"`
	ChecksPassed         bool     `json:"checks_passed"`
	MergeBlockers        []string `json:"merge_blockers"`
	MergeResultPipelines bool     `json:"merge_result_pipelines"`
	BaseSHA              string   `json:"base_sha"`
	MergeResultSHA       string   `json:"merge_result_sha"`
	MergeResultStale     bool     `json:"merge_result_stale"`
	Checks               []struct {
		Number      int64  `json:"number"`
		Pipeline    string `json:"pipeline"`
		Status      string `json:"status"`
		Ref         string `json:"ref"`
		SHA         string `json:"sha"`
		HeadSHA     string `json:"head_sha"`
		BaseSHA     string `json:"base_sha"`
		MergeResult bool   `json:"merge_result"`
	} `json:"checks"`
}

func (e *env) waitPRMergeRun(repo string, prNum int64, headSHA, baseSHA string, want ...string) *store.Run {
	e.t.Helper()
	r, err := e.f.Store.RepoByName(context.Background(), strings.Split(repo, "/")[0], strings.Split(repo, "/")[1])
	if err != nil {
		e.t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := e.f.Store.RunsForPRMerge(context.Background(), r.ID, prNum, headSHA, baseSHA)
		if err == nil && len(runs) > 0 {
			run := runs[0]
			for _, w := range want {
				if run.Status == w {
					return run
				}
			}
			if store.IsTerminal(run.Status) {
				e.t.Fatalf("PR #%d merge-result run #%d (head=%s base=%s): status %s, want %v", prNum, run.Number, headSHA[:8], baseSHA[:8], run.Status, want)
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	runs, _ := e.f.Store.Runs(context.Background(), r.ID, 20)
	e.t.Fatalf("timed out waiting for PR #%d merge-result run (head=%s base=%s) status %v; recent runs=%d", prNum, headSHA[:8], baseSHA[:8], want, len(runs))
	return nil
}

// TestMergeResultPipelinesSemanticConflict verifies that when merge-result
// pipelines are enabled on a protected branch, two PRs that each pass CI
// independently against main cannot both merge if combining them breaks tests
// (even without any git text conflict).
func TestMergeResultPipelinesSemanticConflict(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	stopRunner := e.startRunner(t, "shell")
	defer stopRunner()

	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}

	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	const yml = `name: ci
on:
  pull_request: {}
jobs:
  test:
    image: alpine:3
    steps:
      - name: check env and run tests
        run: |
          echo "HEAD=$FRG_PR_HEAD_SHA BASE=$FRG_PR_BASE_SHA SHA=$FRG_SHA REF=$FRG_REF"
          test -n "$FRG_PR_HEAD_SHA"
          test -n "$FRG_PR_BASE_SHA"
          . ./api.sh
          for f in check_*.sh; do
            sh -e -c ". ./api.sh; . ./$f"
          done
`
	os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(yml), 0o644)
	os.WriteFile(filepath.Join(work, "api.sh"), []byte("API_VERSION=v1\n"), 0o644)
	os.WriteFile(filepath.Join(work, "check_base.sh"), []byte("test \"$API_VERSION\" = \"v1\"\n"), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	e.pushAs(t, work, "admin", e.token, "admin/app", "main")
	base0 := git(t, work, "rev-parse", "HEAD")

	// Enable branch protection with required check "ci" and merge-result pipelines via API.
	var rule protect.Rule
	if code := e.api("PUT", "/api/v1/repos/admin/app/protections/main", map[string]any{
		"push":                   "none",
		"required_checks":        []string{"ci"},
		"merge_result_pipelines": true,
	}, &rule); code != 200 || !rule.MergeResult {
		t.Fatalf("PUT protection: code=%d rule=%+v", code, rule)
	}

	// PR A: changes API_VERSION from v1 to v2 in api.sh and updates check_base.sh.
	git(t, work, "checkout", "-q", "-b", "pr-a", base0)
	os.WriteFile(filepath.Join(work, "api.sh"), []byte("API_VERSION=v2\n"), 0o644)
	os.WriteFile(filepath.Join(work, "check_base.sh"), []byte("test \"$API_VERSION\" = \"v2\"\n"), 0o644)
	git(t, work, "commit", "-q", "-am", "bump API_VERSION to v2")
	headA := git(t, work, "rev-parse", "HEAD")
	e.pushAs(t, work, "admin", e.token, "admin/app", "pr-a")

	// PR B: branched from base0, adds check_caller.sh which calls v1 (no git text conflict with PR A!).
	git(t, work, "checkout", "-q", "-b", "pr-b", base0)
	os.WriteFile(filepath.Join(work, "check_caller.sh"), []byte("test \"$API_VERSION\" = \"v1\"\n"), 0o644)
	git(t, work, "add", "check_caller.sh")
	git(t, work, "commit", "-q", "-m", "add caller expecting v1")
	headB := git(t, work, "rev-parse", "HEAD")
	e.pushAs(t, work, "admin", e.token, "admin/app", "pr-b")

	// Open both PRs against main.
	prA, err := f.OpenPR(ctx, e.admin, r, "main", r, "pr-a", "Bump API to v2", "")
	if err != nil {
		t.Fatal(err)
	}
	prB, err := f.OpenPR(ctx, e.admin, r, "main", r, "pr-b", "Add caller for v1", "")
	if err != nil {
		t.Fatal(err)
	}

	// Both PRs run merge-result pipelines against base0 and pass independently.
	runA := e.waitPRMergeRun("admin/app", prA.Number, headA, base0, store.StatusSuccess)
	runB1 := e.waitPRMergeRun("admin/app", prB.Number, headB, base0, store.StatusSuccess)
	if runA.Ref != fmt.Sprintf("refs/pull/%d/merge", prA.Number) || runA.SHA == headA {
		t.Fatalf("PR A run did not execute merge commit: ref=%s sha=%s head=%s", runA.Ref, runA.SHA, headA)
	}
	if runB1.Ref != fmt.Sprintf("refs/pull/%d/merge", prB.Number) || runB1.SHA == headB {
		t.Fatalf("PR B run did not execute merge commit: ref=%s sha=%s head=%s", runB1.Ref, runB1.SHA, headB)
	}

	// Verify API reports merge-result metadata and zero blockers for both PRs.
	var detailA, detailB prDetailResp
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/pulls/%d", prA.Number), nil, &detailA); code != 200 {
		t.Fatalf("GET PR A: %d", code)
	}
	if !detailA.MergeResultPipelines || detailA.BaseSHA != base0 || detailA.MergeResultSHA != runA.SHA || len(detailA.MergeBlockers) != 0 {
		t.Fatalf("unexpected PR A detail: %+v", detailA)
	}
	if len(detailA.Checks) != 1 || !detailA.Checks[0].MergeResult || detailA.Checks[0].HeadSHA != headA || detailA.Checks[0].BaseSHA != base0 {
		t.Fatalf("unexpected PR A checks: %+v", detailA.Checks)
	}
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/pulls/%d", prB.Number), nil, &detailB); code != 200 {
		t.Fatalf("GET PR B: %d", code)
	}
	if len(detailB.MergeBlockers) != 0 {
		t.Fatalf("PR B should be mergeable before PR A merges, got blockers: %v", detailB.MergeBlockers)
	}

	// Merge PR A into main!
	var mergeResp struct {
		SHA string `json:"sha"`
	}
	if code := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/pulls/%d/merge", prA.Number), map[string]string{"method": "merge"}, &mergeResp); code != 200 {
		t.Fatalf("merge PR A: %d", code)
	}
	base1 := mergeResp.SHA
	if base1 == "" || base1 == base0 {
		t.Fatalf("main did not move after PR A merge: base0=%s base1=%s", base0, base1)
	}

	// PR B MUST automatically get a fresh merge-result run on (base1 + headB) which FAILS!
	runB2 := e.waitPRMergeRun("admin/app", prB.Number, headB, base1, store.StatusFailure)
	if runB2.Number == runB1.Number || runB2.SHA == runB1.SHA {
		t.Fatalf("expected new merge commit run for PR B: old=%+v new=%+v", runB1, runB2)
	}

	// PR B can NO LONGER be merged!
	if code := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/pulls/%d/merge", prB.Number), map[string]string{"method": "merge"}, nil); code == 200 {
		t.Fatal("PR B merged despite failing merge-result check against new main!")
	}
	detailB = prDetailResp{}
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/pulls/%d", prB.Number), nil, &detailB); code != 200 {
		t.Fatalf("GET PR B after base moved: %d", code)
	}
	if !detailB.Mergeable {
		t.Fatalf("PR B should have no git text conflict, got conflicts=%v", detailB.Conflicts)
	}
	if detailB.BaseSHA != base1 || len(detailB.MergeBlockers) == 0 || !strings.Contains(detailB.MergeBlockers[0], "failure") {
		t.Fatalf("expected merge-result failure blocker on PR B, got: %+v", detailB)
	}

	// Outdated merge-result run (runB1) cannot be rerun.
	if code := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/rerun", runB1.Number), nil, nil); code == 202 {
		t.Fatal("outdated merge-result run was allowed to rerun")
	}

	// Push a fix to PR B updating check_caller.sh for v2 -> fresh merge-result run passes -> PR B can merge!
	git(t, work, "checkout", "-q", "pr-b")
	os.WriteFile(filepath.Join(work, "check_caller.sh"), []byte("test \"$API_VERSION\" = \"v2\"\n"), 0o644)
	git(t, work, "commit", "-q", "-am", "update caller for v2")
	headB2 := git(t, work, "rev-parse", "HEAD")
	e.pushAs(t, work, "admin", e.token, "admin/app", "pr-b")

	e.waitPRMergeRun("admin/app", prB.Number, headB2, base1, store.StatusSuccess)
	if code := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/pulls/%d/merge", prB.Number), map[string]string{"method": "merge"}, &mergeResp); code != 200 {
		t.Fatalf("merge fixed PR B: %d", code)
	}
}

// TestMergeResultConflictAndForkSecurity verifies merge-conflict handling
// (no broken pipelines run, conflict surfaced as blocker) and that fork PRs
// retain every security boundary (no secrets, approval still required even
// when a maintainer updates the base branch).
func TestMergeResultConflictAndForkSecurity(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	stopRunner := e.startRunner(t, "shell")
	defer stopRunner()

	r, err := f.CreateRepo(ctx, e.admin, "admin", "proj", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetRepoSecret(ctx, e.admin, r, "API_SECRET", "super-secret-value", nil); err != nil {
		t.Fatal(err)
	}
	prot := true
	if err := f.SetRepoSecret(ctx, e.admin, r, "PROD_SECRET", "prod-only-secret", &prot); err != nil {
		t.Fatal(err)
	}

	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	const yml = `name: ci
on:
  pull_request: {}
jobs:
  check:
    image: alpine:3
    secrets: [API_SECRET, PROD_SECRET]
    steps:
      - name: verify secrets and content
        run: |
          test -z "${PROD_SECRET:-}"
          echo "API_SET=$(test -n "${API_SECRET:-}" && echo yes || echo no)"
          cat data.txt
`
	os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(yml), 0o644)
	os.WriteFile(filepath.Join(work, "data.txt"), []byte("base-line\n"), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	e.pushAs(t, work, "admin", e.token, "admin/proj", "main")
	base0 := git(t, work, "rev-parse", "HEAD")

	// Enable merge-result pipelines via Web UI protection form as well, or Forge service.
	// Allow admin direct push so we can easily test base movement on main.
	if err := f.SetProtection(ctx, e.admin, r, protect.Rule{
		Pattern:        "main",
		Push:           protect.PushAdmin,
		Checks:         []string{"ci"},
		MergeResult:    true,
		BlockOnChanges: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Conflict PR: touches data.txt differently from what main will have.
	git(t, work, "checkout", "-q", "-b", "conflict-pr", base0)
	os.WriteFile(filepath.Join(work, "data.txt"), []byte("pr-line\n"), 0o644)
	git(t, work, "commit", "-q", "-am", "pr edit")
	headConflict := git(t, work, "rev-parse", "HEAD")
	e.pushAs(t, work, "admin", e.token, "admin/proj", "conflict-pr")

	prConflict, err := f.OpenPR(ctx, e.admin, r, "main", r, "conflict-pr", "Conflict PR", "")
	if err != nil {
		t.Fatal(err)
	}
	e.waitPRMergeRun("admin/proj", prConflict.Number, headConflict, base0, store.StatusSuccess)

	// 2. Fork PR from outsider bob (no write access).
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	fork, err := f.Fork(ctx, bob, r, "bob")
	if err != nil {
		t.Fatal(err)
	}
	git(t, work, "checkout", "-q", "-b", "fork-feat", base0)
	os.WriteFile(filepath.Join(work, "fork.txt"), []byte("from-bob\n"), 0o644)
	git(t, work, "add", "fork.txt")
	git(t, work, "commit", "-q", "-m", "fork change")
	headFork := git(t, work, "rev-parse", "HEAD")
	e.pushAs(t, work, "bob", bobTok, "bob/proj", "fork-feat")

	prFork, err := f.OpenPR(ctx, bob, r, "main", fork, "fork-feat", "Fork PR", "")
	if err != nil {
		t.Fatal(err)
	}
	// Fork PR's merge-result run must be held for approval.
	held1 := e.waitPRMergeRun("admin/proj", prFork.Number, headFork, base0, store.StatusApproval)

	// Now maintainer admin pushes a conflicting change to main!
	git(t, work, "checkout", "-q", "main")
	os.WriteFile(filepath.Join(work, "data.txt"), []byte("main-line\n"), 0o644)
	git(t, work, "commit", "-q", "-am", "main edit")
	base1 := git(t, work, "rev-parse", "HEAD")
	e.pushAs(t, work, "admin", e.token, "admin/proj", "main")

	// Conflict PR:
	// - Must NOT have any merge-result run for base1.
	// - refs/pull/<n>/merge must have been deleted.
	// - API reports mergeable=false, conflicts=["data.txt"], and a merge conflict blocker.
	if runs, _ := f.Store.RunsForPRMerge(ctx, r.ID, prConflict.Number, headConflict, base1); len(runs) != 0 {
		t.Fatalf("conflicting PR should not run merge-result pipeline, got %d run(s)", len(runs))
	}
	if _, err := f.Git(r).ResolveRef(ctx, fmt.Sprintf("refs/pull/%d/merge", prConflict.Number)); err == nil {
		t.Fatal("stale refs/pull/N/merge was not removed on conflict")
	}
	var conflictDetail prDetailResp
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/proj/pulls/%d", prConflict.Number), nil, &conflictDetail); code != 200 {
		t.Fatalf("GET conflicting PR: %d", code)
	}
	if conflictDetail.Mergeable || len(conflictDetail.Conflicts) == 0 || conflictDetail.Conflicts[0] != "data.txt" {
		t.Fatalf("expected conflict on data.txt, got: %+v", conflictDetail)
	}
	if len(conflictDetail.MergeBlockers) == 0 || !strings.Contains(conflictDetail.MergeBlockers[0], "merge conflict") {
		t.Fatalf("expected merge conflict blocker, got: %v", conflictDetail.MergeBlockers)
	}

	// Fork PR after maintainer pushed to main:
	// - Old held run for base0 must be cancelled.
	// - New merge-result run for base1 must STILL wait for approval (StatusApproval)!
	//   A maintainer pushing to main must NEVER bypass fork approval!
	held2 := e.waitPRMergeRun("admin/proj", prFork.Number, headFork, base1, store.StatusApproval)
	if held2.Number == held1.Number {
		t.Fatal("fork PR did not create a new merge-result run when main moved")
	}
	e.waitRun("admin/proj", held1.Number, store.StatusCancelled)

	// Give runner a moment to verify it does NOT pick up the held run.
	time.Sleep(500 * time.Millisecond)
	if cur, _ := f.Store.RunByID(ctx, held2.ID); cur.Status != store.StatusApproval {
		t.Fatalf("held fork merge-result run changed status without approval: %s", cur.Status)
	}

	// Outsider bob still cannot approve it.
	bobAPI := &env{t: t, f: f, srv: e.srv, token: bobTok}
	if code := bobAPI.api("POST", fmt.Sprintf("/api/v1/repos/admin/proj/runs/%d/approve", held2.Number), nil, nil); code != 403 {
		t.Fatalf("outsider approved fork run: %d", code)
	}

	// Maintainer approves -> runs against merged commit (base1 + headFork), still with fork=true and NO secrets!
	if code := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/proj/runs/%d/approve", held2.Number), nil, nil); code != 202 {
		t.Fatalf("approve fork merge-result run: %d", code)
	}
	done := e.waitRun("admin/proj", held2.Number, store.StatusSuccess)
	jobs, _ := f.Store.Jobs(ctx, held2.ID)
	if len(jobs) != 1 || !strings.Contains(jobs[0].Spec, `"fork":true`) {
		t.Fatalf("approved fork merge-result job lost fork flag: %+v", jobs)
	}
	logBytes, _ := f.Logs.Read(done.Jobs[0].ID)
	if !strings.Contains(string(logBytes), "main-line") {
		t.Fatalf("fork merge-result job did not see base1's data.txt:\n%s", logBytes)
	}
	if !strings.Contains(string(logBytes), "API_SET=no") {
		t.Fatalf("unprotected secret was unexpectedly passed to fork merge-result job:\n%s", logBytes)
	}
	if strings.Contains(string(logBytes), "super-secret-value") || strings.Contains(string(logBytes), "prod-only-secret") {
		t.Fatalf("secret leaked to fork merge-result job!")
	}
}

// TestMergeResultInterfaces verifies enabling and inspecting merge-result
// pipelines across Web UI settings and SSH CLI.
func TestMergeResultInterfaces(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "webmr", "", false)
	if err != nil {
		t.Fatal(err)
	}
	b := e.signIn(t, e.admin)

	// Web UI protection form persists merge_result checkbox.
	body := b.ok("save protection", 200, "/admin/webmr/settings/branches")(
		b.post("/admin/webmr/settings/branches",
			"do", "set", "pattern", "main", "push", "none", "checks", "ci", "changes", "1", "merge_result", "1"))
	has(t, "protection summary", body, "merge-result pipelines")
	rule, ok, err := f.BranchRule(ctx, r, "main")
	if err != nil || !ok || !rule.MergeResult {
		t.Fatalf("web UI did not persist merge_result: err=%v ok=%v rule=%+v", err, ok, rule)
	}

	// SSH CLI protect set --merge-result and protect list.
	var out, errb bytes.Buffer
	cli := &sshd.CLI{F: f, User: e.admin, In: strings.NewReader(""), Out: &out, Err: &errb, Ctx: ctx}
	if code := cli.Run([]string{"protect", "set", "--push", "none", "--checks", "ci", "--merge-result", "admin/webmr", "release/*"}); code != 0 {
		t.Fatalf("cli protect set: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "merge-result pipelines") {
		t.Fatalf("cli protect set output missing merge-result pipelines: %q", out.String())
	}
	relRule, ok, err := f.BranchRule(ctx, r, "release/1")
	if err != nil || !ok || !relRule.MergeResult {
		t.Fatalf("cli did not persist merge_result: err=%v ok=%v rule=%+v", err, ok, relRule)
	}
}
