package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
)

const variablesPipeline = `name: ci
on:
  push:
    branches: [main]
  manual: true
env:
  FROM_PIPELINE: pipeline
jobs:
  show:
    image: alpine
    runs-on: [shell]
    env:
      FROM_JOB: job
    secrets: [TOKEN, ABSENT]
    steps:
      - echo "owner=$FROM_OWNER repo=$FROM_REPO pipeline=$FROM_PIPELINE job=$FROM_JOB"
      - echo "token=$([ "$TOKEN" = hush-hush ] && echo right) absent=[$ABSENT] empty=[${EMPTY-unset}]"
      - name: wanted
        if: var.FROM_REPO == 'repo'
        run: echo the step ran
      - name: unwanted
        if: var.FROM_REPO == 'owner'
        run: echo the step should not run
  yes:
    image: alpine
    runs-on: [shell]
    if: var.FROM_REPO == 'repo' && env.FROM_PIPELINE == 'pipeline'
    steps: [echo yes]
  no:
    image: alpine
    runs-on: [shell]
    if: var.FROM_OWNER != 'owner'
    steps: [echo no]
`

// TestVariablesInJobs: jobs and conditions get the variables of the owner and
// the repository, under what the pipeline and its secrets say, and a manual
// run's over all. The stored job, which readers can see, doesn't have them.
func TestVariablesInJobs(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) {
		c.CI.RunnerRepos = map[string][]string{"test-shell": {"admin/app"}}
	})
	ctx, f := context.Background(), e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []struct {
		owner       bool
		name, value string
	}{
		{true, "FROM_OWNER", "owner"}, {true, "FROM_REPO", "owner"}, {true, "FROM_PIPELINE", "owner"},
		{false, "FROM_REPO", "repo"}, {false, "FROM_JOB", "repo"}, {false, "TOKEN", "not the secret"}, {false, "ABSENT", "not a secret"}, {false, "EMPTY", ""},
	} {
		if v.owner {
			err = f.SetOwnerVariable(ctx, e.admin, e.admin, v.name, v.value)
		} else {
			err = f.SetRepoVariable(ctx, e.admin, r, v.name, v.value)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := f.SetRepoSecret(ctx, e.admin, r, "TOKEN", "hush-hush", nil); err != nil {
		t.Fatal(err)
	}
	e.startRunner(t, "shell")
	e.push(t, "admin/app", map[string]string{".frg.yml": variablesPipeline})

	check := func(n int64, want ...string) {
		t.Helper()
		run := e.waitRun("admin/app", n, "success", "failure", "error")
		got := map[string]string{}
		for _, j := range run.Jobs {
			got[j.Name] = j.Status
			if stored, err := f.Store.JobByID(ctx, j.ID); err != nil || strings.Contains(stored.Spec, `"FROM_OWNER"`) {
				t.Errorf("%s: the stored job has a variable, or %v: %s", j.Name, err, stored.Spec)
			}
			if j.Name == "show" {
				log := e.jobLog("admin/app", j.ID)
				has(t, "log", log, want...)
				hasNot(t, "log", log, "the step should not run")
			}
		}
		if got["show"] != "success" || got["yes"] != "success" || got["no"] != "skipped" {
			t.Errorf("run %d: %v", n, got)
		}
	}
	check(1, "owner=owner repo=repo pipeline=pipeline job=job", "token=right absent=[] empty=[]", "the step ran")

	if code := e.api("POST", "/api/v1/repos/admin/app/runs", map[string]any{"ref": "main", "env": map[string]string{"FROM_JOB": "by hand"}}, nil); code >= 300 {
		t.Fatalf("manual run: %d", code)
	}
	check(2, "job=by hand")
}

// TestVariablesEverywhere: every interface sets, shows and removes variables;
// admins change them, writers can read them, and others can't.
func TestVariablesEverywhere(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx, f := context.Background(), e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	people, token := map[string]*store.User{}, map[string]string{}
	for _, role := range []string{"read", "write"} {
		u, _ := f.Store.CreateUser(ctx, role+"er", false, false)
		if err := f.SetCollaborator(ctx, e.admin, r, u.Name, role); err != nil {
			t.Fatal(err)
		}
		people[role] = u
		token[role], _ = f.Store.CreateAccessToken(ctx, u.ID, "t")
	}
	is := func(what string, want ...string) {
		t.Helper()
		vs, err := f.RepoVariables(ctx, e.admin, r)
		got := []string{}
		for _, v := range vs {
			s := v.Name + "=" + v.Value
			if v.Owner != "" {
				s += " from " + v.Owner
			}
			if v.Overridden {
				s += " overridden"
			}
			got = append(got, s)
		}
		if err != nil || strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s: %q %v, want %q", what, got, err, want)
		}
	}

	// SSH
	cli := func(u *store.User, in string, line ...string) string {
		var out bytes.Buffer
		c := &sshd.CLI{F: f, User: u, In: strings.NewReader(in), Out: &out, Err: &out, Ctx: ctx}
		c.Run(line)
		return out.String()
	}
	has(t, "set", cli(e.admin, "", "variable", "set", "admin/app", "host", "a.example.com"), "variable HOST saved")
	cli(e.admin, "two\nlines\n", "variable", "set", "admin/app", "TEXT")
	cli(e.admin, "", "var", "set", "admin", "HOST", "b.example.com")
	is("ssh", "HOST=a.example.com", "TEXT=two\nlines", "HOST=b.example.com from admin overridden")
	has(t, "list", cli(people["write"], "", "variable", "list", "admin/app"), "HOST  a.example.com\n", `two\nlines`, "inherited from admin (overridden by repo)")
	if got := cli(people["write"], "", "variable", "get", "admin/app", "host"); got != "a.example.com\n" {
		t.Errorf("get: %q", got)
	}
	has(t, "a writer", cli(people["write"], "", "variable", "set", "admin/app", "HOST", "x"), "permission denied")
	hasNot(t, "a reader", cli(people["read"], "", "variable", "list", "admin/app"), "example.com")
	hasNot(t, "a writer, owner's", cli(people["write"], "", "variable", "list", "admin"), "example.com")
	has(t, "rm", cli(e.admin, "", "variable", "rm", "admin/app", "NOPE"), "not found")
	cli(e.admin, "", "variable", "rm", "admin/app", "text")
	is("ssh rm", "HOST=a.example.com", "HOST=b.example.com from admin overridden")

	// API
	const at, theirs = "/api/v1/repos/admin/app/variables", "/api/v1/users/admin/variables"
	for _, x := range []struct {
		who, method, path string
		body              any
		want              int
	}{
		{"admin", "PUT", at + "/port", map[string]any{"value": "80"}, 204},
		{"admin", "PUT", at + "/EMPTY", map[string]any{"value": ""}, 204},
		{"admin", "PUT", at + "/PORT", map[string]any{}, 400},
		{"admin", "PUT", at + "/FRG_X", map[string]any{"value": "x"}, 400},
		{"admin", "PUT", at + "/A-B", map[string]any{"value": "x"}, 400},
		{"admin", "PUT", at + "/BIG", map[string]any{"value": strings.Repeat("x", forge.MaxVariableValue+1)}, 400},
		{"admin", "DELETE", at + "/HOST", nil, 204},
		{"admin", "DELETE", at + "/HOST", nil, 404},
		{"admin", "PUT", theirs + "/ZONE", map[string]any{"value": "eu"}, 204},
		{"admin", "DELETE", theirs + "/NOPE", nil, 404},
		{"write", "GET", at, nil, 200},
		{"write", "PUT", at + "/PORT", map[string]any{"value": "1"}, 403},
		{"write", "DELETE", at + "/PORT", nil, 403},
		{"write", "GET", theirs, nil, 403},
		{"write", "PUT", theirs + "/ZONE", map[string]any{"value": "1"}, 403},
		{"read", "GET", at, nil, 403},
		{"read", "PUT", at + "/PORT", map[string]any{"value": "1"}, 403},
	} {
		tok := e.token
		if x.who != "admin" {
			tok = token[x.who]
		}
		if code := e.apiAs(tok, x.method, x.path, x.body, nil); code != x.want {
			t.Errorf("%s %s %s: %d, want %d", x.who, x.method, x.path, code, x.want)
		}
	}
	is("api", "EMPTY=", "PORT=80", "HOST=b.example.com from admin", "ZONE=eu from admin")
	var list []struct {
		Name, Value, Scope, Owner string
		Overridden                bool
	}
	if e.api("GET", at, nil, &list); len(list) != 4 || list[1].Value != "80" || list[1].Scope != "repo" || list[2].Scope != "owner" || list[2].Owner != "admin" {
		t.Errorf("list: %+v", list)
	}
	if e.api("GET", theirs, nil, &list); len(list) != 2 || list[1].Value != "eu" || list[1].Scope != "owner" {
		t.Errorf("owner's list: %+v", list)
	}

	// web UI
	b := e.signIn(t, e.admin)
	const page = "/admin/app/settings/variables"
	body := b.ok("set", 200, page)(b.post(page, "do", "var-set", "name", "motd", "value", "\na <b>\r\nc"))
	has(t, "web", body, "MOTD", "a &lt;b&gt;\nc</textarea>", "From admin", "b.example.com", "available here")
	b.ok("reserved", 422, "")(b.post(page, "do", "var-set", "name", "CI", "value", "x"))
	b.ok("remove", 200, page)(b.post(page, "do", "var-remove", "id", "EMPTY"))
	is("web", "MOTD=\na <b>\nc", "PORT=80", "HOST=b.example.com from admin", "ZONE=eu from admin")
	const account = "/-/account/variables"
	b.ok("owner", 200, account)(b.post(account, "do", "var-remove", "id", "ZONE"))
	has(t, "owner", b.ok("owner", 200, account)(b.post(account, "do", "var-set", "name", "HOST", "value", "c.example.com")), "c.example.com")
	is("web, owner", "MOTD=\na <b>\nc", "PORT=80", "HOST=c.example.com from admin")
	org, err := f.CreateOrg(ctx, e.admin, "acme")
	if err != nil {
		t.Fatal(err)
	}
	has(t, "org", b.ok("org", 200, "/-/orgs/acme")(b.post("/-/orgs/acme", "do", "var-set", "name", "TEAM", "value", "blue")), "TEAM", "blue")
	if err := f.SetOrgMember(ctx, e.admin, org, "writeer", "member"); err != nil {
		t.Fatal(err)
	}
	w := e.signIn(t, people["write"])
	hasNot(t, "a member", w.ok("a member", 200, "")(w.get("/-/orgs/acme")), "TEAM")
	w.ok("a writer", 404, "")(w.get(page))
	w.ok("a writer", 403, "")(w.post(page, "do", "var-set", "name", "PORT", "value", "1"))

	// the limit counts new ones only, and deleting the repository deletes them
	for i := 2; i < forge.MaxVariables; i++ {
		if err := f.SetRepoVariable(ctx, e.admin, r, fmt.Sprintf("N%d", i), "x"); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := f.SetRepoVariable(ctx, e.admin, r, "ONE_MORE", "x"); err == nil {
		t.Error("there is no limit")
	}
	if err := f.SetRepoVariable(ctx, e.admin, r, "PORT", "81"); err != nil {
		t.Errorf("at the limit, a new value: %v", err)
	}
	if err := f.DeleteRepo(ctx, e.admin, r); err != nil {
		t.Fatal(err)
	}
	if vs, err := f.Store.Variables(ctx, store.VariableScope{RepoID: r.ID}); err != nil || len(vs) != 0 {
		t.Errorf("after deleting the repository: %d %v", len(vs), err)
	}
}

// TestVariablesInPlans: a plan considers the variables for those who can read
// them, and tells the others that it doesn't, whatever their values are.
func TestVariablesInPlans(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx, f := context.Background(), e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetRepoVariable(ctx, e.admin, r, "STAGE", "prod"); err != nil {
		t.Fatal(err)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	plan := func(u *store.User) ci.PipelinePlan {
		t.Helper()
		ps, err := f.PlanPipelines(ctx, u, r, "", ci.PlanRequest{Ref: "main", YAML: "jobs:\n  ship:\n    image: alpine\n    if: var.STAGE == 'prod'\n    steps: [echo hi]\n"})
		if err != nil || len(ps) != 1 || len(ps[0].Jobs) != 1 {
			t.Fatalf("plan: %+v %v", ps, err)
		}
		return ps[0]
	}
	if p := plan(e.admin); p.Jobs[0].Status != store.StatusQueued || len(p.Warnings) != 0 {
		t.Errorf("admin: %+v", p)
	}
	if p := plan(bob); p.Jobs[0].Status != store.StatusSkipped || len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "variables") {
		t.Errorf("a reader: %+v", p)
	}
	if _, err := f.RepoVariables(ctx, bob, r); !errors.Is(err, forge.ErrForbidden) {
		t.Errorf("a reader lists variables: %v", err)
	}
}
