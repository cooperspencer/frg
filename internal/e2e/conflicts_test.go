package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
)

// conflictingPR opens a pull request in admin/app whose branch and main both
// changed main.go (twice) and logo.bin.
func (e *env) conflictingPR(t *testing.T) (*store.Repo, *store.Issue) {
	t.Helper()
	ctx := context.Background()
	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	old := map[string]bool{}
	save := func(branch, newBranch, path, content string) {
		t.Helper()
		x := forge.FileEdit{Branch: branch, NewBranch: newBranch, Path: path, Content: []byte(content)}
		if old[path] {
			x.OldPath = path
		}
		old[path] = true
		if _, err := e.f.EditFile(ctx, e.admin, r, x); err != nil {
			t.Fatal(err)
		}
	}
	code := func(a, b string) string {
		return "package main\n\n\tvar a = " + a + "\n" + strings.Repeat("// between\n", 20) + "\tvar b = " + b + "\n"
	}
	save("main", "", "main.go", code("1", "1"))
	save("main", "", "logo.bin", "\x00old")
	save("main", "feat", "main.go", code("<2>", "2"))
	save("feat", "", "logo.bin", "\x00feat")
	pr, err := e.f.OpenPR(ctx, e.admin, r, "main", r, "feat", "Change", "")
	if err != nil {
		t.Fatal(err)
	}
	save("main", "", "main.go", code("3", "3"))
	save("main", "", "logo.bin", "\x00main!")
	return r, pr
}

func (e *env) content(r *store.Repo, rev, path string) string {
	b, _, err := e.f.Git(r).Blob(context.Background(), rev, path, 1<<20)
	if err != nil {
		e.t.Error(err)
	}
	return string(b)
}

func TestWebConflicts(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	r, pr := e.conflictingPR(t)
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	a, b, out := e.signIn(t, e.admin), e.signIn(t, bob), e.browser(t)
	at := fmt.Sprintf("/admin/app/pulls/%d", pr.Number)

	has(t, "link", a.ok("pull request", 200, "")(a.get(at)), `href="`+at+`/conflicts"`)
	hasNot(t, "link of others", b.ok("pull request", 200, "")(b.get(at)), at+"/conflicts")
	if _, body, where := out.get(at + "/conflicts"); strings.Contains(body, "var a") || !strings.Contains(where, "login") {
		t.Errorf("signed out: at %s", where)
	}
	page := a.ok("conflicts", 200, "")(a.get(at + "/conflicts"))
	has(t, "conflicts", page, "Conflict 1 of 2", "Conflict 2 of 2", "var a = &lt;2&gt;", "var b = 3", `name="use_1_1" value="base+head"`,
		"not a text file", "12 lines without conflicts", "&lt;&lt;&lt;&lt;&lt;&lt;&lt; feat", "Commit to feat")
	has(t, "conflicts of others", b.ok("read only", 200, "")(b.get(at+"/conflicts")), `class="cf-all" disabled`, "You need write access")

	st, err := e.f.PRStatus(ctx, r, pr)
	if err != nil {
		t.Fatal(err)
	}
	form := func(kv ...string) []string {
		return append([]string{"head", st.HeadSHA, "base", st.BaseSHA, "path_0", "logo.bin", "path_1", "main.go", "text_1", "whole", "text_1_0", "\tmine\r\n\tsecond\r\n", "text_1_1", "", "use_1", ""}, kv...)
	}
	b.ok("without write access", 403, "")(b.postFiles(at+"/conflicts", "files", nil, form("use_0", "base", "use_1_0", "head", "use_1_1", "head")...))
	// what was chosen and typed stays when something is missing
	page = a.ok("undecided", 422, "")(a.postFiles(at+"/conflicts", "files", nil, form("use_0", "base", "use_1_0", "text")...))
	has(t, "undecided", page, "main.go, conflict 2", `name="use_0" value="base" checked`, `name="use_1_0" value="text" checked`, "\tmine\n\tsecond\n")
	a.ok("done", 200, at)(a.postFiles(at+"/conflicts", "files", nil, form("use_0", "base", "use_1_0", "text", "use_1_1", "head+base")...))
	want := "package main\n\n\tmine\n\tsecond\n" + strings.Repeat("// between\n", 20) + "\tvar b = 2\n\tvar b = 3\n"
	if got := e.content(r, "feat", "main.go"); got != want {
		t.Errorf("main.go: %q", got)
	}
	if got := e.content(r, "feat", "logo.bin"); got != "\x00main!" {
		t.Errorf("logo.bin: %q", got)
	}
	page = a.ok("pull request", 200, "")(a.get(at))
	has(t, "afterwards", page, "No conflicts", "Merge pull request")
	hasNot(t, "afterwards", page, "/conflicts")
	has(t, "again", a.ok("conflicts", 200, "")(a.get(at+"/conflicts")), "There are no conflicts")
	a.ok("sent twice", 409, "")(a.postFiles(at+"/conflicts", "files", nil, form("use_0", "base", "use_1_0", "head", "use_1_1", "head")...))
	a.ok("no pull request", 404, "")(a.get("/admin/app/pulls/99/conflicts"))
}

