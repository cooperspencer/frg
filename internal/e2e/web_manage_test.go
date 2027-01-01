package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

// ok fails the test unless a page came back with the wanted status and URL
// ("" = any), and returns the page.
func (b *browser) ok(what string, wantCode int, wantAt string) func(int, string, string) string {
	return func(code int, body, at string) string {
		b.t.Helper()
		at = strings.TrimSuffix(at, "?saved")
		if code != wantCode || wantAt != "" && at != wantAt {
			b.t.Fatalf("%s: %d at %s, want %d at %s\n%s", what, code, at, wantCode, wantAt, regexp.MustCompile(`(?s)<main.*</main>`).FindString(body))
		}
		return body
	}
}

func has(t *testing.T, what, body string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(body, p) {
			t.Errorf("%s: %q is missing", what, p)
		}
	}
}

func hasNot(t *testing.T, what, body string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if strings.Contains(body, p) {
			t.Errorf("%s: %q should not be there", what, p)
		}
	}
}

func pubKey(t *testing.T, name string) string {
	s, _ := newKey(t, t.TempDir(), name)
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(s.PublicKey()))) + " " + name
}

func TestWebRepoSettings(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.Mirror.AllowLoopback = true })
	ctx := context.Background()
	f := e.f
	if _, err := f.Store.CreateUser(ctx, "bob", false, false); err != nil {
		t.Fatal(err)
	}
	b := e.signIn(t, e.admin)
	b.ok("create", 200, "/admin/app")(b.post("/-/new", "owner", "admin", "name", "app", "private", "1", "lfs", "1"))
	repo := func() *store.Repo {
		t.Helper()
		r, err := f.Store.RepoByName(ctx, "admin", "app")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := repo(); !r.LFS || !r.Private {
		t.Errorf("created: %+v", r)
	}
	dir := e.push(t, "admin/app", map[string]string{"a.txt": "a"})
	git(t, dir, "push", "-q", "origin", "main:next")

	const at = "/admin/app/settings"
	b.ok("save", 200, at)(b.post(at, "do", "save", "description", "two\r\nlines", "branch", "next"))
	if r := repo(); r.Description != "two  lines" || r.DefaultBranch != "next" || r.Private || r.LFS {
		t.Errorf("saved: %+v", r)
	}
	b.ok("days", 200, at)(b.post(at, "do", "save", "branch", "next", "keep_logs", " 30 ", "keep_artifacts", ""))
	if r := repo(); r.KeepLogDays != 30 || r.KeepArtifactDays != 0 {
		t.Errorf("days: %+v", r)
	}
	has(t, "days", b.ok("settings", 200, "")(b.get(at)), `name="keep_logs" inputmode="numeric" autocomplete="off" value="30" placeholder="180"`, "No artifacts of at most 10.0 GB")
	has(t, "too many days", b.ok("too many", 422, "")(b.post(at, "do", "save", "branch", "next", "keep_logs", "200")), "keeps logs for 180 days")
	b.ok("no number", 422, "")(b.post(at, "do", "save", "branch", "next", "keep_logs", "x"))
	b.ok("unknown branch", 422, "")(b.post(at, "do", "save", "branch", "nope"))
	b.ok("unknown action", 404, "")(b.post(at, "do", "explode"))
	b.ok("unknown section", 404, "")(b.get(at + "/nope"))

	b.ok("unknown user", 422, "")(b.post(at+"/access", "do", "set", "user", "nobody", "role", "write"))
	b.ok("bad role", 422, "")(b.post(at+"/access", "do", "set", "user", "bob", "role", "king"))
	b.ok("add", 200, at+"/access")(b.post(at+"/access", "do", "set", "user", "bob", "role", "admin"))
	cs, _ := f.Store.Collaborators(ctx, repo().ID)
	if len(cs) != 1 || cs[0].User.Name != "bob" || cs[0].Role != "admin" {
		t.Fatalf("collaborators: %+v", cs)
	}
	b.ok("remove", 200, "")(b.post(at+"/access", "do", "remove", "id", fmt.Sprint(cs[0].User.ID)))
	if cs, _ = f.Store.Collaborators(ctx, repo().ID); len(cs) != 0 {
		t.Errorf("still there: %+v", cs)
	}

	has(t, "default rule", b.ok("rules", 200, "")(b.get(at+"/branches")), "tags v*", "no moving · no delete")
	b.ok("edit the tag rule", 200, "")(b.post(at+"/branches", "do", "set", "tags", "1", "id", "refs/tags/v*", "pattern", "v*", "push", "admin", "delete", "1"))
	if rules, _ := f.Store.Protections(ctx, repo().ID); len(rules) != 1 || rules[0].Pattern != "refs/tags/v*" || rules[0].Push != "admin" || !rules[0].AllowDelete || rules[0].AllowForce {
		t.Errorf("tag rule: %+v", rules)
	}
	b.ok("remove the tag rule", 200, "")(b.post(at+"/branches", "do", "remove", "id", "refs/tags/v*"))
	b.ok("protect", 200, at+"/branches")(b.post(at+"/branches", "do", "set", "pattern", "main", "push", "none", "approvals", "2", "checks", "ci, , lint", "changes", "1"))
	b.ok("bad number", 422, "")(b.post(at+"/branches", "do", "set", "pattern", "main", "approvals", "many"))
	b.ok("rename the rule", 200, "")(b.post(at+"/branches", "do", "set", "id", "main", "pattern", "release/*", "push", "admin", "signed", "1"))
	rules, _ := f.Store.Protections(ctx, repo().ID)
	if len(rules) != 1 || rules[0].Pattern != "release/*" || rules[0].Push != "admin" || !rules[0].RequireSigned || rules[0].BlockOnChanges {
		t.Errorf("rules: %+v", rules)
	}
	b.ok("unprotect", 200, "")(b.post(at+"/branches", "do", "remove", "id", "release/*"))
	if rules, _ = f.Store.Protections(ctx, repo().ID); len(rules) != 0 {
		t.Errorf("rules: %+v", rules)
	}

	b.ok("owner secret", 200, "/-/account/secrets")(b.post("/-/account/secrets", "do", "set", "name", "SHARED", "value", "s3cr3t"))
	body := b.ok("secret", 200, at+"/secrets")(b.post(at+"/secrets", "do", "set", "name", "deploy_token", "value", "hush-hush"))
	has(t, "secrets", body, "DEPLOY_TOKEN", "SHARED")
	hasNot(t, "secrets", body, "hush-hush", "s3cr3t")
	b.ok("reserved name", 422, "")(b.post(at+"/secrets", "do", "set", "name", "CI", "value", "x"))
	b.ok("remove secret", 200, "")(b.post(at+"/secrets", "do", "remove", "id", "DEPLOY_TOKEN"))
	if ss, _ := f.RepoSecrets(ctx, e.admin, repo()); len(ss) != 1 || ss[0].Name != "SHARED" {
		t.Errorf("secrets: %+v", ss)
	}

	b.ok("bad mirror", 422, "")(b.post(at+"/mirrors", "do", "add", "url", "file:///etc"))
	body = b.ok("mirror", 200, at+"/mirrors")(b.post(at+"/mirrors", "do", "add", "url", e.srv.URL+"/admin/copy.git", "username", "admin", "password", "pa55word", "interval", "1h"))
	has(t, "mirrors", body, e.srv.URL+"/admin/copy.git", "every hour")
	hasNot(t, "mirrors", body, "pa55word")
	ms, _ := f.Mirrors(ctx, e.admin, repo())
	if len(ms) != 1 || ms[0].Secret == "" {
		t.Fatalf("mirrors: %+v", ms)
	}
	id := fmt.Sprint(ms[0].ID)
	b.ok("edit mirror", 200, "")(b.post(at+"/mirrors", "do", "save", "id", id, "url", ms[0].URL, "username", "admin", "interval", "0"))
	b.ok("sync", 200, "")(b.post(at+"/mirrors", "do", "sync", "id", id))
	if m, _ := f.Store.MirrorByID(ctx, ms[0].ID); m.Interval != 0 || m.Secret != ms[0].Secret {
		t.Errorf("an empty password must keep the old one: %+v", m)
	}
	has(t, "ssh mirror", b.ok("ssh mirror", 200, "")(b.post(at+"/mirrors", "do", "add", "url", "git@127.0.0.1:x/y.git")), "Deploy key", "ssh-ed25519 ")
	b.ok("remove mirror", 200, "")(b.post(at+"/mirrors", "do", "remove", "id", id))
	if ms, _ = f.Mirrors(ctx, e.admin, repo()); len(ms) != 1 {
		t.Errorf("mirrors: %+v", ms)
	}
	b.ok("bad pull mirror", 422, "")(b.post("/-/new/mirror", "owner", "admin", "url", "nonsense", "interval", "8h"))
	b.ok("pull mirror", 200, "/admin/copy")(b.post("/-/new/mirror", "owner", "admin", "url", e.srv.URL+"/admin/app.git", "name", "copy", "interval", "8h"))
	has(t, "pull mirror", b.ok("its settings", 200, "")(b.get("/admin/copy/settings/mirrors")), "follows", "every 8 hours")
	has(t, "pull mirror", b.ok("its page", 200, "")(b.get("/admin/copy")), "mirror of "+e.srv.URL+"/admin/app.git")

	has(t, "activity", b.ok("activity", 200, "")(b.get("/admin/app/activity")), "set secret DEPLOY_TOKEN")
	b.ok("bad name", 422, "")(b.post(at, "do", "rename", "name", "a b"))
	b.ok("rename", 200, "/admin/tool/settings")(b.post(at, "do", "rename", "name", "tool"))
	b.ok("delete, wrong name", 422, "")(b.post("/admin/tool/settings", "do", "delete", "confirm", "app"))
	b.ok("delete", 200, "/")(b.post("/admin/tool/settings", "do", "delete", "confirm", "tool"))
	if _, err := f.Store.RepoByName(ctx, "admin", "tool"); err == nil {
		t.Error("the repository is still there")
	}
}

