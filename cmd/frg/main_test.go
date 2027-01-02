package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alecthomas/kong"

	"github.com/cooperspencer/frg/internal/runner"
)

// parse runs the real command line through kong without executing it.
func parse(t *testing.T, args ...string) (*cli, string, error) {
	t.Helper()
	var c cli
	var out bytes.Buffer
	p, err := newParser(&c, kong.Writers(&out, &out), kong.Exit(func(int) { panic("exit") }))
	if err != nil {
		t.Fatal(err)
	}
	var ctx *kong.Context
	func() {
		defer func() {
			if r := recover(); r != nil && r != "exit" {
				panic(r)
			}
		}()
		ctx, err = p.Parse(compatArgs(args))
	}()
	if ctx == nil {
		return &c, out.String(), err
	}
	return &c, ctx.Command(), err
}

func TestCommandLine(t *testing.T) {
	c, cmd, err := parse(t, "serve", "-c", "/etc/frg/frg.yaml", "-debug")
	if err != nil || cmd != "serve" || c.Serve.Config != "/etc/frg/frg.yaml" || !c.Serve.Debug {
		t.Errorf("serve: %v %q %+v", err, cmd, c.Serve)
	}
	// the flag package's single-dash long flags still work, as does --flag=value
	c, _, err = parse(t, "runner", "-server", "http://x", "--token=fgr_1", "-concurrency", "2", "-labels", "gpu")
	if err != nil || c.Runner.Server != "http://x" || c.Runner.Token != "fgr_1" || c.Runner.Concurrency != 2 || c.Runner.Labels != "gpu" ||
		c.Runner.Executor != "docker" || c.Runner.LogFormat != "pretty" {
		t.Errorf("runner: %v %+v", err, c.Runner)
	}
	if _, _, err := parse(t, "runner", "--executor", "vm"); err == nil {
		t.Error("unknown executor accepted")
	}
	if _, _, err := parse(t, "runner", "--concurrency", "0"); err == nil {
		t.Error("concurrency 0 accepted")
	}
	if _, _, err := parse(t, "runner", "--cache-max-mb", "-1"); err == nil {
		t.Error("negative cache-max-mb accepted")
	}
	c, _, err = parse(t, "runner", "--cache-dir", "/var/cache/frg", "--cache-max-mb", "0")
	if err != nil || c.Runner.CacheDir != "/var/cache/frg" || c.Runner.CacheMaxMB != 0 {
		t.Errorf("runner cache flags: %v %+v", err, c.Runner)
	}
	if c.Runner.CacheMaxEntryMB != 256 {
		t.Errorf("default cache-max-entry-mb: %d", c.Runner.CacheMaxEntryMB)
	}
	if _, _, err := parse(t, "runner", "--cache-max-entry-mb", "0"); err == nil {
		t.Error("cache-max-entry-mb 0 accepted")
	}
	// admin passes everything after its own flags to the SSH CLI untouched
	c, cmd, err = parse(t, "admin", "-c", "f.yaml", "user", "create", "-admin", "alice", "ssh-ed25519 AAAA")
	if err != nil || cmd != "admin <args>" || c.Admin.Config != "f.yaml" || !reflect.DeepEqual(c.Admin.Args, []string{"user", "create", "-admin", "alice", "ssh-ed25519 AAAA"}) {
		t.Errorf("admin: %v %q %+v", err, cmd, c.Admin)
	}
	if c, _, err := parse(t, "admin", "rekey", "-old-key-file", "data/secret.key"); err != nil || !reflect.DeepEqual(c.Admin.Args, []string{"rekey", "--old-key-file", "data/secret.key"}) {
		t.Errorf("admin rekey: %v %+v", err, c.Admin)
	}
	if c, cmd, err := parse(t, "hook", "pre-receive"); err != nil || cmd != "hook <name>" || c.Hook.Name != "pre-receive" {
		t.Errorf("hook: %v %q", err, cmd)
	}
	for _, args := range [][]string{{}, {"help"}, {"--help"}} {
		if _, out, _ := parse(t, args...); !strings.Contains(out, "Usage: frg <command>") || !strings.Contains(out, "runner") || strings.Contains(out, "hook") {
			t.Errorf("help for %v:\n%s", args, out)
		}
	}
	if _, out, _ := parse(t, "help", "serve"); !strings.Contains(out, "Usage: frg serve") || !strings.Contains(out, "FRG_DATA_DIR") {
		t.Errorf("help serve:\n%s", out)
	}
	if _, out, _ := parse(t, "--version"); !strings.Contains(out, "frg "+version) {
		t.Errorf("--version: %q", out)
	}
	if _, _, err := parse(t, "frobnicate"); err == nil {
		t.Error("unknown command accepted")
	}
}

// kong makes cp-us of CPUs: these flags have the names that the docs use, and
// still take the old ones.
func TestRunnerFlagNames(t *testing.T) {
	for _, f := range [][]string{
		{"--cpus", "2", "--selinux-relabel", "--k8s-namespace", "ci", "--k8s-service-account", "jobs"},
		{"--cp-us", "2", "--se-linux-relabel", "--k-8-s-namespace", "ci", "--k-8-s-service-acct", "jobs"},
	} {
		c, _, err := parse(t, append([]string{"runner"}, f...)...)
		if r := c.Runner; err != nil || r.CPUs != "2" || !r.SELinuxRelabel || r.K8sNamespace != "ci" || r.K8sServiceAcct != "jobs" {
			t.Errorf("%v: %v %+v", f, err, r)
		}
	}
}

