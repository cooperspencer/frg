package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
)

const secretsPipeline = `name: ci
on:
  push: {branches: ['**'], tags: ['**']}
  pull_request: {}
  manual: true
  schedule:
    - cron: "0 3 * * *"
jobs:
  deploy:
    image: alpine:3
    secrets: [TOKEN, PLAIN]
    steps:
      - 'echo "token=${TOKEN:+yes} plain=${PLAIN:+yes} ref=$FRG_REF"'
`

// TestProtectedSecrets: whatever somebody with write access does by
// themselves, their jobs run without the protected secret and say why; runs
// on protected branches and tags get it.
func TestProtectedSecrets(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := setup(t)
	ctx := context.Background()
	f := e.f
	e.startRunner(t, "shell")
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	startProtectedRunner(t, f, e.srv.URL, r)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	on := true
	must(f.SetCollaborator(ctx, e.admin, r, "bob", "write"))
	must(f.SetRepoSecret(ctx, e.admin, r, "TOKEN", "protected-value", &on))
	must(f.SetRepoSecret(ctx, e.admin, r, "PLAIN", "plain-value", nil))

	n := int64(0)
	// check waits for run number num and looks at its log: why is a part of
	// the reason for withholding TOKEN, or empty if the job must have it.
	check := func(what string, num int64, why string) {
		t.Helper()
		run := e.waitRun("admin/app", num, store.StatusSuccess)
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/repos/admin/app/jobs/%d/log", e.srv.URL, run.Jobs[0].ID), nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		resp, err := http.DefaultClient.Do(req)
		must(err)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		log := string(b)
		want, not := []string{"token=yes plain=yes"}, []string{"protected secrets"}
		if why != "" {
			want, not = []string{"token= plain=yes", "without the protected secrets it lists: TOKEN", "why: ", why}, []string{"token=yes"}
		}
		has(t, what, log, want...)
		hasNot(t, what, log, not...)
	}
	next := func(what, why string) {
		t.Helper()
		n++
		check(what, n, why)
	}
	manual := func(who *store.User, ref string) {
		t.Helper()
		if _, err := f.TriggerManual(ctx, who, r, ref, ""); err != nil {
			t.Fatalf("manual run on %q: %v", ref, err)
		}
	}
	rerun := func(num int64) {
		t.Helper()
		run, err := f.Store.RunByNumber(ctx, r.ID, num)
		must(err)
		must(f.RerunRun(ctx, bob, r, run, false))
	}

	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(secretsPipeline), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	e.pushAs(t, work, "bob", bobTok, "admin/app", "main")
	next("a branch without a rule", "people with write access can change branch main by themselves")

	must(f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: "main", Push: protect.PushAdmin}))
	must(f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: "release/*", Push: protect.PushAdmin}))
	rerun(1)
	check("a rerun of a run from before the protection", 1, "branch main wasn't protected like this when the run started")
	manual(bob, "main")
	next("a manual run on the protected branch", "")
	rerun(n)
	check("its rerun", n, "")
	if k, err := f.RunSchedules(ctx, time.Date(2026, 11, 25, 3, 0, 0, 0, time.UTC)); err != nil || k != 1 {
		t.Fatalf("schedules: %d %v", k, err)
	}
	next("a scheduled run", "")

	// bob writes his own pipeline and tries to get it run with the secret
	git(t, work, "checkout", "-q", "-b", "evil")
	git(t, work, "commit", "-q", "--allow-empty", "-m", "print the secrets")
	sha := strings.TrimSpace(gitOut(t, work, "rev-parse", "HEAD"))
	e.pushAs(t, work, "bob", bobTok, "admin/app", "evil")
	next("his own branch", "people with write access can change branch evil by themselves")
	git(t, work, "tag", "v1")
	e.pushAs(t, work, "bob", bobTok, "admin/app", "v1")
	next("a tag of his, under the default rule for v*", "people with write access can change tag v1 by themselves")
	if _, err := f.OpenPR(ctx, bob, r, "main", r, "evil", "", ""); err != nil {
		t.Fatal(err)
	}
	next("a pull request", "pull requests never count as protected")
	manual(bob, sha)
	next("a manual run on a commit", "the run isn't on a branch or tag")
	e.pushAs(t, work, "bob", bobTok, "admin/app", "evil:refs/tags/refs/heads/release/1")
	next("a tag that is called like a protected branch", "people with write access can change tag refs/heads/release/1")
	if runs, err := f.TriggerManual(ctx, bob, r, "refs/heads/release/1", ""); err == nil {
		t.Errorf("a manual run on a protected branch that is really a tag: %+v", runs)
	}
	if err := f.CreateBranch(ctx, bob, r, "release/2", "evil"); err == nil {
		t.Error("bob created a protected branch")
	}

	// tags that only admins create
	must(f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: protect.TagPattern("v*"), Push: protect.PushAdmin}))
	git(t, work, "checkout", "-q", "main")
	git(t, work, "tag", "-a", "-m", "version 2", "v2")
	e.pushAs(t, work, "admin", e.token, "admin/app", "v2")
	next("an annotated tag of an admin", "")

	retryDenied := func(reason string) {
		t.Helper()
		old, err := f.Store.RunByNumber(ctx, r.ID, 2)
		must(err)
		if err := f.RerunRun(ctx, bob, r, old, false); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("protected rerun: %v", err)
		}
		got, err := f.JobSecrets(ctx, r, old, []string{"TOKEN"})
		if err != nil || len(got.Values) > 0 || !strings.Contains(got.Reason, reason) {
			t.Errorf("withheld: %+v %v", got, err)
		}
	}
	// the rules count when the job starts
	must(f.RemoveProtection(ctx, e.admin, r, "main"))
	retryDenied("people with write access can change branch main by themselves")
	must(f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: "main", Push: protect.PushAdmin, AllowForce: true}))
	git(t, work, "commit", "-q", "--amend", "--allow-empty", "-m", "another history")
	e.pushAs(t, work, "admin", e.token, "admin/app", "main")
	next("a push of an admin", "")
	retryDenied("isn't on branch main")

	// what a run gets, without a runner
	run, _ := f.Store.RunByNumber(ctx, r.ID, n)
	must(f.SetOwnerSecret(ctx, e.admin, e.admin, "TOKEN", "the owner's", nil))
	got, err := f.JobSecrets(ctx, r, &store.Run{Ref: "refs/heads/evil", SHA: sha}, []string{"TOKEN"})
	if err != nil || len(got.Values) != 0 || len(got.Withheld) != 1 {
		t.Errorf("an owner secret replaced the protected one: %+v %v", got, err)
	}
	mirror := *r
	mirror.Mirror = true
	if got, err = f.JobSecrets(ctx, &mirror, run, []string{"TOKEN"}); err != nil || !strings.Contains(got.Reason, "mirror") {
		t.Errorf("mirror: %+v %v", got, err)
	}
	if got, err = f.JobSecrets(ctx, r, run, []string{"TOKEN"}); err != nil || got.Values["TOKEN"] != "protected-value" {
		t.Errorf("the last run: %+v %v", got, err)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	b, err := c.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(b)
}