func TestWebAccount(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	b := e.signIn(t, bob)

	b.ok("profile", 200, "/-/account")(b.post("/-/account", "do", "profile", "full_name", "Bob\nB.", "email", "bob@example.com"))
	b.ok("theme", 200, "")(b.post("/-/account", "do", "theme", "theme", "nord"))
	b.ok("no such theme", 422, "")(b.post("/-/account", "do", "theme", "theme", "nope"))
	u, _ := f.Store.UserByID(ctx, bob.ID)
	if u.FullName != "Bob B." || u.Email != "bob@example.com" || u.IsAdmin || f.Store.UserTheme(ctx, bob.ID) != "nord" {
		t.Errorf("profile: %+v", u)
	}

	const keys = "/-/account/keys"
	ks, _ := f.Store.SSHKeys(ctx, bob.ID)
	first := fmt.Sprint(ks[0].ID)
	b.ok("last key", 422, "")(b.post(keys, "do", "remove", "id", first))
	b.ok("bad key", 422, "")(b.post(keys, "do", "add", "key", "nonsense"))
	b.ok("add", 200, keys)(b.post(keys, "do", "add", "key", pubKey(t, "deploy"), "access", "git-read"))
	b.ok("restrict the last full key", 422, "")(b.post(keys, "do", "access", "id", first, "access", "git"))
	b.ok("remove the last full key", 422, "")(b.post(keys, "do", "remove", "id", first))
	ks, _ = f.Store.SSHKeys(ctx, bob.ID)
	if len(ks) != 2 || ks[1].Access != "git-read" {
		t.Fatalf("keys: %+v", ks)
	}
	b.ok("change access", 200, "")(b.post(keys, "do", "access", "id", fmt.Sprint(ks[1].ID), "access", "git"))
	b.ok("bad access", 422, "")(b.post(keys, "do", "access", "id", fmt.Sprint(ks[1].ID), "access", "root"))
	b.ok("remove", 200, "")(b.post(keys, "do", "remove", "id", fmt.Sprint(ks[1].ID)))
	ak, _ := f.Store.SSHKeys(ctx, e.admin.ID)
	if len(ak) == 0 {
		f.AddKey(ctx, e.admin, pubKey(t, "a"))
		f.AddKey(ctx, e.admin, pubKey(t, "b"))
		ak, _ = f.Store.SSHKeys(ctx, e.admin.ID)
	}
	b.ok("someone else's key", 404, "")(b.post(keys, "do", "remove", "id", fmt.Sprint(ak[0].ID)))

	_, armored := genGPGKey(t, "Bob", "bob@example.com")
	b.ok("gpg", 200, keys)(b.post(keys, "do", "gpg", "key", strings.ReplaceAll(armored, "\n", "\r\n")))
	gs, _ := f.GPGKeys(ctx, bob.ID)
	if len(gs) != 1 {
		t.Fatalf("gpg keys: %+v", gs)
	}
	b.ok("remove gpg", 200, "")(b.post(keys, "do", "gpg-remove", "id", fmt.Sprint(gs[0].ID)))

	const tokens = "/-/account/tokens"
	b.ok("token without scopes", 422, "")(b.post(tokens, "do", "create", "name", "x", "expires", "never"))
	body := b.ok("token", 200, tokens)(b.post(tokens, "do", "create", "name", "ci-bot", "code", "write", "issues", "read", "repos", "bob/*", "expires", "30 days"))
	m := regexp.MustCompile(`data-copy="(f[a-z]+_[^"]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("the new token isn't shown")
	}
	if u, err := f.Store.UserByToken(ctx, m[1]); err != nil || u.ID != bob.ID || u.Grant.Full {
		t.Errorf("token: %+v %v", u, err)
	}
	hasNot(t, "tokens", b.ok("list", 200, "")(b.get(tokens)), m[1])
	b.ok("site admin token", 422, "")(b.post(tokens, "do", "create", "name", "x", "site-admin", "1"))
	ts, _ := f.Store.AccessTokens(ctx, bob.ID)
	if len(ts) != 1 || ts[0].ExpiresAt.IsZero() {
		t.Fatalf("tokens: %+v", ts)
	}
	b.ok("excessive lifetime", 422, "")(b.post(tokens, "do", "create", "name", "dated", "code", "read", "expires", "never", "until", "2099-03-31"))
	until := time.Now().UTC().AddDate(0, 1, 0).Format("2006-01-02")
	b.ok("until a date", 200, "")(b.post(tokens, "do", "create", "name", "dated", "code", "read", "until", until))
	if ts, _ := f.Store.AccessTokens(ctx, bob.ID); len(ts) != 2 || ts[1].ExpiresAt.UTC().Format("2006-01-02") != until {
		t.Errorf("tokens: %+v", ts)
	}
	b.ok("revoke", 200, "")(b.post(tokens, "do", "revoke", "id", fmt.Sprint(ts[0].ID)))
	if _, err := f.Store.UserByToken(ctx, m[1]); err == nil {
		t.Error("a revoked token works")
	}

	b.ok("rotate", 200, "")(b.post("/-/account/secrets", "do", "rotate", "id", "pgp"))
	has(t, "signing key", b.ok("public key", 200, "")(b.get("/-/signing-key/bob/pgp")), "BEGIN PGP PUBLIC KEY BLOCK")
	b.ok("taken name", 422, "")(b.post("/-/account", "do", "rename", "name", "admin"))
	b.ok("rename", 200, "/-/account")(b.post("/-/account", "do", "rename", "name", "robert"))
	if u, _ := f.Store.UserByID(ctx, bob.ID); u.Name != "robert" {
		t.Errorf("name: %s", u.Name)
	}
}

func TestWebOrgsAndAdmin(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	eve, _ := f.Store.CreateUser(ctx, "eve", false, false)
	b, x, a := e.signIn(t, bob), e.signIn(t, eve), e.signIn(t, e.admin)

	const org = "/-/orgs/acme"
	b.ok("create", 200, org)(b.post("/-/orgs", "name", "acme"))
	x.ok("stranger", 404, "")(x.get(org))
	x.ok("stranger joins", 404, "")(x.post(org, "do", "member", "user", "eve", "role", "owner"))
	b.ok("add", 200, org)(b.post(org, "do", "member", "user", "eve", "role", "member"))
	b.ok("org in an org", 422, "")(b.post(org, "do", "member", "user", "acme", "role", "member"))
	hasNot(t, "member's view", x.ok("member", 200, "")(x.get(org)), "<h2>Secrets</h2>", `name="do"`)
	for _, form := range [][]string{{"do", "member", "user", "eve", "role", "owner"}, {"do", "member-remove", "id", fmt.Sprint(bob.ID)},
		{"do", "rename", "name", "mine"}, {"do", "set", "name", "A", "value", "b"}, {"do", "rotate", "id", "rsa"}} {
		x.ok(strings.Join(form, " "), 403, "")(x.post(org, form...))
	}
	x.ok("members create repositories", 200, "/acme/app")(x.post("/-/new", "owner", "acme", "name", "app"))
	has(t, "org", b.ok("secret", 200, org)(b.post(org, "do", "set", "name", "KEY", "value", "v")), "KEY")
	b.ok("remove secret", 200, org)(b.post(org, "do", "remove", "id", "KEY"))
	b.ok("rename", 200, "/-/orgs/apex")(b.post(org, "do", "rename", "name", "apex"))
	b.ok("remove", 200, "")(b.post("/-/orgs/apex", "do", "member-remove", "id", fmt.Sprint(eve.ID)))
	b.ok("the last owner leaves", 422, "")(b.post("/-/orgs/apex", "do", "member-remove", "id", fmt.Sprint(bob.ID)))
	b.ok("the last owner steps down", 422, "")(b.post("/-/orgs/apex", "do", "member", "user", "bob", "role", "member"))
	b.ok("another owner", 200, "")(b.post("/-/orgs/apex", "do", "member", "user", "admin", "role", "owner"))
	b.ok("leave", 200, "/-/orgs")(b.post("/-/orgs/apex", "do", "member-remove", "id", fmt.Sprint(bob.ID)))

	// administration is for site admins
	for _, p := range []string{"/-/admin", "/-/admin/users", "/-/admin/users/admin", "/-/admin/runners"} {
		a.ok(p, 200, p)(a.get(p))
		b.ok(p, 404, "")(b.get(p))
		b.ok("post "+p, 404, "")(b.post(p, "do", "gc", "name", "x"))
	}
	const users = "/-/admin/users"
	a.ok("user", 200, users+"/carl")(a.post(users, "name", "carl", "key", pubKey(t, "carl"), "access", "full"))
	a.ok("bad name", 422, "")(a.post(users, "name", "a/b"))
	a.ok("key", 200, "")(a.post(users+"/carl", "do", "key", "key", pubKey(t, "two"), "access", "git"))
	a.ok("make admin", 200, "")(a.post(users+"/carl", "do", "admin", "id", "yes"))
	carl, _ := f.Store.UserByName(ctx, "carl")
	if ks, _ := f.Store.SSHKeys(ctx, carl.ID); len(ks) != 2 || !carl.IsAdmin {
		t.Errorf("carl: %+v, %d keys", carl, len(ks))
	}
	a.ok("own admin flag", 422, "")(a.post(users+"/admin", "do", "admin", "id", "no"))
	a.ok("delete yourself", 422, "")(a.post(users+"/admin", "do", "delete", "confirm", "admin"))
	a.ok("an org as admin", 422, "")(a.post(users+"/apex", "do", "admin", "id", "yes"))
	a.ok("rename", 200, users+"/charles")(a.post(users+"/carl", "do", "rename", "name", "charles"))
	a.ok("delete, wrong name", 422, "")(a.post(users+"/charles", "do", "delete", "confirm", "carl"))
	a.ok("delete", 200, users)(a.post(users+"/charles", "do", "delete", "confirm", "charles"))
	if _, err := f.Store.UserByName(ctx, "charles"); err == nil {
		t.Error("the user is still there")
	}

	const runners = "/-/admin/runners"
	body := a.ok("runner", 200, runners)(a.post(runners, "do", "create", "name", "builder", "labels", "gpu"))
	m := regexp.MustCompile(`data-copy="frg runner --server ` + regexp.QuoteMeta(e.srv.URL) + ` --token (fgr_\w+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no command to start the runner")
	}
	hasNot(t, "runners", a.ok("list", 200, "")(a.get(runners)), m[1])
	r, err := f.Store.RunnerByToken(ctx, m[1])
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprint(r.ID)
	a.ok("labels", 200, "")(a.post(runners, "do", "labels", "id", id, "labels", "big, gpu"))
	a.ok("disable", 200, "")(a.post(runners, "do", "disable", "id", id))
	if r, _ = f.Store.RunnerByName(ctx, "builder"); r.Enabled || strings.Join(r.Extra, ",") != "big,gpu" {
		t.Errorf("runner: %+v", r)
	}
	a.ok("delete runner", 200, "")(a.post(runners, "do", "delete", "id", id))
	has(t, "gc", a.ok("gc", 200, "/-/admin")(a.post("/-/admin", "do", "gc")), "Removed 0 blobs")
}

