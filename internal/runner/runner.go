// Package runner is the CI execution agent. It pulls jobs from a forge
// server over HTTP, executes them in Docker (or directly on the host with the
// shell executor), streams logs back and uploads artifacts. Runners are
// stateless and can be added or removed at any time.
package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	stdpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/rs/zerolog"
)

type Config struct {
	Server      string
	Token       string
	TokenFile   string // optional file holding runner token (avoids exposing token in argv)
	Labels      []string
	Concurrency int
	WorkDir     string
	// CacheDir holds runner-local dependency caches (default: <WorkDir>/cache).
	CacheDir string
	// CacheMaxBytes caps total disk usage of CacheDir (0 = default 1 GiB, <0 = disabled).
	CacheMaxBytes int64
	// CacheMaxEntryBytes caps one compressed archive, local or shared (0 = default 256 MiB).
	CacheMaxEntryBytes int64
	// CacheMaxCount caps the number of cached archives in CacheDir (0 = default 256).
	CacheMaxCount int
	Executor      string // docker | podman | shell | kubernetes
	Docker        string // container CLI binary (docker or podman)
	// SELinuxRelabel appends :Z to container workspace bind mounts (Podman/SELinux hosts).
	SELinuxRelabel bool
	// Registry overrides FRG_REGISTRY for jobs (host[:port]) when the
	// --server address is not how job containers' Docker daemon reaches the
	// registry, e.g. a compose service name.
	Registry string
	// DockerSocket, if set, is the host's Docker socket mounted into job
	// containers at /var/run/docker.sock so jobs can build and push images.
	// Jobs then control the host's Docker daemon (effectively root on this
	// machine); never mounted for pull requests from forks.
	DockerSocket string
	// Network is the Docker/Podman network job containers join,
	// e.g. the compose network so jobs reach the server by service name.
	Network string
	// Container resource limits and Linux capabilities for docker/podman executors.
	Memory         string   // e.g. "2g", "512m" (--memory)
	CPUs           string   // e.g. "2", "1.5" (--cpus)
	PidsLimit      int      // --pids-limit (0 = default 512, <0 = unlimited)
	StorageLimitMB int      // optional workspace storage cap in MiB (0 = unlimited)
	CapDrop        []string // --cap-drop (e.g. "ALL" to lock down job containers)
	CapAdd         []string // --cap-add (e.g. "CHOWN", "SETUID", "SETGID")
	Pull           string   // when to ask the registry for an image: "always" (default) or "missing"
	// Kubernetes executor settings (used when Executor == "kubernetes").
	Kubernetes K8sConfig
	// WorkspaceCleanup controls job workspace removal: "always" (default), "on_success", or "never".
	WorkspaceCleanup string
	// DrainTimeout, when > 0, allows in-flight jobs to finish cleanly on shutdown
	// before cancelling them.
	DrainTimeout time.Duration
	// What the artifacts one job downloads may unpack to (0 = default).
	MaxDownloadMB    int
	MaxDownloadFiles int
	// HeartbeatInterval overrides the default 5s job heartbeat interval (for tests).
	HeartbeatInterval time.Duration
	Version           string
}

type Runner struct {
	cfg         Config
	area        *workArea // while Run runs
	http        *http.Client
	log         zerolog.Logger
	rootless    bool // detected rootless Podman daemon
	draining    atomic.Bool
	forceAbort  atomic.Bool
	claimMu     sync.Mutex
	claimCancel context.CancelFunc
	jobCancelMu sync.Mutex
	jobCancel   context.CancelFunc
}

func New(cfg Config, log zerolog.Logger) (*Runner, error) {
	if cfg.Token == "" && cfg.TokenFile != "" {
		tok, err := LoadTokenFile(cfg.TokenFile)
		if err != nil {
			return nil, err
		}
		cfg.Token = tok
	}
	if cfg.Server == "" || cfg.Token == "" {
		return nil, errors.New("--server and --token (or --token-file) are required")
	}
	cfg.Server = strings.TrimRight(cfg.Server, "/")
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if cfg.Executor == "" {
		cfg.Executor = "docker"
	}
	switch cfg.Executor {
	case "docker", "podman", "shell", "kubernetes":
	default:
		return nil, fmt.Errorf("--executor must be docker, podman, shell, or kubernetes, not %q", cfg.Executor)
	}
	if cfg.WorkspaceCleanup == "" {
		cfg.WorkspaceCleanup = CleanupAlways
	}
	switch cfg.WorkspaceCleanup {
	case CleanupAlways, CleanupOnSuccess, CleanupNever:
	default:
		return nil, fmt.Errorf("--workspace-cleanup must be always, on_success, or never, not %q", cfg.WorkspaceCleanup)
	}
	if cfg.Executor == "podman" && cfg.Docker == "" {
		cfg.Docker = "podman"
	}
	if cfg.Docker == "" {
		cfg.Docker = "docker"
		if _, err := exec.LookPath("docker"); err != nil {
			if _, err := exec.LookPath("podman"); err == nil {
				cfg.Docker = "podman"
			}
		}
	}
	switch cfg.Pull {
	case "":
		cfg.Pull = "always"
	case "always", "missing":
	default:
		return nil, fmt.Errorf("--pull must be always or missing, not %q", cfg.Pull)
	}
	if cfg.MaxDownloadMB < 0 || cfg.MaxDownloadFiles < 0 {
		return nil, errors.New("--max-download-mb and --max-download-files can't be negative")
	}
	if cfg.MaxDownloadMB == 0 {
		cfg.MaxDownloadMB = defaultMaxDownloadMB
	}
	if cfg.MaxDownloadFiles == 0 {
		cfg.MaxDownloadFiles = defaultMaxDownloadFiles
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = filepath.Join(os.TempDir(), "frg-runner")
	}
	if cfg.CacheDir == "" {
		cfg.CacheDir = filepath.Join(cfg.WorkDir, "cache")
	}
	if cfg.CacheMaxBytes == 0 {
		cfg.CacheMaxBytes = defaultMaxCacheBytes
	}
	if cfg.CacheMaxBytes > 0 && cfg.CacheMaxEntryBytes > max(cfg.CacheMaxBytes, defaultMaxCacheEntry) {
		log.Warn().Int64("cache_max_mb", cfg.CacheMaxBytes>>20).Int64("cache_max_entry_mb", cfg.CacheMaxEntryBytes>>20).
			Msg("one cache archive can't be larger than the whole cache: raise --cache-max-mb, too")
	}
	if cfg.CacheMaxCount <= 0 {
		cfg.CacheMaxCount = defaultMaxCacheCount
	}
	// The executor, OS and architecture are always labels; --labels adds to them.
	seen := map[string]bool{}
	var labels []string
	base := []string{cfg.Executor, runtime.GOOS, runtime.GOARCH}
	if cfg.DockerSocket != "" {
		if cfg.Executor != "docker" && cfg.Executor != "podman" {
			return nil, fmt.Errorf("--docker-socket needs the docker or podman executor")
		}
		if _, err := os.Stat(cfg.DockerSocket); err != nil {
			return nil, fmt.Errorf("docker socket: %w", err)
		}
		base = append(base, "docker-socket") // pipelines can ask for it: runs-on: docker-socket
	}
	for _, l := range append(base, cfg.Labels...) {
		if l = strings.TrimSpace(l); l != "" && !seen[l] {
			seen[l] = true
			labels = append(labels, l)
		}
	}
	cfg.Labels = labels
	var err error
	if cfg.CapDrop, err = normalizeCaps(cfg.CapDrop); err != nil {
		return nil, fmt.Errorf("--cap-drop: %w", err)
	}
	if cfg.CapAdd, err = normalizeCaps(cfg.CapAdd); err != nil {
		return nil, fmt.Errorf("--cap-add: %w", err)
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o700); err != nil {
		return nil, err
	}
	var rootless bool
	if cfg.Executor == "docker" || cfg.Executor == "podman" {
		if out, err := exec.Command(cfg.Docker, "version", "--format", "{{.Server.Version}}").CombinedOutput(); err != nil {
			if cfg.Executor == "podman" {
				if out2, err2 := exec.Command(cfg.Docker, "version", "--format", "{{.Client.Version}}").CombinedOutput(); err2 != nil {
					return nil, fmt.Errorf("%s is not usable: %v: %s", cfg.Docker, err2, strings.TrimSpace(string(out2)))
				}
			} else {
				return nil, fmt.Errorf("%s is not usable: %v: %s", cfg.Docker, err, strings.TrimSpace(string(out)))
			}
		}
		if cfg.Executor == "podman" || strings.Contains(strings.ToLower(filepath.Base(cfg.Docker)), "podman") {
			if out, err := exec.Command(cfg.Docker, "info", "--format", "{{.Host.Security.Rootless}}").Output(); err == nil {
				rootless = strings.TrimSpace(string(out)) == "true"
			}
		}
	}
	return &Runner{cfg: cfg, http: &http.Client{Timeout: 60 * time.Second}, log: log, rootless: rootless}, nil
}

