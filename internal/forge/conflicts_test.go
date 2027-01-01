package forge

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// conflictEnv has a repository with main, and a pull request from a branch.
type conflictEnv struct {
	t     *testing.T
	f     *Forge
	admin *store.User
	r     *store.Repo
}

func newConflictEnv(t *testing.T, base map[string][]byte) *conflictEnv {
	t.Helper()
	e := &conflictEnv{t: t, f: newEnvTestForge(t)}
	ctx := context.Background()
	e.admin, _ = e.f.Store.UserByName(ctx, "admin")
	var err error
	if e.r, err = e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false); err != nil {
		t.Fatal(err)
	}
	e.write(e.r, "main", base)
	return e
}

func (e *conflictEnv) tip(r *store.Repo, branch string) string {
	sha, _ := e.f.Git(r).ResolveRef(context.Background(), "refs/heads/"+branch)
	return sha
}

// write commits to a branch as a push does.
func (e *conflictEnv) write(r *store.Repo, branch string, files map[string][]byte) string {
	e.t.Helper()
	ctx, g := context.Background(), e.f.Git(r)
	old := e.tip(r, branch)
	tree, err := g.BuildFilesTree(ctx, old, files, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	var parents []string
	if old != "" {
		parents = []string{old}
	}
	sha, err := g.CommitTree(ctx, tree, parents, "change", gitx.Signature{Name: "a", Email: "a@x"})
	if err != nil {
		e.t.Fatal(err)
	}
	if old == "" {
		old = gitx.ZeroSHA
	}
	if err := e.f.commitTo(ctx, e.admin, r, g, branch, old, sha); err != nil {
		e.t.Fatal(err)
	}
	return sha
}

func (e *conflictEnv) branch(r *store.Repo, name string) {
	e.t.Helper()
	if err := e.f.Git(r).UpdateRef(context.Background(), "refs/heads/"+name, e.tip(r, "main"), gitx.ZeroSHA); err != nil {
		e.t.Fatal(err)
	}
}

func (e *conflictEnv) file(r *store.Repo, rev, path string) string {
	b, _, err := e.f.Git(r).Blob(context.Background(), rev, path, 1<<20)
	if err != nil {
		return "(none)"
	}
	return string(b)
}

const conflictLines = "1\n2\n3\n4\n5\n6\n7\n8\n9\n"

func TestResolveConflicts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	e := newConflictEnv(t, map[string][]byte{"a.txt": []byte(conflictLines), "win.txt": []byte("a\r\nb\r\nc\r\n"), "gone.txt": []byte("x\n"),
		"kept.txt": []byte("x\n"), "pic.bin": {0, 1}, "clean.txt": []byte(conflictLines)})
	f, r := e.f, e.r
	e.branch(r, "feat")
	edit := func(pairs ...string) []byte { return []byte(strings.NewReplacer(pairs...).Replace(conflictLines)) }
	head := e.write(r, "feat", map[string][]byte{"a.txt": edit("2", "two", "8", "eight"), "win.txt": []byte("a\r\nhead\r\nc\r\n"), "gone.txt": nil,
		"kept.txt": []byte("head\n"), "pic.bin": {0, 2}, "clean.txt": edit("1", "one"), "new.txt": []byte("new\n")})
	pr, err := f.OpenPR(ctx, e.admin, r, "main", r, "feat", "x", "")
	if err != nil {
		t.Fatal(err)
	}
	base := e.write(r, "main", map[string][]byte{"a.txt": edit("2", "zwei", "8", "acht"), "win.txt": []byte("a\r\nbase\r\nc\r\n"), "gone.txt": []byte("base\n"),
		"kept.txt": nil, "pic.bin": {0, 3}, "clean.txt": edit("9", "nine")})

	cs, err := f.PRConflicts(ctx, e.admin, r, pr, "")
	if err != nil {
		t.Fatal(err)
	}
	if cs.HeadSHA != head || cs.BaseSHA != base || cs.Blocked != "" || len(cs.Files) != 5 {
		t.Fatalf("conflicts: %+v", cs)
	}
	texts := map[string]int{}
	for n := range cs.Files {
		c := &cs.Files[n]
		texts[c.Path] = c.Conflicts()
		if (c.Parts == nil) != (c.Note != "") {
			t.Errorf("%s: %d parts, note %q", c.Path, len(c.Parts), c.Note)
		}
	}
	if want := map[string]int{"a.txt": 2, "win.txt": 1, "gone.txt": 0, "kept.txt": 0, "pic.bin": 0}; !maps.Equal(texts, want) {
		t.Errorf("conflicts: %v, want %v", texts, want)
	}

	good := func() Resolution {
		return Resolution{HeadSHA: head, BaseSHA: base, Files: []FileResolution{
			{Path: "a.txt", Hunks: []HunkResolution{{Use: UseHeadBase}, {Use: UseText, Text: "VIII"}}},
			{Path: "win.txt", Hunks: []HunkResolution{{Use: UseBaseHead}}},
			{Path: "gone.txt", Use: UseHead}, {Path: "kept.txt", Use: UseHead}, {Path: "pic.bin", Use: UseBase},
		}}
	}
	refuse := func(what, want string, change func(*Resolution)) {
		t.Helper()
		x := good()
		change(&x)
		if _, err := f.ResolveConflicts(ctx, e.admin, r, pr, x); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	refuse("a file is missing", "pic.bin", func(x *Resolution) { x.Files = x.Files[:4] })
	refuse("a conflict is missing", "a.txt, conflict 2", func(x *Resolution) { x.Files[0].Hunks = x.Files[0].Hunks[:1] })
	refuse("too many conflicts", "only 2", func(x *Resolution) { x.Files[0].Hunks = append(x.Files[0].Hunks, HunkResolution{Use: UseHead}) })
	refuse("unknown decision", "unknown", func(x *Resolution) { x.Files[0].Hunks[0].Use = "mine" })
	refuse("unknown decision for a file", "unknown", func(x *Resolution) { x.Files[0].Use = "mine" })
	refuse("another file", "has no conflict", func(x *Resolution) {
		x.Files = append(x.Files, FileResolution{Path: "clean.txt", Use: UseText, Text: "sneaky"})
	})
	refuse("twice", "twice", func(x *Resolution) { x.Files = append(x.Files, x.Files[0]) })
	refuse("text for a binary file", "choose", func(x *Resolution) { x.Files[4] = FileResolution{Path: "pic.bin", Use: UseText, Text: "x"} })
	refuse("markers left", "<<<<<<<", func(x *Resolution) {
		x.Files[0] = FileResolution{Path: "a.txt", Use: UseText, Text: cs.Files[0].Marked("feat", "main")}
	})
	refuse("no commits", "which commits", func(x *Resolution) { x.BaseSHA = "main" })
	refuse("another base", "rewritten", func(x *Resolution) { x.BaseSHA = head })
	refuse("another head", ErrHeadMoved.Error(), func(x *Resolution) { x.HeadSHA = base })
	if e.tip(r, "feat") != head {
		t.Fatal("a refused resolution moved the branch")
	}

	// who may: with write access, and a token for code
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	if _, err := f.ResolveConflicts(ctx, bob, r, pr, good()); !errors.Is(err, ErrForbidden) {
		t.Errorf("without write access: %v", err)
	}
	if cs, err := f.PRConflicts(ctx, bob, r, pr, ""); err != nil || !strings.Contains(cs.Blocked, "write access") || f.MayResolve(ctx, bob, pr) {
		t.Errorf("without write access: %+v, %v", cs, err)
	}
	if _, err := f.PRConflicts(ctx, nil, r, pr, ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("signed out: %v", err)
	}
	token := *e.admin
	token.Grant = &store.Grant{Scopes: map[string]store.Access{store.ScopeIssues: store.AccessWrite, store.ScopeCode: store.AccessRead}}
	if _, err := f.ResolveConflicts(ctx, &token, r, pr, good()); !errors.Is(err, ErrForbidden) {
		t.Errorf("token that can't write code: %v", err)
	}

	// the rules of the branch
	rule := protect.Rule{Pattern: "feat", Push: protect.PushNone}
	if err := f.Store.SaveProtection(ctx, r.ID, rule); err != nil {
		t.Fatal(err)
	}
	refuse("protected branch", "protected", func(*Resolution) {})
	if cs, err := f.PRConflicts(ctx, e.admin, r, pr, ""); err != nil || !strings.Contains(cs.Blocked, "protected") {
		t.Errorf("protected branch: %+v, %v", cs, err)
	}
	if err := f.Store.DeleteProtection(ctx, r.ID, "feat"); err != nil {
		t.Fatal(err)
	}

	// main moves on meanwhile: what was decided stays right
	e.write(r, "main", map[string][]byte{"later.txt": []byte("later\n")})
	sha, err := f.ResolveConflicts(ctx, e.admin, r, pr, good())
	if err != nil {
		t.Fatal(err)
	}
	c, err := f.Git(r).Commit(ctx, "refs/heads/feat")
	if err != nil || c.SHA != sha || !slices.Equal(c.Parents, []string{head, base}) || c.Subject != "Merge branch 'main' into feat" {
		t.Errorf("commit: %+v, %v", c, err)
	}
	for path, want := range map[string]string{
		"a.txt": "1\ntwo\nzwei\n3\n4\n5\n6\n7\nVIII\n9\n", "win.txt": "a\r\nbase\r\nhead\r\nc\r\n", "gone.txt": "(none)", "kept.txt": "head\n",
		"pic.bin": "\x00\x03", "clean.txt": "one\n2\n3\n4\n5\n6\n7\n8\nnine\n", "new.txt": "new\n", "later.txt": "(none)",
	} {
		if got := e.file(r, sha, path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	pr, _ = f.Store.IssueByID(ctx, pr.ID)
	st, err := f.PRStatus(ctx, r, pr)
	if err != nil || st.HeadSHA != sha || !st.Mergeable || st.Pusher != "admin" {
		t.Errorf("afterwards: head %s, mergeable %v, pusher %q, %v", st.HeadSHA, st.Mergeable, st.Pusher, err)
	}
	if _, err := f.ResolveConflicts(ctx, e.admin, r, pr, Resolution{HeadSHA: sha, BaseSHA: e.tip(r, "main")}); err == nil || !strings.Contains(err.Error(), "no conflicts") {
		t.Errorf("without conflicts: %v", err)
	}
	if _, err := f.MergePR(ctx, e.admin, r, pr, "merge"); err != nil {
		t.Errorf("merge: %v", err)
	}
	if _, err := f.PRConflicts(ctx, e.admin, r, pr, ""); err != nil {
		if pr, _ = f.Store.IssueByID(ctx, pr.ID); pr.State != "merged" {
			t.Errorf("state %s", pr.State)
		}
	}
}

// TestResolveForkConflicts: the branch is in a fork, which doesn't have the
// commits of the base branch yet.
func TestResolveForkConflicts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	e := newConflictEnv(t, map[string][]byte{"a.txt": []byte("x\n")})
	f, r := e.f, e.r
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	fork, err := f.Fork(ctx, bob, r, "bob")
	if err != nil {
		t.Fatal(err)
	}
	head := e.write(fork, "main", map[string][]byte{"a.txt": []byte("bob\n")})
	pr, err := f.OpenPR(ctx, bob, r, "main", fork, "main", "x", "")
	if err != nil {
		t.Fatal(err)
	}
	base := e.write(r, "main", map[string][]byte{"a.txt": []byte("admin\n")})
	cs, err := f.PRConflicts(ctx, bob, r, pr, "")
	if err != nil || cs.Blocked != "" || cs.HeadName != "bob/app:main" || cs.BaseName != "admin/app:main" {
		t.Fatalf("conflicts: %+v, %v", cs, err)
	}
	res := Resolution{HeadSHA: head, BaseSHA: base, Files: []FileResolution{{Path: "a.txt", Hunks: []HunkResolution{{Use: UseBaseHead}}}}}
	eve, _ := f.Store.CreateUser(ctx, "eve", false, false)
	if err := f.SetCollaborator(ctx, e.admin, r, "eve", "write"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ResolveConflicts(ctx, eve, r, pr, res); !errors.Is(err, ErrForbidden) {
		t.Errorf("write access to the base only: %v", err)
	}
	sha, err := f.ResolveConflicts(ctx, bob, r, pr, res)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.file(fork, "refs/heads/main", "a.txt"); got != "admin\nbob\n" || e.tip(fork, "main") != sha {
		t.Errorf("fork: %q", got)
	}
	if e.tip(r, "main") != base {
		t.Error("the base branch moved")
	}
	pr, _ = f.Store.IssueByID(ctx, pr.ID)
	if st, err := f.PRStatus(ctx, r, pr); err != nil || st.HeadSHA != sha || !st.Mergeable {
		t.Errorf("afterwards: %+v, %v", st, err)
	}
}

// TestUnresolvableConflicts: what can't be decided file by file is refused,
// not guessed; and the mode of a file survives.
func TestUnresolvableConflicts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	body := []byte(strings.Repeat("some line\n", 30))
	e := newConflictEnv(t, map[string][]byte{"old.txt": body, "run.sh": []byte("x\n")})
	f, r := e.f, e.r
	e.branch(r, "renames")
	e.write(r, "renames", map[string][]byte{"old.txt": nil, "one.txt": body})
	pr, err := f.OpenPR(ctx, e.admin, r, "main", r, "renames", "x", "")
	if err != nil {
		t.Fatal(err)
	}
	e.branch(r, "exec")
	g := f.Git(r)
	blob, err := g.WriteBlob(ctx, []byte("head\n"))
	if err != nil {
		t.Fatal(err)
	}
	old := e.tip(r, "exec")
	tree, _ := g.TreeOf(ctx, old)
	if tree, err = g.ChangeTree(ctx, tree, []gitx.PathVersion{{Path: "run.sh", Version: gitx.Version{Mode: "100755", SHA: blob}}}); err != nil {
		t.Fatal(err)
	}
	sha, err := g.CommitTree(ctx, tree, []string{old}, "x", gitx.Signature{Name: "a", Email: "a@x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.commitTo(ctx, e.admin, r, g, "exec", old, sha); err != nil {
		t.Fatal(err)
	}
	pr2, err := f.OpenPR(ctx, e.admin, r, "main", r, "exec", "x", "")
	if err != nil {
		t.Fatal(err)
	}
	e.write(r, "main", map[string][]byte{"old.txt": nil, "two.txt": body, "run.sh": []byte("base\n")})

	cs, err := f.PRConflicts(ctx, e.admin, r, pr, "")
	if err != nil || !strings.Contains(cs.Blocked, "renamed") {
		t.Fatalf("renamed twice: %+v, %v", cs, err)
	}
	x := Resolution{HeadSHA: cs.HeadSHA, BaseSHA: cs.BaseSHA}
	for _, c := range cs.Files {
		x.Files = append(x.Files, FileResolution{Path: c.Path, Use: UseHead})
	}
	if _, err := f.ResolveConflicts(ctx, e.admin, r, pr, x); err == nil || !strings.Contains(err.Error(), "renamed") {
		t.Errorf("renamed twice: %v", err)
	}

	cs, err = f.PRConflicts(ctx, e.admin, r, pr2, "")
	if err != nil || len(cs.Files) != 1 {
		t.Fatalf("conflicts: %+v, %v", cs, err)
	}
	if sha, err = f.ResolveConflicts(ctx, e.admin, r, pr2, Resolution{HeadSHA: cs.HeadSHA, BaseSHA: cs.BaseSHA,
		Files: []FileResolution{{Path: "run.sh", Use: UseText, Text: "both\n"}}}); err != nil {
		t.Fatal(err)
	}
	es, err := g.Tree(ctx, sha, "")
	if err != nil || !slices.ContainsFunc(es, func(x gitx.TreeEntry) bool { return x.Name == "run.sh" && x.Mode == "100755" }) {
		t.Errorf("run.sh isn't executable any more: %+v, %v", es, err)
	}
}
