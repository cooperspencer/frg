package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/refs"
	"github.com/cooperspencer/frg/internal/store"
)

// TestShortReferences: references link to what exists and can be read.
func TestShortReferences(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	must(err)
	secret, err := f.CreateRepo(ctx, e.admin, "admin", "secret", "", true)
	must(err)
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	must(err)
	_, err = f.CreateIssue(ctx, e.admin, secret, "hidden plan", "")
	must(err)
	hiddenDir := e.push(t, "admin/secret", map[string]string{"a": "secret"})
	hidden := git(t, hiddenDir, "rev-parse", "HEAD")

	dir := e.push(t, "admin/app", map[string]string{".frg.yml": prPipeline})
	first := git(t, dir, "rev-parse", "HEAD")
	waitFor(t, "a pipeline", func() bool {
		_, err := f.Store.RunByNumber(ctx, r.ID, 1)
		return err == nil
	})
	// a branch that is called like a commit isn't one
	git(t, dir, "push", "-q", "origin", "HEAD:refs/heads/abcdef1")
	must(os.WriteFile(filepath.Join(dir, "b"), []byte("b"), 0o644))
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "second", "-m", "Follows "+first[:10]+" & <b>#1</b>, not #99")
	git(t, dir, "push", "-q", "origin", "HEAD")
	second := git(t, dir, "rev-parse", "HEAD")

	body := strings.Join([]string{"#1", "#99", "run #1", "run #99", first[:7], "0000000", "abcdef1", "admin/secret#1", "admin/secret@" + hidden[:8], "admin/nothing#1"}, ", ")
	i, err := f.CreateIssue(ctx, bob, r, "first", body)
	must(err)
	must(f.Comment(ctx, bob, r, i, &store.Comment{Body: "see **run #1**"}))

	public := []string{`<a href="/admin/app/issues/1" title="first">#1</a>`, `<a href="/admin/app/runs/1">run #1</a>`, `<a href="/admin/app/commit/` + first + `">` + first[:7] + `</a>`,
		`<strong><a href="/admin/app/runs/1">run #1</a></strong>`}
	private := []string{`<a href="/admin/secret/issues/1" title="hidden plan">admin/secret#1</a>`, `<a href="/admin/secret/commit/` + hidden + `">`}
	never := []string{"issues/99", "runs/99", "commit/0000000", ">abcdef1</a>", `href="/admin/nothing`}
	for _, c := range []struct {
		user      *store.User
		has, hasn []string
	}{
		{e.admin, append(private, public...), never},
		{bob, public, append([]string{"hidden plan", `href="/admin/secret`, hidden}, never...)},
	} {
		b := e.signIn(t, c.user)
		page := b.ok("the issue", 200, "")(b.get("/admin/app/issues/1"))
		for _, s := range c.has {
			if !strings.Contains(page, s) {
				t.Errorf("%s: no %s", c.user.Name, s)
			}
		}
		for _, s := range c.hasn {
			if strings.Contains(page, s) {
				t.Errorf("%s: has %s", c.user.Name, s)
			}
		}
	}

	b := e.signIn(t, bob)
	page := b.ok("the commit", 200, "")(b.get("/admin/app/commit/" + second))
	want := `<a href="/admin/app/commit/` + first + `">` + first[:10] + `</a> &amp; &lt;b&gt;<a href="/admin/app/issues/1" title="first">#1</a>&lt;/b&gt;, not #99`
	if !strings.Contains(page, want) {
		t.Errorf("the commit's page doesn't have %s", want)
	}

	// URLs of the web UI become as short, for those who can read what they lead to
	at := e.srv.URL
	_, err = f.CreateIssue(ctx, bob, r, "urls", strings.Join([]string{at + "/admin/app", at + "/admin/app/issues/1", at + "/admin/app/runs/1", at + "/admin/app/commit/" + first,
		at + "/admin/secret", at + "/admin/secret/issues/1", at + "/admin/nothing", "[text](" + at + "/admin/app)"}, "\n"))
	must(err)
	all := []string{`<a href="/admin/app">admin/app</a>`, `<a href="/admin/app/issues/1" title="first">#1</a>`, `<a href="/admin/app/runs/1">run #1</a>`,
		`<a href="/admin/app/commit/` + first + `">` + first[:8] + `</a>`, at + "/admin/nothing<br", `<a href="` + at + `/admin/app" rel="nofollow">text</a>`}
	for u, want := range map[*store.User][]string{
		e.admin: append([]string{`<a href="/admin/secret">admin/secret</a>`, `<a href="/admin/secret/issues/1" title="hidden plan">admin/secret#1</a>`}, all...),
		bob:     append([]string{at + "/admin/secret<br", at + "/admin/secret/issues/1<br"}, all...),
	} {
		b := e.signIn(t, u)
		page := b.ok("the URLs", 200, "")(b.get("/admin/app/issues/2"))
		for _, s := range want {
			if !strings.Contains(page, s) {
				t.Errorf("%s: no %s", u.Name, s)
			}
		}
		if u == bob && (strings.Contains(page, "hidden plan") || strings.Contains(page, `href="/admin/secret`)) {
			t.Error("bob sees what is in a private repository")
		}
	}

	// what one text can make the server look up is bounded
	var many []refs.Ref
	for n := int64(1); n <= 1000; n++ {
		many = append(many, refs.Ref{Number: 1001 - n})
	}
	if found, err := f.ResolveRefs(ctx, bob, r, many); err != nil || len(found) != 0 {
		t.Errorf("%v, %v", found, err)
	}
}