// A claim waits about 25 seconds for work. A server that answers "no work"
// right away (older ones do for a disabled runner) is asked again only after
// claimPause.
const (
	quickClaim = time.Second
	claimPause = 15 * time.Second
)

// Drain stops the runner from claiming any new jobs while allowing currently
// executing jobs to finish normally.
func (r *Runner) Drain() {
	r.draining.Store(true)
	r.claimMu.Lock()
	if r.claimCancel != nil {
		r.claimCancel()
	}
	r.claimMu.Unlock()
}

// ForceAbort immediately cancels any in-flight jobs (called on a second signal
// or after DrainTimeout has already expired).
func (r *Runner) ForceAbort() {
	r.forceAbort.Store(true)
	r.Drain()
	r.jobCancelMu.Lock()
	if r.jobCancel != nil {
		r.jobCancel()
	}
	r.jobCancelMu.Unlock()
}

// Draining reports whether Drain has been initiated on this runner.
func (r *Runner) Draining() bool { return r.draining.Load() }

// Run claims and executes jobs until ctx is cancelled or Drain is called.
// When Drain is called (or cfg.DrainTimeout > 0 on ctx cancellation), the runner
// stops claiming new work and lets in-flight jobs complete gracefully.
func (r *Runner) Run(ctx context.Context) error {
	r.log.Info().Str("server", r.cfg.Server).Str("labels", strings.Join(r.cfg.Labels, ",")).Str("executor", r.cfg.Executor).Int("concurrency", r.cfg.Concurrency).Bool("rootless", r.rootless).Msg("runner started")
	area, err := r.newWorkArea()
	if err != nil {
		return fmt.Errorf("work directory %s: %w", r.cfg.WorkDir, err)
	}
	r.area = area
	defer area.remove()

	claimCtx, claimCancel := context.WithCancel(ctx)
	r.claimMu.Lock()
	r.claimCancel = claimCancel
	if r.draining.Load() {
		claimCancel()
	}
	r.claimMu.Unlock()
	defer claimCancel()

	// jobCtx controls in-flight jobs. Graceful draining is initiated via
	// r.Drain() (stopping new claims while running jobs finish). Cancelling ctx
	// forces immediate cancellation of in-flight jobs (e.g. on second signal or
	// after DrainTimeout has already elapsed), unless ctx was cancelled before
	// Drain() was ever called and DrainTimeout > 0.
	jobCtx, jobCancel := context.WithCancel(context.Background())
	defer jobCancel()
	r.jobCancelMu.Lock()
	r.jobCancel = jobCancel
	if r.forceAbort.Load() {
		jobCancel()
	}
	r.jobCancelMu.Unlock()
	var drainTimerMu sync.Mutex
	var drainTimer *time.Timer
	stopWatch := context.AfterFunc(ctx, func() {
		claimCancel()
		if !r.forceAbort.Load() && r.cfg.DrainTimeout > 0 {
			r.draining.Store(true)
			r.log.Info().Dur("drain_timeout", r.cfg.DrainTimeout).Msg("draining; waiting for running jobs to complete")
			drainTimerMu.Lock()
			drainTimer = time.AfterFunc(r.cfg.DrainTimeout, jobCancel)
			drainTimerMu.Unlock()
			return
		}
		jobCancel()
	})
	defer func() {
		stopWatch()
		drainTimerMu.Lock()
		if drainTimer != nil {
			drainTimer.Stop()
		}
		drainTimerMu.Unlock()
	}()

	sem := make(chan struct{}, r.cfg.Concurrency)
	var wg sync.WaitGroup
	wg.Go(func() { r.removeLeftovers(jobCtx) }) // jobs needn't wait for it
	backoff := time.Second
claimLoop:
	for claimCtx.Err() == nil && !r.draining.Load() {
		select {
		case sem <- struct{}{}:
		case <-claimCtx.Done():
			break claimLoop
		}
		if claimCtx.Err() != nil || r.draining.Load() {
			<-sem
			break
		}
		asked := time.Now()
		job, err := r.claim(claimCtx)
		if err != nil {
			<-sem
			if claimCtx.Err() != nil || r.draining.Load() {
				break
			}
			r.log.Warn().Err(err).Dur("retry_in_ms", backoff).Msg("claim failed")
			select {
			case <-time.After(backoff):
			case <-claimCtx.Done():
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		if job == nil {
			<-sem
			if time.Since(asked) < quickClaim {
				select {
				case <-time.After(claimPause):
				case <-claimCtx.Done():
				}
			}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			r.execute(jobCtx, job)
		}()
	}
	r.log.Info().Msg("shutting down; waiting for running jobs")
	wg.Wait()
	return nil
}

// ---------------------------------------------------------------- protocol

func (r *Runner) do(ctx context.Context, method, path string, body io.Reader, contentType string, out any) (int, error) {
	return r.doWith(r.http, ctx, method, path, body, contentType, out)
}

// uploadArtifact sends one artifact. Uploads may be large: the job's own
// timeout limits them, not the short one for other requests.
// archive marks a directory packed as .tar.gz.
func (r *Runner) uploadArtifact(ctx context.Context, p *ci.JobPayload, name string, archive bool, body io.Reader) error {
	path := fmt.Sprintf("/api/v1/runner/jobs/%d/artifacts?attempt=%d&name=%s", p.JobID, p.Attempt, urlQueryEscape(name))
	if archive {
		path += "&archive=1"
	}
	_, err := r.doWith(&http.Client{Transport: r.http.Transport}, ctx, "POST", path, body, "application/octet-stream", nil)
	return err
}

func (r *Runner) doWith(client *http.Client, ctx context.Context, method, path string, body io.Reader, contentType string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.cfg.Server+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil && resp.StatusCode == 200 {
		return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
	}
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func (r *Runner) postJSON(ctx context.Context, path string, in, out any) (int, error) {
	b, _ := json.Marshal(in)
	return r.do(ctx, "POST", path, bytes.NewReader(b), "application/json", out)
}

// reportTimeout is how long a finished job's log and result are retried while
// the server can't be reached, e.g. because it is restarting.
const reportTimeout = 5 * time.Minute

// temporary reports whether a request that failed with this status (0: no
// response) may work later.
func temporary(code int) bool {
	return code == 0 || code >= 500 || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout
}

// retry calls fn until it succeeds, fails for good or ctx ends.
func retry(ctx context.Context, fn func() (int, error)) error {
	wait := 500 * time.Millisecond
	for {
		code, err := fn()
		if err == nil || !temporary(code) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		// stay well below the server's 15s between checks for stale jobs, so
		// that after a restart it hears from us first
		wait = min(wait*2, 8*time.Second)
	}
}

func (r *Runner) advertisedFeatures() []string {
	if r.cfg.Executor == "shell" {
		return []string{ci.RunnerFeatureDownload, ci.FeatureCache, ci.FeatureDebug, ci.FeatureRelease}
	}
	return ci.RunnerFeatures
}

func (r *Runner) claim(ctx context.Context) (*ci.JobPayload, error) {
	var p ci.JobPayload
	code, err := r.postJSON(ctx, "/api/v1/runner/claim", map[string]any{
		"protocol":    ci.RunnerProtocol,
		"labels":      r.cfg.Labels,
		"version":     r.cfg.Version,
		"wait":        true,
		"features":    r.advertisedFeatures(),
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
		"executor":    r.cfg.Executor,
		"concurrency": r.cfg.Concurrency,
		"max_memory":  r.cfg.Memory,
		"max_cpus":    r.cfg.CPUs,
	}, &p)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNoContent {
		return nil, nil
	}
	if p.Attempt < 1 {
		return nil, errors.New("server does not support job attempts; upgrade the server")
	}
	return &p, nil
}

// ---------------------------------------------------------------- log shipping

// logShipper batches output and POSTs it to the server, masking secrets
// across chunk boundaries and individual lines of multi-line secrets.
type logShipper struct {
	r       *Runner
	jobID   int64
	attempt int
	mu      sync.Mutex
	buf     bytes.Buffer
	flushMu sync.Mutex
	tail    string // buffered suffix that may be a prefix of a secret
	mask    []string
	done    chan struct{}
	wg      sync.WaitGroup

	// masked output the server hasn't accepted yet (guarded by flushMu)
	unsent  string
	seq     int64 // monotonically increasing idempotency sequence for unsent chunk
	lost    bool  // unsent was cut to maxUnsent
	wait    time.Duration
	retryAt time.Time
	last    context.Context // limits the final attempts; set by Close
}

// maxUnsent bounds the output kept while the server is unreachable (the server
// accepts at most 4 MB per request).
const maxUnsent = 2 << 20

func buildMaskPatterns(secrets map[string]string) []string {
	return ci.BuildSecretMasks(secrets)
}

func maskStreaming(data string, masks []string, final bool) (emit, keep string) {
	return ci.RedactChunk(data, masks, final)
}

func newLogShipper(r *Runner, p *ci.JobPayload, secrets map[string]string) *logShipper {
	l := &logShipper{r: r, jobID: p.JobID, attempt: p.Attempt, mask: buildMaskPatterns(secrets), done: make(chan struct{})}
	l.wg.Add(1)
	go l.loop()
	return l
}

func (l *logShipper) Write(p []byte) (int, error) {
	l.mu.Lock()
	l.buf.Write(p)
	big := l.buf.Len() > 64<<10
	l.mu.Unlock()
	if big {
		l.flush(false)
	}
	return len(p), nil
}

func (l *logShipper) Printf(format string, a ...any) { fmt.Fprintf(l, format, a...) }

func (l *logShipper) flush(final bool) {
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.mu.Lock()
	if l.buf.Len() == 0 && l.unsent == "" && (!final || len(l.tail) == 0) {
		l.mu.Unlock()
		return
	}
	data := l.tail + l.buf.String()
	l.buf.Reset()
	l.mu.Unlock()
	l.tail = ""

	emit, keep := maskStreaming(data, l.mask, final)
	l.tail = keep
	l.unsent += emit
	if over := len(l.unsent) - maxUnsent; over > 0 {
		l.unsent, l.lost = l.unsent[over:], true
	}
	if l.unsent == "" {
		return
	}
	if final {
		if err := retry(l.last, l.send); err != nil {
			l.r.log.Error().Err(err).Int64("job", l.jobID).Msg("the end of the log could not be uploaded")
		}
		return
	}
	if time.Now().Before(l.retryAt) {
		return
	}
	code, err := l.send()
	if err == nil {
		l.wait = 0
		return
	}
	l.r.log.Warn().Err(err).Int64("job", l.jobID).Msg("log upload failed")
	if !temporary(code) {
		l.unsent, l.lost = "", false
		return
	}
	// keep it for later; the job goes on meanwhile
	l.wait = min(max(2*l.wait, 500*time.Millisecond), 8*time.Second)
	l.retryAt = time.Now().Add(l.wait)
}

// send uploads the pending output with an idempotent sequence number so
// retries after a lost HTTP response never duplicate lines on the server.
func (l *logShipper) send() (int, error) {
	if l.seq == 0 {
		l.seq = 1
	}
	body := l.unsent
	if l.lost {
		body = cYellow + "[frg] some output was lost while the server was unreachable" + cReset + "\n" + body
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code, err := l.r.do(ctx, "POST", fmt.Sprintf("/api/v1/runner/jobs/%d/log?attempt=%d&seq=%d", l.jobID, l.attempt, l.seq), strings.NewReader(body), "text/plain", nil)
	if err == nil {
		l.unsent, l.lost = "", false
		l.seq++
	}
	return code, err
}

func (l *logShipper) loop() {
	defer l.wg.Done()
	t := time.NewTicker(400 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			l.flush(false)
		case <-l.done:
			l.flush(true)
			return
		}
	}
}

// Close uploads what is left, trying until ctx ends.
func (l *logShipper) Close(ctx context.Context) {
	l.last = ctx
	close(l.done)
	l.wg.Wait()
}

// ---------------------------------------------------------------- execution

const (
	cDim    = "\x1b[2m"
	cBold   = "\x1b[1m"
	cCyan   = "\x1b[36m"
	cRed    = "\x1b[31m"
	cGreen  = "\x1b[32m"
	cMag    = "\x1b[35m"
	cYellow = "\x1b[33m"
	cReset  = "\x1b[0m"
)

func (r *Runner) execute(parent context.Context, p *ci.JobPayload) {
	log := r.log.With().Int64("job", p.JobID).Str("repo", p.Repo).Str("name", p.Spec.Name).Logger()
	log.Info().Msg("job started")
	// The job token lets steps use the forge as the job (clone, push packages
	// of this repository); mask it like a secret.
	masked := map[string]string{"FRG_TOKEN": p.CloneToken}
	for k, v := range p.Secrets {
		masked[k] = v
	}
	out := newLogShipper(r, p, masked)
	timeout := p.Spec.Timeout
	if timeout <= 0 {
		timeout = time.Hour
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	// heartbeat + remote cancellation + interactive debug session dispatch
	dbg := newJobDebugManager(r, p)
	defer dbg.Close()
	hbInterval := r.cfg.HeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = 5 * time.Second
	}
	var cancelled, lost bool
	var flagMu sync.Mutex
	hbDone := make(chan struct{})
	defer close(hbDone) // only once the result is reported, or the server may give up on the job
	go func() {
		t := time.NewTicker(hbInterval)
		defer t.Stop()
		fails := 0
		for {
			select {
			case <-hbDone:
				return
			case <-t.C:
				var resp struct {
					Cancel        bool                     `json:"cancel"`
					DebugSessions []ci.DebugSessionRequest `json:"debug_sessions"`
				}
				hctx, hc := context.WithTimeout(context.Background(), 10*time.Second)
				_, err := r.postJSON(hctx, fmt.Sprintf("/api/v1/runner/jobs/%d/heartbeat?attempt=%d", p.JobID, p.Attempt), nil, &resp)
				hc()
				if err != nil {
					fails++
					if fails >= 12 { // ~1 min without contact
						flagMu.Lock()
						lost = true
						flagMu.Unlock()
						cancel()
					}
					continue
				}
				fails = 0
				if resp.Cancel {
					flagMu.Lock()
					cancelled = true
					flagMu.Unlock()
					cancel()
					continue
				}
				for _, req := range resp.DebugSessions {
					dbg.Start(ctx, req)
				}
			}
		}
	}()

	status, exit, failureReason := r.runJob(ctx, p, out, dbg)
	flagMu.Lock()
	switch {
	case cancelled:
		status, failureReason = "cancelled", "cancelled"
		out.Printf("\n%s[frg] job cancelled%s\n", cRed, cReset)
	case lost:
		status, failureReason = "error", "runner_lost"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		status, failureReason = "failure", "timeout"
		out.Printf("\n%s[frg] job exceeded its timeout of %s%s\n", cRed, timeout, cReset)
	case parent.Err() != nil:
		status, failureReason = "error", "runner_shutdown"
		out.Printf("\n%s[frg] runner shut down while the job was running%s\n", cRed, cReset)
	}
	flagMu.Unlock()
	color := cGreen
	if status != "success" {
		color = cRed
	}
	out.Printf("\n%s%s[frg] job finished: %s%s\n", cBold, color, status, cReset)

	fctx, fc := context.WithTimeout(context.Background(), reportTimeout)
	defer fc()
	// a runner that is shutting down doesn't wait that long
	defer context.AfterFunc(parent, func() { time.AfterFunc(30*time.Second, fc) })()
	out.Close(fctx)
	if err := retry(fctx, func() (int, error) {
		body := map[string]any{"status": status, "exit_code": exit}
		if failureReason != "" {
			body["failure_reason"] = failureReason
		}
		return r.postJSON(fctx, fmt.Sprintf("/api/v1/runner/jobs/%d/finish?attempt=%d", p.JobID, p.Attempt), body, nil)
	}); err != nil {
		log.Error().Err(err).Msg("report finish")
	}
	log.Info().Str("status", status).Int("exit", exit).Msg("job finished")
}

// socketForJob requires both operator configuration and an explicit request.
func (r *Runner) socketForJob(spec ci.JobSpec) string {
	if spec.Fork || !slices.Contains(spec.Labels, "docker-socket") {
		return ""
	}
	return r.cfg.DockerSocket
}

// dockerExecutor is for a job whose workspace ws is in area w.
func (r *Runner) dockerExecutor(w *workArea, ws, image string) *dockerExecutor {
	return &dockerExecutor{
		bin:            r.cfg.Docker,
		name:           "frg-" + filepath.Base(ws),
		owner:          w.id(),
		image:          image,
		ws:             ws,
		pull:           r.cfg.Pull,
		network:        r.cfg.Network,
		memory:         r.cfg.Memory,
		cpus:           r.cfg.CPUs,
		pidsLimit:      r.cfg.PidsLimit,
		capDrop:        r.cfg.CapDrop,
		capAdd:         r.cfg.CapAdd,
		rootless:       r.rootless,
		selinuxRelabel: r.cfg.SELinuxRelabel,
	}
}

type stepOutput interface {
	io.Writer
	Printf(format string, args ...any)
}

func runSteps(ctx context.Context, ex executor, steps []ci.Step, out stepOutput) (status string, exit int, failureReason string) {
	status = "success"
	stepFailed := false
	for i, step := range steps {
		if ctx.Err() != nil {
			if !stepFailed {
				status, exit, failureReason = "failure", -1, "timeout"
			}
			break
		}
		life := strings.TrimSpace(step.If)
		if stepFailed {
			if life != "always" && life != "failure" && life != "on_failure" {
				continue
			}
		} else if life == "failure" || life == "on_failure" {
			continue
		}
		name := step.Name
		if name == "" {
			name = fmt.Sprintf("step %d", i+1)
		}
		out.Printf("\n%s%s▸ %s%s\n", cBold, cCyan, name, cReset)
		for _, l := range strings.Split(strings.TrimSpace(step.Run), "\n") {
			out.Printf("%s%s$%s %s%s%s\n", cBold, cMag, cReset, cDim, l, cReset)
		}
		start := time.Now()
		stepCtx := ctx
		var cancel context.CancelFunc
		if step.Timeout != "" {
			d, err := time.ParseDuration(step.Timeout)
			if err != nil || d <= 0 {
				out.Printf("[frg] invalid step timeout\n")
				return "error", -1, "invalid_step_timeout"
			}
			stepCtx, cancel = context.WithTimeout(ctx, d)
		}
		code, err := ex.Exec(stepCtx, step.Run, out)
		if cancel != nil {
			timedOut := stepCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
			cancel()
			if timedOut {
				out.Printf("[frg] step timed out after %s\n", step.Timeout)
				if !stepFailed {
					status, exit, failureReason = "failure", -1, "timeout"
				}
				stepFailed = true
				continue
			}
		}
		took := time.Since(start).Round(100 * time.Millisecond)
		if err != nil && ctx.Err() == nil {
			out.Printf("%s[frg] step error: %v%s\n", cRed, err, cReset)
			if !stepFailed {
				status, exit, failureReason = "error", -1, "runner_error"
			}
			stepFailed = true
			continue
		}
		if ctx.Err() != nil {
			if !stepFailed {
				status, exit, failureReason = "failure", -1, "timeout"
			}
			break
		}
		if code != 0 {
			out.Printf("%s%s✗ %s failed with exit code %d%s %s(%s)%s\n", cBold, cRed, name, code, cReset, cDim, took, cReset)
			if !stepFailed {
				status, exit, failureReason = "failure", code, "script_failure"
			}
			stepFailed = true
			continue
		}
		out.Printf("%s✓%s %s %s(%s)%s\n", cGreen, cReset, name, cDim, took, cReset)
	}
	return status, exit, failureReason
}

// runJob prepares the workspace, runs every step and collects artifacts.
func (r *Runner) runJob(ctx context.Context, p *ci.JobPayload, out *logShipper, dbg *jobDebugManager) (status string, exit int, failureReason string) {
	if p.Spec.Fork && (r.cfg.Executor == "shell" || r.cfg.DockerSocket != "" || len(p.Secrets) != 0) {
		out.Printf("[frg] refusing unsafe fork job before checkout\n")
		return "error", -1, "unsafe_fork_job"
	}
	ws, err := os.MkdirTemp(r.area.dir, fmt.Sprintf("job-%d-", p.JobID))
	if err != nil {
		out.Printf("%s[frg] cannot create workspace: %v%s\n", cRed, err, cReset)
		return "error", -1, "workspace_failed"
	}
	if r.cfg.Executor != "shell" {
		// Parent WorkDir is 0700; allow non-root container UIDs to read/traverse /workspace.
		_ = os.Chmod(ws, 0o755)
	}
	defer func() {
		keep := r.cfg.WorkspaceCleanup == CleanupNever || (r.cfg.WorkspaceCleanup == CleanupOnSuccess && status != "success")
		if keep {
			r.log.Info().Int64("job", p.JobID).Str("path", ws).Str("policy", r.cfg.WorkspaceCleanup).Msg("preserving job workspace per workspace_cleanup policy")
			return
		}
		if err := removeWorkspace(ws); err != nil {
			r.log.Error().Err(err).Int64("job", p.JobID).Str("path", ws).Msg("a job's workspace couldn't be removed; the next runner to start tries again")
		}
	}()

	out.Printf("%s%s▸ checkout%s %s%s @ %s%s\n", cBold, cCyan, cReset, cDim, p.Repo, short(p.SHA), cReset)
	if err := r.checkout(ctx, p, ws, out); err != nil {
		out.Printf("%s[frg] checkout failed: %v%s\n", cRed, err, cReset)
		return "error", -1, "checkout_failed"
	}
	if len(p.Downloads) > 0 {
		out.Printf("%s%s▸ download%s %sartifacts of needed jobs%s\n", cBold, cCyan, cReset, cDim, cReset)
		if err := r.downloadArtifacts(ctx, p, ws, out); err != nil {
			out.Printf("%s[frg] download failed, so no step runs: %v%s\n", cRed, err, cReset)
			return "failure", -1, "download_failed"
		}
	}

	for _, c := range p.Spec.AllCaches() {
		if err := c.Validate(); err != nil {
			out.Printf("%s[frg] invalid cache: %v%s\n", cRed, err, cReset)
			return "error", -1, "invalid_config"
		}
	}
	var resolvedCaches []resolvedCacheEntry
	if p.Spec.HasCaches() {
		out.Printf("\n%s%s▸ cache%s\n", cBold, cCyan, cReset)
		resolvedCaches = r.restoreAllCaches(ctx, p, ws, out)
	}

	env := map[string]string{}
	for k, v := range p.Spec.Env {
		if err := ci.ValidEnvName(k); err != nil || strings.IndexByte(v, 0) >= 0 {
			out.Printf("%s[frg] invalid job environment variable %q%s\n", cRed, k, cReset)
			return "error", -1, "invalid_config"
		}
		env[k] = v
	}
	// Server-authoritative FRG_*/FORGE_*/CI variables always win over job env.
	for k, v := range p.Env {
		env[k] = v
	}
	for k, v := range p.Secrets {
		if err := ci.ValidEnvName(k); err != nil || strings.IndexByte(v, 0) >= 0 {
			out.Printf("%s[frg] invalid secret environment variable %q%s\n", cRed, k, cReset)
			return "error", -1, "invalid_config"
		}
		env[k] = v
	}
	env["FRG_TOKEN"], env["FORGE_TOKEN"] = p.CloneToken, p.CloneToken
	for _, k := range []string{"FRG_REGISTRY", "FORGE_REGISTRY"} {
		if env[k] != "" && r.registryHost() != "" {
			env[k] = r.registryHost()
		}
	}

	if r.cfg.Executor != "shell" && !ci.ValidImage(p.Spec.Image) {
		out.Printf("%s[frg] invalid image %q%s\n", cRed, p.Spec.Image, cReset)
		return "error", -1, "invalid_config"
	}
	var ex executor
	switch r.cfg.Executor {
	case "shell":
		if len(p.Spec.Services) > 0 {
			out.Printf("%s[frg] this job has services:, which need a runner with the docker executor; this one uses the shell executor%s\n", cRed, cReset)
			return "error", -1, "unsupported_executor"
		}
		ex = &shellExecutor{dir: ws, env: env}
	case "kubernetes":
		kx, err := r.kubernetesExecutor(p, ws, env)
		if err != nil {
			out.Printf("%s[frg] could not configure kubernetes executor: %v%s\n", cRed, err, cReset)
			return "error", -1, "environment_start_failed"
		}
		ex = kx
	default:
		d := r.dockerExecutor(r.area, ws, p.Spec.Image)
		d.env = env
		d.services = p.Spec.Services
		if err := os.WriteFile(ws+imageSuffix, []byte(p.Spec.Image), 0o600); err != nil {
			out.Printf("%s[frg] cannot prepare the workspace: %v%s\n", cRed, err, cReset)
			return "error", -1, "workspace_failed"
		}
		d.socket = r.socketForJob(p.Spec)
		if d.socket != "" {
			out.Printf("%s[frg] the host's Docker daemon is available at /var/run/docker.sock%s\n", cDim, cReset)

		}
		ex = d
	}
	services := ""
	for i, svc := range p.Spec.Services {
		if i == 0 {
			services = ", services "
		} else {
			services += ", "
		}
		services += svc.Name
	}
	out.Printf("%s%s▸ prepare%s %s%s executor, image %s%s%s\n", cBold, cCyan, cReset, cDim, r.cfg.Executor, p.Spec.Image, services, cReset)
	if err := ex.Start(ctx, out); err != nil {
		out.Printf("%s[frg] could not start environment: %v%s\n", cRed, err, cReset)
		ex.Stop()
		return "error", -1, "environment_start_failed"
	}
	defer ex.Stop()
	if dex, ok := ex.(debugExecutor); ok && dbg != nil {
		dbg.SetExecutor(dex)
		defer dbg.Close()
	}

	status, exit, failureReason = runSteps(ctx, ex, p.Spec.Steps, out)

	if slc, ok := ex.(serviceLogCollector); ok {
		slc.CollectServiceLogs(status, out)
	}
	if r.cfg.StorageLimitMB > 0 && status == "success" {
		limit := int64(r.cfg.StorageLimitMB) * 1024 * 1024
		if used := dirSizeBytes(ws); used > limit {
			out.Printf("%s[frg] workspace size (%d MiB) exceeded runner storage limit (%d MiB)%s\n", cRed, used/(1024*1024), r.cfg.StorageLimitMB, cReset)
			status, exit, failureReason = "failure", 1, "storage_limit_exceeded"
		}
	}

	pubEnv := map[string]string{}
	for k, v := range p.Env {
		pubEnv[k] = v
	}
	for k, v := range p.Spec.Env {
		pubEnv[k] = v
	}

	fixed := false
	var released []ci.ReleasePackage
	if status == "success" && len(p.Spec.Packages) > 0 && ctx.Err() == nil {
		out.Printf("\n%s%s▸ packages%s\n", cBold, cCyan, cReset)
		if p.Spec.Fork {
			out.Printf("%s[frg] pull request from a fork: skipping package publishing%s\n", cDim, cReset)
		} else {
			ex.Fix(ctx)
			fixed = true
			var err error
			if released, err = r.publishPackages(ctx, p, ws, pubEnv, out); err != nil {
				out.Printf("%s%s✗ package publishing failed: %v%s\n", cBold, cRed, err, cReset)
				status, exit, failureReason = "failure", 1, "package_publish_failed"
			}
		}
	}
	if status == "success" && p.Spec.Release && ctx.Err() == nil {
		out.Printf("\n%s%s▸ release%s\n", cBold, cCyan, cReset)
		if tag, ok := strings.CutPrefix(p.Ref, "refs/tags/"); !ok || p.Spec.Fork {
			out.Printf("%s[frg] not the pipeline of a tag: no release%s\n", cDim, cReset)
		} else if err := r.publishRelease(ctx, p, released); err != nil {
			out.Printf("%s%s✗ publishing the release failed: %v%s\n", cBold, cRed, err, cReset)
			status, exit, failureReason = "failure", 1, "release_publish_failed"
		} else {
			out.Printf("%s✓%s published release %s\n", cGreen, cReset, tag)
		}
	}

	if p.Spec.Reports != nil && (ctx.Err() == nil || failureReason == "timeout") {
		repCtx := ctx
		var repCancel context.CancelFunc
		if ctx.Err() != nil {
			repCtx, repCancel = context.WithTimeout(context.WithoutCancel(ctx), postStepUploadTimeout)
		} else {
			repCtx, repCancel = context.WithTimeout(ctx, postStepUploadTimeout)
		}
		if repCtx.Err() == nil {
			out.Printf("\n%s%s▸ reports%s\n", cBold, cCyan, cReset)
			if !fixed {
				ex.Fix(repCtx)
				fixed = true
			}
			if err := r.collectReports(repCtx, p, ws, out); err != nil && repCtx.Err() == nil {
				out.Printf("%s%s✗ reports upload failed: %v%s\n", cBold, cRed, err, cReset)
				if status == "success" {
					status, exit, failureReason = "failure", 1, "report_upload_failed"
				}
			}
		}
		repCancel()
	}

	// Artifact upload: legacy artifacts run when ctx is still active;
	// structured specs with when: on_failure|always also get a bounded upload
	// context when a step timed out (as long as the job wasn't cancelled).
	if shouldUploadAnyArtifact(&p.Spec, status) {
		upCtx := ctx
		var upCancel context.CancelFunc
		if ctx.Err() != nil && failureReason == "timeout" && len(p.Spec.ArtifactSpecs) > 0 {
			upCtx, upCancel = context.WithTimeout(context.WithoutCancel(ctx), postStepUploadTimeout)
		}
		if upCtx.Err() == nil {
			out.Printf("\n%s%s▸ artifacts%s\n", cBold, cCyan, cReset)
			if !fixed {
				ex.Fix(upCtx) // make container-created files readable
				fixed = true
			}
			if !r.uploadAllArtifacts(upCtx, p, status, ws, out) && upCtx.Err() == nil {
				out.Printf("%s%s✗ not all artifacts could be uploaded%s\n", cBold, cRed, cReset)
				if status == "success" {
					status, exit, failureReason = "failure", 1, "artifact_upload_failed"
				}
			}
		}
		if upCancel != nil {
			upCancel()
		}
	}

	if len(resolvedCaches) > 0 && p.Cache != nil && p.Cache.Write != "" && (r.cacheEnabled() || p.Cache.Remote) && ctx.Err() == nil {
		anySave := false
		for _, rc := range resolvedCaches {
			if rc.spec.ShouldSave(status) {
				anySave = true
				break
			}
		}
		if anySave {
			out.Printf("\n%s%s▸ cache save%s\n", cBold, cCyan, cReset)
			if !fixed {
				ex.Fix(ctx)
				fixed = true
			}
			r.saveAllCaches(ctx, p, status, resolvedCaches, ws, out)
		}
	}
	return status, exit, failureReason
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// checkoutGitEnv builds the environment for host git/git-lfs commands during
// checkout: auth is passed via URL-scoped GIT_CONFIG_* variables (never on the
// command line and never sent to third-party submodule hosts), protocols are
// restricted to http/https, host credential helpers and hooks are disabled,
// and FRG_RUNNER_* secrets are stripped.
func checkoutGitEnv(cloneURL, auth string) []string {
	env := append(hostEnv(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=true",
		"SSH_ASKPASS=true",
		"GIT_ALLOW_PROTOCOL=https:http",
		"GIT_LFS_SKIP_SMUDGE=1",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_NO_REPLACE_OBJECTS=1",
	)
	cfg := [][2]string{
		{"credential.helper", ""},
		{"core.hooksPath", os.DevNull},
		{"core.fsmonitor", "false"},
		{"protocol.file.allow", "never"},
		{"http.followRedirects", "false"},
	}
	if cloneURL != "" {
		// Pin lfs.url to the job's trusted clone origin so an untrusted
		// .lfsconfig committed to the repo cannot redirect git-lfs to internal
		// hosts or cloud metadata endpoints (runner-host SSRF).
		cfg = append(cfg, [2]string{"lfs.url", strings.TrimRight(cloneURL, "/") + "/info/lfs"})
	}
	if auth != "" && cloneURL != "" {
		cfg = append(cfg, [2]string{"http." + cloneURL + ".extraHeader", "Authorization: Basic " + auth})
	}
	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(cfg)))
	for i, kv := range cfg {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]),
		)
	}
	return env
}

