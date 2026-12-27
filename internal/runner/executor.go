package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

// executor runs job steps in some environment.
type executor interface {
	Start(ctx context.Context, out io.Writer) error
	Exec(ctx context.Context, script string, out io.Writer) (exitCode int, err error)
	Fix(ctx context.Context) // normalise workspace ownership before reading artifacts
	Stop()
}

func envList(env map[string]string, withValues bool) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if withValues {
			out = append(out, k+"="+env[k])
		} else {
			out = append(out, k)
		}
	}
	return out
}

func exitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return -1, err
}

// ---------------------------------------------------------------- docker

const defaultPidsLimit = 512

// dockerExecutor starts one long-lived container per job (so state carries
// across steps) and runs each step with `docker exec`.
type dockerExecutor struct {
	bin, name, image, ws, network string
	socket                        string   // host Docker socket to mount, if any
	memory                        string   // --memory limit (e.g. "2g"), optional
	cpus                          string   // --cpus limit (e.g. "2"), optional
	pidsLimit                     int      // --pids-limit (0 = defaultPidsLimit, <0 = disabled)
	capDrop                       []string // --cap-drop capabilities, optional
	capAdd                        []string // --cap-add capabilities, optional
	env                           map[string]string
	multi                         map[string]string // env vars containing CR/LF, passed via exec stdin
	created                       bool              // there may be a container
	started                       bool
}

// cmd builds a host docker CLI command with a clean host environment. Job
// environment variables must NEVER be added to the host docker process's
// environment (otherwise a pipeline could set DOCKER_HOST, DOCKER_CONFIG,
// LD_PRELOAD, PATH, etc. for the host CLI).
func (d *dockerExecutor) cmd(ctx context.Context, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, d.bin, args...)
	c.Env = hostEnv()
	return c
}

// partitionEnv validates env keys/values and splits single-line entries (safe
// for `docker run --env-file`) from multi-line entries (which contain CR or LF
// and would be split by --env-file).
func partitionEnv(env map[string]string) (single, multi map[string]string, err error) {
	single = make(map[string]string, len(env))
	multi = map[string]string{}
	for k, v := range env {
		if err := ci.ValidEnvName(k); err != nil {
			return nil, nil, err
		}
		if strings.IndexByte(v, 0) >= 0 {
			return nil, nil, fmt.Errorf("environment variable %q contains NUL byte", k)
		}
		if strings.ContainsAny(v, "\r\n") {
			multi[k] = v
		} else {
			single[k] = v
		}
	}
	return single, multi, nil
}

