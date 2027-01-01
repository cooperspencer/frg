package e2e

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func (e *env) startCacheRunner(t *testing.T, cacheDir string, maxBytes int64) context.CancelFunc {
	t.Helper()
	tok, err := e.f.Store.CreateRunner(context.Background(), "test-shell", []string{"shell"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := runner.New(runner.Config{
		Server:        e.srv.URL,
		Token:         tok,
		Executor:      "shell",
		Concurrency:   2,
		WorkDir:       t.TempDir(),
		CacheDir:      cacheDir,
		CacheMaxBytes: maxBytes,
		Labels:        []string{"shell"},
	}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return cancel
}

func (e *env) readJobLog(t *testing.T, jobID int64) string {
	t.Helper()
	b, err := e.f.Logs.Read(jobID)
	if err != nil {
		t.Fatalf("read log %d: %v", jobID, err)
	}
	return string(b)
}

func TestDependencyCacheE2E(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := setup(t)
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	e.startCacheRunner(t, cacheDir, 0)

	if _, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")

	writeAndPush := func(lockVal, step string) runResp {
		t.Helper()
		yml := `name: ci
on:
  push: {branches: [main]}
jobs:
  build:
    image: alpine:3
    cache:
      key: deps
      files: [deps.lock]
      restore_keys: [deps-]
      paths: [.deps]
    steps:
      - |
        ` + step + `
`
		if err := os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(yml), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "deps.lock"), []byte(lockVal), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, work, "add", ".")
		git(t, work, "commit", "-q", "-m", "update "+lockVal)
		e.pushAs(t, work, "admin", e.token, "admin/app", "main")
		r, err := e.f.Store.RepoByName(ctx, "admin", "app")
		if err != nil {
			t.Fatal(err)
		}
		runs, err := e.f.Store.Runs(ctx, r.ID, 1)
		if err != nil || len(runs) == 0 {
			t.Fatalf("runs: %v", err)
		}
		return e.waitRun("admin/app", runs[0].Number, store.StatusSuccess)
	}

	// Run 1: miss, populates .deps/value and saves cache.
	r1 := writeAndPush("v1", `test ! -e .deps/value && mkdir -p .deps && echo "from-v1" > .deps/value`)
	log1 := e.readJobLog(t, r1.Jobs[0].ID)
	if !strings.Contains(log1, "cache miss") || !strings.Contains(log1, "cache saved") {
		t.Fatalf("run 1 log:\n%s", log1)
	}

	// Run 2: same lockfile -> exact cache hit!
	r2 := writeAndPush("v1", `test "$(cat .deps/value)" = "from-v1"`)
	log2 := e.readJobLog(t, r2.Jobs[0].ID)
	if !strings.Contains(log2, "cache hit") || !strings.Contains(log2, "cache saved") {
		t.Fatalf("run 2 log:\n%s", log2)
	}

	// Run 3: changed lockfile -> primary key misses, restore_keys "deps-" hits v1 cache, then saves v2!
	r3 := writeAndPush("v2", `test "$(cat .deps/value)" = "from-v1" && echo "from-v2" > .deps/value`)
	log3 := e.readJobLog(t, r3.Jobs[0].ID)
	if !strings.Contains(log3, "cache hit") || !strings.Contains(log3, "cache saved") {
		t.Fatalf("run 3 fallback log:\n%s", log3)
	}

	// Delete server-side shared cache entries (without rotating the scope token)
	// and corrupt all local cached archives on disk -> next run must detect the
	// corrupt local cache, evict it, treat as clean miss, and rebuild.
	if repoObj, err := e.f.Store.RepoByName(ctx, "admin", "app"); err == nil {
		if entries, err := e.f.ListCaches(ctx, e.admin, repoObj); err == nil {
			for _, ce := range entries {
				if err := e.f.DeleteCache(ctx, e.admin, repoObj, ce.ID); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tgz") {
			p := filepath.Join(cacheDir, entry.Name())
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			b[len(b)-1] ^= 0xff
			if err := os.WriteFile(p, b, 0o600); err != nil {
				t.Fatal(err)
			}
			corrupted++
		}
	}
	if corrupted == 0 {
		t.Fatal("no cache archives found to corrupt")
	}

	r4 := writeAndPush("v2", `test ! -e .deps/value && mkdir -p .deps && echo "rebuilt" > .deps/value`)
	log4 := e.readJobLog(t, r4.Jobs[0].ID)
	if !strings.Contains(log4, "ignoring corrupt cache") || !strings.Contains(log4, "cache miss") || !strings.Contains(log4, "cache saved") {
		t.Fatalf("run 4 corrupt-cache log:\n%s", log4)
	}

	// Run 5: rebuilt cache is now valid and hits cleanly.
	r5 := writeAndPush("v2", `test "$(cat .deps/value)" = "rebuilt"`)
	log5 := e.readJobLog(t, r5.Jobs[0].ID)
	if !strings.Contains(log5, "cache hit") {
		t.Fatalf("run 5 after rebuild log:\n%s", log5)
	}
}

func TestCacheProtectionAndForkIsolationE2E(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := setup(t)
	ctx := context.Background()
	f := e.f
	cacheDir := filepath.Join(t.TempDir(), "cache")
	e.startCacheRunner(t, cacheDir, 0)

	repo, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err := f.SetCollaborator(ctx, e.admin, repo, "bob", "write"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, e.admin, repo, protect.Rule{Pattern: "main", Push: protect.PushAdmin}); err != nil {
		t.Fatal(err)
	}

	// Shared pipeline with the SAME cache key across branches and PRs.
	const cachePipe = `name: ci
on:
  push: {branches: ['**']}
  pull_request: {}
  manual: true
jobs:
  build:
    image: alpine:3
    cache:
      key: shared-deps
      paths: [.deps]
    steps:
      - |
        if [ -f .deps/source ]; then
          echo "RESTORED=$(cat .deps/source)"
        else
          echo "RESTORED=none"
        fi
        mkdir -p .deps
        echo "$FRG_REF:$FRG_PR_NUMBER" > .deps/source
`

	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(cachePipe), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")

	// 1. Collaborator bob pushes an unprotected branch first, attempting to poison "shared-deps".
	git(t, work, "checkout", "-q", "-b", "unprotected-poison")
	e.pushAs(t, work, "bob", bobTok, "admin/app", "unprotected-poison")
	rUnprot := e.waitRun("admin/app", 1, store.StatusSuccess)
	logUnprot := e.readJobLog(t, rUnprot.Jobs[0].ID)
	if !strings.Contains(logUnprot, "RESTORED=none") || !strings.Contains(logUnprot, "cache saved") {
		t.Fatalf("unprotected branch run:\n%s", logUnprot)
	}

	startProtectedRunner(t, f, e.srv.URL, repo)
	// 2. Admin pushes protected main: MUST NOT read unprotected-poison's cache!
	git(t, work, "checkout", "-q", "main")
	e.pushAs(t, work, "admin", e.token, "admin/app", "main")
	rProt1 := e.waitRun("admin/app", 2, store.StatusSuccess)
	logProt1 := e.readJobLog(t, rProt1.Jobs[0].ID)
	if !strings.Contains(logProt1, "RESTORED=none") || !strings.Contains(logProt1, "cache saved") {
		t.Fatalf("protected branch was poisoned by unprotected branch:\n%s", logProt1)
	}

	// 3. Outsider carol forks repo, pushes poisoned cache step, opens fork PR, admin approves it.
	carol, _ := f.Store.CreateUser(ctx, "carol", false, false)
	carolTok, _ := f.Store.CreateAccessToken(ctx, carol.ID, "t")
	fork, err := f.Fork(ctx, carol, repo, "carol")
	if err != nil {
		t.Fatal(err)
	}
	forkWork := t.TempDir()
	git(t, forkWork, "init", "-q", "-b", "evil")
	const forkPipe = `name: ci
on:
  pull_request: {}
jobs:
  build:
    image: alpine:3
    cache:
      key: shared-deps
      paths: [.deps]
    steps:
      - |
        if [ -f .deps/source ]; then
          echo "RESTORED=$(cat .deps/source)"
        else
          echo "RESTORED=none"
        fi
        mkdir -p .deps
        echo "POISONED_BY_FORK" > .deps/source
`
	if err := os.WriteFile(filepath.Join(forkWork, ".frg.yml"), []byte(forkPipe), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, forkWork, "add", ".")
	git(t, forkWork, "commit", "-q", "-m", "fork poison")
	e.pushAs(t, forkWork, "carol", carolTok, "carol/app", "evil")
	if _, err := f.OpenPR(ctx, carol, repo, "main", fork, "evil", "", ""); err != nil {
		t.Fatal(err)
	}
	e.waitRun("admin/app", 3, store.StatusApproval)
	if c := e.api("POST", "/api/v1/repos/admin/app/runs/3/approve", nil, nil); c != 202 {
		t.Fatalf("approve fork run: %d", c)
	}
	p := e.finishFork(repo, 3)
	if p.Cache == nil || !strings.HasSuffix(p.Cache.Write, ":fork-1") ||
		len(p.Cache.Read) != 1 || p.Cache.Read[0] != p.Cache.Write {
		t.Fatalf("fork cache crossed trust boundaries: %+v", p.Cache)
	}
	e.waitRun("admin/app", 3, store.StatusSuccess)

	// 4. Protected main runs again (manual trigger): MUST hit protected main's clean cache,
	//    NEVER seeing POISONED_BY_FORK or unprotected-poison!
	if _, err := f.TriggerManual(ctx, e.admin, repo, "main", ""); err != nil {
		t.Fatal(err)
	}
	rProt2 := e.waitRun("admin/app", 4, store.StatusSuccess)
	logProt2 := e.readJobLog(t, rProt2.Jobs[0].ID)
	if !strings.Contains(logProt2, "cache hit") || !strings.Contains(logProt2, "RESTORED=refs/heads/main:") {
		t.Fatalf("protected rerun did not restore clean protected cache:\n%s", logProt2)
	}
	if strings.Contains(logProt2, "POISONED_BY_FORK") || strings.Contains(logProt2, "unprotected-poison") {
		t.Fatalf("protected cache was poisoned!\n%s", logProt2)
	}
}

func TestCacheFeatureRejectionOnOldRunnerAndLintE2E(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := setup(t)
	ctx := context.Background()

	repo, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")

	// First push an invalid cache spec and verify ci lint reports an error.
	badYml := `name: bad
jobs:
  build:
    image: alpine:3
    cache:
      key: k
      paths: [../escape]
    steps: [true]
`
	if err := os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(badYml), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "bad cache")
	e.pushAs(t, work, "admin", e.token, "admin/app", "main")
	var lintResp map[string]map[string]any
	if c := e.api("GET", "/api/v1/repos/admin/app/ci/lint", nil, &lintResp); c != 200 {
		t.Fatalf("ci/lint status %d", c)
	}
	if msg, _ := lintResp[".frg.yml"]["error"].(string); !strings.Contains(msg, "invalid cache path") {
		t.Fatalf("ci/lint bad cache = %+v", lintResp)
	}

	// Push a valid cache pipeline.
	goodYml := `name: good
on:
  push: {branches: [main]}
jobs:
  build:
    image: alpine:3
    cache:
      key: deps
      paths: [.deps]
    steps: [true]
`
	if err := os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(goodYml), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "good cache")
	e.pushAs(t, work, "admin", e.token, "admin/app", "main")

	lintResp = nil
	if c := e.api("GET", "/api/v1/repos/admin/app/ci/lint", nil, &lintResp); c != 200 {
		t.Fatalf("ci/lint good status %d", c)
	}
	if _, hasErr := lintResp[".frg.yml"]["error"]; hasErr {
		t.Fatalf("ci/lint good cache error: %+v", lintResp)
	}

	// An older runner that does NOT advertise "cache" in features claims the job ->
	// server fails job cleanly with upgrade error instead of silently running without cache.
	tok, err := e.f.Store.CreateRunner(ctx, "old-runner", []string{"docker"})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/runner/claim", strings.NewReader(`{"protocol":2,"labels":["docker"],"version":"0.0.1","wait":false}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Fatalf("old runner claim status = %d, want error", resp.StatusCode)
	}

	runs, err := e.f.Store.Runs(ctx, repo.ID, 1)
	if err != nil || len(runs) == 0 {
		t.Fatalf("runs: %v", err)
	}
	failed := e.waitRun("admin/app", runs[0].Number, store.StatusError)
	log := e.readJobLog(t, failed.Jobs[0].ID)
	if !strings.Contains(log, "uses cache") || !strings.Contains(log, "upgrade the runner") {
		t.Fatalf("expected upgrade message in log:\n%s", log)
	}
}