func TestWebRefsReleasesWiki(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, _ := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	dir := e.push(t, "admin/app", map[string]string{"a.txt": "one\n", ".frg.yml": "name: ci\non: {manual: true}\njobs:\n  build:\n    image: x\n    steps: [\"true\"]\n",
		".frg/pipelines/broken.yml": "jobs: [\n"})
	b, out := e.signIn(t, e.admin), e.browser(t)
	g := f.Git(r)
	ref := func(name string) string { sha, _ := g.ResolveRef(ctx, name); return sha }

	// branches and tags
	b.ok("branch", 200, "/admin/app/branches")(b.post("/admin/app/branches", "do", "create", "name", "release/1", "from", "main"))
	b.ok("bad branch", 422, "")(b.post("/admin/app/branches", "do", "create", "name", "a..b", "from", "main"))
	b.ok("tag", 200, "/admin/app/tags")(b.post("/admin/app/tags", "do", "create", "name", "v0/1", "from", "main", "message", "first\r\none"))
	b.ok("tag 2", 200, "")(b.post("/admin/app/tags", "do", "create", "name", "two", "from", "main"))
	b.ok("delete tag", 200, "")(b.post("/admin/app/tags", "do", "delete", "id", "two"))
	b.ok("no such tag", 404, "")(b.post("/admin/app/tags", "do", "delete", "id", "two"))
	if ref("refs/heads/release/1") == "" || ref("refs/tags/v0/1") == "" || ref("refs/tags/two") != "" {
		t.Error("refs are wrong")
	}
	b.ok("default branch", 422, "")(b.post("/admin/app/branches", "do", "delete", "id", "main"))

	// revert and cherry-pick
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("two\n"), 0o644)
	git(t, dir, "commit", "-qam", "two")
	git(t, dir, "push", "-q", "origin", "main")
	sha := ref("refs/heads/main")
	has(t, "commit", b.ok("commit", 200, "")(b.get("/admin/app/commit/"+sha)), "/revert", "/cherry-pick", "release/1")
	hasNot(t, "commit, signed out", out.ok("commit", 200, "")(out.get("/admin/app/commit/"+sha)), "/revert")
	b.ok("pick", 200, "")(b.post("/admin/app/commit/"+sha+"/cherry-pick", "branch", "release/1", "how", "direct"))
	if c, _ := g.Commit(ctx, "refs/heads/release/1"); c.Subject != "two" {
		t.Errorf("release/1 is at %q", c.Subject)
	}
	b.ok("pick nowhere", 422, "")(b.post("/admin/app/commit/"+sha+"/cherry-pick", "how", "direct"))
	b.ok("revert", 200, "/admin/app/pulls/1")(b.post("/admin/app/commit/"+sha+"/revert", "branch", "main", "how", "pr"))

	// merge it, then revert that; revisions and stack
	git(t, dir, "fetch", "-q")
	pr, _ := f.Store.IssueByNumber(ctx, r.ID, 1)
	git(t, dir, "checkout", "-q", "-B", "top", "origin/"+pr.PR.HeadBranch)
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644)
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-qm", "more")
	git(t, dir, "push", "-q", "origin", "top")
	b.ok("stacked", 200, "/admin/app/pulls/2")(b.post("/admin/app/pulls/new", "base", pr.PR.HeadBranch, "head", "top", "title", "On top"))
	has(t, "stack", b.ok("stack", 200, "")(b.get("/admin/app/pulls/2")), "<h2>Stack</h2>", `href="/admin/app/pulls/1"`)
	git(t, dir, "push", "-q", "origin", "top:"+pr.PR.HeadBranch)
	has(t, "revisions", out.ok("revisions", 200, "")(out.get("/admin/app/pulls/1/revisions")), "?from=1&amp;to=2")
	has(t, "interdiff", out.ok("interdiff", 200, "")(out.get("/admin/app/pulls/1/revisions?from=1&to=2")), "Revision 1 to 2", ">new<", "b.txt")
	for _, q := range []string{"from=1&to=9", "from=2&to=1", "to=x"} {
		if c, _, _ := out.get("/admin/app/pulls/1/revisions?" + q); c < 400 || c == 500 {
			t.Errorf("interdiff %s: %d", q, c)
		}
	}
	b.ok("merge", 200, "")(b.post("/admin/app/pulls/1/merge", "method", "squash", "head", ref("refs/pull/1/head")))
	has(t, "merged", b.ok("merged", 200, "")(b.get("/admin/app/pulls/1")), "/pulls/1/revert", "/pulls/1/cherry-pick")
	b.ok("revert pr", 200, "/admin/app/commit/"+func() string {
		b.ok("revert pr", 200, "")(b.post("/admin/app/pulls/1/revert", "branch", "main", "how", "direct"))
		return ref("refs/heads/main")
	}())(b.get("/admin/app/commit/" + ref("refs/heads/main")))

	// releases
	b.ok("no tag", 422, "")(b.post("/admin/app/releases/new", "title", "x", "body", "keep this"))
	has(t, "release", b.ok("release", 200, "/admin/app/releases")(b.post("/admin/app/releases/new", "tag", "v1.0/a", "target", "main", "title", "One", "body", "**new**")), "<strong>new</strong>")
	has(t, "tags", b.ok("tags", 200, "")(b.get("/admin/app/tags")), ">release<", "/releases/new?tag=v0%2f1")
	b.ok("delete release", 200, "/admin/app/releases")(b.post("/admin/app/releases", "do", "delete", "id", "v1.0/a"))
	if rs, _ := f.Store.Releases(ctx, r.ID); len(rs) != 0 || ref("refs/tags/v1.0/a") == "" {
		t.Error("the release should be gone and its tag still there")
	}

	// wiki
	b.ok("wiki, empty", 200, "")(b.get("/admin/app/wiki"))
	b.ok("new page", 200, "/admin/app/wiki/Home.md")(b.post("/admin/app/wiki", "do", "save", "name", "Home", "body", "# Hi\r\nsee [[Set Up]]"))
	has(t, "missing page", b.ok("missing page", 404, "")(b.get("/admin/app/wiki/Set-Up")), "/admin/app/wiki/Set-Up?new")
	hasNot(t, "missing page, signed out", out.ok("missing page", 404, "")(out.get("/admin/app/wiki/Set-Up")), "?new")
	has(t, "its form", b.ok("its form", 200, "")(b.get("/admin/app/wiki/Set-Up?new")), `value="Set Up"`)
	head := regexp.MustCompile(`name="head" value="(\w+)"`).FindStringSubmatch(b.ok("edit", 200, "")(b.get("/admin/app/wiki/Home.md?edit")))[1]
	b.ok("rename", 200, "/admin/app/wiki/guides/Start.md")(b.post("/admin/app/wiki/Home.md", "do", "save", "name", "guides/Start", "body", "two", "head", head))
	has(t, "stale edit", b.ok("stale edit", 422, "")(b.post("/admin/app/wiki/guides/Start.md", "do", "save", "name", "guides/Start", "body", "my long text", "head", head)), "my long text", "someone else saved")
	body := b.ok("history", 200, "")(b.get("/admin/app/wiki/guides/Start.md?history"))
	rev := regexp.MustCompile(`\?rev=(\w+)`).FindStringSubmatch(body)
	if rev == nil {
		t.Fatal("no history")
	}
	has(t, "old version", out.ok("old version", 200, "")(out.get("/admin/app/wiki/guides/Start.md?rev="+rev[1])), "old version", "two")
	hasNot(t, "wiki, signed out", out.ok("wiki", 200, "")(out.get("/admin/app/wiki/guides/Start.md")), "ssh://")
	has(t, "wiki clone", b.ok("wiki", 200, "")(b.get("/admin/app/wiki/guides/Start.md")), "ssh://", "/admin/app.wiki.git")
	if _, _, at := out.get("/admin/app/wiki/guides/Start.md?edit"); !strings.HasPrefix(at, "/-/login") {
		t.Errorf("edit, signed out: at %s", at)
	}
	b.ok("delete page", 200, "/admin/app/wiki")(b.post("/admin/app/wiki/guides/Start.md", "do", "delete"))

	// board
	b.ok("column", 200, "/admin/app/board")(b.post("/admin/app/board", "do", "add", "name", "Review"))
	lanes := func() []forge.BoardLane {
		bd, err := f.Board(ctx, e.admin, r)
		if err != nil {
			t.Fatal(err)
		}
		return bd.Lanes
	}
	l := lanes()
	n := len(l)
	col := fmt.Sprint(l[n-2].Column.ID)
	b.ok("left", 200, "")(b.post("/admin/app/board", "do", "left", "id", col))
	b.ok("rename", 200, "")(b.post("/admin/app/board", "do", "rename", "id", col, "name", "Checking"))
	if l = lanes(); l[n-3].Column.Name != "Checking" {
		t.Errorf("lanes: %+v", l)
	}
	b.ok("issue in it", 200, "/admin/app/board")(b.post("/admin/app/issues/new", "title", "Look", "column", col))
	if l = lanes(); len(l[n-3].Cards) != 1 {
		t.Error("the issue isn't in the column")
	}
	b.ok("delete column", 200, "")(b.post("/admin/app/board", "do", "delete", "id", col))
	if len(lanes()) != n-1 {
		t.Error("the column is still there")
	}

	// pipelines
	body = out.ok("lint", 200, "")(out.get("/admin/app/runs/lint?ref=release/1"))
	has(t, "lint", body, ".frg.yml", "1 job: build", "broken.yml", ">error<")
	out.ok("lint, no such branch", 404, "")(out.get("/admin/app/runs/lint?ref=nope"))
	run, err := f.TriggerManual(ctx, e.admin, r, "main", "ci")
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.Store.Jobs(ctx, run[0].ID)
	has(t, "spec", out.ok("spec", 200, "")(out.get(fmt.Sprintf("/admin/app/runs/%d/jobs/%d/spec", run[0].Number, jobs[0].ID))), "\"image\": \"x\"")
}

