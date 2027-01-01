package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

// browser is a web UI client with cookies.
type browser struct {
	t    *testing.T
	base string
	c    *http.Client
}

func (e *env) browser(t *testing.T) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t, e.srv.URL, &http.Client{Jar: jar}}
}

// webCode returns a sign-in code for a user, adding an SSH key if needed.
func (e *env) webCode(t *testing.T, u *store.User) string {
	t.Helper()
	ctx := context.Background()
	ks, err := e.f.Store.SSHKeys(ctx, u.ID)
	if err == nil && len(ks) == 0 {
		signer, _ := newKey(t, t.TempDir(), "k")
		if err := e.f.AddKey(ctx, u, string(gossh.MarshalAuthorizedKey(signer.PublicKey()))); err != nil {
			t.Fatal(err)
		}
		ks, err = e.f.Store.SSHKeys(ctx, u.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	code, err := e.f.Store.CreateWebLogin(ctx, ks[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func (e *env) signIn(t *testing.T, u *store.User) *browser {
	t.Helper()
	b := e.browser(t)
	if code, _, at := b.post("/-/login", "code", e.webCode(t, u)); code != 200 || at != "/" {
		t.Fatalf("sign in: %d at %s", code, at)
	}
	return b
}

func (b *browser) do(req *http.Request) (int, string, string) {
	b.t.Helper()
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Request.URL.RequestURI()
}

func (b *browser) get(path string) (int, string, string) {
	b.t.Helper()
	req, _ := http.NewRequest("GET", b.base+path, nil)
	return b.do(req)
}

// post sends a form as a browser on the same site does. It returns the
// status, page and URL after redirects.
func (b *browser) post(path string, kv ...string) (int, string, string) {
	b.t.Helper()
	return b.postFrom(b.base, "same-origin", path, kv...)
}

func (b *browser) postFrom(origin, site, path string, kv ...string) (int, string, string) {
	b.t.Helper()
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	req, _ := http.NewRequest("POST", b.base+path, strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin)
	if site != "" {
		req.Header.Set("Sec-Fetch-Site", site)
	}
	return b.do(req)
}

func TestWebLogin(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.AnonymousRead = false })
	ctx := context.Background()
	if _, err := e.f.CreateRepo(ctx, e.admin, "admin", "hidden", "topsecret", true); err != nil {
		t.Fatal(err)
	}
	b := e.browser(t)

	// signed out: everything leads to the sign-in page, which leads back
	if _, body, at := b.get("/admin/hidden/issues?state=all"); at != "/-/login?next="+url.QueryEscape("/admin/hidden/issues?state=all") || !strings.Contains(body, "web-login") {
		t.Errorf("signed out: at %s", at)
	}

	// opening the link says who it is for and doesn't use it up
	code := e.webCode(t, e.admin)
	for range 2 {
		c, body, _ := b.get("/-/login?code=" + code)
		if c != 200 || !strings.Contains(body, "Sign in as admin") || strings.Contains(body, "topsecret") {
			t.Errorf("link: %d", c)
		}
		if strings.Count(body, code) != 1 {
			t.Error("the code is on the page outside of the form")
		}
	}
	// another site can't submit it
	for _, site := range []string{"cross-site", ""} {
		if c, _, _ := b.postFrom("https://evil.example", site, "/-/login", "code", code); c != 403 {
			t.Errorf("sign-in from another site: %d, want 403", c)
		}
	}
	if c, _, at := b.post("/-/login", "code", code, "next", "//evil.example/x"); c != 200 || at != "/" {
		t.Fatalf("sign in: %d at %s", c, at)
	}
	if c, body, _ := b.get("/admin/hidden"); c != 200 || !strings.Contains(body, "This repository is empty") {
		t.Errorf("signed in, private repository: %d", c)
	}
	if c, _, _ := e.browser(t).post("/-/login", "code", code); c != 403 {
		t.Errorf("a code worked twice: %d", c)
	}
	// the whole link can be pasted
	if c, _, at := e.browser(t).post("/-/login", "code", " https://x/-/login?code="+e.webCode(t, e.admin)+"\n", "next", "/admin"); c != 200 || at != "/admin" {
		t.Errorf("pasted link: %d at %s", c, at)
	}

	// the cookie opens the web UI only, and scripts can't read it
	u, _ := url.Parse(e.srv.URL)
	cookies := b.c.Jar.Cookies(u)
	if len(cookies) != 1 {
		t.Fatalf("cookies: %v", cookies)
	}
	for _, p := range []string{"/api/v1/repos/admin/hidden", "/admin/hidden.git/info/refs?service=git-upload-pack"} {
		if c, _, _ := b.get(p); c != 401 && c != 403 && c != 404 {
			t.Errorf("%s with a web session: %d", p, c)
		}
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).
		PostForm(e.srv.URL+"/-/login", url.Values{"code": {e.webCode(t, e.admin)}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if sc := resp.Header.Get("Set-Cookie"); !strings.Contains(sc, "HttpOnly") || !strings.Contains(sc, "SameSite=Lax") {
		t.Errorf("cookie: %q", sc)
	}

	// actions from other sites are refused, and nobody ends others' sessions
	if c, _, _ := b.postFrom("https://evil.example", "cross-site", "/-/new", "name", "forged"); c != 403 {
		t.Errorf("action from another site: %d, want 403", c)
	}
	if _, err := e.f.Store.RepoByName(ctx, "admin", "forged"); err == nil {
		t.Error("another site created a repository")
	}
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	bb := e.signIn(t, bob)
	if c, body, _ := bb.get("/admin/hidden"); c != 404 || strings.Contains(body, "topsecret") {
		t.Errorf("bob sees a private repository: %d", c)
	}
	list, _ := e.f.Store.WebSessions(ctx, e.admin.ID)
	for _, s := range list {
		bb.post(fmt.Sprintf("/-/sessions/%d/end", s.ID))
	}
	if c, body, _ := b.get("/-/sessions"); c != 200 || !strings.Contains(body, "this browser") || strings.Count(body, "/end") != len(list) {
		t.Errorf("sessions: %d", c)
	}

	// signing out ends the session on the server too
	if c, _, _ := b.post("/-/logout"); c != 200 {
		t.Errorf("sign out: %d", c)
	}
	b.c.Jar.SetCookies(u, cookies)
	if _, _, at := b.get("/admin/hidden"); !strings.HasPrefix(at, "/-/login") {
		t.Errorf("after signing out: at %s", at)
	}
}

func TestWebActions(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	bob, err := e.f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	admin, reader, out := e.signIn(t, e.admin), e.signIn(t, bob), e.browser(t)

	want := func(what string, wantCode int, wantAt string, code int, body, at string) {
		t.Helper()
		if code != wantCode || wantAt != "" && at != wantAt {
			msg := regexp.MustCompile(`(?s)<main.*</main>`).FindString(body)
			t.Fatalf("%s: %d at %s, want %d at %s\n%s", what, code, at, wantCode, wantAt, msg)
		}
	}
	check := func(what string, wantCode int, wantAt string) func(int, string, string) {
		return func(code int, body, at string) { t.Helper(); want(what, wantCode, wantAt, code, body, at) }
	}

	check("create", 200, "/admin/app")(admin.post("/-/new", "owner", "admin", "name", "app", "description", "an app"))
	check("create twice", 422, "")(admin.post("/-/new", "owner", "admin", "name", "app"))
	check("create for someone else", 422, "")(reader.post("/-/new", "owner", "admin", "name", "mine"))
	r, err := e.f.Store.RepoByName(ctx, "admin", "app")
	if err != nil || r.Private {
		t.Fatalf("created: %+v %v", r, err)
	}
	dir := e.push(t, "admin/app", map[string]string{"main.go": "package main\n", ".frg/pipelines/slow.yml": "on: {manual: true}\njobs:\n  a:\n    image: x\n    steps: [\"true\"]\n"})
	branch := func(name, content string) {
		t.Helper()
		git(t, dir, "checkout", "-q", "-B", name, "main")
		os.WriteFile(filepath.Join(dir, "main.go"), []byte(content), 0o644)
		git(t, dir, "commit", "-qam", "change for "+name)
		git(t, dir, "push", "-qf", "origin", name)
	}
	branch("feat", "package main\n\nfunc main() {}\n")

	// issues
	if _, _, at := out.post("/admin/app/issues/new", "title", "anonymous"); !strings.HasPrefix(at, "/-/login") {
		t.Errorf("signed out: at %s", at)
	}
	check("no title", 422, "")(reader.post("/admin/app/issues/new", "title", " ", "body", "keep this"))
	check("issue", 200, "/admin/app/issues/1")(reader.post("/admin/app/issues/new", "title", "It breaks", "body", "see `x`"))
	check("comment", 200, "")(reader.post("/admin/app/issues/1/comment", "body", "more on #1"))
	check("empty comment", 422, "")(reader.post("/admin/app/issues/1/comment", "body", " "))
	check("edit", 200, "/admin/app/issues/1")(admin.post("/admin/app/issues/1/edit", "title", "It broke", "body", "b", "labels", "bug, , docs,bug"))
	check("close", 200, "")(admin.post("/admin/app/issues/1/comment", "body", "done", "state", "closed"))
	i, _ := e.f.Store.IssueByNumber(ctx, r.ID, 1)
	if i.Title != "It broke" || strings.Join(i.Labels, "|") != "bug|docs" || i.State != "closed" {
		t.Errorf("issue: %+v", i)
	}
	if _, body, _ := reader.get("/admin/app/issues/1"); !strings.Contains(body, `more on <a href="/admin/app/issues/1"`) || !strings.Contains(body, "Reopen") {
		t.Error("issue page: comment, or the author's reopen button missing")
	}
	check("reopen own", 200, "")(reader.post("/admin/app/issues/1/comment", "state", "open"))
	check("admin's issue", 200, "/admin/app/issues/2")(admin.post("/admin/app/issues/new", "title", "Internal"))
	check("edit someone else's", 403, "")(reader.post("/admin/app/issues/2/edit", "title", "x"))
	check("close someone else's", 403, "")(reader.post("/admin/app/issues/2/comment", "state", "closed"))
	check("bad state", 422, "")(admin.post("/admin/app/issues/2/comment", "state", "merged"))
	b, err := e.f.Board(ctx, e.admin, r)
	if err != nil {
		t.Fatal(err)
	}
	col := b.Lanes[1].Column
	check("move", 200, "")(admin.post("/admin/app/issues/2/move", "column", fmt.Sprint(col.ID), "index", "0"))
	check("move someone else's", 403, "")(reader.post("/admin/app/issues/2/move", "column", fmt.Sprint(b.Lanes[0].Column.ID)))
	b, _ = e.f.Board(ctx, e.admin, r)
	if li, _ := b.Find(2); li != 1 {
		t.Errorf("card in lane %d, want 1", li)
	}

	// pull requests
	if c, body, _ := admin.get("/admin/app/pulls/new?head=feat"); c != 200 || !strings.Contains(body, "change for feat") || !strings.Contains(body, `class="add"`) {
		t.Errorf("compare: %d", c)
	}
	if _, body, _ := admin.get("/admin/app/pulls/new?head=main"); strings.Contains(body, "Create pull request") {
		t.Error("offers a pull request from main into main")
	}
	check("open", 200, "/admin/app/pulls/3")(admin.post("/admin/app/pulls/new", "base", "main", "head", "feat", "title", "Add main"))
	head := func() string {
		t.Helper()
		_, body, _ := admin.get("/admin/app/pulls/3")
		m := regexp.MustCompile(`name="head" value="([0-9a-f]{40})"`).FindStringSubmatch(body)
		if m == nil {
			t.Fatal("no merge form")
		}
		return m[1]
	}
	seen := head()
	if _, body, _ := reader.get("/admin/app/pulls/3"); strings.Contains(body, "/merge") {
		t.Error("someone without write access is offered to merge")
	}
	check("line comment", 200, "")(reader.post("/admin/app/pulls/3/comment", "body", "why?", "path", "main.go", "line", "3"))
	if _, body, _ := reader.get("/admin/app/pulls/3/files"); !strings.Contains(body, `class="cmrow"`) || !strings.Contains(body, "why?") {
		t.Error("the line comment isn't in the diff")
	}
	check("approve own", 422, "")(admin.post("/admin/app/pulls/3/review", "event", "approve", "head", seen))
	check("approve without access", 403, "")(reader.post("/admin/app/pulls/3/review", "event", "approve", "head", seen))
	check("merge without access", 403, "")(reader.post("/admin/app/pulls/3/merge", "method", "merge", "head", seen))
	if err := e.f.Store.SetCollaborator(ctx, r.ID, bob.ID, "write"); err != nil {
		t.Fatal(err)
	}
	branch("feat", "package main\n\nfunc main() { println() }\n")
	check("approve an old version", 422, "")(reader.post("/admin/app/pulls/3/review", "event", "approve", "head", seen))
	check("merge an old version", 422, "")(admin.post("/admin/app/pulls/3/merge", "method", "merge", "head", seen))
	seen = head()
	check("approve", 200, "")(reader.post("/admin/app/pulls/3/review", "event", "approve", "head", seen))
	check("unknown method", 422, "")(admin.post("/admin/app/pulls/3/merge", "method", "x", "head", seen))
	check("merge", 200, "/admin/app/pulls/3")(admin.post("/admin/app/pulls/3/merge", "method", "squash", "head", seen, "delete", "1"))
	if p, _ := e.f.Store.IssueByNumber(ctx, r.ID, 3); p.State != "merged" {
		t.Errorf("state: %s", p.State)
	}
	if _, err := e.f.Git(r).ResolveRef(ctx, "refs/heads/feat"); err == nil {
		t.Error("the branch is still there")
	}

	// pipelines
	e.f.Store.SetCollaborator(ctx, r.ID, bob.ID, "read")
	check("trigger without access", 403, "")(reader.post("/admin/app/runs", "ref", "main", "pipeline", "slow"))
	check("trigger", 200, "")(admin.post("/admin/app/runs", "ref", "main", "pipeline", "slow"))
	runs, err := e.f.Store.Runs(ctx, r.ID, 10)
	if err != nil || len(runs) == 0 {
		t.Fatalf("runs: %v %v", runs, err)
	}
	at := fmt.Sprintf("/admin/app/runs/%d", runs[0].Number)
	check("cancel without access", 403, "")(reader.post(at + "/cancel"))
	check("cancel", 200, at)(admin.post(at + "/cancel"))
	check("rerun", 200, at)(admin.post(at + "/rerun"))
	check("unknown action", 404, "")(admin.post(at + "/explode"))

	// forks, watching, inbox
	check("fork", 200, "/bob/app")(reader.post("/admin/app/fork", "owner", "bob"))
	check("watch", 200, "/admin/app")(reader.post("/admin/app/watch", "on", "1"))
	if !e.f.Store.IsWatching(ctx, bob.ID, r.ID) {
		t.Error("not watching")
	}
	admin.post("/admin/app/issues/new", "title", "News")
	if _, body, _ := reader.get("/-/inbox"); !strings.Contains(body, `href="/admin/app/issues/4"`) || !strings.Contains(body, "unread") {
		t.Error("inbox: no unread event for the new issue")
	}
	reader.post("/-/inbox/read")
	if n := e.f.UnreadCount(ctx, bob); n != 0 {
		t.Errorf("%d unread", n)
	}
	if _, body, _ := admin.post("/-/preview", "body", "**b** #1 <script>x</script>", "repo", "admin/app"); strings.TrimSpace(body) != `<p><strong>b</strong> <a href="/admin/app/issues/1" title="It broke">#1</a> </p>` {
		t.Errorf("preview: %q", body)
	}

	// logs of a private repository are for those who can see it
	jobs, _ := e.f.Store.Jobs(ctx, runs[0].ID)
	r.Private = true
	e.f.Store.UpdateRepo(ctx, r)
	log := fmt.Sprintf("%s/jobs/%d/log", at, jobs[0].ID)
	if c, _, _ := out.get(log); c != 404 {
		t.Errorf("log of a private repository: %d, want 404", c)
	}
}

func TestWebLoginCommand(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	full, _ := newKey(t, dir, "full")
	other, _ := newKey(t, dir, "other")

	f, addr := startSSH(t, func(c *config.Config) { c.Web.Enabled = true })
	u, _ := f.Store.CreateUser(context.Background(), "alice", true, false)
	f.AddKey(context.Background(), u, string(gossh.MarshalAuthorizedKey(full.PublicKey())))
	out, err := sshRun(addr, "web-login", full)
	m := regexp.MustCompile(`/-/login\?code=([0-9a-f]+)`).FindStringSubmatch(out)
	if err != nil || m == nil {
		t.Fatalf("web-login: %v %q", err, out)
	}
	if got, err := f.Store.WebLoginUser(context.Background(), m[1]); err != nil || got.ID != u.ID {
		t.Errorf("code is for %v, %v", got, err)
	}
	if out, err := sshRun(addr, "web-login", other); err == nil {
		t.Errorf("an unknown key got a link: %q", out)
	}
	f.Cfg.Web.Enabled = false
	if out, err := sshRun(addr, "web-login", full); err == nil || !strings.Contains(out, "disabled") {
		t.Errorf("with the web UI off: %v %q", err, out)
	}
}