func (r *Runner) checkout(ctx context.Context, p *ci.JobPayload, ws string, out io.Writer) error {
	cloneURL := r.cloneURL(p)
	auth := base64.StdEncoding.EncodeToString([]byte(p.CloneUser + ":" + p.CloneToken))
	gitEnv := checkoutGitEnv(cloneURL, auth)
	git := func(args ...string) error {
		c := exec.CommandContext(ctx, "git", args...)
		c.Dir = ws
		c.Env = gitEnv
		var stderr bytes.Buffer
		c.Stdout, c.Stderr = io.Discard, &stderr
		if err := c.Run(); err != nil {
			return fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}
	steps := [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", cloneURL},
		{"fetch", "-q", "--depth=50", "origin", p.SHA},
		{"checkout", "-q", "--detach", "FETCH_HEAD"},
	}
	for _, s := range steps {
		if err := git(s...); err != nil {
			// fall back to fetching the ref if the server refuses SHA wants
			if s[0] == "fetch" {
				if err2 := git("fetch", "-q", "origin", "+"+p.Ref+":refs/remotes/origin/ci"); err2 == nil {
					if err3 := git("checkout", "-q", "--detach", p.SHA); err3 == nil {
						break
					}
				}
			}
			return err
		}
	}
	if fi, err := os.Lstat(filepath.Join(ws, ".gitmodules")); err == nil && fi.Mode().IsRegular() {
		checkoutSubmodules(ctx, ws, cloneURL, gitEnv, out, 0)
	}
	if p.LFS {
		if fi, err := os.Lstat(filepath.Join(ws, ".lfsconfig")); err == nil && fi.Mode().IsRegular() && !safeLFSConfig(filepath.Join(ws, ".lfsconfig"), cloneURL) {
			fmt.Fprintf(out, "%s[frg] skipped git lfs pull: .lfsconfig points to a disallowed or external URL%s\n", cYellow, cReset)
		} else if _, err := exec.LookPath("git-lfs"); err != nil {
			fmt.Fprintf(out, "%s[frg] this repository uses Git LFS, but git-lfs is not installed on the runner: LFS files stay pointer files%s\n", cYellow, cReset)
		} else if err := git("lfs", "pull"); err != nil {
			return fmt.Errorf("fetching Git LFS files: %w", err)
		} else {
			fmt.Fprintf(out, "%sGit LFS files fetched%s\n", cDim, cReset)
		}
	}
	fmt.Fprintf(out, "%scheckout complete%s\n", cDim, cReset)
	return nil
}

const maxSubmoduleDepth = 4

// checkoutSubmodules validates .gitmodules at dir before initializing direct
// submodules (non-recursively), then recurses into each checked-out submodule
// directory up to maxSubmoduleDepth so nested .gitmodules cannot bypass
// safeSubmodules SSRF checks.
func checkoutSubmodules(ctx context.Context, dir, cloneURL string, gitEnv []string, out io.Writer, depth int) {
	if depth >= maxSubmoduleDepth {
		return
	}
	gm := filepath.Join(dir, ".gitmodules")
	if !safeSubmodules(gm, cloneURL) {
		fmt.Fprintf(out, "%s[frg] skipped .gitmodules containing disallowed or private/loopback submodule URL%s\n", cYellow, cReset)
		return
	}
	c := exec.CommandContext(ctx, "git", "submodule", "update", "--init", "--depth=1")
	c.Dir = dir
	c.Env = gitEnv
	c.Stdout, c.Stderr = io.Discard, io.Discard
	if err := c.Run(); err != nil {
		return
	}
	for _, sub := range parseSubmodulePaths(gm) {
		if !validSubmoduleRelPath(sub) {
			continue
		}
		subDir := filepath.Join(dir, filepath.FromSlash(sub))
		if fi, err := os.Lstat(filepath.Join(subDir, ".gitmodules")); err == nil && fi.Mode().IsRegular() {
			checkoutSubmodules(ctx, subDir, cloneURL, gitEnv, out, depth+1)
		}
	}
}

func parseSubmodulePaths(gitmodulesPath string) []string {
	b, err := os.ReadFile(gitmodulesPath)
	if err != nil || len(b) > 256<<10 {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), "path") {
			if p := strings.TrimSpace(v); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func validSubmoduleRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" {
			return false
		}
	}
	return true
}

