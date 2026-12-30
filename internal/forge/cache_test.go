package forge

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestJobCacheScopeIsolation(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	ctx := t.Context()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// Push an initial commit on main and a feature branch into the bare repo.
	work := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = work
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@x")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")
	sha := runGit("rev-parse", "HEAD")
	runGit("remote", "add", "origin", f.RepoPath(r))
	runGit("push", "-q", "origin", "main")
	runGit("checkout", "-q", "-b", "feature")
	runGit("push", "-q", "origin", "feature")

	spec := &ci.JobSpec{Cache: &ci.Cache{Key: "deps", Paths: ci.StringList{"deps"}}}

	// Without cache configured, scope is nil.
	if sc, err := f.JobCacheScope(ctx, r, &store.Run{Ref: "refs/heads/main", SHA: sha}, &ci.JobSpec{}); err != nil || sc != nil {
		t.Fatalf("no-cache job got %+v, %v", sc, err)
	}

	// Protect main so only admins push.
	if err := f.SetProtection(ctx, admin, r, protect.Rule{Pattern: "main", Push: protect.PushAdmin}); err != nil {
		t.Fatal(err)
	}

	protRun := &store.Run{Ref: "refs/heads/main", SHA: sha, Protected: true}
	protScope, err := f.JobCacheScope(ctx, r, protRun, spec)
	if err != nil || protScope == nil {
		t.Fatalf("protected scope: %+v, %v", protScope, err)
	}
	if !strings.HasSuffix(protScope.Write, ":protected") || !slices.Equal(protScope.Read, []string{protScope.Write}) {
		t.Fatalf("unexpected protected scope: %+v", protScope)
	}

	// Unprotected branch must not share read or write scope with protected branch.
	unprotRun := &store.Run{Ref: "refs/heads/feature", SHA: sha, Protected: false}
	unprotScope, err := f.JobCacheScope(ctx, r, unprotRun, spec)
	if err != nil || unprotScope == nil {
		t.Fatalf("unprotected scope: %+v, %v", unprotScope, err)
	}
	if !strings.HasSuffix(unprotScope.Write, ":unprotected") || slices.Contains(unprotScope.Read, protScope.Write) || unprotScope.Write == protScope.Write {
		t.Fatalf("unprotected scope leaked/overlapped protected: %+v vs %+v", unprotScope, protScope)
	}

	// Run started on main BEFORE protection cannot access protected scope on rerun.
	preProtRun := &store.Run{Ref: "refs/heads/main", SHA: sha, Protected: false}
	preProtScope, err := f.JobCacheScope(ctx, r, preProtRun, spec)
	if err != nil || preProtScope == nil || preProtScope.Write == protScope.Write || slices.Contains(preProtScope.Read, protScope.Write) {
		t.Fatalf("pre-protection rerun accessed protected scope: %+v", preProtScope)
	}

	// Same-repo PR is unprotected.
	prRun := &store.Run{Ref: "refs/heads/feature", SHA: sha, PRNumber: 5}
	prScope, err := f.JobCacheScope(ctx, r, prRun, spec)
	if err != nil || prScope == nil || prScope.Write == protScope.Write || slices.Contains(prScope.Read, protScope.Write) {
		t.Fatalf("same-repo PR scope: %+v", prScope)
	}

	// Fork PR gets isolated per-PR fork scope and cannot touch protected or unprotected scopes.
	forkSpec := &ci.JobSpec{Fork: true, Cache: spec.Cache}
	forkRun := &store.Run{Ref: "refs/heads/evil", SHA: sha, PRNumber: 7}
	forkScope, err := f.JobCacheScope(ctx, r, forkRun, forkSpec)
	if err != nil || forkScope == nil {
		t.Fatalf("fork scope: %+v, %v", forkScope, err)
	}
	if !strings.HasSuffix(forkScope.Write, ":fork-7") || !slices.Equal(forkScope.Read, []string{forkScope.Write}) {
		t.Fatalf("unexpected fork scope: %+v", forkScope)
	}
	if forkScope.Write == protScope.Write || forkScope.Write == unprotScope.Write {
		t.Fatalf("fork scope collided: %+v", forkScope)
	}

	// Formerly protected run rerun after protection removal skips caching.
	if err := f.RemoveProtection(ctx, admin, r, "main"); err != nil {
		t.Fatal(err)
	}
	if sc, err := f.JobCacheScope(ctx, r, protRun, spec); err != nil || sc != nil {
		t.Fatalf("formerly protected rerun should skip cache, got %+v, %v", sc, err)
	}

	// Mirrors never get protected scope.
	mirror := *r
	mirror.Mirror = true
	if sc, err := f.JobCacheScope(ctx, &mirror, &store.Run{Ref: "refs/heads/main", SHA: sha}, spec); err != nil || sc == nil || strings.HasSuffix(sc.Write, ":protected") {
		t.Fatalf("mirror got unexpected scope: %+v, %v", sc, err)
	}
}
