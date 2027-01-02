package runner

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
)

// skipEmptyWorkspace is a line for a fake docker CLI that runs what it is given:
// Stop's cleanup script is written to file instead. It must never run here,
// because /workspace is this very checkout when the tests are a job of frg's CI.
func skipEmptyWorkspace(file string) string {
	return `case "$*" in *"` + emptyWorkspace + `"*) printf '%s\n' "$*" > "` + file + `"; exit 0 ;; esac`
}

// writeScript writes a program that the test runs. A process that another test
// starts at that moment would inherit the open file, and Linux refuses to run a
// file that is open for writing ("text file busy"): so none starts meanwhile.
func writeScript(t *testing.T, file, script string) {
	t.Helper()
	syscall.ForkLock.RLock()
	err := os.WriteFile(file, []byte(script), 0o755)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
}

// wantEmptyWorkspace checks that Stop asked for the cleanup.
func wantEmptyWorkspace(t *testing.T, file string) {
	t.Helper()
	if b, err := os.ReadFile(file); err != nil || !strings.Contains(string(b), emptyWorkspace) {
		t.Errorf("Stop didn't empty the workspace: %q, %v", b, err)
	}
}

// TestDockerExecutorIsolatesHostEnv verifies that untrusted job environment
// variables (such as DOCKER_HOST, DOCKER_CONFIG, LD_PRELOAD, or secrets) are
// never placed into the host docker CLI's process environment or argv, while
// single-line vars are passed via a 0600 temporary --env-file (cleaned up after
// Start) and multi-line vars are passed over exec stdin.
func TestDockerExecutorIsolatesHostEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test harness requires unix sh")
	}

	dir := t.TempDir()
	envDump := filepath.Join(dir, "host_env.txt")
	argsDump := filepath.Join(dir, "args.txt")
	envFileCopy := filepath.Join(dir, "envfile_copy.txt")
	envFilePathFile := filepath.Join(dir, "envfile_path.txt")
	envFilePermFile := filepath.Join(dir, "envfile_perm.txt")
	execEnvDump := filepath.Join(dir, "exec_host_env.txt")
	execArgsDump := filepath.Join(dir, "exec_args.txt")
	cleanupFile := filepath.Join(dir, "cleanup.txt")

	fakeDocker := filepath.Join(dir, "docker")
	script := `#!/bin/sh
set -e
cmd="$1"
case "$cmd" in
  image)
    exit 0
    ;;
  run)
    env > "` + envDump + `"
    printf '%s\n' "$@" > "` + argsDump + `"
    prev=""
    for a in "$@"; do
      if [ "$prev" = "--env-file" ]; then
        printf '%s' "$a" > "` + envFilePathFile + `"
        cp "$a" "` + envFileCopy + `"
        ls -l "$a" | awk '{print $1}' > "` + envFilePermFile + `"
      fi
      prev="$a"
    done
    exit 0
    ;;
  exec)
    ` + skipEmptyWorkspace(cleanupFile) + `
    env > "` + execEnvDump + `"
    printf '%s\n' "$@" > "` + execArgsDump + `"
    # Shift past: exec [-i] <container> sh -e -c <script>
    shift
    if [ "$1" = "-i" ]; then shift; fi
    shift # container name
    exec "$@"
    ;;
  rm|kill)
    exit 0
    ;;
esac
`
	writeScript(t, fakeDocker, script)

	t.Setenv("FRG_RUNNER_TOKEN", "fgr_host_runner_secret")
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONFIG", "")
	t.Setenv("LD_PRELOAD", "")

	multiVal := "-----BEGIN KEY-----\nabc'def$HOME`id`\n-----END KEY-----\n"
	d := &dockerExecutor{
		bin:    fakeDocker,
		name:   "forge-test-job",
		image:  "alpine:3",
		ws:     t.TempDir(), // not dir: Stop deletes it
		memory: "2g",
		cpus:   "1.5",
		env: map[string]string{
			"DOCKER_HOST":   "tcp://attacker.invalid:2375",
			"DOCKER_CONFIG": "/workspace/.docker",
			"LD_PRELOAD":    "/workspace/evil.so",
			"SINGLE_SECRET": "s3cr3t=with spaces",
			"MULTI_SECRET":  multiVal,
		},
	}

	if err := d.Start(context.Background(), io.Discard); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 1. Host docker run process must NOT see any job env vars or FRG_RUNNER_TOKEN.
	hostEnvBytes, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatal(err)
	}
	hostEnvStr := string(hostEnvBytes)
	for _, forbidden := range []string{
		"tcp://attacker.invalid:2375",
		"/workspace/.docker",
		"/workspace/evil.so",
		"s3cr3t=with spaces",
		"BEGIN KEY",
		"fgr_host_runner_secret",
	} {
		if strings.Contains(hostEnvStr, forbidden) {
			t.Errorf("host docker run env leaked %q", forbidden)
		}
	}

	// 2. Command-line args must NOT contain secret values.
	argsBytes, err := os.ReadFile(argsDump)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(argsBytes)
	for _, secret := range []string{"s3cr3t=with spaces", "BEGIN KEY", "tcp://attacker.invalid:2375"} {
		if strings.Contains(argsStr, secret) {
			t.Errorf("docker run argv leaked %q", secret)
		}
	}
	if !strings.Contains(argsStr, "--env-file") {
		t.Fatalf("expected --env-file in docker run args, got:\n%s", argsStr)
	}
	for _, want := range []string{
		"--security-opt=no-new-privileges:true",
		"--pids-limit\n512",
		"--memory\n2g",
		"--cpus\n1.5",
	} {
		if !strings.Contains(argsStr, want) {
			t.Errorf("docker run args missing hardening flag %q; got:\n%s", want, argsStr)
		}
	}
	if strings.Contains(argsStr, "--cap-drop") || strings.Contains(argsStr, "--cap-add") {
		t.Errorf("docker run args should use Docker default capabilities when capDrop/capAdd are unset; got:\n%s", argsStr)
	}

	// 3. Temp env file must have 0600 perms, contain single-line vars, exclude multi-line vars, and be removed after Start.
	permBytes, _ := os.ReadFile(envFilePermFile)
	if perm := strings.TrimSpace(string(permBytes)); !strings.HasPrefix(perm, "-rw-------") {
		t.Errorf("env file permissions = %q, want -rw-------", perm)
	}
	envFileBytes, err := os.ReadFile(envFileCopy)
	if err != nil {
		t.Fatal(err)
	}
	envFileStr := string(envFileBytes)
	for _, want := range []string{
		"DOCKER_HOST=tcp://attacker.invalid:2375\n",
		"DOCKER_CONFIG=/workspace/.docker\n",
		"SINGLE_SECRET=s3cr3t=with spaces\n",
	} {
		if !strings.Contains(envFileStr, want) {
			t.Errorf("env file missing %q; got:\n%s", want, envFileStr)
		}
	}
	if strings.Contains(envFileStr, "MULTI_SECRET=") {
		t.Errorf("multi-line var should not be in --env-file")
	}
	origPath, _ := os.ReadFile(envFilePathFile)
	if _, err := os.Stat(strings.TrimSpace(string(origPath))); !os.IsNotExist(err) {
		t.Errorf("temp env file %q was not removed after Start", string(origPath))
	}

	// 4. Exec must deliver the exact multi-line value (including quotes, $, backticks, trailing newline)
	// without leaking it into host docker exec env or argv, and must give the step /dev/null on stdin.
	var out bytes.Buffer
	code, err := d.Exec(context.Background(), `printf '%s' "$MULTI_SECRET"; printf '<<STDIN:%s>>' "$(cat)"`, &out)
	if err != nil || code != 0 {
		t.Fatalf("Exec failed: code=%d err=%v out=%q", code, err, out.String())
	}
	wantOut := multiVal + "<<STDIN:>>"
	if out.String() != wantOut {
		t.Errorf("Exec output = %q, want %q", out.String(), wantOut)
	}

	execHostEnv, _ := os.ReadFile(execEnvDump)
	for _, forbidden := range []string{"tcp://attacker.invalid:2375", "BEGIN KEY", "fgr_host_runner_secret"} {
		if strings.Contains(string(execHostEnv), forbidden) {
			t.Errorf("host docker exec env leaked %q", forbidden)
		}
	}
	execArgs, _ := os.ReadFile(execArgsDump)
	if strings.Contains(string(execArgs), "BEGIN KEY") {
		t.Errorf("docker exec argv leaked multi-line secret")
	}

	d.Stop()
	wantEmptyWorkspace(t, cleanupFile)
}

