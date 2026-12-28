package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
	"net/http/httptest"
)

func runGitB(b *testing.B, dir string, args ...string) {
	b.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=bench", "GIT_AUTHOR_EMAIL=bench@local",
		"GIT_COMMITTER_NAME=bench", "GIT_COMMITTER_EMAIL=bench@local",
		"GIT_TERMINAL_PROMPT=0",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// BenchmarkGitCloneFetchPush measures end-to-end smart-HTTP git clone,
// incremental fetch, and push latency and throughput.
func BenchmarkGitCloneFetchPush(b *testing.B) {
	cfg := config.Default()
	cfg.DataDir = b.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	srv := httptest.NewServer(web.New(f).Handler())
	b.Cleanup(srv.Close)
	cfg.HTTP.PublicURL = srv.URL

	ctx := context.Background()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		b.Fatal(err)
	}
	tok, err := f.Store.CreateAccessToken(ctx, admin.ID, "bench")
	if err != nil {
		b.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, admin, "admin", "bench", "", false); err != nil {
		b.Fatal(err)
	}
	remoteURL := strings.Replace(srv.URL, "://", "://admin:"+tok+"@", 1) + "/admin/bench.git"

	seedDir := b.TempDir()
	runGitB(b, seedDir, "init", "-q", "-b", "main")
	body := strings.Repeat("package bench\nfunc work() {}\n", 100)
	for i := range 20 {
		p := filepath.Join(seedDir, fmt.Sprintf("pkg%d.go", i))
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	runGitB(b, seedDir, "add", "-A")
	runGitB(b, seedDir, "commit", "-qm", "seed")
	runGitB(b, seedDir, "remote", "add", "origin", remoteURL)
	runGitB(b, seedDir, "push", "-q", "origin", "main")

	b.Run("clone_http", func(b *testing.B) {
		tmp := b.TempDir()
		var i int
		for b.Loop() {
			i++
			dst := filepath.Join(tmp, fmt.Sprintf("c%d", i))
			runGitB(b, tmp, "clone", "-q", "--bare", remoteURL, dst)
		}
	})

	b.Run("fetch_http", func(b *testing.B) {
		cloneDir := filepath.Join(b.TempDir(), "repo.git")
		runGitB(b, filepath.Dir(cloneDir), "clone", "-q", "--bare", remoteURL, cloneDir)
		for b.Loop() {
			runGitB(b, cloneDir, "fetch", "-q", "origin")
		}
	})

	b.Run("push_http", func(b *testing.B) {
		var i int
		for b.Loop() {
			i++
			if err := os.WriteFile(filepath.Join(seedDir, "counter.txt"), []byte(fmt.Sprintf("n=%d\n", i)), 0o644); err != nil {
				b.Fatal(err)
			}
			runGitB(b, seedDir, "add", "counter.txt")
			runGitB(b, seedDir, "commit", "-qm", fmt.Sprintf("c%d", i))
			runGitB(b, seedDir, "push", "-q", "origin", "main")
		}
	})
}