func TestWebPackages(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	c := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	for _, p := range []string{"generic/app/1.0/tool", "generic/app/1.0/tool.sha", "generic/app/1.1/tool", "generic/secret/1/plans"} {
		if resp, _ := c.do("PUT", "/api/packages/admin/"+p, []byte("data of "+p), nil); resp.StatusCode != 201 {
			t.Fatalf("upload %s: %d", p, resp.StatusCode)
		}
	}
	if resp, body := c.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/upload", makeDebBytes(t, "app", "1.0-1", "amd64", "zst"), nil); resp.StatusCode != 201 {
		t.Fatalf("deb: %d %s", resp.StatusCode, body)
	}
	if code := c.pushImage("admin/app", "v1", []byte(`{"architecture":"amd64","os":"linux"}`), []byte("layer")); code != 201 {
		t.Fatalf("image: %d", code)
	}
	a, b, out := e.signIn(t, e.admin), e.signIn(t, bob), e.browser(t)

	has(t, "all", a.ok("all", 200, "")(a.get("/-/packages")), "/-/packages/admin/generic/secret", "/-/packages/admin/debian/app", "/-/packages/admin/container/app")
	for who, x := range map[string]*browser{"bob": b, "signed out": out} {
		body := x.ok(who, 200, "")(x.get("/-/packages?owner=admin"))
		has(t, who, body, "/-/packages/admin/generic/app")
		hasNot(t, who, body, "secret")
		x.ok(who+" private", 404, "")(x.get("/-/packages/admin/generic/secret"))
		hasNot(t, who, x.ok(who+" page", 200, "")(x.get("/-/packages/admin/generic/app")), `name="do"`)
	}
	hasNot(t, "repo tab", out.ok("repo tab", 200, "")(out.get("/admin/app/packages")), "secret")
	has(t, "deb", out.ok("deb", 200, "")(out.get("/-/packages/admin/debian/app")), "bookworm main", "app_1.0-1_amd64.deb", "/repository.key")
	has(t, "image", out.ok("image", 200, "")(out.get("/-/packages/admin/container/app")), "docker pull ", "/admin/app:v1", "image ·")

	// downloads follow the package's permissions
	at := "/-/packages/admin/generic/secret?file=" + digestOf([]byte("data of generic/secret/1/plans"))
	if body := a.ok("download", 200, "")(a.get(at)); body != "data of generic/secret/1/plans" {
		t.Errorf("download: %q", body)
	}
	b.ok("private download", 404, "")(b.get(at))
	b.ok("a private file through a public package", 404, "")(b.get(strings.Replace(at, "/secret?", "/app?", 1)))

	const app = "/-/packages/admin/generic/app"
	b.ok("delete without access", 403, "")(b.post(app, "do", "delete-version", "id", "1.0"))
	b.ok("delete all without access", 403, "")(b.post(app, "do", "delete", "confirm", "app"))
	a.ok("delete file", 200, app)(a.post(app, "do", "delete-version", "id", "1.0", "file", "tool.sha"))
	a.ok("delete nothing", 404, "")(a.post(app, "do", "delete-version"))
	hasNot(t, "files", a.ok("delete version", 200, app)(a.post(app, "do", "delete-version", "id", "1.0")), "1.0<")
	a.ok("delete tag", 200, "")(a.post("/-/packages/admin/container/app", "do", "delete-version", "id", "v1"))
	a.ok("wrong name", 422, "")(a.post(app, "do", "delete", "confirm", "nope"))
	a.ok("delete", 200, "/-/packages")(a.post(app, "do", "delete", "confirm", "app"))
	a.ok("gone", 404, "")(a.get(app))
}