// normalizedOrigin returns "scheme://host:port" with default ports normalized.
func normalizedOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme == "" || host == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// safeLFSConfig rejects .lfsconfig files that declare any lfs url outside the
// job's exact clone origin.
func safeLFSConfig(path, cloneURL string) bool {
	b, err := os.ReadFile(path)
	if err != nil || len(b) > 64<<10 {
		return false
	}
	cu, _ := url.Parse(cloneURL)
	cloneOrigin := normalizedOrigin(cu)
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		kl := strings.ToLower(strings.TrimSpace(k))
		if kl != "url" && kl != "lfsurl" {
			continue
		}
		u, err := url.Parse(strings.TrimSpace(v))
		if err != nil || cloneOrigin == "" || normalizedOrigin(u) != cloneOrigin {
			return false
		}
	}
	return true
}

// safeSubmodules inspects .gitmodules before running host-side
// `git submodule update`, blocking non-http(s) protocols and private/loopback/
// link-local/metadata IP targets (preventing runner-host SSRF) unless the URL
// is relative or targets the exact same scheme+host+port origin as cloneURL.
func safeSubmodules(gitmodulesPath, cloneURL string) bool {
	b, err := os.ReadFile(gitmodulesPath)
	if err != nil || len(b) > 256<<10 {
		return false
	}
	cu, _ := url.Parse(cloneURL)
	cloneOrigin := normalizedOrigin(cu)
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "url") {
			continue
		}
		raw := strings.TrimSpace(v)
		if raw == "" {
			continue
		}
		// Relative submodule URLs resolve against origin (cloneURL).
		if strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
			return false
		}
		host := strings.ToLower(u.Hostname())
		if host == "" {
			return false
		}
		if cloneOrigin != "" && normalizedOrigin(u) == cloneOrigin {
			continue
		}
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
			return false
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if isPrivateOrMetaIP(addr) {
				return false
			}
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		cancel()
		if err != nil || len(addrs) == 0 {
			return false
		}
		for _, a := range addrs {
			if isPrivateOrMetaIP(a) {
				return false
			}
		}
	}
	return true
}

func isPrivateOrMetaIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		b := addr.As4()
		// CGNAT 100.64.0.0/10, benchmarking 198.18.0.0/15, 0.0.0.0/8
		if (b[0] == 100 && b[1] >= 64 && b[1] <= 127) || (b[0] == 198 && (b[1] == 18 || b[1] == 19)) || b[0] == 0 {
			return true
		}
	}
	return false
}

// uploadArtifacts globs patterns relative to the workspace. Directories are
// streamed as .tar.gz archives. All filesystem access is confined to ws via
// os.Root so symlinks created inside the job container can never read host
// files or traverse directories outside the workspace. It reports whether
// everything that was found arrived; patterns without a match are fine.
func (r *Runner) uploadArtifacts(ctx context.Context, p *ci.JobPayload, ws string, out io.Writer) (ok bool) {
	ok = true
	root, err := os.OpenRoot(ws)
	if err != nil {
		fmt.Fprintf(out, "%scannot open workspace: %v%s\n", cRed, err, cReset)
		return false
	}
	defer root.Close()
	fsys := root.FS()

	seen := map[string]bool{}
	for _, pat := range p.Spec.Artifacts {
		cleanPat := stdpath.Clean("/" + filepath.ToSlash(pat))[1:]
		if cleanPat == "" {
			cleanPat = "."
		}
		matches, err := fs.Glob(fsys, cleanPat)
		if err != nil {
			fmt.Fprintf(out, "%sinvalid artifact pattern %q: %v%s\n", cRed, pat, err, cReset)
			continue
		}
		if len(matches) == 0 {
			fmt.Fprintf(out, "%sno files match %q%s\n", cDim, pat, cReset)
			continue
		}
		for _, rel := range matches {
			if seen[rel] {
				continue
			}
			seen[rel] = true
			if !r.uploadOneArtifact(ctx, p, root, rel, out) {
				ok = false
			}
		}
	}
	return ok
}