func TestDockerExecutorCapabilities(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("shell test harness requires unix sh")
	}

	dir := t.TempDir()
	argsDump := filepath.Join(dir, "args.txt")
	fakeDocker := filepath.Join(dir, "docker")
	script := `#!/bin/sh
case "$1" in
  image|rm|kill) exit 0 ;;
  run) printf '%s\n' "$@" > "` + argsDump + `"; exit 0 ;;
esac
`
	writeScript(t, fakeDocker, script)

	d := &dockerExecutor{
		bin:     fakeDocker,
		name:    "frg-cap-test",
		image:   "alpine:3",
		ws:      dir,
		capDrop: []string{"all", "NET_RAW, all"},
		capAdd:  []string{"chown,setuid", "SETGID", ""},
	}
	if err := d.Start(context.Background(), io.Discard); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer d.Stop()

	argsBytes, err := os.ReadFile(argsDump)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(argsBytes)
	want := []string{
		"--cap-drop=ALL",
		"--cap-drop=NET_RAW",
		"--cap-add=CHOWN",
		"--cap-add=SETUID",
		"--cap-add=SETGID",
	}
	lastIdx := -1
	for _, w := range want {
		idx := strings.Index(argsStr, w)
		if idx < 0 {
			t.Fatalf("docker run args missing %q; got:\n%s", w, argsStr)
		}
		if idx < lastIdx {
			t.Errorf("expected %q after previous capability flag; got:\n%s", w, argsStr)
		}
		lastIdx = idx
	}
	if strings.Count(argsStr, "--cap-drop=ALL") != 1 {
		t.Errorf("duplicate --cap-drop=ALL in args:\n%s", argsStr)
	}

	for _, bad := range [][]string{{"--privileged"}, {"ALL bad"}, {"123CAP"}} {
		badExec := &dockerExecutor{bin: fakeDocker, name: "frg-bad-cap", image: "alpine:3", ws: dir, capDrop: bad}
		if err := badExec.Start(context.Background(), io.Discard); err == nil {
			t.Errorf("expected error for invalid capDrop %v", bad)
		}
		badExec = &dockerExecutor{bin: fakeDocker, name: "frg-bad-cap", image: "alpine:3", ws: dir, capAdd: bad}
		if err := badExec.Start(context.Background(), io.Discard); err == nil {
			t.Errorf("expected error for invalid capAdd %v", bad)
		}
	}
}