// TestWebRefusals: every change to a repository is refused to people who may
// only read it, and to everyone who isn't signed in.
func TestWebRefusals(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, _ := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	e.push(t, "admin/app", map[string]string{"a.txt": "one\n"})
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	carl, _ := f.Store.CreateUser(ctx, "carl", false, false)
	f.Store.SetCollaborator(ctx, r.ID, carl.ID, "write")
	f.CreateTag(ctx, e.admin, r, "v1", "main", "")
	f.CreateBranch(ctx, e.admin, r, "dev", "main")
	f.CreateRelease(ctx, e.admin, r, "v1", "", "", "")
	f.SaveWikiPage(ctx, e.admin, r, forge.WikiEdit{Name: "Home", Content: "hi"})
	bd, _ := f.Board(ctx, e.admin, r)
	col := fmt.Sprint(bd.Lanes[0].Column.ID)
	sha, _ := f.Git(r).ResolveRef(ctx, "refs/heads/main")
	evs, _ := f.Store.RepoEvents(ctx, r.ID, 100)
	reader, writer, out := e.signIn(t, bob), e.signIn(t, carl), e.browser(t)

	type form struct {
		path string
		kv   []string
	}
	admin := []form{
		{"/settings", []string{"do", "save", "branch", "main", "private", "1"}},
		{"/settings", []string{"do", "rename", "name", "x"}},
		{"/settings", []string{"do", "delete", "confirm", "app"}},
		{"/settings/access", []string{"do", "set", "user", "bob", "role", "admin"}},
		{"/settings/access", []string{"do", "remove", "id", fmt.Sprint(carl.ID)}},
		{"/settings/branches", []string{"do", "set", "pattern", "main"}},
		{"/settings/branches", []string{"do", "remove", "id", "main"}},
		{"/settings/secrets", []string{"do", "set", "name", "A", "value", "b"}},
		{"/settings/mirrors", []string{"do", "add", "url", "https://example.com/x/y.git"}},
	}
	write := []form{
		{"/branches", []string{"do", "create", "name", "x", "from", "main"}},
		{"/branches", []string{"do", "delete", "id", "dev"}},
		{"/tags", []string{"do", "create", "name", "x", "from", "main"}},
		{"/tags", []string{"do", "delete", "id", "v1"}},
		{"/commit/" + sha + "/revert", []string{"branch", "main"}},
		{"/commit/" + sha + "/cherry-pick", []string{"branch", "dev"}},
		{"/releases/new", []string{"tag", "v2"}},
		{"/releases", []string{"do", "delete", "id", "v1"}},
		{"/board", []string{"do", "add", "name", "x"}},
		{"/board", []string{"do", "rename", "id", col, "name", "x"}},
		{"/board", []string{"do", "delete", "id", col}},
		{"/wiki", []string{"do", "save", "name", "x", "body", "y"}},
		{"/wiki/Home.md", []string{"do", "save", "name", "Home", "body", "y"}},
		{"/wiki/Home.md", []string{"do", "delete"}},
	}
	for _, x := range append(admin, write...) {
		reader.ok("reader "+x.path+" "+strings.Join(x.kv, " "), 403, "")(reader.post("/admin/app"+x.path, x.kv...))
		if _, _, at := out.post("/admin/app"+x.path, x.kv...); !strings.HasPrefix(at, "/-/login") {
			t.Errorf("signed out, %s %v: at %s", x.path, x.kv, at)
		}
	}
	for _, x := range admin {
		writer.ok("writer "+x.path+" "+strings.Join(x.kv, " "), 403, "")(writer.post("/admin/app"+x.path, x.kv...))
	}
	for _, p := range []string{"/settings", "/settings/access", "/settings/branches", "/settings/secrets", "/settings/mirrors"} {
		writer.ok("writer sees "+p, 404, "")(writer.get("/admin/app" + p))
	}
	if now, _ := f.Store.RepoEvents(ctx, r.ID, 100); len(now) != len(evs) {
		t.Errorf("something changed: %+v", now[:len(now)-len(evs)])
	}

	// pages don't offer what would be refused
	for _, p := range []string{"", "/branches", "/tags", "/releases", "/wiki", "/board", "/commit/" + sha} {
		hasNot(t, "reader "+p, reader.ok("reader", 200, "")(reader.get("/admin/app"+p)), `name="do"`, "/revert", "releases/new", "?edit")
	}

	// a mirror is read-only here too
	if err := f.Store.CreateMirror(ctx, &store.Mirror{RepoID: r.ID, Direction: forge.MirrorPull, URL: "https://example.com/x.git"}); err != nil {
		t.Fatal(err)
	}
	a := e.signIn(t, e.admin)
	a.ok("delete a mirror's tag", 422, "")(a.post("/admin/app/tags", "do", "delete", "id", "v1"))
	a.ok("branch in a mirror", 422, "")(a.post("/admin/app/branches", "do", "create", "name", "x", "from", "main"))
	hasNot(t, "mirror", a.ok("mirror", 200, "")(a.get("/admin/app/branches")), `name="do"`)
}

