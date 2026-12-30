package forge

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/cooperspencer/frg/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

func genPubKey(t *testing.T) gossh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pk
}

func TestRegisterAtomicFirstUserAdmin(t *testing.T) {
	t.Parallel()

	t.Run("closed registration allows only one first admin under concurrency", func(t *testing.T) {
		f := newTestMirrorForge(t)
		f.Cfg.AllowFirstAdmin = true
		f.Cfg.AllowRegistration = false
		ctx := context.Background()

		const workers = 8
		keys := make([]gossh.PublicKey, workers)
		for i := range keys {
			keys[i] = genPubKey(t)
		}
		var wg sync.WaitGroup
		results := make(chan *store.User, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				u, err := f.Register(ctx, fmt.Sprintf("user%d", i), keys[i])
				if err == nil {
					results <- u
				}
			}(i)
		}
		wg.Wait()
		close(results)

		var created []*store.User
		for u := range results {
			created = append(created, u)
		}
		if len(created) != 1 || !created[0].IsAdmin {
			t.Fatalf("expected exactly 1 admin user, got %d (%+v)", len(created), created)
		}
	})

	t.Run("open registration grants admin to exactly one first user under concurrency", func(t *testing.T) {
		f := newTestMirrorForge(t)
		f.Cfg.AllowFirstAdmin = true
		f.Cfg.AllowRegistration = true
		ctx := context.Background()

		const workers = 8
		keys := make([]gossh.PublicKey, workers)
		for i := range keys {
			keys[i] = genPubKey(t)
		}
		var wg sync.WaitGroup
		results := make(chan *store.User, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				u, err := f.Register(ctx, fmt.Sprintf("user%d", i), keys[i])
				if err == nil {
					results <- u
				}
			}(i)
		}
		wg.Wait()
		close(results)

		admins, total := 0, 0
		for u := range results {
			total++
			if u.IsAdmin {
				admins++
			}
		}
		if total != workers || admins != 1 {
			t.Fatalf("got total=%d admins=%d, want total=%d admins=1", total, admins, workers)
		}
	})
}

