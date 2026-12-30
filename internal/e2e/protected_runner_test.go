package e2e

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// TestProtectedRunnerEndToEnd: a shell runner without an entry in the config
// serves the repository it was given, and only runs on its protected branch.
func TestProtectedRunnerEndToEnd(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.CI.RunnerRepos = nil })
	ctx := context.Background()
	f := e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: "main", Push: protect.PushAdmin}); err != nil {
		t.Fatal(err)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err := f.SetCollaborator(ctx, e.admin, r, "bob", "write"); err != nil {
		t.Fatal(err)
	}

	var made struct{ Token string }
	if c := e.api("POST", "/api/v1/runners", map[string]any{"name": "deploy", "repos": []string{"admin/app"}, "protected": true}, &made); c != 201 {
		t.Fatalf("create: %d", c)
	}
	run, err := runner.New(runner.Config{Server: e.srv.URL, Token: made.Token, Executor: "shell", Concurrency: 1, WorkDir: t.TempDir()}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	rctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); run.Run(rctx) }()
	t.Cleanup(func() { stop(); <-done })

	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, ".frg.yml"), []byte("name: ci\njobs:\n  j:\n    image: alpine:3\n    steps: [\"true\"]\n"), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	e.pushAs(t, work, "admin", e.token, "admin/app", "main")
	e.waitRun("admin/app", 1, store.StatusSuccess)

	git(t, work, "checkout", "-q", "-b", "evil")
	git(t, work, "commit", "-q", "--allow-empty", "-m", "take over the machine")
	e.pushAs(t, work, "bob", bobTok, "admin/app", "evil")
	time.Sleep(1500 * time.Millisecond) // give the runner a chance to (wrongly) take it
	var got struct {
		Status string
		Jobs   []struct{ Status, Waiting string }
	}
	e.api("GET", "/api/v1/repos/admin/app/runs/2", nil, &got)
	if len(got.Jobs) != 1 || got.Jobs[0].Status != store.StatusQueued {
		t.Fatalf("bob's branch: %+v", got)
	}
	const why = "only for protected branches and tags: people with write access can change branch evil"
	has(t, "api", got.Jobs[0].Waiting, why)
	b := e.signIn(t, e.admin)
	has(t, "web", b.ok("run", 200, "")(b.get("/admin/app/runs/2")), why)
	var out bytes.Buffer
	c := &sshd.CLI{F: f, User: bob, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx}
	c.Run([]string{"ci", "view", "admin/app", "2"})
	has(t, "ssh", out.String(), "j: Waiting, but", why)

	// the runner takes it once an admin lifts the protection
	const runners = "/-/admin/runners"
	rn, _ := f.Store.RunnerByName(ctx, "deploy")
	has(t, "web", b.ok("runners", 200, "")(b.get(runners)), "Serves admin/app, protected branches and tags only")
	b.ok("access", 200, runners)(b.post(runners, "do", "access", "id", strconv.FormatInt(rn.ID, 10), "repos", "admin/app"))
	e.waitRun("admin/app", 2, store.StatusSuccess)
}

// TestRunnerAccessEverywhere: SSH commands and API show and change it.
func TestRunnerAccessEverywhere(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.CI.RunnerRepos = map[string][]string{"box": {"admin/app"}} })
	ctx := context.Background()
	f := e.f
	for _, n := range []string{"app", "lib"} {
		if _, err := f.CreateRepo(ctx, e.admin, "admin", n, "", false); err != nil {
			t.Fatal(err)
		}
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	cli := func(u *store.User, line ...string) string {
		var out bytes.Buffer
		c := &sshd.CLI{F: f, User: u, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx}
		c.Run(line)
		return out.String()
	}
	has(t, "create", cli(e.admin, "runner", "create", "box", "gpu", "--repos", "admin/app,admin/lib", "--protected"), "fgr_")
	has(t, "list", cli(e.admin, "runner", "list"), "(protected)", "admin/app, admin/lib, as far as ci.runner_repos allows it: admin/app")
	has(t, "repos", cli(e.admin, "runner", "repos", "box", "admin/lib"), "serves admin/lib, as far as")
	has(t, "clear", cli(e.admin, "runner", "repos", "box", "--clear"), "serves admin/app (ci.runner_repos)")
	has(t, "unknown", cli(e.admin, "runner", "repos", "box", "admin/nope"), "no repository")
	cli(e.admin, "runner", "unprotect", "box")
	for _, line := range [][]string{{"runner", "protect", "box"}, {"runner", "repos", "box", "*"}} {
		has(t, "bob", cli(bob, line...), "permission denied")
	}

	var got struct {
		Repos       []string
		ConfigRepos []string `json:"config_repos"`
		Protected   bool
	}
	if c := e.api("PATCH", "/api/v1/runners/box", map[string]any{"repos": []string{"*"}, "protected": true}, &got); c != 200 ||
		strings.Join(got.Repos, ",") != "*" || strings.Join(got.ConfigRepos, ",") != "admin/app" || !got.Protected {
		t.Errorf("patch: %d %+v", c, got)
	}
	if e.api("PATCH", "/api/v1/runners/box", map[string]any{"labels": []string{"big"}}, &got); !got.Protected || len(got.Repos) != 1 {
		t.Errorf("labels changed the access: %+v", got)
	}
}