// writeEnvFile writes single-line KEY=VALUE entries to a private (0600) temp
// file for `docker run --env-file`, keeping secrets out of argv and host env.
func writeEnvFile(env map[string]string) (string, error) {
	f, err := os.CreateTemp("", "frg-env-*")
	if err != nil {
		return "", err
	}
	path := f.Name()
	var b strings.Builder
	for _, kv := range envList(env, true) {
		b.WriteString(kv)
		b.WriteByte('\n')
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// exportScript renders multi-line environment variables as POSIX shell exports
// piped on stdin to `docker exec -i`, keeping secrets out of argv and host env.
func exportScript(env map[string]string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString("export ")
		b.WriteString(k)
		b.WriteString("='")
		b.WriteString(strings.ReplaceAll(env[k], "'", `'\''`))
		b.WriteString("'\n")
	}
	// Trailing no-op ensures $(cat) does not strip trailing newlines inside values.
	b.WriteString(":\n")
	return b.String()
}

func validCap(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func normalizeCaps(caps []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, raw := range caps {
		for _, part := range strings.Split(raw, ",") {
			c := strings.TrimSpace(part)
			if c == "" {
				continue
			}
			if !validCap(c) {
				return nil, fmt.Errorf("invalid Linux capability %q", c)
			}
			upper := strings.ToUpper(c)
			if !seen[upper] {
				seen[upper] = true
				out = append(out, upper)
			}
		}
	}
	return out, nil
}

// limits are the restrictions for every container that runs the job's image,
// which may be anything.
func (d *dockerExecutor) limits() ([]string, error) {
	args := []string{"--security-opt=no-new-privileges:true"}
	capDrop, err := normalizeCaps(d.capDrop)
	if err != nil {
		return nil, fmt.Errorf("invalid cap-drop: %w", err)
	}
	capAdd, err := normalizeCaps(d.capAdd)
	if err != nil {
		return nil, fmt.Errorf("invalid cap-add: %w", err)
	}
	for _, cap := range capDrop {
		args = append(args, "--cap-drop="+cap)
	}
	for _, cap := range capAdd {
		args = append(args, "--cap-add="+cap)
	}
	pids := d.pidsLimit
	if pids == 0 {
		pids = defaultPidsLimit
	}
	if pids > 0 {
		args = append(args, "--pids-limit", strconv.Itoa(pids))
	}
	if d.memory != "" {
		args = append(args, "--memory", d.memory)
	}
	if d.cpus != "" {
		args = append(args, "--cpus", d.cpus)
	}
	return args, nil
}

func (d *dockerExecutor) Start(ctx context.Context, out io.Writer) error {
	single, multi, err := partitionEnv(d.env)
	if err != nil {
		return fmt.Errorf("invalid environment: %w", err)
	}
	limits, err := d.limits()
	if err != nil {
		return err
	}
	d.multi = multi

	// pull explicitly so progress is visible in the log
	if err := d.cmd(ctx, "image", "inspect", d.image).Run(); err != nil {
		fmt.Fprintf(out, "%spulling %s…%s\n", cDim, d.image, cReset)
		pull := d.cmd(ctx, "pull", "-q", d.image)
		pull.Stdout, pull.Stderr = out, out
		if err := pull.Run(); err != nil {
			return fmt.Errorf("pull %s: %w", d.image, err)
		}
	}
	args := append([]string{"run", "-d", "--name", d.name, "--label", "frg.job=1",
		"-v", d.ws + ":/workspace", "-w", "/workspace", "--entrypoint", "sh"}, limits...)
	if d.network != "" {
		args = append(args, "--network", d.network)
	}
	if d.socket != "" {
		args = append(args, "-v", d.socket+":/var/run/docker.sock")
	}
	if len(single) > 0 {
		envPath, err := writeEnvFile(single)
		if err != nil {
			return fmt.Errorf("write env file: %w", err)
		}
		defer os.Remove(envPath)
		args = append(args, "--env-file", envPath)
	}
	args = append(args, d.image, "-c", "trap 'exit 0' TERM; while :; do sleep 3600 & wait $!; done")
	c := d.cmd(ctx, args...)
	d.created = true // even if this fails, for example without a shell in the image
	if b, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("docker run: %v: %s", err, b)
	}
	d.started = true
	return nil
}

func (d *dockerExecutor) Exec(ctx context.Context, script string, out io.Writer) (int, error) {
	var c *exec.Cmd
	if len(d.multi) > 0 {
		c = d.cmd(ctx, "exec", "-i", d.name, "sh", "-e", "-c", "eval \"$(cat)\"; exec </dev/null\n"+script)
		c.Stdin = strings.NewReader(exportScript(d.multi))
	} else {
		c = d.cmd(ctx, "exec", d.name, "sh", "-e", "-c", script)
	}
	c.Stdout, c.Stderr = out, out
	// on cancellation kill the container so exec returns promptly
	c.Cancel = func() error {
		d.cmd(context.Background(), "kill", d.name).Run()
		return c.Process.Kill()
	}
	c.WaitDelay = 10 * time.Second
	return exitCode(c.Run())
}

func (d *dockerExecutor) Fix(ctx context.Context) {
	if d.started {
		uid, gid := os.Getuid(), os.Getgid()
		d.cmd(ctx, "exec", d.name, "chown", "-R", fmt.Sprintf("%d:%d", uid, gid), "/workspace").Run()
	}
}

// Stop removes the container and the workspace. On Linux, files that the job
// wrote as root can only be removed from inside a container.
func (d *dockerExecutor) Stop() {
	if !d.created {
		return
	}
	const empty = "rm -rf /workspace/* /workspace/.[!.]* /workspace/..?*"
	run := func(args ...string) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		d.cmd(ctx, args...).Run()
	}
	if d.started {
		run("exec", d.name, "sh", "-c", empty)
	}
	run("rm", "-f", d.name)
	if os.RemoveAll(d.ws) != nil && d.started {
		// The container was killed because the job was cancelled or took too
		// long: use a new one, with the same limits but no network.
		limits, _ := d.limits() // Start checked them
		args := append([]string{"run", "--rm", "--name", d.name + "-cleanup", "--label", "frg.job=1", "--network", "none", "--user", "0",
			"-v", d.ws + ":/workspace", "--entrypoint", "sh"}, limits...)
		run(append(args, d.image, "-c", empty)...)
		run("rm", "-f", d.name+"-cleanup") // if that took too long
	}
}

// ---------------------------------------------------------------- shell

// shellExecutor runs steps directly on the host. No isolation: use only on
// trusted, dedicated machines (or for development).
type shellExecutor struct {
	dir string
	env map[string]string
}

func (s *shellExecutor) Start(ctx context.Context, out io.Writer) error { return nil }
func (s *shellExecutor) Fix(ctx context.Context)                        {}
func (s *shellExecutor) Stop()                                          {}

func (s *shellExecutor) Exec(ctx context.Context, script string, out io.Writer) (int, error) {
	c := exec.CommandContext(ctx, "sh", "-e", "-c", script)
	c.Dir = s.dir
	c.Env = append(hostEnv(), envList(s.env, true)...)
	c.Env = append(c.Env, "FRG_WORKSPACE="+s.dir, "FORGE_WORKSPACE="+s.dir)
	c.Stdout, c.Stderr = out, out
	killTree(c) // cancellation also kills children (sleep, make, …)
	c.WaitDelay = 5 * time.Second
	return exitCode(c.Run())
}

// hostEnv is the runner's environment minus its own credentials and
// settings, which job steps must not see.
func hostEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "FRG_RUNNER_") || strings.HasPrefix(kv, "FRG_SECRET_") ||
			strings.HasPrefix(kv, "FORGE_RUNNER_") || strings.HasPrefix(kv, "FORGE_SECRET_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}
