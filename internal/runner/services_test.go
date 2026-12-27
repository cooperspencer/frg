package runner

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/rs/zerolog"
)

// fakeDocker writes a docker CLI that logs each call as one line to the
// returned file. FAKE_READY=fail makes ready checks fail, FAKE_READY=2 makes
// the first two fail; FAKE_RUNNING is what inspect says about a container.
func fakeDocker(t *testing.T) (bin, calls string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	dir := t.TempDir()
	bin, calls = filepath.Join(dir, "docker"), filepath.Join(dir, "calls")
	tries := filepath.Join(dir, "tries")
	script := `#!/bin/sh
echo "$*" >> '` + calls + `'
prev=""
for a in "$@"; do
  if [ "$prev" = "--env-file" ]; then echo "env-file: $(cat "$a")" >> '` + calls + `'; fi
  prev="$a"
done
case "$1" in
image) echo sha256:1 ;;
inspect) echo "${FAKE_RUNNING:-true}" ;;
logs) echo "database system is starting up" ;;
exec)
  case "$2" in *-svc-*) ;; *) exit 0 ;; esac
  case "${FAKE_READY:-0}" in
  fail) echo "no response"; exit 1 ;;
  *) n=$(cat '` + tries + `' 2>/dev/null || echo 0); n=$((n+1)); echo $n > '` + tries + `'
     [ "$n" -gt "${FAKE_READY:-0}" ] || { echo "no response"; exit 1; } ;;
  esac ;;
ps) echo "c1 c2" ;;
network) [ "$2" = ls ] && echo n1 ;;
esac
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func readCalls(t *testing.T, calls string) []string {
	t.Helper()
	b, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// index returns the position of the first call that contains all of parts.
func index(calls []string, parts ...string) int {
	for i, c := range calls {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(c, p)
		}
		if ok {
			return i
		}
	}
	return -1
}

func serviceExecutor(t *testing.T, bin string) *dockerExecutor {
	t.Helper()
	readyPause = 10 * time.Millisecond
	t.Cleanup(func() { readyPause = time.Second })
	return &dockerExecutor{
		bin: bin, name: "frg-job-1-x", owner: "runner-7", image: "golang:1", ws: t.TempDir(), network: "compose",
		pull: "missing", memory: "1g", pidsLimit: 50, capDrop: []string{"NET_RAW"},
		env: map[string]string{"SECRET": "job-only"},
		services: []ci.Service{
			{Name: "cache", Image: "redis:7"},
			{Name: "db", Image: "postgres:17", Env: map[string]string{"POSTGRES_PASSWORD": "pw"}, Ready: "pg_isready", ReadyTimeout: "5s"},
		},
	}
}

// TestServices: services start on a network of the job's own, with the job's
// limits and only their own environment; the job joins that network and the
// runner's; the steps wait until they are ready; and Stop removes it all.
func TestServices(t *testing.T) {
	bin, log := fakeDocker(t)
	t.Setenv("FAKE_READY", "2")
	d := serviceExecutor(t, bin)
	var out strings.Builder
	if err := d.Start(context.Background(), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	calls := readCalls(t, log)
	net := index(calls, "network create --label frg.job=1 --label frg.runner=runner-7 frg-job-1-x-net")
	db := index(calls, "run -d --name frg-job-1-x-svc-db --network frg-job-1-x-net --network-alias db",
		"--label frg.runner=runner-7", "--security-opt=no-new-privileges:true", "--cap-drop=NET_RAW", "--pids-limit 50", "--memory 1g", "--env-file", "postgres:17")
	cache := index(calls, "run -d --name frg-job-1-x-svc-cache --network frg-job-1-x-net --network-alias cache", "--memory 1g", "redis:7")
	job := index(calls, "run -d --name frg-job-1-x ", "--network frg-job-1-x-net", "golang:1")
	connect := index(calls, "network connect compose frg-job-1-x")
	if net < 0 || db < net || cache < net || job < db || connect < job {
		t.Fatalf("order: network %d, db %d, cache %d, job %d, connect %d:\n%s", net, db, cache, job, connect, strings.Join(calls, "\n"))
	}
	if strings.Contains(calls[cache], "--env-file") {
		t.Errorf("cache has no environment: %s", calls[cache])
	}
	if i := index(calls, "env-file: POSTGRES_PASSWORD=pw"); i != db+1 {
		t.Errorf("db's environment: %d, want %d", i, db+1)
	}
	if strings.Contains(strings.Join(calls, "\n"), "job-only") && index(calls, "env-file: SECRET=job-only") != job+1 {
		t.Errorf("a service got the job's environment:\n%s", strings.Join(calls, "\n"))
	}
	if n := strings.Count(strings.Join(calls, "\n"), "exec frg-job-1-x-svc-db sh -c pg_isready"); n != 3 {
		t.Errorf("%d ready checks, want 3", n)
	}
	for _, want := range []string{"service db is ready", "service cache is ready"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in %s", want, out.String())
		}
	}

	os.Remove(log)
	d.Stop()
	calls = readCalls(t, log)
	rmJob := index(calls, "rm -f frg-job-1-x")
	rmSvc := index(calls, "rm -f frg-job-1-x-svc-cache frg-job-1-x-svc-db")
	rmNet := index(calls, "network rm frg-job-1-x-net")
	if rmJob < 0 || rmSvc < 0 || rmNet < rmSvc {
		t.Errorf("cleanup:\n%s", strings.Join(calls, "\n"))
	}
}

// TestServiceNotReady: a service that never gets ready, or stops, ends the
// job before its steps with its last output; everything is still removed.
func TestServiceNotReady(t *testing.T) {
	for _, c := range []struct{ ready, running, want string }{
		{"fail", "true", "service db: not ready after 1s: no response"},
		{"fail", "false", "it stopped"}, // cache, checked first
	} {
		bin, log := fakeDocker(t)
		t.Setenv("FAKE_READY", c.ready)
		t.Setenv("FAKE_RUNNING", c.running)
		d := serviceExecutor(t, bin)
		d.services[1].ReadyTimeout = "1s"
		var out strings.Builder
		err := d.Start(context.Background(), &out)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("error %v, want %q", err, c.want)
		}
		if !strings.Contains(out.String(), "the last output of service") || !strings.Contains(out.String(), "database system is starting up") {
			t.Errorf("no service output in %s", out.String())
		}
		d.Stop()
		calls := readCalls(t, log)
		if index(calls, "rm -f frg-job-1-x-svc-cache frg-job-1-x-svc-db") < 0 || index(calls, "network rm frg-job-1-x-net") < 0 {
			t.Errorf("cleanup:\n%s", strings.Join(calls, "\n"))
		}
	}
}

// TestServiceStartFails: whatever was created before a failure is removed, and
// nothing is created for an invalid service.
func TestServiceStartFails(t *testing.T) {
	bin, log := fakeDocker(t)
	d := serviceExecutor(t, bin)
	d.services[0].Image = "-v/:/host"
	if err := d.Start(context.Background(), &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "invalid image") {
		t.Fatalf("error %v", err)
	}
	d.Stop()
	if calls := readCalls(t, log); index(calls, "network create") >= 0 || index(calls, "run") >= 0 {
		t.Errorf("calls:\n%s", strings.Join(calls, "\n"))
	}

	// without services, no network either
	os.Remove(log)
	d = serviceExecutor(t, bin)
	d.services = nil
	if err := d.Start(context.Background(), &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	d.Stop()
	calls := readCalls(t, log)
	if index(calls, "network create") >= 0 || index(calls, "network rm") >= 0 || index(calls, "--network compose") < 0 {
		t.Errorf("calls:\n%s", strings.Join(calls, "\n"))
	}
}

// TestLeftoverNetworks: the cleanup after a runner that is gone removes its
// networks after its containers.
func TestLeftoverNetworks(t *testing.T) {
	bin, log := fakeDocker(t)
	r := &Runner{cfg: Config{Docker: bin}, log: zerolog.Nop()}
	n, err := r.removeContainers(context.Background(), "runner-7")
	if err != nil || n != 2 {
		t.Fatalf("%d, %v", n, err)
	}
	calls := readCalls(t, log)
	rm := index(calls, "rm -f c1 c2")
	ls := index(calls, "network ls -q --filter label=frg.runner=runner-7")
	rmNet := index(calls, "network rm n1")
	if index(calls, "ps -aq --filter label=frg.runner=runner-7") != 0 || rm < 0 || ls < rm || rmNet < ls {
		t.Errorf("calls:\n%s", strings.Join(calls, "\n"))
	}
}
