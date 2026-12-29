package runner

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

func TestShellExecutorDebugExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test requires unix sh")
	}
	t.Setenv("FRG_RUNNER_TOKEN", "fgr_host_secret_must_not_leak")
	ws := t.TempDir()
	ex := &shellExecutor{
		dir: ws,
		env: map[string]string{
			"JOB_MARKER": "debug-env-ok",
		},
	}

	// Pipe mode
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	proc, err := ex.DebugExec(ctx, ci.DebugSessionRequest{ID: "s1", PTY: false})
	if err != nil {
		t.Fatalf("DebugExec pipe: %v", err)
	}
	defer proc.kill()

	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(&out, proc.stdout)
	}()
	_, _ = io.WriteString(proc.stdin, "pwd\necho \"$JOB_MARKER\"\necho \"runner=$FRG_RUNNER_TOKEN\"\nexit 5\n")
	_ = proc.stdin.Close()

	code, err := proc.wait()
	<-done
	if err != nil || code != 5 {
		t.Fatalf("wait: code=%d err=%v out=%q", code, err, out.String())
	}
	if !strings.Contains(out.String(), ws) {
		t.Errorf("expected workspace %q in output %q", ws, out.String())
	}
	if !strings.Contains(out.String(), "debug-env-ok") {
		t.Errorf("expected job env in output %q", out.String())
	}
	if strings.Contains(out.String(), "fgr_host_secret_must_not_leak") {
		t.Errorf("runner token leaked into debug shell: %q", out.String())
	}

	// PTY mode with resize
	ptyProc, err := ex.DebugExec(ctx, ci.DebugSessionRequest{ID: "s2", PTY: true, Cols: 90, Rows: 30, Term: "xterm-256color"})
	if err != nil {
		t.Fatalf("DebugExec pty: %v", err)
	}
	defer ptyProc.kill()
	if ptyProc.resize == nil {
		t.Fatal("expected non-nil resize func for PTY mode")
	}
	if err := ptyProc.resize(110, 35); err != nil {
		t.Fatalf("resize: %v", err)
	}
	var ptyOut bytes.Buffer
	ptyDone := make(chan struct{})
	go func() {
		defer close(ptyDone)
		_, _ = io.Copy(&ptyOut, ptyProc.stdout)
	}()
	_, _ = io.WriteString(ptyProc.stdin, "echo pty-ok-$TERM\nexit 0\n")
	code, err = ptyProc.wait()
	<-ptyDone
	if err != nil || code != 0 {
		t.Fatalf("pty wait: code=%d err=%v out=%q", code, err, ptyOut.String())
	}
	if !strings.Contains(ptyOut.String(), "pty-ok-xterm-256color") {
		t.Errorf("expected pty output with TERM, got %q", ptyOut.String())
	}
}

func TestDockerExecutorDebugExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test requires unix sh")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "exec_args.txt")
	envFile := filepath.Join(dir, "exec_host_env.txt")
	cleanupFile := filepath.Join(dir, "cleanup.txt")
	fakeDocker := filepath.Join(dir, "docker")
	script := `#!/bin/sh
set -e
cmd="$1"
case "$cmd" in
  image|run|rm|kill)
    exit 0
    ;;
  exec)
    ` + skipEmptyWorkspace(cleanupFile) + `
    printf '%s\n' "$@" > "` + argsFile + `"
    env > "` + envFile + `"
    shift # exec
    while [ $# -gt 0 ]; do
      case "$1" in
        -i|-it|-t) shift ;;
        -e) shift 2 ;;
        *) break ;;
      esac
    done
    shift # container name
    exec "$@"
    ;;
esac
`
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FRG_RUNNER_TOKEN", "fgr_host_runner_secret")

	d := &dockerExecutor{
		bin:   fakeDocker,
		name:  "frg-job-debug-test",
		image: "alpine:3",
		ws:    t.TempDir(), // not dir: Stop deletes it
		env: map[string]string{
			"DOCKER_HOST": "tcp://untrusted.invalid:2375",
		},
	}

	// Must fail before Start.
	if _, err := d.DebugExec(context.Background(), ci.DebugSessionRequest{ID: "pre"}); err == nil {
		t.Fatal("expected error before Start")
	}

	if err := d.Start(context.Background(), io.Discard); err != nil {
		t.Fatalf("Start: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	proc, err := d.DebugExec(ctx, ci.DebugSessionRequest{ID: "d1", PTY: false, Term: "xterm"})
	if err != nil {
		t.Fatalf("DebugExec: %v", err)
	}
	defer proc.kill()
	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(&out, proc.stdout)
	}()
	_, _ = io.WriteString(proc.stdin, "echo docker-debug-ok\nexit 0\n")
	_ = proc.stdin.Close()
	code, err := proc.wait()
	<-done
	if err != nil || code != 0 || !strings.Contains(out.String(), "docker-debug-ok") {
		t.Fatalf("docker debug exec: code=%d err=%v out=%q", code, err, out.String())
	}

	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(argsBytes)
	for _, want := range []string{"exec", "-i", "-e", "TERM=xterm", "frg-job-debug-test", "sh"} {
		if !strings.Contains(argsStr, want) {
			t.Errorf("docker exec args missing %q:\n%s", want, argsStr)
		}
	}
	envBytes, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(envBytes), "untrusted.invalid") || strings.Contains(string(envBytes), "fgr_host_runner_secret") {
		t.Errorf("host docker exec env leaked forbidden value:\n%s", string(envBytes))
	}

	// Must fail after Stop.
	d.Stop()
	if _, err := d.DebugExec(context.Background(), ci.DebugSessionRequest{ID: "post"}); err == nil {
		t.Fatal("expected error after Stop")
	}
	wantEmptyWorkspace(t, cleanupFile)
}
