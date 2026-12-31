package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
)

// TestCommitAccounts: commits show the author's account, not just the name
// that git has for them.
func TestCommitAccounts(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	f.Store.CreateUser(ctx, "eve", false, false)
	r, _ := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	dir := e.push(t, "admin/app", map[string]string{"a": "b"})
	git(t, dir, "commit", "-q", "--author=Robert Builder <Bob@Example.com>", "--allow-empty", "-m", "by bob")
	ent, armored := genGPGKey(t, "Robert Builder", "bob@example.com")
	writeGPGSignedCommit(t, dir, "s", "s", "signed", "bob@example.com", ent)
	git(t, dir, "push", "-q", "origin", "HEAD:main")

	log := func() (signed, plain gitx.Commit) {
		t.Helper()
		cs, err := f.Git(r).Log(ctx, "refs/heads/main", 0, 2, "")
		if err != nil || len(cs) != 2 {
			t.Fatalf("log: %v", err)
		}
		f.VerifyCommits(ctx, cs)
		for i := range cs { // both ways to ask agree
			c := cs[i]
			c.Account = ""
			if f.VerifyCommit(ctx, &c); c.Account != cs[i].Account {
				t.Errorf("%s: %q and %q", c.Subject, c.Account, cs[i].Account)
			}
		}
		return cs[0], cs[1]
	}
	want := func(what, signed, plain string) {
		t.Helper()
		if s, p := log(); s.Account != signed || p.Account != plain {
			t.Errorf("%s: signed by %q, plain by %q; want %q and %q", what, s.Account, p.Account, signed, plain)
		}
	}
	setMail := func(who string, mail string) {
		t.Helper()
		u, _ := f.Store.UserByName(ctx, who)
		u.Email = mail
		if err := f.Store.SetProfile(ctx, u.ID, u.FullName, u.Email); err != nil {
			t.Fatal(err)
		}
	}
	want("nobody has the address", "", "")
	if _, p := log(); p.Who() != "Robert Builder" {
		t.Errorf("unknown author: %q", p.Who())
	}
	setMail("bob", "bob@example.com")
	want("bob has it", "bob", "bob")

	out := e.browser(t)
	_, plain := log()
	page := out.ok("commit", 200, "")(out.get("/admin/app/commit/" + plain.SHA))
	has(t, "commit", page, `<a href="/bob"><b>bob</b></a> (Robert Builder)`)
	page = out.ok("commits", 200, "")(out.get("/admin/app/commits"))
	has(t, "commits", page, `<span title="Robert Builder">bob</span>`)
	hasNot(t, "commits", page, "bob@example.com", "Bob@Example.com") // addresses aren't for the web page
	var list []struct{ Author, Email, Account string }
	if code := e.api("GET", "/api/v1/repos/admin/app/commits?limit=2", nil, &list); code != 200 || len(list) != 2 || list[1].Account != "bob" || list[1].Author != "Robert Builder" {
		t.Errorf("api: %d %+v", code, list)
	}

	// someone else claims the address: only the signature can tell
	setMail("eve", "bob@example.com")
	want("two claim it", "", "")
	if _, err := f.AddGPGKey(ctx, bob, bob, armored); err != nil {
		t.Fatal(err)
	}
	want("two claim it, bob's key", "bob", "")
	setMail("bob", "")
	// Once bob clears their account email, bob's GPG key no longer verifies
	// bob@example.com (preventing self-asserted GPG UID email spoofing), so
	// both commits fall back to eve while eve uniquely claims that address.
	want("only eve has the profile email", "eve", "eve")
	setMail("eve", "")

	// commits made here, by someone without an address
	if _, err := f.SaveWikiPage(ctx, e.admin, r, forge.WikiEdit{Name: "Home", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	pages, _ := f.WikiPages(ctx, e.admin, r)
	hist, _ := f.WikiHistory(ctx, e.admin, r, "Home")
	if len(pages) != 1 || pages[0].Author != "admin" || len(hist) != 1 || hist[0].Account != "admin" {
		t.Errorf("wiki: %+v %+v", pages, hist)
	}
	host := strings.Split(f.Cfg.SSH.PublicAddr, ":")[0]
	for mail, acc := range map[string]string{"eve@" + host: "eve", "nobody@" + host: "", "eve@elsewhere.example": "", "@" + host: "", "": ""} {
		cs := []gitx.Commit{{AuthorEmail: mail}}
		if f.VerifyCommits(ctx, cs); cs[0].Account != acc {
			t.Errorf("%q: %q, want %q", mail, cs[0].Account, acc)
		}
	}
	setMail("eve", "eve@elsewhere.example")
	cs := []gitx.Commit{{AuthorEmail: "eve@" + host}}
	if f.VerifyCommits(ctx, cs); cs[0].Account != "" {
		t.Errorf("a made-up address of someone with a real one: %q", cs[0].Account)
	}
}
