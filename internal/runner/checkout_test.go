package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestCheckoutGitEnvScopesAuthAndRestrictsProtocols(t *testing.T) {
	t.Setenv("FRG_RUNNER_TOKEN", "fgr_secret_runner_token")
	const cloneURL = "http://forge.test:23232/alice/app.git"
	env := checkoutGitEnv(cloneURL, "dGVzdDp0b2tlbg==")

	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "fgr_secret_runner_token") {
		t.Error("checkoutGitEnv leaked FRG_RUNNER_TOKEN")
	}
	if strings.Contains(joined, "=http.extraHeader\n") {
		t.Error("checkoutGitEnv must not set unscoped http.extraHeader")
	}
	for _, want := range []string{
		"GIT_ALLOW_PROTOCOL=https:http",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_LFS_SKIP_SMUDGE=1",
		"http." + cloneURL + ".extraHeader",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("checkoutGitEnv missing %q", want)
		}
	}

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	// Verify git's own URL-matching sends the Authorization header ONLY to cloneURL
	// (and its LFS subpaths), never to external submodule hosts or sibling repos.
	checkURLMatch := func(target string) string {
		c := exec.Command("git", "config", "--get-urlmatch", "http.extraHeader", target)
		c.Env = env
		out, _ := c.Output()
		return strings.TrimSpace(string(out))
	}
	if got := checkURLMatch(cloneURL); got != "Authorization: Basic dGVzdDp0b2tlbg==" {
		t.Errorf("cloneURL extraHeader = %q, want Authorization header", got)
	}
	if got := checkURLMatch(cloneURL + "/info/lfs/objects/batch"); got != "Authorization: Basic dGVzdDp0b2tlbg==" {
		t.Errorf("LFS subpath extraHeader = %q, want Authorization header", got)
	}
	for _, other := range []string{
		"https://attacker.example/sub.git",
		"http://forge.test:23232/bob/other.git",
		"http://forge.test:23232/alice/app.git.evil.example/repo.git",
	} {
		if got := checkURLMatch(other); got != "" {
			t.Errorf("extraHeader leaked to %s: %q", other, got)
		}
	}

	// Verify file:// transport is blocked.
	srcRepo := filepath.Join(t.TempDir(), "local.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", srcRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	dst := filepath.Join(t.TempDir(), "dst")
	c := exec.Command("git", "clone", "file://"+filepath.ToSlash(srcRepo), dst)
	c.Env = env
	if out, err := c.CombinedOutput(); err == nil {
		t.Fatalf("expected file:// clone to be blocked, succeeded: %s", out)
	}
}

func TestUsesLFSIgnoresSymlinks(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires unix")
	}
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.WriteFile(outside, []byte("*.bin filter=lfs diff=lfs merge=lfs -text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	if usesLFS(ws) {
		t.Error("usesLFS followed a symlink outside the workspace")
	}
	os.Remove(filepath.Join(ws, ".gitattributes"))
	if err := os.WriteFile(filepath.Join(ws, ".gitattributes"), []byte("*.bin filter=lfs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !usesLFS(ws) {
		t.Error("usesLFS failed to detect regular .gitattributes")
	}
}

func TestWorkDirPermissions(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("unix permissions test")
	}
	wd := filepath.Join(t.TempDir(), "runner-work")
	_, err := New(Config{
		Server:   "http://forge.test",
		Token:    "fgr_test",
		Executor: "shell",
		WorkDir:  wd,
	}, zerolog.Nop())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	fi, err := os.Stat(wd)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("WorkDir perm = %o, want 0700 (no group/other access)", perm)
	}
}