// uploadOneArtifact reports false if the upload failed, true also for files
// that are skipped on purpose.
func (r *Runner) uploadOneArtifact(ctx context.Context, p *ci.JobPayload, root *os.Root, rel string, out io.Writer) bool {
	fi, err := root.Stat(rel)
	if err != nil {
		fmt.Fprintf(out, "%sskipping %s: %v%s\n", cYellow, rel, err, cReset)
		return true
	}
	name := stdpath.Base(rel)
	if name == "" || name == "." || name == "/" {
		name = "workspace"
	}
	if fi.IsDir() {
		name += ".tar.gz"
		pr, pw := io.Pipe()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			pw.CloseWithError(tarDir(pw, root, rel))
		}()
		err := r.uploadArtifact(ctx, p, name, true, pr)
		pr.Close()
		wg.Wait()
		if err != nil {
			fmt.Fprintf(out, "%supload of %s failed: %v%s\n", cRed, name, err, cReset)
			return false
		}
		fmt.Fprintf(out, "uploaded %s\n", name)
		return true
	}
	if !fi.Mode().IsRegular() {
		fmt.Fprintf(out, "%sskipping non-regular file %s%s\n", cYellow, rel, cReset)
		return true
	}
	f, _, err := openRegular(root, rel)
	if err != nil {
		fmt.Fprintf(out, "%scannot read %s: %v%s\n", cRed, name, err, cReset)
		return false
	}
	defer f.Close()
	if err := r.uploadArtifact(ctx, p, name, false, f); err != nil {
		fmt.Fprintf(out, "%supload of %s failed: %v%s\n", cRed, name, err, cReset)
		return false
	}
	fmt.Fprintf(out, "uploaded %s\n", name)
	return true
}