// TestWebActivityGraph: the start page shows your own graph once you are
// signed in, and profiles count only what the viewer may see.
func TestWebActivityGraph(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	for _, name := range []string{"pub", "hidden"} {
		r, err := e.f.CreateRepo(ctx, e.admin, "admin", name, "", name == "hidden")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.f.CreateIssue(ctx, e.admin, r, "one", ""); err != nil {
			t.Fatal(err)
		}
	}
	count := func(who *store.User) (int, string) {
		t.Helper()
		cs, err := e.f.Contributions(ctx, who, e.admin.ID, time.Now().AddDate(-1, 0, 0))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, c := range cs {
			n += c.Count
		}
		return n, fmt.Sprintf("%d contributions in the last year", n)
	}
	allN, all := count(e.admin)
	_, public := count(nil)
	if all == public {
		t.Fatalf("the test needs contributions to a private repository: %s", all)
	}
	a, b, out := e.signIn(t, e.admin), e.signIn(t, bob), e.browser(t)
	body := a.ok("start page", 200, "/")(a.get("/"))
	todayTip := fmt.Sprintf(`class="h4" aria-label="%d contributions on %s"`, allN, time.Now().Format("Jan 2, 2006"))
	has(t, "start page", body, all, todayTip, "busiest "+time.Now().Format("Jan 2"))
	if n := strings.Count(body, " on "+time.Now().Format("Jan 2, 2006")); n != 1 {
		t.Errorf("today is in the graph %d times", n)
	}
	has(t, "bob's start page", b.ok("start page", 200, "/")(b.get("/")), "0 contributions in the last year")
	hasNot(t, "start page, signed out", out.ok("start page", 200, "/")(out.get("/")), "contributions in the last year")
	has(t, "own profile", a.ok("profile", 200, "")(a.get("/admin")), all)
	has(t, "profile, bob", b.ok("profile", 200, "")(b.get("/admin")), public)
	has(t, "profile, signed out", out.ok("profile", 200, "")(out.get("/admin")), public)
}
