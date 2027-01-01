package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
	gossh "golang.org/x/crypto/ssh"
)

// webEnv is a server with the web UI enabled (it is off by default).
func webEnv(t *testing.T, mutate func(*config.Config)) *env {
	t.Helper()
	cfg := config.Default()
	cfg.AnonymousRead = true // exercise public and private visibility in this fixture
	cfg.DataDir = t.TempDir()
	cfg.Web.Enabled = true
	if mutate != nil {
		mutate(cfg)
	}
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(web.New(f).Handler())
	cfg.HTTP.PublicURL = srv.URL
	t.Cleanup(func() { srv.Close(); f.Close() })
	u, err := f.Store.CreateUser(context.Background(), "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := f.Store.CreateAccessToken(context.Background(), u.ID, "test")
	return &env{t: t, f: f, srv: srv, token: tok, admin: u}
}

// page fetches a page without credentials, as a browser would.
func (e *env) page(path string) (int, string, http.Header) {
	e.t.Helper()
	resp, err := http.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func (e *env) push(t *testing.T, repo string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	for p, c := range files {
		p = filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "first commit")
	git(t, dir, "remote", "add", "origin", strings.Replace(e.srv.URL, "://", "://x:"+e.token+"@", 1)+"/"+repo+".git")
	git(t, dir, "push", "-q", "origin", "main")
	return dir
}

func TestWebOffByDefault(t *testing.T) {
	t.Parallel()

	e := setup(t)
	if _, body, _ := e.page("/"); !strings.Contains(body, "/api/v1/docs") {
		t.Errorf("/ should stay plain text without web.enabled: %q", body)
	}
	if code, _, _ := e.page("/-/search"); code != 404 {
		t.Errorf("/-/search: %d, want 404", code)
	}
}

func TestWebPages(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	pub, err := e.f.CreateRepo(ctx, e.admin, "admin", "pub", "a public one", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.CreateRepo(ctx, e.admin, "admin", "empty", "", false); err != nil {
		t.Fatal(err)
	}
	dir := e.push(t, "admin/pub", map[string]string{
		"README.md":  "# Hello\n\n<script>alert(1)</script>\n\n[docs](docs/a.md) ![pic](docs/p.svg) <img src=x onerror=alert(1)>\n[bad](javascript:alert(1))\n",
		"main.go":    "package main\n\n/* two\nlines */\nfunc main() { println(\"<b>\") }\n",
		"docs/a.md":  "[up](../main.go)\n",
		"docs/p.svg": `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`,
		"evil.html":  "<script>alert(1)</script>",
		// paths that look like git requests
		"objects/x.txt": "an object", "info/refs": "not refs", "HEAD": "not head",
		"a b#c?.txt": "odd name",
	})
	git(t, dir, "checkout", "-q", "-b", "feat/slash")
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
	git(t, dir, "commit", "-qam", "shorter main")
	git(t, dir, "push", "-q", "origin", "feat/slash")
	sha := git(t, dir, "rev-parse", "HEAD")
	is, err := e.f.CreateIssue(ctx, e.admin, pub, "A <i>bug</i>", "It **breaks** <script>alert(1)</script>")
	if err != nil {
		t.Fatal(err)
	}
	pr, err := e.f.OpenPR(ctx, e.admin, pub, "main", pub, "feat/slash", "Shorten main", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.Comment(ctx, e.admin, pub, pr, &store.Comment{Body: "why this line?", Review: "comment", Path: "main.go", Line: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.CreateRelease(ctx, e.admin, pub, "v1.0", "main", "One", "first *release*"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.SaveWikiPage(ctx, e.admin, pub, forge.WikiEdit{Name: "Home", Content: "see [[Getting Started|start]]"}); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		path string
		code int
		want []string
	}{
		{"/", 200, []string{"admin/", "pub", "a public one"}},
		{"/admin", 200, []string{"in the last year", "/admin/pub"}},
		{"/admin/pub", 200, []string{"first commit", `href="/admin/pub/blob/main/docs/a.md"`, `src="/admin/pub/raw/main/docs/p.svg"`, e.srv.URL + "/admin/pub.git"}},
		{"/admin/pub.git", 200, []string{"first commit"}}, // a pasted clone URL redirects
		{"/admin/empty", 200, []string{"This repository is empty"}},
		{"/admin/pub/tree/feat/slash/docs", 200, []string{"a.md"}},
		{"/admin/pub/blob/main/docs", 200, []string{"a.md"}}, // a directory redirects to its tree
		{"/admin/pub/tree/" + sha, 200, []string{"main.go"}},
		{"/admin/pub/blob/main/main.go", 200, []string{`<span class="s-kw">package</span>`, "&lt;b&gt;", `id="L5"`}},
		{"/admin/pub/blob/main/docs/a.md", 200, []string{`href="/admin/pub/blob/main/main.go"`}},
		{"/admin/pub/blob/main/objects/x.txt", 200, []string{"an object"}},
		{"/admin/pub/blob/main/info/refs", 200, []string{"not refs"}},
		{"/admin/pub/blob/main/HEAD", 200, []string{"not head"}},
		{"/admin/pub/blob/main/a%20b%23c%3F.txt", 200, []string{"odd name"}},
		{"/admin/pub/commits", 200, []string{"first commit"}},
		{"/admin/pub/commits/feat/slash/main.go", 200, []string{"shorter main"}},
		{"/admin/pub/commit/" + sha, 200, []string{"shorter main", `class="add"`, `class="del"`}},
		{"/admin/pub/branches", 200, []string{"feat/slash", "default"}},
		{"/admin/pub/tags", 200, []string{"v1.0"}},
		{"/admin/pub/issues", 200, []string{"A &lt;i&gt;bug&lt;/i&gt;"}},
		{fmt.Sprintf("/admin/pub/issues/%d", is.Number), 200, []string{"<strong>breaks</strong>"}},
		{fmt.Sprintf("/admin/pub/issues/%d", pr.Number), 200, []string{"Shorten main"}}, // redirects to the pull request
		{"/admin/pub/pulls", 200, []string{"Shorten main"}},
		{fmt.Sprintf("/admin/pub/pulls/%d", pr.Number), 200, []string{"No conflicts", "why this line?"}},
		{fmt.Sprintf("/admin/pub/pulls/%d/commits", pr.Number), 200, []string{"shorter main"}},
		{fmt.Sprintf("/admin/pub/pulls/%d/files", pr.Number), 200, []string{`class="cmrow"`, "why this line?"}},
		{"/admin/pub/board", 200, []string{"bug"}},
		{"/admin/pub/runs", 200, []string{"No pipeline has run yet"}},
		{"/admin/pub/releases", 200, []string{"<em>release</em>"}},
		{"/admin/pub/wiki", 200, []string{`href="/admin/pub/wiki/Getting%20Started"`}},
		{"/-/search?q=println", 200, []string{"<mark>println</mark>"}},
		{"/-/search?q=println&in=admin/pub", 200, []string{"<mark>println</mark>"}},
		{"/-/search?q=x", 200, []string{"at least 2 characters"}},
		{"/-/repos", 200, []string{`"name":"admin/pub"`, `"name":"admin/empty"`}},
		{"/-/repos?q=PUBLIC+pub", 200, []string{`[{"name":"admin/pub","description":"a public one","path":"/admin/pub"}]`}},
		{"/-/repos?q=nope", 200, []string{"[]"}},
		{"/nobody", 404, nil}, {"/admin/nope", 404, nil}, {"/admin/pub/tree/nope", 404, nil}, {"/admin/pub/blob/main/nope", 404, nil},
		{"/admin/pub/issues/99", 404, nil}, {"/admin/pub/issues/x", 404, nil}, {"/admin/pub/runs/9", 404, nil},
		{"/admin/pub/commit/HEAD", 404, nil}, {"/admin/pub/commit/--output=x", 404, nil}, {"/admin/pub/wiki/Nope", 404, nil},
	} {
		code, body, h := e.page(c.path)
		if code != c.code {
			t.Errorf("%s: %d, want %d", c.path, code, c.code)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: no %q in the page", c.path, w)
			}
		}
		for _, bad := range []string{"alert(1)</script>", "onerror", "javascript:", "ZgotmplZ"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s: %q in the page", c.path, bad)
			}
		}
		if !strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") {
			t.Errorf("%s: no content security policy", c.path)
		}
	}

	// pushed files are never served as something that runs scripts
	for path, typ := range map[string]string{"evil.html": "text/plain", "docs/p.svg": "image/svg+xml"} {
		_, _, h := e.page("/admin/pub/raw/main/" + path)
		if !strings.HasPrefix(h.Get("Content-Type"), typ) || h.Get("X-Content-Type-Options") != "nosniff" ||
			!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
			t.Errorf("raw %s: %v", path, h)
		}
	}

	for _, a := range []string{"app.css", "app.js", "icon-default.svg", "icon-nord.svg"} {
		if code, body, _ := e.page("/-/assets/" + a); code != 200 || body == "" {
			t.Errorf("asset %s: %d", a, code)
		}
	}

	// git, the API and pushes still work next to it
	git(t, t.TempDir(), "clone", "-q", e.srv.URL+"/admin/pub.git", "a")
	git(t, t.TempDir(), "clone", "-q", e.srv.URL+"/admin/pub", "b")
	if code := e.api("GET", "/api/v1/repos/admin/pub", nil, nil); code != 200 {
		t.Errorf("API: %d", code)
	}
}

// TestWebPrivate: signed out, the web UI never shows private content, and API
// tokens don't change that.
func TestWebPrivate(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	priv, err := e.f.CreateRepo(ctx, e.admin, "admin", "hidden", "topsecret", true)
	if err != nil {
		t.Fatal(err)
	}
	e.push(t, "admin/hidden", map[string]string{"README.md": "topsecret needle"})
	if _, err := e.f.CreateIssue(ctx, e.admin, priv, "topsecret", ""); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/", "/admin", "/-/search?q=needle", "/-/repos", "/-/repos?q=hidden"} {
		if code, body, _ := e.page(p); code != 200 || strings.Contains(body, "topsecret") || strings.Contains(body, "hidden<") || strings.Contains(body, "admin/hidden") {
			t.Errorf("%s: %d, or shows the private repository", p, code)
		}
	}
	for _, p := range []string{"", "/tree/main", "/blob/main/README.md", "/raw/main/README.md", "/commits", "/branches", "/tags", "/issues", "/issues/1",
		"/pulls", "/board", "/runs", "/releases", "/wiki"} {
		req, _ := http.NewRequest("GET", e.srv.URL+"/admin/hidden"+p, nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 404 || strings.Contains(string(b), "topsecret") {
			t.Errorf("/admin/hidden%s: %d, want 404", p, resp.StatusCode)
		}
	}
	if code, _, _ := e.page("/-/search?q=needle&in=admin/hidden"); code != 404 {
		t.Errorf("search in a private repository: %d, want 404", code)
	}

	// a private instance shows only the sign-in page, not even which users exist
	e.f.Cfg.AnonymousRead = false
	for _, p := range []string{"/", "/admin", "/nobody", "/admin/hidden", "/-/search?q=needle", "/-/repos?q=hidden"} {
		if code, body, _ := e.page(p); code != 200 || !strings.Contains(body, "web-login") || strings.Contains(body, "topsecret") {
			t.Errorf("private instance, %s: %d, want the sign-in page", p, code)
		}
	}
}

func TestTUIDisabled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	known, _ := newKey(t, dir, "known")
	unknown, _ := newKey(t, dir, "unknown")
	f, addr := startSSH(t, func(c *config.Config) {
		c.TUI.Enabled = false
		c.Web.Enabled = true
		c.AnonymousRead = false
		c.AllowRegistration = true
	})
	// signing up happens in the TUI, so there is nothing for unknown keys to do
	if _, err := sshRun(addr, "help", unknown); err == nil {
		t.Error("an unknown key was let in on an instance where it can't register")
	}
	u, _ := f.Store.CreateUser(context.Background(), "alice", true, false)
	f.AddKey(context.Background(), u, string(gossh.MarshalAuthorizedKey(known.PublicKey())))
	out, err := sshShell(addr, known)
	if err == nil || !strings.Contains(out, "terminal UI is disabled") || !strings.Contains(out, f.Cfg.HTTP.PublicURL) {
		t.Errorf("interactive session: %v, %q", err, out)
	}
	if out, err := sshRun(addr, "repo create app", known); err != nil {
		t.Errorf("commands should still work: %v %s", err, out)
	}
}
