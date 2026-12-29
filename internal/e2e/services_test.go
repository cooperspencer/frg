package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
)

const servicesPipeline = "on: {push: {branches: [x]}}\njobs:\n  j:\n    image: alpine:3.22\n    services: {db: {image: postgres:17-alpine}}\n    steps: ['echo not-reached-$((1+1))']\n"

// onlyJob waits for the only job of the only run on x to end, and returns it
// with its log.
func onlyJob(t *testing.T, e *env, r *store.Repo) (*store.Job, string) {
	t.Helper()
	ctx := context.Background()
	var job *store.Job
	waitFor(t, "the job", func() bool {
		runs, _ := e.f.Store.Runs(ctx, r.ID, 10)
		for _, run := range runs {
			if run.Ref == "refs/heads/x" {
				js, _ := e.f.Store.Jobs(ctx, run.ID)
				if len(js) == 1 && store.IsTerminal(js[0].Status) {
					job = js[0]
				}
			}
		}
		return job != nil
	})
	b, _ := e.f.Logs.Read(job.ID)
	return job, string(b)
}

// TestServicesNeedContainers: capability-based scheduling keeps a services job
// queued instead of letting a shell-only runner claim and fail it, explains why
// in WaitingFor, and ci lint / ci plan report the docker requirement.
func TestServicesNeedContainers(t *testing.T) {
	e := setup(t)
	e.startRunner(t, "shell")
	r, work, url := pushRepo(t, e)
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": servicesPipeline})
	ctx := context.Background()
	var run *store.Run
	var job *store.Job
	waitFor(t, "queued services job", func() bool {
		runs, _ := e.f.Store.Runs(ctx, r.ID, 10)
		for _, candidate := range runs {
			if candidate.Ref == "refs/heads/x" {
				js, _ := e.f.Store.Jobs(ctx, candidate.ID)
				if len(js) == 1 {
					run, job = candidate, js[0]
					return true
				}
			}
		}
		return false
	})
	// Give the shell runner a brief window to prove it does NOT claim a services job.
	time.Sleep(400 * time.Millisecond)
	jNow, err := e.f.Store.JobByID(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if jNow.Status != store.StatusQueued {
		t.Fatalf("shell runner should not claim services job: got status %s", jNow.Status)
	}
	notes := e.f.WaitingFor(ctx, r, run, []*store.Job{jNow})
	if !strings.Contains(notes[jNow.ID], "requires a docker, podman, or kubernetes runner") {
		t.Errorf("WaitingFor = %q, want container/kubernetes runner explanation", notes[jNow.ID])
	}
	var out bytes.Buffer
	c := &sshd.CLI{F: e.f, User: e.admin, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx}
	c.Run([]string{"ci", "lint", "admin/app", "x"})
	has(t, "ci lint", out.String(), "note: j: services db need a runner with the docker executor")
}

// TestServicesNeedNewRunner: a runner that doesn't name the feature in its
// claim, as older ones don't, gets an error instead of a job without services.
func TestServicesNeedNewRunner(t *testing.T) {
	e := setup(t)
	r, work, url := pushRepo(t, e)
	tok, err := e.f.Store.CreateRunner(context.Background(), "old", nil)
	if err != nil {
		t.Fatal(err)
	}
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": servicesPipeline})
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		body, _ := json.Marshal(map[string]any{"protocol": 2, "labels": []string{"docker"}})
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/runner/claim", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var p ci.JobPayload
		json.NewDecoder(resp.Body).Decode(&p)
		resp.Body.Close()
		if resp.StatusCode == 200 && len(p.Spec.Services) > 0 {
			t.Fatal("an old runner got the job")
		}
		if resp.StatusCode >= 400 {
			break
		}
	}
	j, log := onlyJob(t, e, r)
	if j.Status != store.StatusError || !strings.Contains(log, "runner old is too old for this job, which uses services") {
		t.Errorf("%s:\n%s", j.Status, log)
	}
}

// TestDockerServices: jobs reach their services by name once they are ready,
// and nothing of them stays after success, failure, timeout and cancellation.
func TestDockerServices(t *testing.T) {
	d := dockerSetup(t)
	ctx := context.Background()
	for _, img := range []string{"alpine:3.22", "postgres:17-alpine"} {
		if out, err := exec.Command(d.bin, "pull", "-q", img).CombinedOutput(); err != nil {
			t.Fatalf("docker pull: %v: %s", err, out)
		}
	}
	// The service has the job's limits (see dockerSetup); its ready check says so.
	const db = `
    services:
      db:
        image: postgres:17-alpine
        env: {POSTGRES_PASSWORD: pw}
        ready: pg_isready -h 127.0.0.1 -U postgres && test "$(cat /sys/fs/cgroup/pids.max)" = 100 && grep -q '^NoNewPrivs:.*1' /proc/self/status
`
	runs := d.run(map[string]string{
		"good": `
  j:
    image: postgres:17-alpine` + db + `
    steps:
      - PGPASSWORD=pw psql -h db -U postgres -tAc 'select 40+2'
      - test -z "$POSTGRES_PASSWORD" && echo no-service-env
`,
		"bad": `
  j:
    image: postgres:17-alpine` + db + `
    steps: ['PGPASSWORD=pw psql -h db -U postgres -c "select 1" && exit 7']
`,
		"never": `
  j:
    image: alpine:3.22
    services: {db: {image: postgres:17-alpine, env: {POSTGRES_PASSWORD: pw}, ready: "false", ready_timeout: 3s}}
    steps: ['echo not-reached-$((1+1))']
`,
		"slow": `
  j:
    image: alpine:3.22
    timeout: 40s` + db + `
    steps: ['echo waiting; sleep 600']
`,
		"cancelled": `
  j:
    image: alpine:3.22` + db + `
    steps: ['echo run$((40+2)); sleep 600']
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
		"good":      {store.StatusSuccess, 0, "\n42\n"},
		"bad":       {store.StatusFailure, 7, "failed with exit code 7"},
		"never":     {store.StatusError, -1, "service db: not ready after 3s"},
		"slow":      {store.StatusFailure, -1, "exceeded its timeout of 40s"},
		"cancelled": {store.StatusCancelled, -1, "job cancelled"},
	} {
		j, log := d.finished(runs[name])
		if j.Status != want.status || j.ExitCode != want.exit || !strings.Contains(log, want.log) {
			t.Errorf("%s: %s, exit code %d; want %s, %d and %q in:\n%s", name, j.Status, j.ExitCode, want.status, want.exit, want.log, log)
		}
		if name == "good" && !strings.Contains(log, "\nno-service-env\n") {
			t.Errorf("the job got the service's environment:\n%s", log)
		}
		if strings.Contains(log, "not-reached-2") {
			t.Errorf("%s: steps ran without a ready service", name)
		}
	}
	d.stop()
	d.clean()
}
