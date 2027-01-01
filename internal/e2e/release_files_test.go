package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
)

const releasePipeline = `name: release
on:
  push:
    branches: [main]
    tags: ["v*"]
  manual: true
jobs:
  publish:
    image: alpine
    runs-on: [shell]
    steps:
      - mkdir -p dist
      - printf one > dist/app-linux
      - printf two > dist/app-mac
      - printf one > dist/app-copy
    packages:
      - type: generic
        files: ["dist/*"]
        replace: true
    release: true
`

type apiRelease struct {
	Tag, Title, Notes, Author string
	Files                     []struct {
		Name, SHA256, Package, Version, URL string
		Size                                int64
	}
}

// TestReleaseFiles: a tag's pipeline publishes the release with its files, and
// every interface shows them to those who can read the repository.
func TestReleaseFiles(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) {
		c.CI.RunnerRepos = map[string][]string{"test-shell": {"admin/app"}}
	})
	ctx, f := context.Background(), e.f
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", true)
	must(err)
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	must(err)
	bobTok, err := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	must(err)
	must(f.Store.SetCollaborator(ctx, r.ID, bob.ID, "read"))
	eve, err := f.Store.CreateUser(ctx, "eve", false, false)
	must(err)
	e.startRunner(t, "shell")

	dir := e.push(t, "admin/app", map[string]string{".frg.yml": releasePipeline})
	// a pipeline of a branch runs the same job, and publishes no release
	e.waitRun("admin/app", 1, "success")
	if rs, _ := f.Store.Releases(ctx, r.ID); len(rs) != 0 {
		t.Fatalf("a branch has a release: %+v", rs[0])
	}

	git(t, dir, "tag", "-a", "v1.2.0", "-m", "The first one", "-m", "With *many* things")
	git(t, dir, "push", "-q", "origin", "v1.2.0")
	run := e.waitRun("admin/app", 2, "success", "failure")
	if log := e.jobLog("admin/app", run.Jobs[0].ID); run.Status != "success" || !strings.Contains(log, "published release v1.2.0") {
		t.Fatalf("%s, the log should mention the release:\n%s", run.Status, log)
	}

	// API: also for those who can only read
	var rel apiRelease
	at := "/api/v1/repos/admin/app/releases"
	if code := e.apiAs(bobTok, "GET", at+"/v1.2.0", nil, &rel); code != 200 {
		t.Fatalf("release: %d", code)
	}
	if rel.Title != "The first one" || rel.Notes != "With *many* things" || rel.Author != "admin" || len(rel.Files) != 3 {
		t.Fatalf("release: %+v", rel)
	}
	linux := rel.Files[1]
	if linux.Name != "app-linux" || linux.Size != 3 || linux.Package != "admin/app" || linux.Version != "1.2.0" ||
		linux.SHA256 != "7692c3ad3540bb803c020b3aee66cd8887123234ea0c6e7143c0add73ff431ed" ||
		linux.URL != e.srv.URL+"/api/packages/admin/generic/app/1.2.0/app-linux" {
		t.Errorf("file: %+v", linux)
	}
	var all []apiRelease
	if code := e.apiAs(bobTok, "GET", at, nil, &all); code != 200 || len(all) != 1 || len(all[0].Files) != 3 {
		t.Errorf("releases: %d %+v", code, all)
	}

	// web: the files are linked, and each link downloads what it says
	b := e.signIn(t, bob)
	page := b.ok("releases", 200, "")(b.get("/admin/app/releases"))
	for _, name := range []string{"app-copy", "app-linux", "app-mac"} {
		q := url.Values{"file": {"sha256:" + linux.SHA256}, "name": {name}}
		if name == "app-mac" {
			q.Set("file", "sha256:"+rel.Files[2].SHA256)
		}
		href := "/-/packages/admin/generic/app?" + q.Encode()
		has(t, "releases", page, `<a href="`+strings.ReplaceAll(href, "&", "&amp;")+`">`+name+`</a>`)
		want := map[string]string{"app-mac": "two"}[name]
		if want == "" {
			want = "one"
		}
		if got := b.ok(name, 200, "")(b.get(href)); got != want {
			t.Errorf("%s has %q, want %q", name, got, want)
		}
	}
	if strings.Contains(page, "/releases/edit") {
		t.Error("a reader sees the edit button")
	}
	b.ok("a reader edits", 404, "")(b.get("/admin/app/releases/edit?tag=v1.2.0"))
	b.ok("a reader saves", 403, "")(b.post("/admin/app/releases/edit?tag=v1.2.0", "title", "x"))
	s := e.signIn(t, eve)
	s.ok("a stranger", 404, "")(s.get("/admin/app/releases"))

	// notes written later stay when the job runs again
	a := e.signIn(t, e.admin)
	a.ok("no such release", 404, "")(a.get("/admin/app/releases/edit?tag=v9"))
	has(t, "edit", a.ok("edit", 200, "")(a.get("/admin/app/releases/edit?tag=v1.2.0")), "Edit release v1.2.0", "With *many* things")
	has(t, "edited", a.ok("save", 200, "/admin/app/releases")(a.post("/admin/app/releases/edit?tag=v1.2.0", "title", "Better", "body", "**new** notes")), "Better", "<strong>new</strong>", "app-linux", "Delete its 3 files, too")
	if code := e.api("POST", "/api/v1/repos/admin/app/runs", map[string]string{"ref": "v1.2.0"}, nil); code >= 300 {
		t.Fatalf("run again: %d", code)
	}
	e.waitRun("admin/app", 3, "success")
	rel = apiRelease{}
	e.api("GET", at+"/v1.2.0", nil, &rel)
	if rel.Title != "Better" || rel.Notes != "**new** notes" || len(rel.Files) != 3 {
		t.Errorf("after another run: %+v", rel)
	}

	// a release that was there before the pipeline ran gets the files
	_, err = f.CreateRelease(ctx, e.admin, r, "v1.3.0", "main", "By hand", "mine")
	must(err)
	e.waitRun("admin/app", 4, "success")
	rel = apiRelease{}
	e.api("GET", at+"/v1.3.0", nil, &rel)
	if rel.Title != "By hand" || rel.Notes != "mine" || len(rel.Files) != 3 || rel.Files[0].Version != "1.3.0" {
		t.Errorf("made by hand: %+v", rel)
	}

	// CLI
	if code, out := e.cliAs(bob, "release", "view", "admin/app", "v1.2.0"); code != 0 || !strings.Contains(out, "**new** notes") || !strings.Contains(out, linux.SHA256) || !strings.Contains(out, linux.URL) {
		t.Errorf("view: %d %s", code, out)
	}
	for _, args := range [][]string{{"edit", "-t", "x"}, {"delete"}, {"delete", "--files"}} {
		if code, out := e.cliAs(bob, append(append([]string{"release"}, args...), "admin/app", "v1.2.0")...); code == 0 {
			t.Errorf("a reader may %v: %s", args, out)
		}
	}
	if code, out := e.cliAs(e.admin, "release", "edit", "-t", "Best", "admin/app", "v1.2.0"); code != 0 {
		t.Errorf("edit: %s", out)
	}
	if x, err := f.Store.Release(ctx, r.ID, "v1.2.0"); err != nil || x.Title != "Best" || x.Notes != "**new** notes" {
		t.Errorf("edited: %+v %v", x, err)
	}
	if code := e.apiAs(bobTok, "PATCH", at+"/v1.2.0", map[string]string{"title": "x"}, nil); code != 403 {
		t.Errorf("a reader edits: %d", code)
	}
	if code := e.api("PATCH", at+"/v1.2.0", map[string]string{"notes": "short"}, &rel); code != 200 || rel.Title != "Best" || rel.Notes != "short" {
		t.Errorf("patch: %d %+v", code, rel)
	}

	// what is in a package that somebody can't read isn't listed
	pkg, err := f.Store.PackageByName(ctx, e.admin.ID, store.PkgGeneric, "app")
	must(err)
	must(f.Store.SetPackageRepo(ctx, pkg.ID, 0))
	rel = apiRelease{}
	if code := e.apiAs(bobTok, "GET", at+"/v1.2.0", nil, &rel); code != 200 || len(rel.Files) != 0 {
		t.Errorf("files of a private package: %d %+v", code, rel.Files)
	}
	must(f.Store.SetPackageRepo(ctx, pkg.ID, r.ID))

	// deleting keeps the files, or not
	files := func(version string) int {
		fs, err := f.Store.FilesByVersion(ctx, pkg.ID, version)
		must(err)
		return len(fs)
	}
	a.ok("delete", 200, "/admin/app/releases")(a.post("/admin/app/releases", "do", "delete", "id", "v1.2.0"))
	if n := files("1.2.0"); n != 3 {
		t.Errorf("%d files left, want 3", n)
	}
	a.ok("delete all", 200, "/admin/app/releases")(a.post("/admin/app/releases", "do", "delete", "id", "v1.3.0", "also", "1"))
	if n := files("1.3.0"); n != 0 {
		t.Errorf("%d files left, want none", n)
	}
	if rs, _ := f.Store.Releases(ctx, r.ID); len(rs) != 0 {
		t.Errorf("%d releases left", len(rs))
	}
}

