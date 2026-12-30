package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// runnerProcess makes the test binary a runner, for tests that kill one.
const runnerProcess = "test-runner-process"

func runRunnerProcess() int {
	r, err := runner.New(runner.Config{Server: os.Getenv("T_SERVER"), Token: os.Getenv("T_TOKEN"), Executor: os.Getenv("T_EXECUTOR"),
		Docker: os.Getenv("T_DOCKER"), WorkDir: os.Getenv("T_WORKDIR")}, zerolog.New(os.Stderr))
	if err == nil {
		err = r.Run(context.Background())
	}
	fmt.Fprintln(os.Stderr, err)
	return 1
}

// TestKilledRunnerShell and TestKilledRunnerDocker: a runner is killed during a
// job. The next one removes what it left, and touches nothing of a runner that
// is still working in the same directory.
func TestKilledRunnerShell(t *testing.T) {
	t.Parallel()
	testKilledRunner(t, "shell", "")
}

func TestKilledRunnerDocker(t *testing.T) { testKilledRunner(t, "docker", dockerCLI(t)) }

func testKilledRunner(t *testing.T, executor, docker string) {
	e := setup(t)
	ctx := context.Background()
	workDir := filepath.Join(t.TempDir(), "work [shared]") // not a pattern
	r, work, url := pushRepo(t, e)
	repos := []string{"admin/app"}
	start := func(name, label string) (kill func()) {
		t.Helper()
		var tok string
		var err error
		if tok, err = e.f.Store.CreateRunner(ctx, name, []string{label}); err != nil {
			t.Fatal(err)
		}
		rn, err := e.f.Store.RunnerByName(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.f.SetRunnerRepos(ctx, e.admin, rn.ID, repos); err != nil {
			t.Fatal(err)
		}
		c := exec.Command(os.Args[0], runnerProcess)
		c.Env = append(os.Environ(), "T_SERVER="+e.srv.URL, "T_TOKEN="+tok, "T_EXECUTOR="+executor, "T_DOCKER="+docker, "T_WORKDIR="+workDir)
		var out strings.Builder
		c.Stdout, c.Stderr = &out, &out
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		done := false
		kill = func() {
			if !done {
				done = true
				c.Process.Kill() // SIGKILL: it can't do anything about it
				c.Wait()
				if t.Failed() {
					t.Logf("%s:\n%s", name, out.String())
				}
			}
		}
		t.Cleanup(kill)
		return kill
	}
	job := func(label string) string {
		services := ""
		if docker != "" && label == "one" { // they are left, too
			services = "    services: {db: {image: postgres:17-alpine, env: {POSTGRES_HOST_AUTH_METHOD: trust}}}\n"
		}
		// ends by itself, as nothing stops what a killed shell runner started
		return "on: {push: {branches: [x]}}\njobs:\n  j:\n    image: alpine:3.22\n    runs-on: [" + label + "]\n" + services + "    steps: ['" + rootFiles +
			"', 'touch started; for i in $(seq 400); do if [ -e go ]; then exit 0; fi; sleep 0.1; done; exit 1']\n"
	}
	killFirst := start("first", "one")
	start("neighbour", "two")
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": "on: {push: {branches: [other]}}\njobs: {t: {image: a, steps: ['true']}}\n",
		".frg/pipelines/one.yml": job("one"), ".frg/pipelines/two.yml": job("two")})
	workspaces := map[string]string{}
	var runs []*store.Run
	waitFor(t, "both jobs", func() bool {
		all, err := e.f.Store.Runs(ctx, r.ID, 100)
		if err != nil {
			t.Fatal(err)
		}
		runs = nil
		for _, run := range all {
			if run.Ref != "refs/heads/x" {
				continue
			}
			runs = append(runs, run)
			js, err := e.f.Store.Jobs(ctx, run.ID)
			if err != nil || len(js) != 1 {
				t.Fatal(js, err)
			}
			areas, _ := os.ReadDir(workDir)
			for _, a := range areas {
				wss, _ := os.ReadDir(filepath.Join(workDir, a.Name()))
				for _, ws := range wss {
					p := filepath.Join(workDir, a.Name(), ws.Name())
					if _, err := os.Stat(filepath.Join(p, "started")); err == nil && strings.HasPrefix(ws.Name(), fmt.Sprintf("job-%d-", js[0].ID)) {
						workspaces[run.Pipeline] = p
					}
				}
			}
		}
		return len(workspaces) == 2
	})
	containers := func(ws string) string {
		if docker == "" {
			return ""
		}
		out, err := exec.Command(docker, "ps", "-aq", "--filter", "label=frg.runner="+filepath.Base(filepath.Dir(ws))).CombinedOutput()
		if err != nil {
			t.Fatalf("docker ps: %v: %s", err, out)
		}
		ids := strings.TrimSpace(string(out))
		if out, err = exec.Command(docker, "network", "ls", "-q", "--filter", "label=frg.runner="+filepath.Base(filepath.Dir(ws))).CombinedOutput(); err != nil {
			t.Fatalf("docker network ls: %v: %s", err, out)
		}
		return strings.TrimSpace(ids + " " + strings.TrimSpace(string(out)))
	}
	if docker != "" && (containers(workspaces["one"]) == "" || containers(workspaces["two"]) == "") {
		t.Fatal("no containers to clean up")
	}

	killFirst()
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(workspaces["one"]); err != nil {
		t.Fatalf("nothing left to clean up: %v", err)
	}
	start("next", "one-again")
	area := filepath.Dir(workspaces["one"])
	waitFor(t, "the cleanup", func() bool {
		_, err := os.Stat(area + ".lock")
		return os.IsNotExist(err)
	})
	if _, err := os.Stat(area); !os.IsNotExist(err) {
		t.Errorf("files left: %v", err)
	}
	if left := containers(workspaces["one"]); left != "" {
		t.Errorf("containers left: %s", left)
	}

	// the neighbour never noticed
	if err := os.WriteFile(filepath.Join(workspaces["two"], "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if run.Pipeline == "two" {
			e.waitRun("admin/app", run.Number, store.StatusSuccess)
		}
	}
	waitFor(t, "the neighbour's own cleanup", func() bool {
		_, err := os.Stat(workspaces["two"])
		return os.IsNotExist(err) && containers(workspaces["two"]) == ""
	})
}