func TestDockerExecutorRejectsInvalidEnv(t *testing.T) {
	t.Parallel()

	d := &dockerExecutor{
		bin:   "docker",
		name:  "forge-bad",
		image: "alpine:3",
		ws:    t.TempDir(),
		env:   map[string]string{"BAD=KEY": "1"},
	}
	if err := d.Start(context.Background(), io.Discard); err == nil {
		t.Fatal("expected error for invalid env key")
	}

	d.env = map[string]string{"GOOD": "has\x00nul"}
	if err := d.Start(context.Background(), io.Discard); err == nil {
		t.Fatal("expected error for NUL byte in env value")
	}
}

func TestExportScriptPreservesSpecialChars(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	want := "line1\n'single' \"double\" $VAR `cmd` \\back\n\n"
	c := exec.Command("sh", "-e", "-c", "eval \"$(cat)\"; exec </dev/null\nprintf '%s' \"$K\"")
	c.Stdin = strings.NewReader(exportScript(map[string]string{"K": want}))
	got, err := c.Output()
	if err != nil {
		t.Fatalf("sh: %v", err)
	}
	if string(got) != want {
		t.Errorf("got %q, want %q", string(got), want)
	}
}

func TestShellExecutorWorkspaceEnv(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	dir := t.TempDir()
	ex := &shellExecutor{dir: dir}
	var out bytes.Buffer
	code, err := ex.Exec(context.Background(), `printf '%s|%s' "$FRG_WORKSPACE" "$FORGE_WORKSPACE"`, &out)
	if err != nil || code != 0 {
		t.Fatalf("Exec failed: code=%d err=%v out=%q", code, err, out.String())
	}
	want := dir + "|" + dir
	if out.String() != want {
		t.Errorf("workspace env = %q, want %q", out.String(), want)
	}
}

func TestSocketRequiresExplicitRequest(t *testing.T) {
	t.Parallel()

	r := &Runner{cfg: Config{DockerSocket: "/socket"}}
	spec := ci.JobSpec{Labels: []string{"docker"}}
	if r.socketForJob(spec) != "" {
		t.Fatal("ordinary job got socket")
	}
	spec.Labels = append(spec.Labels, "docker-socket")
	if r.socketForJob(spec) != "/socket" {
		t.Fatal("explicit request denied")
	}
	spec.Fork = true
	if r.socketForJob(spec) != "" {
		t.Fatal("fork got socket")
	}
}

// TestDockerCleanupLimits: the container that removes what the job's couldn't
// runs the same image, so it gets the same limits, and no network.
func TestDockerCleanupLimits(t *testing.T) {
	t.Parallel()

	if os.Getuid() == 0 {
		t.Skip("root can remove everything")
	}
	dir := t.TempDir()
	ws, calls, docker := filepath.Join(dir, "ws"), filepath.Join(dir, "calls"), filepath.Join(dir, "docker")
	locked := filepath.Join(ws, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	writeScript(t, docker, "#!/bin/sh\necho \"$*\" >> '"+calls+"'\n")
	d := &dockerExecutor{bin: docker, name: "job", image: "alpine:3", ws: ws, network: "ci", memory: "64m", cpus: "1", pidsLimit: 50, capDrop: []string{"ALL"}}
	if err := d.Start(t.Context(), io.Discard); err != nil {
		t.Fatal(err)
	}
	d.Stop()
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	var cleanup string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "run --rm ") {
			cleanup = l
		}
	}
	for _, want := range []string{"--network none ", "--security-opt=no-new-privileges:true ", "--cap-drop=ALL ", "--memory 64m ", "--cpus 1 ", "--pids-limit 50 "} {
		if !strings.Contains(cleanup, want) {
			t.Errorf("no %q in %q", want, cleanup)
		}
	}
}
