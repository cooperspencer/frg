package forge

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

func TestEditAndDeleteFileService(t *testing.T) {
	t.Parallel()

	f := newEnvTestForge(t)
	ctx := context.Background()
	admin, err := f.Store.UserByName(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "docs", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, r, "bob", "read"); err != nil {
		t.Fatal(err)
	}

	// Read-only user cannot edit files.
	if _, err := f.EditFile(ctx, bob, r, FileEdit{Path: "README.md", Content: []byte("hi\n")}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only EditFile: got %v, want ErrForbidden", err)
	}

	// Invalid paths are rejected.
	for _, bad := range []string{"", "/abs", "../escape", "a/../b", ".git/config", "a/.git/hooks"} {
		if _, err := f.EditFile(ctx, admin, r, FileEdit{Path: bad, Content: []byte("x")}); err == nil {
			t.Fatalf("expected invalid path error for %q", bad)
		}
	}

	// 1. Initial commit on an empty repository.
	res, err := f.EditFile(ctx, admin, r, FileEdit{
		Path:    "README.md",
		Content: []byte("# Hello\n"),
	})
	if err != nil {
		t.Fatalf("initial EditFile: %v", err)
	}
	if res.Branch != r.DefaultBranch || res.SHA == "" || res.Path != "README.md" {
		t.Fatalf("unexpected initial result: %+v", res)
	}

	// 2. Edit with optimistic locking (stale SHA fails, current SHA succeeds).
	if _, err := f.EditFile(ctx, admin, r, FileEdit{
		Branch:  res.Branch,
		OldPath: "README.md",
		Path:    "README.md",
		Content: []byte("# Stale\n"),
		Expect:  strings.Repeat("0", 40),
	}); !errors.Is(err, gitx.ErrStale) {
		t.Fatalf("stale EditFile: got %v, want ErrStale", err)
	}

	res2, err := f.EditFile(ctx, admin, r, FileEdit{
		Branch:  res.Branch,
		OldPath: "README.md",
		Path:    "docs/README.md",
		Content: []byte("# Updated\n"),
		Message: "Move README to docs",
		Expect:  res.SHA,
	})
	if err != nil {
		t.Fatalf("rename EditFile: %v", err)
	}
	g := f.Git(r)
	if _, _, err := g.Blob(ctx, res2.SHA, "README.md", 64); err == nil {
		t.Fatalf("old path README.md still exists after rename")
	}
	got, _, err := g.Blob(ctx, res2.SHA, "docs/README.md", 64)
	if err != nil || string(got) != "# Updated\n" {
		t.Fatalf("renamed blob = %q, err=%v", string(got), err)
	}

	// 3. Preserve executable mode (100755) when editing and renaming a script.
	work := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = work
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("clone", f.RepoPath(r), ".")
	if err := os.WriteFile(filepath.Join(work, "run.sh"), []byte("#!/bin/sh\necho v1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit("add", "run.sh")
	runGit("commit", "-m", "add executable script")
	runGit("push", "origin", res.Branch)

	res3, err := f.EditFile(ctx, admin, r, FileEdit{
		Branch:  res.Branch,
		OldPath: "run.sh",
		Path:    "bin/run.sh",
		Content: []byte("#!/bin/sh\necho v2\n"),
	})
	if err != nil {
		t.Fatalf("edit executable script: %v", err)
	}
	entries, err := g.Tree(ctx, res3.SHA, "bin")
	if err != nil || len(entries) != 1 || entries[0].Mode != "100755" {
		t.Fatalf("expected executable mode 100755 preserved across rename, got %+v (err=%v)", entries, err)
	}

	// 4. Branch protection: direct edit blocked for non-admin writer, PR mode succeeds.
	if err := f.SetCollaborator(ctx, admin, r, "bob", "write"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, admin, r, protect.Rule{Pattern: res.Branch, Push: protect.PushAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.EditFile(ctx, bob, r, FileEdit{
		Branch:  res.Branch,
		OldPath: "docs/README.md",
		Path:    "docs/README.md",
		Content: []byte("# Direct edit blocked\n"),
	}); err == nil || !strings.Contains(err.Error(), "pull request") {
		t.Fatalf("protected direct edit: got %v, want protection error", err)
	}

	prRes, err := f.EditFile(ctx, bob, r, FileEdit{
		Branch:      res.Branch,
		OldPath:     "docs/README.md",
		Path:        "docs/README.md",
		Content:     []byte("# Via PR\n"),
		Message:     "Update docs via PR",
		PullRequest: true,
	})
	if err != nil {
		t.Fatalf("protected PR EditFile: %v", err)
	}
	if prRes.PR == nil || prRes.Branch == res.Branch {
		t.Fatalf("expected new branch and PR, got %+v", prRes)
	}

	// 5. DeleteFile removes the file on an unprotected branch (admin bypass or PR branch).
	delRes, err := f.DeleteFile(ctx, bob, r, FileDelete{
		Branch:  prRes.Branch,
		Path:    "docs/README.md",
		Message: "Remove docs",
		Expect:  prRes.SHA,
	})
	if err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if _, _, err := g.Blob(ctx, delRes.SHA, "docs/README.md", 64); err == nil {
		t.Fatalf("deleted file still exists at %s", delRes.SHA)
	}
	_ = store.StatusSuccess
}
