package forge

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/rs/zerolog"
)

// TestUnreadableRules: whatever branch protection covers is refused while its
// rules, or the reviews they ask for, can't be read.
func TestUnreadableRules(t *testing.T) {
	t.Parallel()

	f, admin, r := pushForge(t)
	ctx := context.Background()
	g, sig := f.Git(r), gitx.Signature{Name: "a", Email: "a@x"}
	base, err := g.WriteFiles(ctx, "main", map[string][]byte{"a": []byte("1")}, "1", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	g.UpdateRef(ctx, "refs/heads/feat", base, gitx.ZeroSHA)
	feat, _ := g.WriteFiles(ctx, "feat", map[string][]byte{"a": []byte("2")}, "2", sig, base)
	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "x", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, admin, r, protect.Rule{Pattern: "main", BlockOnChanges: true}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath(f.Cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rename := func(from, to string) {
		t.Helper()
		if _, err := db.Exec("ALTER TABLE " + from + " RENAME TO " + to); err != nil {
			t.Fatal(err)
		}
	}

	rename("comments", "comments_gone")
	if _, err := f.MergePR(ctx, admin, r, pr, "merge"); err == nil || !strings.Contains(err.Error(), "cannot verify branch protection") {
		t.Errorf("merge without knowing the reviews: %v", err)
	}
	rename("comments_gone", "comments")

	rename("branch_protections", "rules_gone")
	for what, do := range map[string]func() error{
		"push":          func() error { _, err := f.BeginPush(ctx, admin, r, false); return err },
		"merge":         func() error { _, err := f.MergePR(ctx, admin, r, pr, "merge"); return err },
		"delete branch": func() error { return f.DeleteBranch(ctx, admin, r, "feat") },
		"create branch": func() error { return f.CreateBranch(ctx, admin, r, "new", "main") },
		"cherry-pick": func() error {
			_, err := f.CherryPick(ctx, admin, r, feat, PickOptions{Branch: "main"})
			return err
		},
	} {
		if err := do(); err == nil || !strings.Contains(err.Error(), "rules can't be read") {
			t.Errorf("%s: %v", what, err)
		}
	}
	if tip, _ := g.ResolveRef(ctx, "refs/heads/main"); tip != base {
		t.Errorf("main moved to %s", tip)
	}
	rename("rules_gone", "branch_protections")
	if _, err := f.MergePR(ctx, admin, r, pr, "merge"); err != nil {
		t.Errorf("merge once everything can be read again: %v", err)
	}
}

func TestSecretKeyNotReplaced(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	path := filepath.Join(cfg.DataDir, "secret.key")
	open := func() error {
		f, err := New(cfg, zerolog.Nop())
		if err == nil {
			f.Close()
		}
		return err
	}
	if err := open(); err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(path)
	if err != nil || len(key) != 32 {
		t.Fatalf("first start: %d bytes, %v", len(key), err)
	}
	if err := open(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != string(key) {
		t.Error("the key changed on the second start")
	}
	for _, bad := range []string{"", "truncated"} {
		os.WriteFile(path, []byte(bad), 0o600)
		if err := open(); err == nil || !strings.Contains(err.Error(), "damaged") {
			t.Errorf("start with a damaged key: %v", err)
		}
		if b, _ := os.ReadFile(path); string(b) != bad {
			t.Error("the damaged key was replaced")
		}
	}
	os.Remove(path)
	if err := os.Mkdir(path, 0o700); err != nil { // can't be read as a file
		t.Fatal(err)
	}
	if err := open(); err == nil {
		t.Error("started with an unreadable key")
	}
}