func TestConflictsAPIAndCLI(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	r, pr := e.conflictingPR(t)
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := e.f.Store.CreateAccessToken(ctx, bob.ID, "t")
	path := fmt.Sprintf("/api/v1/repos/admin/app/pulls/%d/conflicts", pr.Number)
	var got struct {
		HeadSHA string `json:"head_sha"`
		BaseSHA string `json:"base_sha"`
		Blocked string
		Files   []struct {
			Path, Note, Text string
			Head             struct {
				Exists bool
				Size   int
			}
			Conflicts []struct {
				Line       int
				Head, Base string
			}
		}
	}
	if code := e.api("GET", path, nil, &got); code != 200 || got.Blocked != "" || len(got.Files) != 2 || got.Files[0].Note == "" || got.Files[0].Head.Size != 5 ||
		len(got.Files[1].Conflicts) != 2 || got.Files[1].Conflicts[0].Line != 3 || got.Files[1].Conflicts[0].Base != "\tvar a = 3\n" || !strings.Contains(got.Files[1].Text, ">>>>>>> main\n") {
		t.Fatalf("conflicts: %d %+v", code, got)
	}
	if code, _ := (&httpClient{e.srv, ""}).do("GET", path, nil); code != 401 && code != 404 {
		t.Errorf("signed out: %d", code)
	}
	type m = map[string]any
	body := m{"head_sha": got.HeadSHA, "base_sha": got.BaseSHA, "files": []m{
		{"path": "logo.bin", "use": "head"}, {"path": "main.go", "conflicts": []m{{"use": "base"}, {"use": "text", "text": "\tvar b = 4"}}}}}
	js, _ := json.Marshal(body)
	if code, _ := (&httpClient{e.srv, bobTok}).do("POST", path, js); code != 403 {
		t.Errorf("without write access: %d", code)
	}
	if code := e.api("POST", path, m{"head_sha": got.BaseSHA, "base_sha": got.BaseSHA}, nil); code != 409 {
		t.Errorf("another head: %d", code)
	}
	if code := e.api("POST", path, m{"head_sha": got.HeadSHA, "base_sha": got.BaseSHA}, nil); code != 400 {
		t.Errorf("nothing decided: %d", code)
	}
	var done struct{ SHA string }
	if code := e.api("POST", path, body, &done); code != 200 || len(done.SHA) != 40 {
		t.Fatalf("resolve: %d %+v", code, done)
	}
	if text := e.content(r, "feat", "main.go"); !strings.Contains(text, "var a = 3\n") || !strings.HasSuffix(text, "\tvar b = 4") {
		t.Errorf("main.go: %q", text)
	}

	// main changes the same places again
	for _, f := range [][2]string{{"main.go", "package other\n"}, {"logo.bin", "\x00again"}} {
		if _, err := e.f.EditFile(ctx, e.admin, r, forge.FileEdit{Branch: "main", OldPath: f[0], Path: f[0], Content: []byte(f[1])}); err != nil {
			t.Fatal(err)
		}
	}
	num := fmt.Sprint(pr.Number)
	cli := func(u *store.User, in string, args ...string) (int, string) {
		var out bytes.Buffer
		c := &sshd.CLI{F: e.f, User: u, In: strings.NewReader(in), Out: &out, Err: &out, Ctx: ctx}
		code := c.Run(append([]string{"pr"}, args...))
		return code, out.String()
	}
	_, view := cli(e.admin, "", "conflicts", "admin/app", num)
	has(t, "pr conflicts", view, done.SHA, "logo.bin: not a text file", "<<<<<<< feat", ">>>>>>> main")
	if code, out := cli(e.admin, "", "resolve", "--keep-base", "logo.bin", "admin/app", num); code == 0 || !strings.Contains(out, "main.go") {
		t.Errorf("one is missing: %d %s", code, out)
	}
	if code, out := cli(e.admin, "", "resolve", "--keep-base", "logo.bin", "--keep-head", "main.go", "--head", got.HeadSHA, "admin/app", num); code == 0 {
		t.Errorf("an old head: %s", out)
	}
	if code, out := cli(bob, "", "resolve", "--keep-base", "logo.bin", "--keep-head", "main.go", "admin/app", num); code == 0 {
		t.Errorf("without write access: %s", out)
	}
	if code, out := cli(e.admin, "package stdin\n", "resolve", "--keep-base", "logo.bin", "--stdin", "main.go", "--head", done.SHA, "admin/app", num); code != 0 {
		t.Errorf("resolve: %s", out)
	}
	if text := e.content(r, "feat", "main.go"); text != "package stdin\n" {
		t.Errorf("main.go: %q", text)
	}
	if code, out := cli(e.admin, "", "conflicts", "admin/app", num); code != 0 || !strings.Contains(out, "no conflicts") {
		t.Errorf("afterwards: %d %s", code, out)
	}
}