// TestProtectSecretsEverywhere: every interface sets, shows and removes the
// protection, a new value alone never removes it, and only those who manage a
// secret may change it.
func TestProtectSecretsEverywhere(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	startProtectedRunner(t, f, e.srv.URL, r)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	f.SetCollaborator(ctx, e.admin, r, "bob", "write")
	cli := func(u *store.User, in string, line ...string) string {
		var out bytes.Buffer
		c := &sshd.CLI{F: f, User: u, In: strings.NewReader(in), Out: &out, Err: &out, Ctx: ctx}
		c.Run(line)
		return out.String()
	}
	isProtected := func(what string, want bool) {
		t.Helper()
		ss, err := f.RepoSecrets(ctx, e.admin, r)
		if err != nil || len(ss) != 1 || ss[0].Protected != want {
			t.Errorf("%s: %+v %v, want protected=%v", what, ss, err, want)
		}
	}

	// SSH
	has(t, "set", cli(e.admin, "v1", "secret", "set", "admin/app", "KEY", "--protected"), "KEY saved", "no run gets the protected secrets yet")
	isProtected("ssh set --protected", true)
	cli(e.admin, "v2", "secret", "set", "admin/app", "KEY")
	isProtected("ssh, a new value", true)
	cli(e.admin, "v2", "secret", "set", "admin/app", "KEY", "--no-protected")
	isProtected("ssh set --no-protected", false)
	has(t, "a writer", cli(bob, "", "secret", "protect", "admin/app", "KEY"), "permission denied")
	isProtected("a writer", false)
	if err := f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: "main", Push: protect.PushNone, Approvals: 1}); err != nil {
		t.Fatal(err)
	}
	has(t, "protect", cli(e.admin, "", "secret", "protect", "admin/app", "key"), "runs that get the protected secrets: main")
	isProtected("ssh protect", true)
	has(t, "list", cli(e.admin, "", "secret", "list", "admin/app"), "KEY\t", "\tprotected", "runs that get the protected secrets: main")
	cli(e.admin, "", "secret", "unprotect", "admin/app", "KEY")
	isProtected("ssh unprotect", false)
	has(t, "unknown", cli(e.admin, "", "secret", "protect", "admin/app", "NOPE"), "not found")

	// API
	const at = "/api/v1/repos/admin/app/secrets"
	put := func(path string, body map[string]any, want int) {
		t.Helper()
		if c := e.api("PUT", path, body, nil); c != want {
			t.Errorf("PUT %s %v: %d, want %d", path, body, c, want)
		}
	}
	put(at+"/KEY", map[string]any{"protected": true}, 204)
	isProtected("api, only the protection", true)
	put(at+"/KEY", map[string]any{"value": "v3"}, 204)
	isProtected("api, only the value", true)
	put(at+"/KEY", map[string]any{"value": "", "protected": false}, 400)
	put(at+"/KEY", map[string]any{}, 400)
	isProtected("api, refused", true)
	put(at+"/NOPE", map[string]any{"protected": true}, 404)
	var list []struct {
		Name      string
		Protected bool
	}
	e.api("GET", at, nil, &list)
	if len(list) != 1 || !list[0].Protected {
		t.Errorf("api list: %+v", list)
	}
	put("/api/v1/users/admin/secrets/SHARED", map[string]any{"value": "x", "protected": true}, 204)
	if ss, _ := f.OwnerSecrets(ctx, e.admin, e.admin); len(ss) != 1 || !ss[0].Protected {
		t.Errorf("api, owner secret: %+v", ss)
	}
	if err := f.ProtectOwnerSecret(ctx, bob, e.admin, "SHARED", false); err == nil {
		t.Error("bob changed a secret of admin")
	}

	// web UI
	b := e.signIn(t, e.admin)
	const page = "/admin/app/settings/secrets"
	has(t, "web", b.ok("web", 200, "")(b.get(page)), "protected · ", "available here · protected", "Runs that get protected secrets here: main")
	b.ok("unprotect", 200, page)(b.post(page, "do", "unprotect", "id", "KEY"))
	if ss, _ := f.RepoSecrets(ctx, e.admin, r); ss[0].Protected {
		t.Error("web unprotect")
	}
	b.ok("set", 200, page)(b.post(page, "do", "set", "name", "KEY", "value", "v4", "protected", "1"))
	b.ok("set", 200, page)(b.post(page, "do", "set", "name", "KEY", "value", "v5"))
	if ss, _ := f.RepoSecrets(ctx, e.admin, r); !ss[0].Protected {
		t.Error("web set")
	}
	b.ok("owner", 200, "/-/account/secrets")(b.post("/-/account/secrets", "do", "unprotect", "id", "SHARED"))
	if ss, _ := f.OwnerSecrets(ctx, e.admin, e.admin); ss[0].Protected {
		t.Error("web unprotect, account")
	}
	has(t, "activity", b.ok("activity", 200, "")(b.get("/admin/app/activity")), "changed secret KEY (protected)", "changed secret KEY (not protected)")
}
