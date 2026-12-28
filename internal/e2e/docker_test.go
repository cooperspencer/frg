package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// dockerCLI is the docker (or podman) command that FRG_TEST_DOCKER names. The
// tests that need a real container engine are skipped without it.
func dockerCLI(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("FRG_TEST_DOCKER")
	if bin == "" {
		t.Skip("needs a container engine (set FRG_TEST_DOCKER=docker)")
	}
	return bin
}

type dockerEnv struct {
	*env
	bin, workDir string
	r            *store.Repo
	work, url    string
	stop         func() // the runner
}

// dockerSetup starts a server and a runner with the docker executor.
func dockerSetup(t *testing.T) *dockerEnv {
	bin := dockerCLI(t)
	t.Setenv("FRG_RUNNER_PROBE", "the runner's own settings")
	d := &dockerEnv{env: setup(t), bin: bin, workDir: filepath.Join(t.TempDir(), "work")}
	tok, err := d.f.Store.CreateRunner(context.Background(), "containers", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := runner.New(runner.Config{Server: d.srv.URL, Token: tok, Executor: "docker", Docker: bin, Concurrency: 6, WorkDir: d.workDir,
		Memory: "64m", CPUs: "0.5", PidsLimit: 100, CapDrop: []string{"NET_RAW"}}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rn.Run(ctx); close(done) }()
	d.stop = func() { cancel(); <-done }
	t.Cleanup(d.stop)
	d.r, d.work, d.url = pushRepo(t, d.env)
	return d
}

// run starts one pipeline for each of files (name to jobs) with one push, and
// returns the runs by name.
func (d *dockerEnv) run(files map[string]string) map[string]*store.Run {
	d.t.Helper()
	push := map[string]string{".frg.yml": "on: {push: {branches: [other]}}\njobs: {t: {image: a, steps: ['true']}}\n"} // not pushRepo's
	for name, jobs := range files {
		push[".frg/pipelines/"+name+".yml"] = "name: " + name + "\non: {push: {branches: [x]}}\njobs:\n" + jobs
	}
	pushFiles(d.t, d.work, d.url, "x", push)
	runs, err := d.f.Store.Runs(context.Background(), d.r.ID, 100)
	if err != nil {
		d.t.Fatal(err)
	}
	out := map[string]*store.Run{}
	for _, r := range runs {
		if r.Ref == "refs/heads/x" {
			out[r.Pipeline] = r
		}
	}
	if len(out) != len(files) {
		d.t.Fatalf("%d runs, want %d", len(out), len(files))
	}
	return out
}

// job waits until ok is true for the only job of run, and returns its log, too.
func (d *dockerEnv) job(run *store.Run, what string, ok func(j *store.Job, log string) bool) (*store.Job, string) {
	d.t.Helper()
	end := time.Now().Add(2 * time.Minute)
	for {
		jobs, err := d.f.Store.Jobs(context.Background(), run.ID)
		if err != nil || len(jobs) != 1 {
			d.t.Fatalf("jobs of %s: %v, %v", run.Pipeline, jobs, err)
		}
		b, _ := d.f.Logs.Read(jobs[0].ID)
		if ok(jobs[0], string(b)) {
			return jobs[0], string(b)
		}
		if time.Now().After(end) {
			d.t.Fatalf("%s: waited too long until it %s; it is %s:\n%s", run.Pipeline, what, jobs[0].Status, b)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (d *dockerEnv) finished(run *store.Run) (*store.Job, string) {
	d.t.Helper()
	return d.job(run, "finishes", func(j *store.Job, _ string) bool { return store.IsTerminal(j.Status) })
}

// clean fails if anything is left of the jobs that this runner had.
func (d *dockerEnv) clean() {
	d.t.Helper()
	left, err := filepath.Glob(filepath.Join(d.workDir, "*"))
	if err != nil || len(left) > 0 {
		out, _ := exec.Command("ls", append([]string{"-lanR"}, left...)...).CombinedOutput()
		d.t.Errorf("workspaces left: %v, %v\n%s", left, err, out)
	}
	out, err := exec.Command(d.bin, "ps", "-a", "--filter", "label=frg.job=1", "--format", "{{.Names}}").CombinedOutput()
	if err != nil {
		d.t.Fatalf("docker ps: %v: %s", err, out)
	}
	for _, name := range strings.Fields(string(out)) { // others may be using this engine
		b, _ := exec.Command(d.bin, "inspect", "-f", "{{range .Mounts}}{{.Source}} {{end}}", name).Output()
		if strings.Contains(string(b), d.workDir) {
			d.t.Errorf("container left: %s", name)
		}
	}
	// the networks of jobs with services; they have no mounts to tell whose
	// they are, and only the test's runner makes them on CI
	out, err = exec.Command(d.bin, "network", "ls", "--filter", "label=frg.job=1", "--format", "{{.Name}}").CombinedOutput()
	if err != nil {
		d.t.Fatalf("docker network ls: %v: %s", err, out)
	}
	if left := strings.Fields(string(out)); len(left) > 0 {
		d.t.Errorf("networks left: %v", left)
	}
}

// files that only root can delete, in each place that is easy to miss
const rootFiles = `mkdir -p deep/er .hidden && echo x > deep/er/file && echo x > .hidden/file && echo x > ..odd && chmod 700 deep .hidden`

// TestDockerJobs runs jobs in real containers: they succeed, fail, take too
// long or are cancelled, and nothing of them stays.
func TestDockerJobs(t *testing.T) {
	d := dockerSetup(t)
	ctx := context.Background()
	// an image without a shell: the container is created, but can't start
	imp := exec.Command(d.bin, "import", "-", "localhost/frg-test-empty:1")
	imp.Stdin = bytes.NewReader(make([]byte, 1024)) // an empty tar file
	if out, err := imp.CombinedOutput(); err != nil {
		t.Fatalf("docker import: %v: %s", err, out)
	}
	t.Cleanup(func() { exec.Command(d.bin, "rmi", "-f", "localhost/frg-test-empty:1").Run() })
	// an image that no registry has
	if out, err := exec.Command(d.bin, "pull", "-q", "alpine:3.22").CombinedOutput(); err != nil {
		t.Fatalf("docker pull: %v: %s", err, out)
	}
	if out, err := exec.Command(d.bin, "tag", "alpine:3.22", "localhost:1/frg-test-local:1").CombinedOutput(); err != nil {
		t.Fatalf("docker tag: %v: %s", err, out)
	}
	t.Cleanup(func() { exec.Command(d.bin, "rmi", "localhost:1/frg-test-local:1").Run() })
	runs := d.run(map[string]string{
		"local": `
  j:
    image: localhost:1/frg-test-local:1
    steps: ['true']
`,
		"empty": `
  j:
    image: localhost/frg-test-empty:1
    steps: ['true']
`,
		"good": `
  j:
    image: alpine:3.22
    env: {LINES: "one\ntwo", ONE: a b}
    artifacts: [out/result.txt]
    steps:
      - ` + rootFiles + `
      - echo kept > /tmp/state
      - mkdir out && cat /tmp/state > out/result.txt && test "$(pwd)" = /workspace && test -f .frg.yml
      - test "$(echo "$LINES" | wc -l)" = 2 && test "$ONE" = "a b" && echo env-ok
`,
		"bad": `
  j:
    image: alpine:3.22
    steps: ['` + rootFiles + `', 'exit 7', 'echo not-reached-$((1+1))']
`,
		"slow": `
  j:
    image: alpine:3.22
    timeout: 6s
    steps: ['` + rootFiles + `', 'echo waiting; sleep 600']
`,
		"cancelled": `
  j:
    image: alpine:3.22
    steps: ['` + rootFiles + `', 'echo run$((40+2)); sleep 600']
`,
		"missing": `
  j:
    image: localhost:1/frg/no-such-image:1
    steps: ['true']
`,
		"isolated": `
  j:
    image: alpine:3.22
    steps:
      - grep -E '^(NoNewPrivs|CapBnd)' /proc/self/status
      - for f in memory.max pids.max cpu.max; do echo "$f=$(cat /sys/fs/cgroup/$f)"; done
      - test -e /var/run/docker.sock || echo no-socket=1
      - env | grep -c FRG_RUNNER_PROBE || true
      - echo "mounts=$(grep -c ' /workspace ' /proc/mounts)"
`,
	})

	d.job(runs["cancelled"], "sleeps", func(_ *store.Job, log string) bool { return strings.Contains(log, "\nrun42\n") })
	if err := d.f.CancelRun(ctx, d.admin, d.r, runs["cancelled"]); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]struct {
		status string
		exit   int
		log    string
	}{
		"good":      {store.StatusSuccess, 0, "\nenv-ok\n"},
		"bad":       {store.StatusFailure, 7, "failed with exit code 7"},
		"slow":      {store.StatusFailure, -1, "exceeded its timeout of 6s"},
		"cancelled": {store.StatusCancelled, -1, "job cancelled"},
		"missing":   {store.StatusError, -1, "could not start environment"},
		"local":     {store.StatusSuccess, 0, "using the one on this machine"},
		"empty":     {store.StatusError, -1, "could not start environment"},
		"isolated":  {store.StatusSuccess, 0, "\nno-socket=1\n"},
	} {
		j, log := d.finished(runs[name])
		if j.Status != want.status || j.ExitCode != want.exit || !strings.Contains(log, want.log) {
			t.Errorf("%s: %s, exit code %d; want %s, %d and %q in:\n%s", name, j.Status, j.ExitCode, want.status, want.exit, want.log, log)
		}
		if strings.Contains(log, "not-reached-2") {
			t.Errorf("%s: went on after a failed step", name)
		}
	}
	as, err := d.f.Store.RunArtifacts(ctx, runs["good"].ID)
	if err != nil || len(as) != 1 {
		t.Fatalf("artifacts: %v, %v", as, err)
	}
	if b, err := os.ReadFile(as[0].Path); err != nil || string(b) != "kept\n" {
		t.Errorf("artifact %q, %v", b, err)
	}

	_, log := d.finished(runs["isolated"])
	for _, want := range []string{"NoNewPrivs:\t1", "memory.max=67108864", "pids.max=100", "cpu.max=50000 100000", "mounts=1"} {
		if !strings.Contains(log, "\n"+want+"\n") {
			t.Errorf("isolation: no %q in:\n%s", want, log)
		}
	}
	if i := strings.Index(log, "\nCapBnd:\t"); i < 0 {
		t.Errorf("no capabilities in:\n%s", log)
	} else if caps := log[i+9 : i+25]; strings.IndexByte("2367abef", caps[12]) >= 0 { // NET_RAW is bit 13
		t.Errorf("NET_RAW wasn't dropped: %s", caps)
	}
	d.stop() // waits for the cleanup, which comes after the result
	d.clean()
}

// TestDockerRunnerStops: a runner that is stopped takes its containers and
// files with it.
func TestDockerRunnerStops(t *testing.T) {
	d := dockerSetup(t)
	run := d.run(map[string]string{"long": "\n  j:\n    image: alpine:3.22\n    steps: ['" + rootFiles + "', 'echo run$((40+2)); sleep 600']\n"})["long"]
	d.job(run, "sleeps", func(_ *store.Job, log string) bool { return strings.Contains(log, "\nrun42\n") })
	d.stop()
	if j, log := d.finished(run); j.Status != store.StatusError || !strings.Contains(log, "runner shut down") {
		t.Errorf("%s:\n%s", j.Status, log)
	}
	d.clean()
}

// TestDockerJobDebug attaches an interactive debug shell into a running job
// container and verifies commands execute inside /workspace and clean up cleanly.
func TestDockerJobDebug(t *testing.T) {
	d := dockerSetup(t)
	d.f.Cfg.CI.AllowDebug = true
	ctx := context.Background()

	run := d.run(map[string]string{
		"dbg": "\n  j:\n    image: alpine:3.22\n    steps: ['echo dbg-ready; sleep 120']\n",
	})["dbg"]
	j, _ := d.job(run, "starts", func(_ *store.Job, log string) bool {
		return strings.Contains(log, "\ndbg-ready\n")
	})

	sess, err := d.f.StartJobDebug(ctx, d.admin, d.r, run, j.ID, forge.DebugOptions{PTY: false})
	if err != nil {
		t.Fatalf("StartJobDebug: %v", err)
	}
	var out bytes.Buffer
	code, err := sess.Run(ctx, strings.NewReader("pwd\necho container-debug-ok\nexit 0\n"), &out, nil)
	sess.Close()
	if err != nil || code != 0 {
		t.Fatalf("debug Run: code=%d err=%v out=%q", code, err, out.String())
	}
	if !strings.Contains(out.String(), "/workspace") || !strings.Contains(out.String(), "container-debug-ok") {
		t.Errorf("unexpected container debug output: %q", out.String())
	}

	if err := d.f.CancelRun(ctx, d.admin, d.r, run); err != nil {
		t.Fatal(err)
	}
	d.finished(run)
	d.stop()
	d.clean()
}
