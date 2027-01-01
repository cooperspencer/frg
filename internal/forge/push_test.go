package forge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func pushForge(t *testing.T) (*Forge, *store.User, *store.Repo) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	u, _ := f.Store.CreateUser(context.Background(), "admin", true, false)
	r, err := f.CreateRepo(context.Background(), u, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	return f, u, r
}

// refChanged does what follows from a ref that a test changed.
func refChanged(t *testing.T, f *Forge, ctx context.Context, actor *store.User, r *store.Repo, ref, old, new string) {
	t.Helper()
	apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: ref, Old: old, New: new}, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	apply()
}

// TestMergeChecksCurrentHead: a merge requested from a page opened before the
// last push is judged by the checks of the commit it would merge.
func TestMergeChecksCurrentHead(t *testing.T) {
	t.Parallel()

	f, admin, r := pushForge(t)
	ctx := context.Background()
	g, sig := f.Git(r), gitx.Signature{Name: "a", Email: "a@x"}
	commit := func(branch, content, expect string) string {
		t.Helper()
		sha, err := g.WriteFiles(ctx, branch, map[string][]byte{"a.txt": []byte(content)}, content, sig, expect)
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	check := func(sha, status string) {
		t.Helper()
		if _, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/feat", SHA: sha, Status: status}, admin.ID, nil); err != nil {
			t.Fatal(err)
		}
	}
	base := commit("main", "v1", "")
	if err := g.UpdateRef(ctx, "refs/heads/feat", base, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	good := commit("feat", "good", base)
	check(good, store.StatusSuccess)
	if err := f.SetProtection(ctx, admin, r, protect.Rule{Pattern: "main", Push: protect.PushNone, Checks: []string{"ci"}}); err != nil {
		t.Fatal(err)
	}
	stale, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "x", "")
	if err != nil {
		t.Fatal(err)
	}

	bad := commit("feat", "bad", good)
	refChanged(t, f, ctx, admin, r, "refs/heads/feat", good, bad)
	if _, err := f.MergePR(ctx, admin, r, stale, "merge"); err == nil || !strings.Contains(err.Error(), "hasn't run for the latest commit") {
		t.Errorf("merged before the new commit was checked: %v", err)
	}
	check(bad, store.StatusFailure)
	if _, err := f.MergePR(ctx, admin, r, stale, "merge"); err == nil || !strings.Contains(err.Error(), `"ci" is failure`) {
		t.Errorf("merged a commit with a failed check: %v", err)
	}
	if tip, _ := g.ResolveRef(ctx, "refs/heads/main"); tip != base {
		t.Fatalf("main moved to %s", tip)
	}

	fixed := commit("feat", "fixed", bad)
	refChanged(t, f, ctx, admin, r, "refs/heads/feat", bad, fixed)
	check(fixed, store.StatusSuccess)
	sha, err := f.MergePR(ctx, admin, r, stale, "merge")
	if err != nil {
		t.Fatalf("merge with passing checks: %v", err)
	}
	if c, err := g.Commit(ctx, sha); err != nil || len(c.Parents) != 2 || c.Parents[1] != fixed {
		t.Errorf("merge commit %+v, %v; want second parent %s", c, err, fixed)
	}
}

// TestLatePushKeepsPRHead: an older push that is handled after a newer one
// doesn't set the pull request back.
func TestLatePushKeepsPRHead(t *testing.T) {
	t.Parallel()

	f, admin, r := pushForge(t)
	ctx := context.Background()
	g, sig := f.Git(r), gitx.Signature{Name: "a", Email: "a@x"}
	a, _ := g.WriteFiles(ctx, "main", map[string][]byte{"a": []byte("1")}, "1", sig, "")
	g.UpdateRef(ctx, "refs/heads/feat", a, gitx.ZeroSHA)
	b, _ := g.WriteFiles(ctx, "feat", map[string][]byte{"a": []byte("2")}, "2", sig, a)
	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "x", "")
	if err != nil {
		t.Fatal(err)
	}
	c, _ := g.WriteFiles(ctx, "feat", map[string][]byte{"a": []byte("3")}, "3", sig, b)
	d, _ := g.WriteFiles(ctx, "feat", map[string][]byte{"a": []byte("4")}, "4", sig, c)
	refChanged(t, f, ctx, admin, r, "refs/heads/feat", c, d)
	refChanged(t, f, ctx, admin, r, "refs/heads/feat", b, c)
	pr, _ = f.Store.IssueByNumber(ctx, r.ID, pr.Number)
	if ref, _ := g.ResolveRef(ctx, "refs/pull/1/head"); pr.PR.HeadSHA != d || ref != d {
		t.Errorf("PR head %s, ref %s; want %s", pr.PR.HeadSHA, ref, d)
	}
}

func TestParseUpdates(t *testing.T) {
	t.Parallel()

	ups := parseUpdates("1 2 refs/tags/v1\n1 2 refs/heads/b\n0 1 refs/notes/x\n3 3 refs/heads/same\nbroken\n\n")
	if len(ups) != 2 || ups[0] != (RefUpdate{"refs/heads/b", "1", "2"}) || ups[1].Ref != "refs/tags/v1" {
		t.Errorf("%+v", ups)
	}
}

// Both live access checks and push attribution require working hooks.
func TestPushWithoutHooks(t *testing.T) {
	t.Parallel()

	f, admin, r := pushForge(t)
	if !f.hooksOK {
		t.Fatal("hooks don't work here")
	}
	broken := filepath.Join(t.TempDir(), "post-receive")
	os.WriteFile(broken, []byte(protect.PostReceiveScript), 0o644) // not executable, like on a noexec mount
	if err := tryHook(broken); err == nil {
		t.Error("tryHook accepted a hook that can't run")
	}
	if err := f.SetProtection(t.Context(), admin, r, protect.Rule{Pattern: "main", Push: protect.PushNone}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.Cfg.Path("hooks", "pre-receive")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.BeginPush(t.Context(), admin, r, false); err == nil {
		t.Fatal("protected push accepted without hook")
	}
	f.hooksOK = false
	if _, err := f.BeginPush(t.Context(), admin, r, false); err == nil {
		t.Fatal("protected push accepted after installation failure")
	}
	for _, pattern := range []string{"main", "refs/tags/v*"} {
		if err := f.RemoveProtection(t.Context(), admin, r, pattern); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	for _, wiki := range []bool{false, true} {
		if _, err := f.BeginPush(ctx, admin, r, wiki); err == nil {
			t.Fatalf("unprotected push accepted without hooks, wiki=%t", wiki)
		}
	}
	r2, err := f.CreateRepo(ctx, admin, "", "nohooks", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if rules, err := f.Protections(ctx, admin, r2); err != nil || len(rules) != len(protect.DefaultRules()) {
		t.Fatalf("missing default protections: %+v %v", rules, err)
	}
	if err := f.installHooks(); err != nil {
		t.Fatal(err)
	}
	f.hooksOK = true
	if !f.HooksReady() {
		t.Fatal("hooks not restored")
	}
	if err := os.WriteFile(f.Cfg.Path("hooks", "post-receive"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.BeginPush(ctx, admin, r, false); err == nil {
		t.Fatal("altered post-receive allowed")
	}
}