// The commands in the systemd units that we ship have to work.
func TestSystemdUnits(t *testing.T) {
	units, _ := filepath.Glob("../../deploy/*.service")
	if len(units) == 0 {
		t.Fatal("no units")
	}
	for _, u := range units {
		b, err := os.ReadFile(u)
		if err != nil {
			t.Fatal(err)
		}
		_, line, ok := strings.Cut(string(b), "\nExecStart=/usr/local/bin/frg ")
		line, _, _ = strings.Cut(line, "\n")
		if _, _, err := parse(t, strings.Fields(line)...); !ok || err != nil {
			t.Errorf("%s: frg %s: %v", u, line, err)
		}
	}
}

func TestRunnerEnv(t *testing.T) {
	t.Setenv("FRG_RUNNER_SERVER", "https://forge.example")
	t.Setenv("FRG_RUNNER_CONCURRENCY", "3")
	t.Setenv("FRG_RUNNER_EXECUTOR", "shell")
	t.Setenv("FRG_RUNNER_CAP_DROP", "ALL")
	t.Setenv("FRG_RUNNER_CAP_ADD", "CHOWN,SETUID")
	t.Setenv("FRG_RUNNER_CACHE_DIR", "/tmp/custom-cache")
	t.Setenv("FRG_RUNNER_CACHE_MAX_MB", "512")
	t.Setenv("FRG_RUNNER_CACHE_MAX_ENTRY_MB", "384")
	t.Setenv("FRG_LOG_FORMAT", "json")
	c, _, err := parse(t, "runner", "--token", "fgr_x")
	if err != nil || c.Runner.Server != "https://forge.example" || c.Runner.Concurrency != 3 || c.Runner.Executor != "shell" || c.Runner.LogFormat != "json" ||
		c.Runner.CacheDir != "/tmp/custom-cache" || c.Runner.CacheMaxMB != 512 || c.Runner.CacheMaxEntryMB != 384 ||
		!reflect.DeepEqual(c.Runner.CapDrop, []string{"ALL"}) || !reflect.DeepEqual(c.Runner.CapAdd, []string{"CHOWN", "SETUID"}) {
		t.Errorf("runner from env: %v %+v", err, c.Runner)
	}
	// empty env vars leave capabilities unset (Docker defaults)
	t.Setenv("FRG_RUNNER_CAP_DROP", "")
	t.Setenv("FRG_RUNNER_CAP_ADD", "")
	c, _, err = parse(t, "runner", "--token", "fgr_x")
	if err != nil || len(c.Runner.CapDrop) != 0 || len(c.Runner.CapAdd) != 0 {
		t.Errorf("runner with empty cap env: %v drop=%v add=%v", err, c.Runner.CapDrop, c.Runner.CapAdd)
	}
	// flags win over the environment and can be repeated
	c, _, err = parse(t, "runner", "--server", "http://flag", "--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "SETUID,SETGID")
	if err != nil || c.Runner.Server != "http://flag" || !reflect.DeepEqual(c.Runner.CapDrop, []string{"ALL"}) ||
		!reflect.DeepEqual(c.Runner.CapAdd, []string{"CHOWN", "SETUID", "SETGID"}) {
		t.Errorf("flag over env: %v %+v", err, c.Runner)
	}
	t.Setenv("FRG_RUNNER_CONCURRENCY", "lots")
	if _, _, err := parse(t, "runner"); err == nil {
		t.Error("FRG_RUNNER_CONCURRENCY=lots accepted")
	}
}

func TestRunnerFileCacheEntryLimit(t *testing.T) {
	mb := func(n int) *int { return &n }
	for _, tt := range []struct {
		flag int64
		file *int
		want int64
	}{
		{256, nil, 256},
		{256, mb(600), 600},
		{256, mb(64), 64},
		{512, mb(600), 512}, // the flag wins
	} {
		cfg := runner.Config{CacheMaxEntryBytes: tt.flag << 20}
		if err := mergeRunnerFileConfig(&cfg, &runner.FileConfig{CacheMaxEntryMB: tt.file}); err != nil || cfg.CacheMaxEntryBytes != tt.want<<20 {
			t.Errorf("flag %d: got %d MiB, want %d (%v)", tt.flag, cfg.CacheMaxEntryBytes>>20, tt.want, err)
		}
	}
	if err := mergeRunnerFileConfig(&runner.Config{}, &runner.FileConfig{CacheMaxEntryMB: mb(0)}); err == nil {
		t.Error("cache_max_entry_mb: 0 accepted")
	}
}

func TestCompatArgs(t *testing.T) {
	for in, want := range map[string]string{
		"serve -c x -debug":                   "serve -c x --debug",
		"runner -server=http://x -labels a,b": "runner --server=http://x --labels a,b",
		"admin -c x repo create -private a/b": "admin -c x repo create -private a/b",
		"admin rekey --old-key-file k":        "admin rekey --old-key-file k",
		"runner -- -debug":                    "runner -- -debug",
		"help runner":                         "runner --help",
	} {
		if got := strings.Join(compatArgs(strings.Fields(in)), " "); got != want {
			t.Errorf("compatArgs(%q) = %q, want %q", in, got, want)
		}
	}
}
