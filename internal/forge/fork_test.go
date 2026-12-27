package forge

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/rs/zerolog"
)

// pauseGitClone installs a git wrapper that pauses `git clone` until goOn
// exists, touching cloning as soon as clone begins.
func pauseGitClone(t *testing.T) (cloning, goOn string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	bin := t.TempDir()
	cloning, goOn = filepath.Join(bin, "cloning"), filepath.Join(bin, "go-on")
	script := `#!/bin/sh
if [ "$1" = clone ]; then
	touch '` + cloning + `'
	i=0
	while [ ! -e '` + goOn + `' ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done
fi
exec '` + realGit + `' "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return cloning, goOn
}

// TestForkClonesWithoutTheLock checks that while a fork is being cloned,
// unrelated repositories can be created, the fork finishes cleanly, and old
// interrupted staging directories are reaped.
func TestForkClonesWithoutTheLock(t *testing.T) {
	cloning, goOn := pauseGitClone(t)

	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	src, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Git(src).WriteFiles(ctx, "main", map[string][]byte{"README": []byte("hi")}, "init", gitx.Signature{Name: "admin", Email: "admin@forge"}, ""); err != nil {
		t.Fatal(err)
	}

	forked := make(chan error, 1)
	go func() {
		_, err := f.Fork(ctx, bob, src, "bob")
		forked <- err
	}()
	for start := time.Now(); !fileExists(cloning); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("clone did not start")
		}
	}

	created := make(chan error, 1)
	go func() {
		_, err := f.CreateRepo(ctx, admin, "admin", "other", "", false)
		created <- err
	}()
	select {
	case err := <-created:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Error("creating a repository waited for a fork to be cloned")
	}

	os.WriteFile(goOn, nil, 0o644)
	if err := <-forked; err != nil {
		t.Fatal(err)
	}
	fork, err := f.Store.RepoByName(ctx, "bob", "app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Git(fork).ResolveRef(ctx, "refs/heads/main"); err != nil {
		t.Errorf("fork has no main: %v", err)
	}
	if es, _ := os.ReadDir(f.forkDir()); len(es) != 0 {
		t.Errorf("left in %s: %v", f.forkDir(), es)
	}

	// Abandoned clones are deleted only once older than forkCloneAge.
	old := filepath.Join(f.forkDir(), "fork-1")
	os.MkdirAll(filepath.Join(old, "repo.git"), 0o700)
	if err := f.removeForkClones(); err != nil {
		t.Fatal(err)
	}
	if !fileExists(old) {
		t.Fatal("recent clone was deleted")
	}
	past := time.Now().Add(-forkCloneAge - time.Minute)
	os.Chtimes(old, past, past)
	if err := f.removeForkClones(); err != nil {
		t.Fatal(err)
	}
	if fileExists(old) {
		t.Error("old clone is still present")
	}
}

// TestForkRevokedAndSourceGuarded checks that during a clone the source cannot
// be renamed or deleted, and revoking read access fails the fork cleanly.
func TestForkRevokedAndSourceGuarded(t *testing.T) {
	cloning, goOn := pauseGitClone(t)

	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	src, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Git(src).WriteFiles(ctx, "main", map[string][]byte{"README": []byte("hi")}, "init", gitx.Signature{Name: "admin", Email: "admin@forge"}, ""); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := f.Fork(ctx, bob, src, "")
		done <- err
	}()
	for start := time.Now(); !fileExists(cloning); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("clone did not start")
		}
	}

	if err := f.RenameRepo(ctx, admin, src, "gone"); !errors.Is(err, errForkInProgress) {
		t.Fatalf("RenameRepo during fork: got %v, want errForkInProgress", err)
	}
	if err := f.DeleteRepo(ctx, admin, src); !errors.Is(err, errForkInProgress) {
		t.Fatalf("DeleteRepo during fork: got %v, want errForkInProgress", err)
	}

	// Make source private before the clone finishes; bob must not get the fork.
	src.Private = true
	if err := f.UpdateRepo(ctx, admin, src); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(goOn, nil, 0o644)
	if err := <-done; !errors.Is(err, ErrForbidden) {
		t.Fatalf("fork after access revocation: got %v, want ErrForbidden", err)
	}
	if fileExists(f.Cfg.Path("repos", "bob", "app.git")) {
		t.Error("failed fork left repository behind")
	}
	if es, _ := os.ReadDir(f.forkDir()); len(es) != 0 {
		t.Errorf("failed fork left staging files: %v", es)
	}
	f.renameMu.Lock()
	held := len(f.forking)
	f.renameMu.Unlock()
	if held != 0 {
		t.Errorf("forking map still has %d entries", held)
	}
}
