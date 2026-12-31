package e2e

import (
	"context"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var suggestLink = regexp.MustCompile(`<a class="btn good" href="([^"]+)">Open a pull request</a>`)

// TestWebSuggestsPullRequests: whoever pushed a branch is asked whether they
// want to open a pull request for it, and nobody else is.
func TestWebSuggestsPullRequests(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, bob.ID, "write"); err != nil {
		t.Fatal(err)
	}
	b, other := e.signIn(t, e.admin), e.signIn(t, bob)
	links := func(b *browser, path string) (out []string) {
		t.Helper()
		for _, m := range suggestLink.FindAllStringSubmatch(b.ok(path, 200, "")(b.get(path)), -1) {
			out = append(out, html.UnescapeString(m[1]))
		}
		return out
	}
	none := func(when string, b *browser) {
		t.Helper()
		for _, p := range []string{"/admin/app", "/admin/app/pulls"} {
			if ls := links(b, p); len(ls) != 0 {
				t.Errorf("%s: %s suggests %v", when, p, ls)
			}
		}
	}
	// one returns the only link, which has to be on both pages
	one := func(when string) string {
		t.Helper()
		a, c := links(b, "/admin/app"), links(b, "/admin/app/pulls")
		if len(a) != 1 || len(c) != 1 || a[0] != c[0] {
			t.Fatalf("%s: suggests %v and %v, want the same one", when, a, c)
		}
		return a[0]
	}

	dir := e.push(t, "admin/app", map[string]string{"a.txt": "a"})
	none("a push to the default branch", b)
	git(t, dir, "push", "-q", "origin", "main:same")
	none("a branch without anything new", b)

	commit := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, dir, "commit", "-qam", text)
		git(t, dir, "push", "-q", "origin", "HEAD")
	}
	const branch = "fix/a+b&c"
	git(t, dir, "checkout", "-q", "-b", branch)
	commit("First subject")
	link := one("a new branch")
	has(t, "the form", b.ok("the form", 200, "")(b.get(link)), `value="First subject"`, `<option value="fix/a&#43;b&amp;c" selected>`)
	none("somebody else", other)
	if _, body, _ := e.page("/admin/app"); suggestLink.MatchString(body) {
		t.Error("strangers get suggestions")
	}
	if ls := links(b, "/admin/app/issues"); len(ls) != 0 {
		t.Errorf("issues: %v", ls)
	}

	pr, err := f.OpenPR(ctx, e.admin, r, "main", r, branch, "", "")
	if err != nil {
		t.Fatal(err)
	}
	none("an open pull request", b)
	if err := f.SetIssueState(ctx, e.admin, r, pr, "closed"); err != nil {
		t.Fatal(err)
	}
	none("a closed pull request", b)
	commit("Second subject")
	one("another push after that")
	git(t, dir, "push", "-q", "origin", ":refs/heads/"+branch)
	none("a deleted branch", b)

	// from a fork, into its parent
	fork, err := f.Fork(ctx, bob, r, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.AddRecentPush(ctx, bob.ID, fork.ID, "topic"); err != nil {
		t.Fatal(err)
	}
	git(t, f.RepoPath(fork), "update-ref", "refs/heads/topic", git(t, f.RepoPath(fork), "commit-tree", "-p", "main", "-m", "From a fork", "main^{tree}"))
	ls := links(other, "/bob/app")
	if len(ls) != 1 || ls[0] != "/admin/app/pulls/new?head=bob%2Fapp%3Atopic" {
		t.Fatalf("fork: %v", ls)
	}
	has(t, "from a fork", other.ok("from a fork", 200, "")(other.get(ls[0])), `value="From a fork"`)

	// mirrors only change with what they follow
	fork.Mirror = true
	if ss, err := f.PRSuggestions(ctx, bob, fork); err != nil || len(ss) != 0 {
		t.Errorf("mirror: %v %v", ss, err)
	}
}
