package forge

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

func eventLines(t *testing.T, f *Forge, r *store.Repo) string {
	t.Helper()
	evs, err := f.Store.RepoEvents(context.Background(), r.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := len(evs) - 1; i >= 0; i-- {
		out = append(out, evs[i].Actor+": "+evs[i].Summary)
	}
	return strings.Join(out, "\n")
}

// recoverForge has a repository with the branch main at one, and a commit two.
func recoverForge(t *testing.T) (f *Forge, admin *store.User, r *store.Repo, one, two string) {
	t.Helper()
	f, admin, r = pushForge(t)
	ctx, g, sig := context.Background(), f.Git(r), gitx.Signature{Name: "a", Email: "a@x"}
	var err error
	if one, err = g.WriteFiles(ctx, "main", map[string][]byte{"a": []byte("1")}, "1", sig, ""); err != nil {
		t.Fatal(err)
	}
	if two, err = g.WriteFiles(ctx, "main", map[string][]byte{"a": []byte("2")}, "2", sig, one); err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, "refs/heads/main", one, two); err != nil {
		t.Fatal(err)
	}
	return f, admin, r, one, two
}

// TestRecoverLateGit: git went on for a moment after the server had stopped.
func TestRecoverLateGit(t *testing.T) {
	t.Parallel()

	f, admin, r, one, two := recoverForge(t)
	ctx := context.Background()
	p, err := f.BeginPush(ctx, admin, r, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.pushFile(p.id+".pre"), []byte(one+" "+two+" refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cs, wait := f.recoverPush(ctx, p.id, false); !wait || len(cs) != 0 {
		t.Fatalf("%+v, wait %v", cs, wait)
	}
	if err := f.Git(r).UpdateRef(ctx, "refs/heads/main", two, one); err != nil {
		t.Fatal(err)
	}
	cs, wait := f.recoverPush(ctx, p.id, true)
	if wait || len(cs) != 1 {
		t.Fatalf("%+v, wait %v", cs, wait)
	}
	f.finishChanges(ctx, cs)
	if got := eventLines(t, f, r); strings.Count(got, "admin: admin pushed 1 commit(s) to main") != 1 {
		t.Errorf("events:\n%s", got)
	}
	if files, _ := os.ReadDir(f.Cfg.Path("pushes")); len(files) != 0 {
		t.Errorf("left: %v", files)
	}
}

// TestRecoverFromRefs: without a hook that tells what changed, as for mirrors,
// the refs are compared with what they were.
func TestRecoverFromRefs(t *testing.T) {
	t.Parallel()

	f, _, r, one, two := recoverForge(t)
	ctx := context.Background()
	before, err := f.Git(r).RefMap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.follow(r, pushInfo{Who: "mirror", NoCI: true, Before: before}); err != nil {
		t.Fatal(err)
	}
	// a repository that was empty isn't one whose hooks tell
	if _, err := f.follow(r, pushInfo{Who: "first", Before: map[string]string{"refs/heads/main": two}}); err != nil {
		t.Fatal(err)
	}
	if err := f.Git(r).UpdateRef(ctx, "refs/heads/main", two, one); err != nil {
		t.Fatal(err)
	}
	f.Recover(ctx)()
	got := eventLines(t, f, r)
	if strings.Count(got, "mirror pushed 1 commit(s) to main") != 1 || strings.Contains(got, "first") {
		t.Errorf("events:\n%s", got)
	}
}

// TestRecoverOddities: damaged and stray files, an account that is gone, a
// change that stops the server each time, one of a deleted repository.
func TestRecoverOddities(t *testing.T) {
	t.Parallel()

	f, admin, r, one, two := recoverForge(t)
	ctx := context.Background()
	dev, err := f.Store.CreateUser(ctx, "dev", false, false)
	if err != nil {
		t.Fatal(err)
	}
	gone, err := f.CreateRepo(ctx, admin, "admin", "gone", "", false)
	if err != nil {
		t.Fatal(err)
	}
	lost, err := f.BeginPush(ctx, admin, gone, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.DeleteRepo(ctx, admin, gone); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{lost.id: one + " " + two + " refs/heads/main\n", "half.json": `{"Repo":`, "stray.pre": "x", "stray": "x"} {
		if err := os.WriteFile(f.pushFile(name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Git(r).UpdateRef(ctx, "refs/heads/main", two, one); err != nil {
		t.Fatal(err)
	}
	cs := []store.RefChange{
		{RepoID: r.ID, ActorID: dev.ID, Ref: "refs/heads/main", Old: one, New: two},
		{RepoID: r.ID, ActorID: admin.ID, Ref: "refs/heads/bad", Old: gitx.ZeroSHA, New: two, Moved: true},
		{RepoID: r.ID, ActorID: admin.ID, Ref: "refs/tags/never", Old: gitx.ZeroSHA},
	}
	if err := f.Store.AddRefChanges(ctx, cs); err != nil {
		t.Fatal(err)
	}
	for range maxChangeAttempts {
		if err := f.Store.StartRefChange(ctx, cs[1].ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Store.DeleteUser(ctx, dev.ID); err != nil {
		t.Fatal(err)
	}
	f.Recover(ctx)()
	got := eventLines(t, f, r)
	if !strings.Contains(got, "system: someone pushed 1 commit(s) to main") || strings.Contains(got, "bad") || strings.Contains(got, "never") {
		t.Errorf("events:\n%s", got)
	}
	left, err := f.Store.RefChanges(ctx)
	files, _ := os.ReadDir(f.Cfg.Path("pushes"))
	if err != nil || len(left) != 0 || len(files) != 0 {
		t.Errorf("left: %+v, %v, %v", left, files, err)
	}
}

// TestFailedMoveIsForgotten: nothing follows from a change that git refused.
func TestFailedMoveIsForgotten(t *testing.T) {
	t.Parallel()

	f, admin, r, _, two := recoverForge(t)
	ctx := context.Background()
	before := eventLines(t, f, r)
	_, err := f.moveRef(ctx, admin, r, store.RefChange{Ref: "refs/heads/main", Old: two, New: protect.ZeroSHA}, func(ctx context.Context) error {
		return f.Git(r).UpdateRef(ctx, "refs/heads/main", two, two)
	})
	if err == nil {
		t.Fatal("moved")
	}
	left, err := f.Store.RefChanges(ctx)
	if err != nil || len(left) != 0 || eventLines(t, f, r) != before {
		t.Errorf("left: %+v, %v; events:\n%s", left, err, eventLines(t, f, r))
	}
}