// TestJobReleaseRefused: a job can only publish the release of its own tag,
// with files of its own repository, and only if its pipeline says so.
func TestJobReleaseRefused(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx, f := context.Background(), e.f
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	must(err)
	other, err := f.CreateRepo(ctx, e.admin, "admin", "other", "", false)
	must(err)
	_, err = f.Store.EnsurePackageWithRepo(ctx, e.admin.ID, store.PkgGeneric, "other", other.ID)
	must(err)
	dir := e.push(t, "admin/app", map[string]string{"a": "a"})
	sha := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "tag", "v1")
	git(t, dir, "push", "-q", "origin", "v1")
	tok, err := f.Store.CreateRunner(ctx, "r", nil)
	must(err)
	rn, err := f.Store.RunnerByToken(ctx, tok)
	must(err)

	start := func(run store.Run, spec ci.JobSpec) *store.Job {
		t.Helper()
		js, err := json.Marshal(spec)
		must(err)
		run.RepoID, run.Pipeline = r.ID, "p"
		x, err := f.Store.CreateRun(ctx, &run, e.admin.ID, []store.NewJob{{Key: "a", Name: "a", Spec: string(js)}})
		must(err)
		jobs, err := f.Store.Jobs(ctx, x.ID)
		must(err)
		_, err = f.Store.AssignJob(ctx, rn.ID, jobs[0].ID)
		must(err)
		j, err := f.Store.JobByID(ctx, jobs[0].ID)
		must(err)
		return j
	}
	post := func(tok string, j *store.Job, pkgs ...ci.ReleasePackage) int {
		return e.apiAs(tok, "POST", fmt.Sprintf("/api/v1/runner/jobs/%d/release?attempt=%d", j.ID, j.Attempt), map[string]any{"packages": pkgs}, nil)
	}
	tag, yes := store.Run{Ref: "refs/tags/v1", SHA: sha}, ci.JobSpec{Release: true}
	for name, c := range map[string]struct {
		run  store.Run
		spec ci.JobSpec
		pkgs []ci.ReleasePackage
	}{
		"not asked for":      {run: tag},
		"a branch":           {run: store.Run{Ref: "refs/heads/main", SHA: sha}, spec: yes},
		"a fork":             {run: store.Run{Ref: "refs/tags/v1", SHA: sha, IsFork: true}, spec: yes},
		"a pull request":     {run: store.Run{Ref: "refs/tags/v1", SHA: sha, PRNumber: 1}, spec: yes},
		"a moved tag":        {run: store.Run{Ref: "refs/tags/v1", SHA: strings.Repeat("1", 40)}, spec: yes},
		"no such tag":        {run: store.Run{Ref: "refs/tags/v2", SHA: sha}, spec: yes},
		"another repository": {run: tag, spec: yes, pkgs: []ci.ReleasePackage{{Name: "other", Version: "1"}}},
		"no such package":    {run: tag, spec: yes, pkgs: []ci.ReleasePackage{{Name: "nope", Version: "1"}}},
		"too many":           {run: tag, spec: yes, pkgs: make([]ci.ReleasePackage, ci.MaxJobPackages+1)},
	} {
		if code := post(tok, start(c.run, c.spec), c.pkgs...); code < 400 || code >= 500 {
			t.Errorf("%s: %d", name, code)
		}
	}
	j := start(tag, yes)
	if code := post(e.token, j); code != 401 && code != 403 {
		t.Errorf("without a runner's token: %d", code)
	}
	if rs, _ := f.Store.Releases(ctx, r.ID); len(rs) != 0 {
		t.Fatalf("published %+v", rs[0])
	}
	// a tag without a message, and no packages
	if code := post(tok, j); code != 204 {
		t.Errorf("publish: %d", code)
	}
	if x, err := f.Store.Release(ctx, r.ID, "v1"); err != nil || x.Title != "v1" || x.Notes != "" {
		t.Errorf("release: %+v %v", x, err)
	}
	must(f.CI.JobFinished(ctx, j, store.StatusSuccess, 0))
	if code := post(tok, j); code < 400 {
		t.Errorf("after the job: %d", code)
	}
}