func TestDeleteUserWithIssuesCommentsReleasesAndMergedPR(t *testing.T) {
	t.Parallel()

	f := newTestMirrorForge(t)
	ctx := context.Background()

	alice, err := f.Store.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}

	aliceRepo, err := f.CreateRepo(ctx, alice, "alice", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	bobRepo, err := f.CreateRepo(ctx, bob, "bob", "personal", "", false)
	if err != nil {
		t.Fatal(err)
	}
	bobRepoPath := f.RepoPath(bobRepo)
	if err := f.Store.SetCollaborator(ctx, aliceRepo.ID, bob.ID, "write"); err != nil {
		t.Fatal(err)
	}

	// Bob authors an issue, a comment, a release, and merges a PR on alice/app.
	iss, err := f.CreateIssue(ctx, bob, aliceRepo, "bug report", "details")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Comment(ctx, bob, aliceRepo, iss, &store.Comment{Body: "more info"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.CreateRelease(ctx, aliceRepo.ID, bob.ID, "v1.0", "Release 1.0", "notes"); err != nil {
		t.Fatal(err)
	}
	pr, err := f.Store.CreatePullRequest(ctx, aliceRepo.ID, alice.ID, "my pr", "", store.PullRequest{
		HeadRepoID: aliceRepo.ID, HeadBranch: "feat", BaseBranch: "main", HeadSHA: "deadbeef",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.MarkMerged(ctx, pr.ID, bob.ID, "cafebabe"); err != nil {
		t.Fatal(err)
	}

	// Non-admin and self-delete are rejected.
	if err := f.DeleteUser(ctx, bob, alice); err != ErrForbidden {
		t.Errorf("non-admin DeleteUser = %v, want ErrForbidden", err)
	}
	if err := f.DeleteUser(ctx, alice, alice); err == nil {
		t.Error("admin deleted themselves")
	}

	// Deleting bob succeeds cleanly despite all FK references in alice/app.
	if err := f.DeleteUser(ctx, alice, bob); err != nil {
		t.Fatalf("DeleteUser(bob) failed: %v", err)
	}
	if _, err := f.Store.UserByID(ctx, bob.ID); err != store.ErrNotFound {
		t.Errorf("bob still exists: %v", err)
	}
	if _, err := os.Stat(bobRepoPath); !os.IsNotExist(err) {
		t.Errorf("bob's repo directory still exists on disk: %v", err)
	}

	// Alice's issue, comment, release, and merged PR remain intact and readable.
	gotIss, err := f.Store.IssueByNumber(ctx, aliceRepo.ID, iss.Number)
	if err != nil || gotIss.Author != "deleted" || gotIss.AuthorID != 0 {
		t.Errorf("issue after delete = %+v, %v", gotIss, err)
	}
	cs, err := f.Store.Comments(ctx, iss.ID)
	if err != nil || len(cs) != 1 || cs[0].Author != "deleted" || cs[0].AuthorID != 0 {
		t.Errorf("comments after delete = %+v, %v", cs, err)
	}
	rels, err := f.Store.Releases(ctx, aliceRepo.ID)
	if err != nil || len(rels) != 1 || rels[0].Author != "deleted" {
		t.Errorf("releases after delete = %+v, %v", rels, err)
	}
	gotPR, err := f.Store.IssueByNumber(ctx, aliceRepo.ID, pr.Number)
	if err != nil || gotPR.PR == nil || gotPR.PR.MergedBy != "" {
		t.Errorf("merged PR after delete = %+v, %v", gotPR, err)
	}
}

func TestRenameRepoRollbackAndCaseOnly(t *testing.T) {
	t.Parallel()

	f := newTestMirrorForge(t)
	ctx := context.Background()

	alice, err := f.Store.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, alice, "alice", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// Case-only rename keeps the same lowercase directory and updates DB name.
	if err := f.RenameRepo(ctx, alice, r, "App"); err != nil {
		t.Fatalf("case-only RenameRepo failed: %v", err)
	}
	if r.Name != "App" {
		t.Errorf("r.Name = %q, want App", r.Name)
	}

	// If os.Rename fails (e.g. source dir missing), DB rename must roll back cleanly.
	oldPath := f.RepoPath(r)
	backup := oldPath + ".bak"
	if err := os.Rename(oldPath, backup); err != nil {
		t.Fatal(err)
	}
	if err := f.RenameRepo(ctx, alice, r, "renamed"); err == nil {
		t.Fatal("expected RenameRepo to fail when source dir is missing")
	}
	if r.Name != "App" {
		t.Errorf("r.Name mutated on failed rename: %q", r.Name)
	}
	got, err := f.Store.RepoByID(ctx, r.ID)
	if err != nil || got.Name != "App" {
		t.Errorf("DB name not rolled back after os.Rename failure: %+v, %v", got, err)
	}

	// Restore dir and verify normal rename succeeds.
	if err := os.Rename(backup, oldPath); err != nil {
		t.Fatal(err)
	}
	if err := f.RenameRepo(ctx, alice, r, "renamed"); err != nil {
		t.Fatalf("RenameRepo failed: %v", err)
	}
	if _, err := os.Stat(f.RepoPath(r)); err != nil {
		t.Errorf("renamed repo dir missing: %v", err)
	}
}

func TestBootstrapRequiresConsentAndRollsBack(t *testing.T) {
	t.Parallel()

	f := newTestMirrorForge(t)
	ctx := t.Context()
	pk := genPubKey(t)
	for _, open := range []bool{false, true} {
		f.Cfg.AllowRegistration = open
		if _, err := f.Register(ctx, "alice", pk); err == nil {
			t.Fatal("unprovisioned server allowed admin signup")
		}
	}
	key := string(gossh.MarshalAuthorizedKey(pk))
	for _, bad := range []string{"bad", key} {
		f.Cfg.InitialAdminKeys = []string{key, bad}
		if err := f.bootstrap(ctx); err == nil {
			t.Fatal("accepted invalid or duplicate key")
		}
		if n, err := f.Store.CountUsers(ctx); err != nil || n != 0 {
			t.Fatalf("partial admin: %d %v", n, err)
		}
	}
	f.Cfg.InitialAdminKeys = []string{key, string(gossh.MarshalAuthorizedKey(genPubKey(t)))}
	if err := f.bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	u, err := f.UserForKey(ctx, pk)
	if err != nil || !u.IsAdmin {
		t.Fatalf("missing admin: %v", err)
	}
	keys, err := f.Store.SSHKeys(ctx, u.ID)
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys: %v %v", keys, err)
	}
	done := make(chan error, 2)
	go func() { done <- f.DeleteKey(ctx, u, keys[0].ID) }()
	go func() { done <- f.SetKeyAccess(ctx, u, keys[1].ID, store.KeyAccessGit) }()
	a, b := <-done, <-done
	if (a == nil) == (b == nil) {
		t.Fatalf("want exactly one change: %v, %v", a, b)
	}
	keys, err = f.Store.SSHKeys(ctx, u.ID)
	if err != nil || len(keys) == 0 || !keys[0].AllowsTUI() {
		t.Fatalf("lost login key: %v %v", keys, err)
	}
}

func TestRefuseOrphanedRepositoryPaths(t *testing.T) {
	t.Parallel()

	f, u, r := pushForge(t)
	ctx := t.Context()
	orphan := &store.Repo{Owner: u.Name, Name: "old"}
	for _, path := range []string{f.RepoPath(orphan), f.WikiPath(orphan)} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := f.CreateRepo(ctx, u, "", "old", "", false); err == nil {
			t.Fatal("reused old directory", path)
		}
		if err := f.RenameRepo(ctx, u, r, "old"); err == nil {
			t.Fatal("renamed over old directory", path)
		}
		if _, err := f.Store.RepoByName(ctx, u.Name, "old"); err != store.ErrNotFound {
			t.Fatalf("unexpected row: %v", err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}
