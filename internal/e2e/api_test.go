package e2e

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
)

// apiEnv is a server with a private repository that has a branch to merge, and
// people with every kind of access to it.
type apiEnv struct {
	*testing.T
	f      *forge.Forge
	url    string
	tokens map[string]string // by user; "" is nobody
	r      *store.Repo
}

const repoAPI = "/api/v1/repos/owner/app"

func newAPIEnv(t *testing.T) *apiEnv {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(web.New(f).Handler())
	cfg.HTTP.PublicURL = srv.URL
	t.Cleanup(func() { srv.Close(); f.Close() })
	a := &apiEnv{T: t, f: f, url: srv.URL, tokens: map[string]string{"": ""}}
	ctx := context.Background()
	users := map[string]*store.User{}
	for _, name := range []string{"root", "owner", "writer", "reader", "stranger"} {
		if users[name], err = f.Store.CreateUser(ctx, name, name == "root", false); err != nil {
			t.Fatal(err)
		}
		if a.tokens[name], err = f.Store.CreateAccessToken(ctx, users[name].ID, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if a.r, err = f.CreateRepo(ctx, users["owner"], "", "app", "", true); err != nil {
		t.Fatal(err)
	}
	a.call("owner", "PUT", repoAPI+"/collaborators/writer", `{"role":"write"}`, 204, nil)
	a.call("owner", "PUT", repoAPI+"/collaborators/reader", `{"role":"read"}`, 204, nil)
	g, sig := f.Git(a.r), gitx.Signature{Name: "o", Email: "o@x"}
	base, err := g.WriteFiles(ctx, "main", map[string][]byte{"a.txt": []byte("one\n")}, "one", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, "refs/heads/feat", base, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteFiles(ctx, "feat", map[string][]byte{"a.txt": []byte("two\n")}, "two", sig, base); err != nil {
		t.Fatal(err)
	}
	return a
}

func (a *apiEnv) call(user, method, path, body string, want int, out any) []byte {
	a.Helper()
	req, err := http.NewRequest(method, a.url+path, strings.NewReader(body))
	if err != nil {
		a.Fatal(err)
	}
	if tok := a.tokens[user]; tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		a.Fatal(err)
	}
	if resp.StatusCode != want {
		a.Fatalf("%s %s %s as %q: %d, want %d: %s", method, path, body, user, resp.StatusCode, want, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			a.Fatalf("%s %s: %v in %s", method, path, err, b)
		}
	}
	return b
}

// refused: strangers don't learn that the repository exists, and who can see
// it but not do this is told so.
func (a *apiEnv) refused(method, path, body string, forbidden ...string) {
	a.Helper()
	a.call("stranger", method, path, body, 404, nil)
	for _, u := range forbidden {
		a.call(u, method, path, body, 403, nil)
	}
}

type apiIssue struct {
	Number      int64
	Title       string
	Body        string
	State       string
	Author      string
	Labels      []string
	Comments    int
	PullRequest *struct {
		HeadBranch string `json:"head_branch"`
		HeadSHA    string `json:"head_sha"`
	} `json:"pull_request"`
}

func TestAPIIssues(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	issues := repoAPI + "/issues"
	a.refused("POST", issues, `{"title":"x"}`)
	var i apiIssue
	a.call("reader", "POST", issues, `{"title":"broken","body":"since today"}`, 201, &i)
	a.call("owner", "POST", issues, `{"title":"other"}`, 201, nil)
	if i.Number != 1 || i.Title != "broken" || i.Author != "reader" || i.State != "open" {
		t.Errorf("created: %+v", i)
	}
	one := issues + "/1"
	a.refused("GET", one, "")
	a.refused("PATCH", one, `{"title":"x"}`)
	a.call("reader", "PATCH", issues+"/2", `{"title":"not mine"}`, 403, nil)
	a.call("writer", "PATCH", one, `{"title":"very broken","labels":["bug"]}`, 200, &i)
	if i.Title != "very broken" || i.Body != "since today" || strings.Join(i.Labels, ",") != "bug" {
		t.Errorf("edited: %+v", i)
	}
	a.call("reader", "PATCH", one, `{"state":"merged"}`, 400, nil)
	a.call("reader", "PATCH", one, `{"state":"closed"}`, 200, &i)
	if i.State != "closed" {
		t.Errorf("closed: %+v", i)
	}
	numbers := func(query string) string {
		t.Helper()
		var l []apiIssue
		a.call("reader", "GET", issues+query, "", 200, &l)
		var s []string
		for _, i := range l {
			s = append(s, fmt.Sprint(i.Number))
		}
		return strings.Join(s, ",")
	}
	for query, want := range map[string]string{"": "2", "?state=closed": "1", "?state=all": "2,1", "?state=all&q=very": "1",
		"?state=all&limit=1&page=2": "1", "?state=all&limit=1&page=3": ""} {
		if got := numbers(query); got != want {
			t.Errorf("issues%s: %q, want %q", query, got, want)
		}
	}
	a.call("reader", "GET", issues+"?limit=0", "", 400, nil)
	a.call("reader", "GET", issues+"/99", "", 404, nil)
	a.call("reader", "GET", issues+"/x", "", 400, nil)

	comments := one + "/comments"
	a.refused("POST", comments, `{"body":"x"}`)
	a.refused("GET", comments, "")
	a.call("reader", "POST", comments, `{"body":"here too"}`, 201, nil)
	var cs []struct{ Author, Body, Review string }
	a.call("writer", "GET", comments, "", 200, &cs)
	if len(cs) != 1 || cs[0].Author != "reader" || cs[0].Body != "here too" || cs[0].Review != "" {
		t.Errorf("comments: %+v", cs)
	}
	a.call("reader", "GET", one, "", 200, &i)
	if i.Comments != 1 {
		t.Errorf("comment count: %+v", i)
	}
	a.call("reader", "GET", repoAPI+"/pulls/1", "", 404, nil) // an issue isn't a pull request

	// the owner watches the repository
	var ns []struct {
		Repo, Actor, Summary string
		Read                 *bool
	}
	a.call("", "GET", "/api/v1/notifications", "", 401, nil)
	a.call("owner", "GET", "/api/v1/notifications", "", 200, &ns)
	if len(ns) == 0 || ns[0].Repo != "owner/app" || ns[0].Actor != "reader" || ns[0].Read == nil {
		t.Errorf("notifications: %+v", ns)
	}
	if b := a.call("stranger", "GET", "/api/v1/notifications", "", 200, nil); strings.Contains(string(b), "app") {
		t.Errorf("a stranger's notifications: %s", b)
	}
}

func TestAPIReviews(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	pulls := repoAPI + "/pulls"
	a.refused("POST", pulls, `{"title":"two","head":"feat","base":"main"}`)
	var pr apiIssue
	a.call("writer", "POST", pulls, `{"title":"two","head":"feat","base":"main"}`, 201, &pr)
	if pr.Number != 1 || pr.PullRequest == nil || pr.PullRequest.HeadBranch != "feat" {
		t.Fatalf("created: %+v", pr)
	}
	a.call("owner", "PUT", repoAPI+"/protections/main", `{"push":"none","required_approvals":1}`, 200, nil)
	reviews, comments, merge := pulls+"/1/reviews", pulls+"/1/comments", pulls+"/1/merge"
	if b := a.call("writer", "GET", pulls+"/1", "", 200, nil); !bytes.Contains(b, []byte(`"needs 1 approval`)) {
		t.Fatalf("blockers: %s", b)
	}
	a.refused("POST", reviews, `{"event":"approve"}`)
	a.refused("POST", merge, `{}`, "reader")
	a.call("owner", "POST", reviews, `{"event":"applaud"}`, 400, nil)
	a.call("owner", "POST", merge, `{}`, 400, nil)
	a.call("owner", "POST", reviews, `{"event":"changes","body":"why two?"}`, 201, nil)
	a.call("owner", "POST", comments, `{"body":"this line","path":"a.txt","line":1}`, 201, nil)
	var cs []struct {
		Author, Body, Review, Path string
		Line                       int
	}
	a.call("reader", "GET", comments, "", 200, &cs)
	if len(cs) != 2 || cs[0].Review != "changes" || cs[1].Review != "comment" || cs[1].Path != "a.txt" || cs[1].Line != 1 {
		t.Errorf("comments: %+v", cs)
	}
	a.call("writer", "POST", merge, `{}`, 400, nil)
	// only the commit that was looked at is approved and merged
	const old = `"head_sha":"1111111111111111111111111111111111111111"`
	a.call("owner", "POST", reviews, `{"event":"approve",`+old+`}`, 409, nil)
	a.call("writer", "POST", merge, `{}`, 400, nil)
	head := `"head_sha":"` + pr.PullRequest.HeadSHA + `"`
	a.call("owner", "POST", reviews, `{"event":"approve",`+head+`}`, 201, nil)
	a.call("writer", "POST", merge, `{`+old+`}`, 409, nil)
	a.call("writer", "POST", merge, `{`+head+`}`, 200, nil)
	var got struct{ Pull apiIssue }
	a.call("reader", "GET", pulls+"/1", "", 200, &got)
	if got.Pull.State != "merged" || got.Pull.Comments != 3 {
		t.Errorf("after the merge: %+v", got)
	}
}

func TestAPIReleases(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	releases := repoAPI + "/releases"
	a.refused("GET", releases, "")
	a.refused("POST", releases, `{"tag":"one"}`, "reader")
	a.call("writer", "POST", releases, `{"title":"no tag"}`, 400, nil)
	a.call("writer", "POST", releases, `{"tag":"one","target":"nowhere"}`, 404, nil)
	a.call("writer", "POST", releases, `{"tag":"one","target":"feat","title":"First","notes":"new"}`, 201, nil)
	var rs []struct{ Tag, Title, Notes, Author string }
	a.call("reader", "GET", releases, "", 200, &rs)
	if len(rs) != 1 || rs[0].Tag != "one" || rs[0].Title != "First" || rs[0].Notes != "new" || rs[0].Author != "writer" {
		t.Errorf("releases: %+v", rs)
	}
	ctx, g := context.Background(), a.f.Git(a.r)
	tag, err := g.ResolveRef(ctx, "refs/tags/one")
	feat, _ := g.ResolveRef(ctx, "refs/heads/feat")
	if err != nil || tag != feat {
		t.Errorf("tag at %s, %v; want %s", tag, err, feat)
	}
}

func TestAPIBoardColumns(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	columns := repoAPI + "/board/columns"
	type board struct {
		Columns []struct {
			ID   int64
			Name string
			Done bool
		}
	}
	names := func(b board) string {
		var s []string
		for _, c := range b.Columns {
			s = append(s, c.Name)
		}
		return strings.Join(s, ",")
	}
	var b board
	a.call("reader", "GET", repoAPI+"/board", "", 200, &b)
	before := names(b)
	a.refused("POST", columns, `{"name":"Review"}`, "reader")
	var c struct{ ID int64 }
	a.call("writer", "POST", columns, `{"name":"Review"}`, 201, &c)
	a.call("writer", "POST", columns, `{"name":""}`, 400, nil)
	one := fmt.Sprintf("%s/%d", columns, c.ID)
	a.refused("PATCH", one, `{"name":"x"}`, "reader")
	a.refused("DELETE", one, "", "reader")
	a.call("writer", "PATCH", one, `{"name":"Checking","position":1}`, 200, &b)
	if got := names(b); got != "Checking,"+before {
		t.Errorf("columns %s, want Checking,%s", got, before)
	}
	a.call("writer", "PATCH", columns+"/9999", `{"name":"x"}`, 404, nil)
	a.call("writer", "DELETE", one, "", 204, nil)
	a.call("reader", "GET", repoAPI+"/board", "", 200, &b)
	if got := names(b); got != before {
		t.Errorf("columns %s, want %s", got, before)
	}
}

func TestAPIMirrors(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	mirrors := repoAPI + "/mirrors"
	const body = `{"url":"https://example.com/x.git","username":"bot","password":"hunter2","interval":"8h"}`
	a.refused("POST", mirrors, body, "writer", "reader")
	a.refused("GET", mirrors, "", "writer", "reader")
	type mirror struct {
		ID                                 int64
		Direction, URL, Username, Interval string
	}
	var m mirror
	a.call("owner", "POST", mirrors, body, 201, &m)
	if m.Direction != "push" || m.URL != "https://example.com/x.git" || m.Username != "bot" || m.Interval != "8h" {
		t.Errorf("created: %+v", m)
	}
	a.call("owner", "POST", mirrors, `{"url":"file:///etc"}`, 400, nil)
	a.call("owner", "POST", mirrors, `{"url":"https://example.com/y.git","interval":"soon"}`, 400, nil)
	one := fmt.Sprintf("%s/%d", mirrors, m.ID)
	a.refused("PATCH", one, `{"interval":"1h"}`, "writer")
	a.refused("POST", one+"/sync", "", "writer")
	a.refused("DELETE", one, "", "writer")
	a.call("owner", "PATCH", one, `{"interval":"24h"}`, 200, &m)
	if m.Interval != "24h" && m.Interval != "1d" || m.URL != "https://example.com/x.git" || m.Username != "bot" {
		t.Errorf("changed: %+v", m)
	}
	a.call("owner", "POST", one+"/sync", "", 202, nil) // no loop runs here that would connect
	if b := a.call("owner", "GET", mirrors, "", 200, nil); bytes.Contains(b, []byte("hunter2")) || !bytes.Contains(b, []byte("example.com/x.git")) {
		t.Errorf("list: %s", b)
	}
	// another repository's mirror can't be reached through one's own
	a.call("stranger", "POST", "/api/v1/repos", `{"name":"mine"}`, 201, nil)
	theirs := fmt.Sprintf("/api/v1/repos/stranger/mine/mirrors/%d", m.ID)
	a.call("stranger", "PATCH", theirs, `{"interval":"1h"}`, 404, nil)
	a.call("stranger", "POST", theirs+"/sync", "", 404, nil)
	a.call("stranger", "DELETE", theirs, "", 404, nil)
	a.call("owner", "DELETE", one, "", 204, nil)
	a.call("owner", "DELETE", one, "", 404, nil)
}

// TestAPIArtifacts: also that ids of another repository's artifacts and logs
// are of no use.
func TestAPIArtifacts(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	ctx := context.Background()
	run, err := a.f.Store.CreateRun(ctx, &store.Run{RepoID: a.r.ID, Pipeline: "ci", Trigger: "push"}, 0, []store.NewJob{{Key: "build", Name: "build", Spec: "{}"}})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := a.f.Store.Jobs(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	job := jobs[0].ID
	p := filepath.Join(a.f.ArtifactDir(job), "out.txt")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.f.Store.AddArtifact(ctx, &store.Artifact{JobID: job, Name: "out.txt", Path: p, Size: 7}); err != nil {
		t.Fatal(err)
	}
	if err := a.f.Logs.Append(job, []byte("output")); err != nil {
		t.Fatal(err)
	}
	list := fmt.Sprintf("%s/runs/%d/artifacts", repoAPI, run.Number)
	a.refused("GET", list, "")
	var as []struct {
		ID   int64
		Name string
		Size int64
	}
	a.call("reader", "GET", list, "", 200, &as)
	if len(as) != 1 || as[0].Name != "out.txt" || as[0].Size != 7 {
		t.Fatalf("artifacts: %+v", as)
	}
	one, log := fmt.Sprintf("/artifacts/%d", as[0].ID), fmt.Sprintf("/jobs/%d/log", job)
	a.refused("GET", repoAPI+one, "")
	a.refused("GET", repoAPI+log, "")
	if b := a.call("reader", "GET", repoAPI+one, "", 200, nil); string(b) != "content" {
		t.Errorf("artifact: %q", b)
	}
	if b := a.call("reader", "GET", repoAPI+log, "", 200, nil); string(b) != "output" {
		t.Errorf("log: %q", b)
	}
	var repo struct {
		KeepLogDays      int `json:"keep_log_days"`
		KeepArtifactDays int `json:"keep_artifact_days"`
		Artifacts        *struct {
			Count int
			Bytes int64
			Limit int64 `json:"limit_bytes"`
		}
	}
	a.refused("PATCH", repoAPI, `{"keep_artifact_days":7}`)
	a.call("writer", "PATCH", repoAPI, `{"keep_artifact_days":7}`, 403, nil)
	a.call("owner", "PATCH", repoAPI, `{"keep_artifact_days":181}`, 400, nil)
	a.call("owner", "PATCH", repoAPI, `{"keep_artifact_days":7}`, 200, nil)
	a.call("owner", "PATCH", repoAPI, `{"keep_log_days":30}`, 200, nil)
	a.call("reader", "GET", repoAPI, "", 200, &repo)
	if repo.KeepLogDays != 30 || repo.KeepArtifactDays != 7 || repo.Artifacts == nil || repo.Artifacts.Count != 1 || repo.Artifacts.Bytes != 7 || repo.Artifacts.Limit != 10<<30 {
		t.Errorf("repository: %+v, %+v", repo, repo.Artifacts)
	}
	a.call("stranger", "POST", "/api/v1/repos", `{"name":"mine"}`, 201, nil)
	a.call("stranger", "GET", "/api/v1/repos/stranger/mine"+one, "", 404, nil)
	a.call("stranger", "GET", "/api/v1/repos/stranger/mine"+log, "", 404, nil)
}

func TestAPIOrgsForksSecrets(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	a.call("", "POST", "/api/v1/orgs", `{"name":"acme"}`, 401, nil)
	a.call("owner", "POST", "/api/v1/orgs", `{"name":"acme","full_name":"Acme Inc."}`, 201, nil)
	a.call("reader", "POST", "/api/v1/orgs", `{"name":"acme"}`, 400, nil)
	type org struct{ Name, Role string }
	var os []org
	a.call("owner", "GET", "/api/v1/user/orgs", "", 200, &os)
	if len(os) != 1 || os[0] != (org{"acme", "owner"}) {
		t.Errorf("the owner's organizations: %+v", os)
	}
	a.call("reader", "GET", "/api/v1/user/orgs?all=true", "", 200, &os)
	if len(os) != 0 {
		t.Errorf("all organizations, for somebody who isn't an admin: %+v", os)
	}
	a.call("root", "GET", "/api/v1/user/orgs?all=true", "", 200, &os)
	if len(os) != 1 || os[0].Role != "" {
		t.Errorf("all organizations: %+v", os)
	}
	a.call("", "GET", "/api/v1/user/orgs", "", 401, nil)

	// an email address is for the person and admins
	ctx := context.Background()
	owner, err := a.f.Store.UserByName(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.f.UpdateProfile(ctx, owner, owner, "", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	for user, shown := range map[string]bool{"owner": true, "root": true, "reader": false} {
		if b := a.call(user, "GET", "/api/v1/users/owner", "", 200, nil); bytes.Contains(b, []byte("owner@example.com")) != shown {
			t.Errorf("%s sees %s", user, b)
		}
	}
	a.call("owner", "GET", "/api/v1/users/nobody", "", 404, nil)

	a.refused("POST", repoAPI+"/forks", `{}`)
	a.call("reader", "POST", repoAPI+"/forks", `{"owner":"acme"}`, 403, nil)
	var fork struct {
		FullName string `json:"full_name"`
		Private  bool
	}
	a.call("reader", "POST", repoAPI+"/forks", `{}`, 201, &fork)
	if fork.FullName != "reader/app" || !fork.Private {
		t.Errorf("fork: %+v", fork)
	}
	a.call("stranger", "GET", "/api/v1/repos/reader/app", "", 404, nil)

	secrets := repoAPI + "/secrets"
	a.call("owner", "PUT", secrets+"/TOKEN", `{"value":"hunter2"}`, 204, nil)
	a.refused("GET", secrets, "", "writer")
	a.refused("DELETE", secrets+"/TOKEN", "", "writer")
	a.call("owner", "PUT", "/api/v1/users/owner/secrets/SHARED", `{"value":"hunter2"}`, 204, nil)
	a.call("writer", "GET", "/api/v1/users/owner/secrets", "", 403, nil)
	a.call("writer", "DELETE", "/api/v1/users/owner/secrets/SHARED", "", 403, nil)
	for _, l := range []string{secrets, "/api/v1/users/owner/secrets"} {
		if b := a.call("owner", "GET", l, "", 200, nil); bytes.Contains(b, []byte("hunter2")) || !bytes.Contains(b, []byte("SHARED")) {
			t.Errorf("%s: %s", l, b)
		}
	}
	a.call("owner", "DELETE", secrets+"/TOKEN", "", 204, nil)
	a.call("owner", "DELETE", "/api/v1/users/owner/secrets/SHARED", "", 204, nil)
	if b := a.call("owner", "GET", secrets, "", 200, nil); strings.TrimSpace(string(b)) != "[]" {
		t.Errorf("after deleting them: %s", b)
	}
}

func TestAPIManagement(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	a.call("reader", "POST", "/api/v1/users", `{"name":"new"}`, 403, nil)
	a.call("root", "POST", "/api/v1/users", `{"name":"new"}`, 201, nil)
	a.call("owner", "POST", "/api/v1/orgs", `{"name":"devs"}`, 201, nil)
	const members = "/api/v1/orgs/devs/members"
	a.call("stranger", "GET", members, "", 403, nil)
	a.call("owner", "PUT", members+"/new", `{"role":"member"}`, 204, nil)
	if b := a.call("owner", "GET", members, "", 200, nil); !bytes.Contains(b, []byte(`"name": "new"`)) {
		t.Fatalf("members: %s", b)
	}
	a.call("owner", "DELETE", members+"/new", "", 204, nil)
	a.call("root", "DELETE", "/api/v1/users/new", "", 204, nil)
	a.call("root", "POST", "/api/v1/runners", `{"name":"worker"}`, 201, nil)
	a.call("writer", "DELETE", "/api/v1/runners/worker", "", 403, nil)
	a.call("root", "DELETE", "/api/v1/runners/worker", "", 204, nil)
	const keys = "/api/v1/user/ssh-keys"
	for _, name := range []string{"first", "second"} {
		a.call("reader", "POST", keys, fmt.Sprintf(`{"key":%q,"access":"full"}`, pubKey(t, name)), 204, nil)
	}
	var list []struct{ ID int64 }
	a.call("reader", "GET", keys, "", 200, &list)
	if len(list) != 2 {
		t.Fatal(list)
	}
	path := fmt.Sprintf("%s/%d", keys, list[0].ID)
	a.call("reader", "PATCH", path, `{"access":"git-read"}`, 204, nil)
	a.call("reader", "DELETE", path, "", 204, nil)
	a.call("reader", "PUT", repoAPI+"/watch", "", 204, nil)
	a.call("reader", "DELETE", repoAPI+"/watch", "", 204, nil)
	a.call("reader", "POST", "/api/v1/notifications/read", "", 204, nil)
	a.call("reader", "GET", repoAPI+"/ci/lint", "", 200, nil)
	a.call("writer", "POST", repoAPI+"/releases", `{"tag":"one","target":"feat"}`, 201, nil)
	for _, p := range []string{"/releases/one", "/tags/one", "/branches/feat"} {
		a.refused("DELETE", repoAPI+p, "", "reader")
		a.call("writer", "DELETE", repoAPI+p, "", 204, nil)
	}
	owner, _ := a.f.Store.UserByName(t.Context(), "owner")
	grant, err := forge.GrantFrom("admin", "owner/app")
	if err != nil {
		t.Fatal(err)
	}
	token, err := a.f.CreateToken(t.Context(), owner, forge.TokenSpec{Name: "limited", Grant: grant})
	if err != nil {
		t.Fatal(err)
	}
	a.tokens["limited"] = token
	a.call("limited", "GET", keys, "", 403, nil)
	a.call("limited", "GET", repoAPI+"/ci/lint", "", 403, nil)
}