func tarEntryName(base, p string) string {
	if base == "." {
		return p
	}
	return strings.TrimPrefix(p, base+"/")
}

func tarDir(w io.Writer, root *os.Root, relDir string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	base := stdpath.Dir(relDir)
	err := fs.WalkDir(root.FS(), relDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		typ := d.Type()
		if typ&fs.ModeSymlink != 0 {
			// Skip symlinks to prevent workspace escape and tar-slip archives.
			return nil
		}
		if d.IsDir() {
			fi, err := d.Info()
			if err != nil {
				return err
			}
			hdr, err := tar.FileInfoHeader(fi, "")
			if err != nil {
				return err
			}
			hdr.Name = tarEntryName(base, p)
			hdr.Mode = int64(fi.Mode().Perm())
			hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
			return tw.WriteHeader(hdr)
		}
		if !typ.IsRegular() {
			return nil
		}
		f, fi, err := openRegular(root, p)
		if err != nil {
			return err
		}
		defer f.Close()
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = tarEntryName(base, p)
		hdr.Mode = int64(fi.Mode().Perm())
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err = io.CopyN(tw, f, fi.Size())
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func urlQueryEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// cloneURL is the job's repository under the --server URL this runner already
// reaches the server with. The server's own public_url may not be reachable
// from here (e.g. it defaults to localhost, or the runner is on a LAN/VPN
// address), and the job token authenticates either way.
func (r *Runner) cloneURL(p *ci.JobPayload) string {
	if p.Repo != "" {
		return r.cfg.Server + "/" + p.Repo + ".git"
	}
	return p.CloneURL
}

// registryHost is the container registry as reachable from this runner: the
// --server address without scheme (like cloneURL, the server's own public
// URL may not be reachable from here).
func (r *Runner) registryHost() string {
	if r.cfg.Registry != "" {
		return r.cfg.Registry
	}
	h := r.cfg.Server
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	return strings.TrimRight(h, "/")
}

// maxGitattributes is how much of .gitattributes is searched for LFS.
const maxGitattributes = 4 << 20

// usesLFS reports whether the checkout's .gitattributes routes files through
// the LFS filter, without following symlinks outside ws.
func usesLFS(ws string) bool {
	root, err := os.OpenRoot(ws)
	if err != nil {
		return false
	}
	defer root.Close()
	if fi, err := root.Lstat(".gitattributes"); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, _, err := openRegular(root, ".gitattributes")
	if err != nil {
		return false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxGitattributes))
	return err == nil && bytes.Contains(b, []byte("filter=lfs"))
}
