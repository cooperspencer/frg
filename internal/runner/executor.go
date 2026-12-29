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
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

// ExecutorCapabilities describes an executor implementation's runtime
// capabilities, decoupled from the scheduler.
type ExecutorCapabilities struct {
	Name             string
	OS               string
	Arch             string
	Rootless         bool
	SupportsServices bool
	SupportsDebug    bool
	Features         []string
}

// executor runs job steps in some environment (shell, docker, podman, or kubernetes).
type executor interface {
	Start(ctx context.Context, out io.Writer) error
	Exec(ctx context.Context, script string, out io.Writer) (exitCode int, err error)
	Fix(ctx context.Context) // normalise workspace ownership before reading artifacts
	Stop()
}

// serviceLogCollector is optionally implemented by executors that run service
// containers and can capture their logs on job completion or failure.
type serviceLogCollector interface {
	CollectServiceLogs(status string, out io.Writer)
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
	owner                         string   // the runner process, see ownerLabel
	pull                          string   // see Config.Pull
	socket                        string   // host Docker socket to mount, if any
	memory                        string   // --memory limit (e.g. "2g"), optional
	cpus                          string   // --cpus limit (e.g. "2"), optional
	pidsLimit                     int      // --pids-limit (0 = defaultPidsLimit, <0 = disabled)
	capDrop                       []string // --cap-drop capabilities, optional
	capAdd                        []string // --cap-add capabilities, optional
	rootless                      bool     // rootless Podman: use --userns=keep-id and skip host chown
	selinuxRelabel                bool     // append :Z to workspace bind mount (SELinux hosts)
	env                           map[string]string
	multi                         map[string]string // env vars containing CR/LF, passed via exec stdin
	mu                            sync.Mutex        // guards started/stopped against concurrent DebugExec
	created                       bool              // there may be a container
	started                       bool
	stopped                       bool

	services []ci.Service // see ci.Service; they need a network of their own
	jobNet   string       // that network, once it may exist
	svcRun   []string     // names of service containers that may exist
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

// limits are the labels and restrictions for every container that runs the
// job's image, which may be anything.
func (d *dockerExecutor) limits() ([]string, error) {
	args := []string{"--label", "frg.job=1", "--label", ownerLabel + "=" + d.owner, "--security-opt=no-new-privileges:true"}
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

	if err := d.pullImage(ctx, out, d.image); err != nil {
		return err
	}
	if err := d.startServices(ctx, out, limits); err != nil {
		return err
	}
	wsMount := d.ws + ":/workspace"
	if d.selinuxRelabel {
		wsMount += ":Z"
	}
	args := append([]string{"run", "-d", "--name", d.name,
		"-v", wsMount, "-w", "/workspace", "--entrypoint", "sh"}, limits...)
	if d.rootless {
		args = append(args, "--userns=keep-id")
	}
	if d.jobNet != "" {
		args = append(args, "--network", d.jobNet)
	} else if d.network != "" {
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
	d.mu.Lock()
	d.started = true
	d.mu.Unlock()
	if d.jobNet != "" && d.network != "" {
		if b, err := d.cmd(ctx, "network", "connect", d.network, d.name).CombinedOutput(); err != nil {
			return fmt.Errorf("connecting the job to network %s: %v: %s", d.network, err, b)
		}
	}
	return d.waitServices(ctx, out)
}

// pullImage gets the image. A tag can point at a newer image than the one that
// is here, so the registry is asked even then; if that fails, for example for an
// image that was built on this machine, the one that is here does.
func (d *dockerExecutor) pullImage(ctx context.Context, out io.Writer, image string) error {
	id := func() string {
		b, err := d.cmd(ctx, "image", "inspect", "-f", "{{.Id}}", image).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	have := id()
	if have == "" {
		fmt.Fprintf(out, "%spulling %s…%s\n", cDim, image, cReset)
		pull := d.cmd(ctx, "pull", "-q", image) // progress is visible in the log
		pull.Stdout, pull.Stderr = out, out
		if err := pull.Run(); err != nil {
			return fmt.Errorf("pull %s: %w", image, err)
		}
		return nil
	}
	if d.pull == "missing" || strings.Contains(image, "@") { // a digest never changes
		return nil
	}
	if b, err := d.cmd(ctx, "pull", "-q", image).CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("pull %s: %w", image, ctx.Err())
		}
		why := strings.TrimSpace(string(b))
		why = why[strings.LastIndexByte(why, '\n')+1:]
		fmt.Fprintf(out, "%s[frg] couldn't check for a newer %s, using the one on this machine: %s%s\n", cDim, image, why, cReset)
	} else if id() != have {
		fmt.Fprintf(out, "%s[frg] updated %s%s\n", cDim, image, cReset)
	}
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
	if d.started && !d.rootless {
		uid, gid := os.Getuid(), os.Getgid()
		d.cmd(ctx, "exec", d.name, "chown", "-R", fmt.Sprintf("%d:%d", uid, gid), "/workspace").Run()
	}
}

// emptyWorkspace is a script that deletes everything in the workspace.
const emptyWorkspace = "rm -rf /workspace/* /workspace/.[!.]* /workspace/..?*"

// quietly runs a cleanup command, whatever happened to the job.
func (d *dockerExecutor) quietly(args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d.cmd(ctx, args...).Run()
}

// DebugExec starts an interactive shell inside the running job container.
func (d *dockerExecutor) DebugExec(ctx context.Context, req ci.DebugSessionRequest) (*debugProcess, error) {
	d.mu.Lock()
	ok := d.started && !d.stopped
	d.mu.Unlock()
	if !ok {
		return nil, errors.New("job container is not running")
	}
	if req.PTY {
		args := []string{"exec", "-it"}
		if req.Term != "" {
			args = append(args, "-e", "TERM="+req.Term)
		}
		args = append(args, d.name, "sh", "-c", "if command -v bash >/dev/null 2>&1; then exec bash -i; else exec sh -i; fi")
		return startPTY(d.cmd(ctx, args...), req.Cols, req.Rows)
	}
	args := []string{"exec", "-i"}
	if req.Term != "" {
		args = append(args, "-e", "TERM="+req.Term)
	}
	args = append(args, d.name, "sh")
	return startPipes(d.cmd(ctx, args...))
}

// Stop removes the containers, the network and the workspace.
func (d *dockerExecutor) Stop() {
	d.mu.Lock()
	d.stopped = true
	started := d.started
	d.mu.Unlock()
	if d.created {
		if started {
			d.quietly("exec", d.name, "sh", "-c", emptyWorkspace)
		}
		d.quietly("rm", "-f", d.name)
	}
	if len(d.svcRun) > 0 {
		d.quietly(append([]string{"rm", "-f"}, d.svcRun...)...)
	}
	if d.jobNet != "" {
		d.quietly("network", "rm", d.jobNet)
	}
	if started {
		d.removeFiles()
	}
}

// removeFiles removes the workspace. On Linux, files that the job wrote as root
// can only be removed from inside a container. The job's own is gone if it was
// killed, because the job was cancelled or took too long, so this uses a new
// one, with the same limits but no network.
func (d *dockerExecutor) removeFiles() {
	if os.RemoveAll(d.ws) == nil {
		return
	}
	limits, _ := d.limits() // New checked them
	wsMount := d.ws + ":/workspace"
	if d.selinuxRelabel {
		wsMount += ":Z"
	}
	args := []string{"run", "--rm", "--name", d.name + "-cleanup", "--network", "none"}
	if !d.rootless {
		args = append(args, "--user", "0")
	}
	args = append(args, "-v", wsMount, "--entrypoint", "sh")
	args = append(args, limits...)
	d.quietly(append(args, d.image, "-c", emptyWorkspace)...)
	d.quietly("rm", "-f", d.name+"-cleanup") // if that took too long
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
	c.Env = append(shellHostEnv(), envList(s.env, true)...)
	c.Env = append(c.Env, "FRG_WORKSPACE="+s.dir, "FORGE_WORKSPACE="+s.dir)
	c.Stdout, c.Stderr = out, out
	killTree(c) // cancellation also kills children (sleep, make, …)
	c.WaitDelay = 5 * time.Second
	return exitCode(c.Run())
}

// DebugExec starts an interactive shell in the job's workspace directory with
// the job's sanitized environment.
func (s *shellExecutor) DebugExec(ctx context.Context, req ci.DebugSessionRequest) (*debugProcess, error) {
	args := []string{}
	if req.PTY {
		args = append(args, "-i")
	}
	c := exec.CommandContext(ctx, "sh", args...)
	c.Dir = s.dir
	c.Env = append(shellHostEnv(), envList(s.env, true)...)
	c.Env = append(c.Env, "FRG_WORKSPACE="+s.dir, "FORGE_WORKSPACE="+s.dir)
	if req.Term != "" {
		c.Env = append(c.Env, "TERM="+req.Term)
	}
	if req.PTY {
		return startPTY(c, req.Cols, req.Rows)
	}
	return startPipes(c)
}

// shellHostEnv returns a minimal allowlisted host environment for shell jobs
// and host git helpers so runner host credentials (AWS_*, KUBECONFIG,
// SSH_AUTH_SOCK, DOCKER_HOST, FRG_RUNNER_*, etc.) never leak into untrusted jobs.
func shellHostEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case "PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "TEMP", "TMP", "LANG", "TZ", "TERM", "SHELL":
			out = append(out, kv)
		default:
			if strings.HasPrefix(k, "LC_") {
				out = append(out, kv)
			}
		}
	}
	return out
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
