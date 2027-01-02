// Command frg is a single binary containing the server (SSH TUI/CLI/git,
// HTTP API/git, CI orchestrator), the CI runner agent, and a local admin tool.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // schedule timezones work without system zoneinfo (e.g. Alpine images)

	"github.com/alecthomas/kong"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/logging"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/cooperspencer/frg/internal/webui"
	"github.com/rs/zerolog"
)

var version = "0.1.0-dev"

// The command line, parsed by kong. Every flag can also come from the
// environment variable named in its env tag.
type cli struct {
	Serve          serveCmd          `cmd:"" help:"Run the server (SSH + HTTP + CI orchestrator)."`
	Runner         runnerCmd         `cmd:"" help:"Run a CI runner agent."`
	RegisterRunner registerRunnerCmd `cmd:"" name:"register-runner" help:"Exchange a short-lived registration token for a runner credential."`
	Admin          adminCmd          `cmd:"" help:"Run an SSH CLI command locally as a site admin, or backup, restore, verify, rekey."`
	Config         configCmd         `cmd:"" help:"Print an example configuration file."`
	Version        versionCmd        `cmd:"" help:"Print the version."`
	Hook           hookCmd           `cmd:"" hidden:"" help:"Run by git during pushes to protected repositories."`

	VersionFlag kong.VersionFlag `name:"version" short:"v" help:"Print the version."`
}

type registerRunnerCmd struct {
	Server            string `required:"" env:"FRG_RUNNER_SERVER" placeholder:"URL" help:"Server HTTP URL."`
	RegistrationToken string `required:"" env:"FRG_RUNNER_REG_TOKEN" placeholder:"TOKEN" help:"Short-lived registration token (fgrreg_…)."`
	Name              string `required:"" env:"FRG_RUNNER_NAME" help:"Unique runner name."`
	Labels            string `env:"FRG_RUNNER_LABELS" help:"Optional comma-separated extra labels."`
	TokenFile         string `placeholder:"PATH" help:"Write the issued runner token to this file (0600) instead of stdout."`
}

func (cmd *registerRunnerCmd) Run() error {
	var ls []string
	for _, s := range strings.Split(cmd.Labels, ",") {
		if s = strings.TrimSpace(s); s != "" {
			ls = append(ls, s)
		}
	}
	res, err := runner.Register(context.Background(), cmd.Server, cmd.RegistrationToken, cmd.Name, ls)
	if err != nil {
		return err
	}
	if cmd.TokenFile != "" {
		if err := os.WriteFile(cmd.TokenFile, []byte(res.Token+"\n"), 0o600); err != nil {
			return err
		}
		fmt.Printf("registered runner %s (scope: %s); token written to %s\n", res.Name, res.Scope, cmd.TokenFile)
		return nil
	}
	fmt.Printf("registered runner %s (scope: %s)\n%s\n", res.Name, res.Scope, res.Token)
	return nil
}

type serveCmd struct {
	Config    string `short:"c" env:"FRG_CONFIG" placeholder:"FILE" help:"Config file (default ./frg.yaml if present)."`
	LogFormat string `env:"FRG_LOG_FORMAT" help:"Log format: pretty or json."`
	LogLevel  string `env:"FRG_LOG_LEVEL" help:"Log level: debug, info, warn or error."`
	Debug     bool   `help:"Debug logging (or set FRG_DEBUG)."`
}

func (serveCmd) Help() string {
	return `Environment variables override config keys:
  FRG_NAME, FRG_THEME, FRG_DATA_DIR, FRG_SSH_LISTEN, FRG_SSH_PUBLIC_ADDR,
  FRG_SSH_IDLE_TIMEOUT, FRG_HTTP_LISTEN, FRG_HTTP_PUBLIC_URL,
  FRG_TUI_ENABLED, FRG_WEB_ENABLED,
  FRG_ALLOW_FIRST_ADMIN, FRG_ALLOW_REGISTRATION, FRG_ANONYMOUS_READ, FRG_INITIAL_ADMIN_KEYS,
  FRG_INITIAL_ADMIN_NAME,
  FRG_SECRET_KEY_FILE, FRG_SECRET_KEY, FRG_PACKAGES_ENABLED,
  FRG_PACKAGES_MAX_BLOB_MB, FRG_PACKAGES_MAX_OWNER_BYTES, FRG_PACKAGES_MAX_TOTAL_BYTES,
  FRG_PACKAGES_KEEP_DAYS, FRG_PACKAGES_KEEP_VERSIONS,
  FRG_CI_RUNNER_REPOS, FRG_CI_STALE_SECONDS, FRG_CI_MAX_ARTIFACT_MB,
  FRG_CI_MAX_LOG_MB, FRG_MIRROR_ALLOW_LOOPBACK, FRG_MIRROR_ALLOW_PRIVATE,
  FRG_LFS_MAX_OBJECT_MB, FRG_METRICS_ENABLED, FRG_METRICS_TOKEN_FILE, FRG_METRICS_TOKEN,
  FRG_LOG_FORMAT (pretty|json),
  FRG_LOG_LEVEL (debug|info|warn|error).
"frg config" prints every option.`
}

type runnerCmd struct {
	Config           string        `short:"c" env:"FRG_RUNNER_CONFIG" placeholder:"FILE" help:"Optional runner YAML configuration file."`
	Server           string        `env:"FRG_RUNNER_SERVER" placeholder:"URL" help:"Server HTTP URL."`
	Token            string        `env:"FRG_RUNNER_TOKEN" help:"Runner token (fgr_…). Prefer --token-file in production."`
	TokenFile        string        `env:"FRG_RUNNER_TOKEN_FILE" placeholder:"PATH" help:"File containing the runner token (fgr_…)."`
	Labels           string        `env:"FRG_RUNNER_LABELS" help:"Extra comma-separated labels; executor, os and arch are always included."`
	Concurrency      int           `env:"FRG_RUNNER_CONCURRENCY" default:"1" help:"Number of jobs to run in parallel."`
	Workdir          string        `env:"FRG_RUNNER_WORKDIR" placeholder:"DIR" help:"Directory for job workspaces."`
	CacheDir         string        `env:"FRG_RUNNER_CACHE_DIR" placeholder:"DIR" help:"Directory for runner-local dependency caches (default: <workdir>/cache)."`
	CacheMaxMB       int           `env:"FRG_RUNNER_CACHE_MAX_MB" default:"1024" help:"Maximum total size of runner-local dependency caches in MiB (0 disables caching)."`
	CacheMaxEntryMB  int           `env:"FRG_RUNNER_CACHE_MAX_ENTRY_MB" default:"256" help:"Maximum compressed size of one dependency cache archive in MiB. The server has its own limit for shared caches (ci.max_cache_entry_mb)."`
	Executor         string        `env:"FRG_RUNNER_EXECUTOR" default:"docker" enum:"docker,podman,shell,kubernetes" help:"docker | podman | shell | kubernetes; shell runs steps on the host, no isolation."`
	Docker           string        `env:"FRG_RUNNER_DOCKER" help:"Container CLI to use: docker or podman (auto-detected)."`
	SELinuxRelabel   bool          `name:"selinux-relabel" aliases:"se-linux-relabel" env:"FRG_RUNNER_SELINUX_RELABEL" help:"Append :Z SELinux relabel flag to container workspace mounts (Podman/SELinux hosts)."`
	Registry         string        `env:"FRG_RUNNER_REGISTRY" placeholder:"HOST[:PORT]" help:"Registry jobs push to, if not the --server host."`
	DockerSocket     string        `env:"FRG_RUNNER_DOCKER_SOCKET" placeholder:"PATH" help:"Mount this Docker socket for jobs requesting docker-socket. Requires a list of repositories on the server (runner repos) and gives jobs root on this host."`
	Network          string        `env:"FRG_RUNNER_NETWORK" help:"Docker/Podman network for job containers."`
	Memory           string        `env:"FRG_RUNNER_MEMORY" placeholder:"SIZE" help:"Memory limit per job container (e.g. 2g, 512m)."`
	CPUs             string        `name:"cpus" aliases:"cp-us" env:"FRG_RUNNER_CPUS" placeholder:"N" help:"CPU limit per job container (e.g. 2, 1.5)."`
	PidsLimit        int           `env:"FRG_RUNNER_PIDS_LIMIT" default:"512" help:"Maximum PIDs per job container (-1 disables)."`
	StorageLimitMB   int           `env:"FRG_RUNNER_STORAGE_LIMIT_MB" default:"0" help:"Optional workspace storage cap in MiB (0 = unlimited)."`
	Pull             string        `env:"FRG_RUNNER_PULL" default:"always" enum:"always,missing" help:"always: ask the registry for a newer image before each job; missing: only for images that aren't here."`
	CapDrop          []string      `env:"FRG_RUNNER_CAP_DROP" placeholder:"CAP" help:"Linux capabilities to drop from job containers (e.g. ALL to disable package installs)."`
	CapAdd           []string      `env:"FRG_RUNNER_CAP_ADD" placeholder:"CAP" help:"Linux capabilities to add to job containers (e.g. CHOWN,SETUID,SETGID)."`
	MaxDownloadMB    int           `env:"FRG_RUNNER_MAX_DOWNLOAD_MB" default:"10240" help:"Most megabytes that the artifacts a job downloads may unpack to."`
	MaxDownloadFiles int           `env:"FRG_RUNNER_MAX_DOWNLOAD_FILES" default:"100000" help:"Most files and directories that the artifacts a job downloads may unpack to."`
	WorkspaceCleanup string        `env:"FRG_RUNNER_WORKSPACE_CLEANUP" default:"always" enum:"always,on_success,never" help:"When to delete job workspaces: always | on_success | never."`
	DrainTimeout     time.Duration `env:"FRG_RUNNER_DRAIN_TIMEOUT" default:"10m" help:"Maximum time to wait for running jobs to finish on SIGTERM/SIGINT before cancelling them."`
	K8sNamespace     string        `name:"k8s-namespace" aliases:"k-8-s-namespace" env:"FRG_RUNNER_K8S_NAMESPACE" help:"Kubernetes namespace for ephemeral job pods (kubernetes executor)."`
	K8sServiceAcct   string        `name:"k8s-service-account" aliases:"k-8-s-service-acct" env:"FRG_RUNNER_K8S_SERVICE_ACCOUNT" help:"Kubernetes ServiceAccount for job pods (kubernetes executor)."`
	Debug            bool          `help:"Debug logging (same as --log-level debug)."`
	LogFormat        string        `env:"FRG_LOG_FORMAT" default:"pretty" help:"pretty | json."`
	LogLevel         string        `env:"FRG_LOG_LEVEL" default:"info" help:"debug | info | warn | error."`
}

func (r *runnerCmd) Validate() error {
	if r.Concurrency < 1 {
		return fmt.Errorf("--concurrency must be 1 or more")
	}
	if r.MaxDownloadMB < 1 || r.MaxDownloadFiles < 1 {
		return fmt.Errorf("--max-download-mb and --max-download-files must be 1 or more")
	}
	if r.CacheMaxMB < 0 {
		return fmt.Errorf("--cache-max-mb must be 0 or more")
	}
	if r.CacheMaxEntryMB < 1 {
		return fmt.Errorf("--cache-max-entry-mb must be 1 or more")
	}
	return nil
}

type adminCmd struct {
	Config string   `short:"c" env:"FRG_CONFIG" placeholder:"FILE" help:"Config file (default ./frg.yaml if present)."`
	Args   []string `arg:"" optional:"" passthrough:"" help:"An SSH CLI command (frg admin help lists them), or: backup, restore, verify, rekey."`
}

func (adminCmd) Help() string {
	return `Runs commands directly against the data directory with site-admin rights,
for bootstrapping and recovery without SSH access. Examples:
  frg admin user create --admin alice "ssh-ed25519 AAAA..."
  frg admin runner create builder
  frg admin backup FILE       (also while the server runs; see frg admin backup --help)
  frg admin restore FILE      (into an empty data directory)
  frg admin verify [FILE]     (check the data directory or a backup)
  frg admin rekey --old-key-file data/secret.key   (re-encrypt secrets after changing the key)`
}

type rekeyCmd struct {
	OldKeyFile string `required:"" placeholder:"PATH" help:"File holding the previous key (- for stdin)."`
}

type configCmd struct{}
type versionCmd struct{}

type hookCmd struct {
	Name string `arg:"" optional:""`
}

// exitCode ends the program with a status but no further message.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func main() {
	legacyEnv()
	sshd.Version, webui.Version, web.Version = version, version, version
	args := compatArgs(os.Args[1:])
	var c cli
	parser, err := newParser(&c)
	if err != nil {
		panic(err)
	}
	ctx, err := parser.Parse(args)
	if err != nil {
		// a short usage line and exit status 2, like the flag package did
		var pe *kong.ParseError
		if errors.As(err, &pe) && pe.Context != nil {
			pe.Context.PrintUsage(true)
			fmt.Fprintln(os.Stderr)
		}
		parser.Errorf("%s", err)
		os.Exit(2)
	}
	if err := ctx.Run(); err != nil {
		var code exitCode
		if errors.As(err, &code) {
			os.Exit(int(code))
		}
		fmt.Fprintln(os.Stderr, "frg:", err)
		os.Exit(1)
	}
}

func newParser(c *cli, opts ...kong.Option) (*kong.Kong, error) {
	return kong.New(c, append([]kong.Option{
		kong.Name("frg"),
		kong.Description("A terminal-first git forge with integrated CI/CD."),
		kong.Vars{"version": "frg " + version},
		kong.ConfigureHelp(kong.HelpOptions{Compact: true}),
	}, opts...)...)
}

// compatArgs keeps the command lines of earlier versions working: "frg"
// and "frg help [cmd]" show help, and single-dash long flags (-debug,
// -old-key-file, -concurrency 2, as Go's flag package accepted) become
// double-dash ones. Arguments passed through to "frg admin" are left alone:
// the SSH CLI parses them itself.
func compatArgs(args []string) []string {
	if len(args) == 0 {
		return []string{"--help"}
	}
	if args[0] == "help" {
		return append(args[1:], "--help")
	}
	out := append([]string{}, args...)
	end := len(out)
	if out[0] == "admin" {
		end = 1
		for end < len(out) && strings.HasPrefix(out[end], "-") { // admin's own flags
			if out[end] == "-c" || out[end] == "--config" {
				end++
			}
			end++
		}
		if end < len(out) && out[end] == "rekey" {
			end = len(out) // rekey's flags are ours
		}
	}
	for i := 1; i < min(end, len(out)); i++ {
		a := out[i]
		if a == "--" {
			break
		}
		if len(a) > 2 && a[0] == '-' && a[1] != '-' && (a[1] >= 'a' && a[1] <= 'z') {
			out[i] = "-" + a
		}
	}
	return out
}

func (configCmd) Run() error  { _, err := os.Stdout.WriteString(config.Example); return err }
func (versionCmd) Run() error { fmt.Println("frg", version); return nil }

func (h hookCmd) Run() error {
	if h.Name == "pre-receive" {
		return exitCode(protect.RunHook(os.Stdin, os.Stderr))
	}
	return nil
}

// newLogger builds the logger; -debug / FRG_DEBUG force the debug level.
func newLogger(format, level string, debug bool) zerolog.Logger {
	if debug || os.Getenv("FRG_DEBUG") != "" {
		level = "debug"
	}
	return logging.New(logging.Options{Format: format, Level: level})
}

func loadConfig(cfgPath string, debug bool) (*config.Config, zerolog.Logger, error) {
	if cfgPath == "" {
		cfgPath = os.Getenv("FRG_CONFIG")
	}
	if cfgPath == "" {
		if _, err := os.Stat("frg.yaml"); err == nil {
			cfgPath = "frg.yaml"
		} else if _, err := os.Stat(legacyConfig); err == nil {
			cfgPath = legacyConfig
		}
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, zerolog.Nop(), err
	}
	log := newLogger(cfg.Log.Format, cfg.Log.Level, debug)
	warnLegacy(log, cfgPath)
	return cfg, log, nil
}

func loadForge(cfgPath string, debug bool) (*forge.Forge, zerolog.Logger, error) {
	cfg, log, err := loadConfig(cfgPath, debug)
	if err != nil {
		return nil, log, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, log, err
	}
	f, err := forge.New(cfg, log)
	return f, log, err
}

func (cmd *serveCmd) Run() error {
	if err := (logging.Options{Format: cmd.LogFormat, Level: cmd.LogLevel}).Validate(); err != nil {
		return err
	}
	cfg, log, err := loadConfig(cmd.Config, cmd.Debug)
	if err != nil {
		return err
	}
	if cmd.LogFormat != "" || cmd.LogLevel != "" {
		fmtVal := cfg.Log.Format
		if cmd.LogFormat != "" {
			fmtVal = cmd.LogFormat
		}
		lvlVal := cfg.Log.Level
		if cmd.LogLevel != "" {
			lvlVal = cmd.LogLevel
		}
		log = newLogger(fmtVal, lvlVal, cmd.Debug)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	f, err := forge.New(cfg, log)
	if err != nil {
		return err
	}
	defer f.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sshSrv, err := sshd.New(f)
	if err != nil {
		return err
	}
	httpSrv := web.New(f)
	if f.Cfg.Pprof.Enabled {
		if f.Cfg.Pprof.BlockRate > 0 {
			runtime.SetBlockProfileRate(f.Cfg.Pprof.BlockRate)
		}
		if f.Cfg.Pprof.MutexFraction > 0 {
			runtime.SetMutexProfileFraction(f.Cfg.Pprof.MutexFraction)
		}
		log.Warn().Int("block_rate", f.Cfg.Pprof.BlockRate).Int("mutex_fraction", f.Cfg.Pprof.MutexFraction).
			Msg("pprof endpoints enabled at /debug/pprof/ (site-admin authenticated)")
	}

	var bgWG sync.WaitGroup
	startBG := func(fn func()) {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			fn()
		}()
	}
	recoverFn := f.Recover(ctx)
	startBG(recoverFn) // finds what is left over before anything new comes in
	startBG(func() { f.CI.Loop(ctx) })
	startBG(func() { f.ScheduleLoop(ctx) })
	startBG(func() { f.MirrorLoop(ctx) })
	startBG(func() { f.WebhookLoop(ctx) })
	startBG(func() { f.AutoMergeLoop(ctx) })
	startBG(func() { f.ExpireLoop(ctx) })
	if cfg := f.Cfg; cfg.Packages.Enabled {
		startBG(func() { f.PackageGCLoop(ctx) })
	}

	errc := make(chan error, 2)
	go func() { errc <- sshSrv.ListenAndServe() }()
	go func() { errc <- httpSrv.ListenAndServe() }()
	if f.Cfg.Healthchecks.PingURL != "" {
		startBG(func() { f.HealthchecksLoop(ctx) })
	}
	log.Info().Str("version", version).Str("data", f.Cfg.DataDir).Str("ssh", f.Cfg.SSH.Listen).
		Str("http", f.Cfg.HTTP.Listen).Str("connect", f.Cfg.SSHCommand()).Msg("frg started")
	if n, _ := f.Store.CountUsers(ctx); n == 0 && f.Cfg.TUI.Enabled && f.Cfg.AllowFirstAdmin {
		log.Warn().Msg("no users yet: the first SSH key to connect and register becomes the administrator")
	} else if n == 0 {
		log.Warn().Msg("no users yet: create the administrator with frg admin user create --admin NAME KEY")
	}
	if f.Cfg.AllowRegistration && !f.Cfg.TUI.Enabled {
		log.Warn().Msg("allow_registration has no effect while the TUI is disabled: users sign up in the TUI")
	}
	if u, err := url.Parse(f.Cfg.HTTP.PublicURL); err == nil && u.Scheme == "http" && !isLoopback(u.Hostname()) {
		log.Warn().Msg("http.public_url uses plaintext http without TLS: tokens, git credentials, and sessions can be intercepted in transit. Put FRG behind a TLS reverse proxy and set an https http.public_url")
	}
	for _, w := range f.Cfg.SecurityWarnings() {
		log.Warn().Msg("security config: " + w)
	}

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errc:
	}
	log.Info().Msg("shutting down")
	// Flip /readyz to 503 immediately, stop accepting new work, and cancel loops.
	f.MarkDraining()
	stop()
	f.CloseDebugSessions()

	// Shut down SSH and HTTP concurrently with independent 10s budgets so a
	// slow SSH session cannot starve HTTP request draining.
	var srvWG sync.WaitGroup
	srvWG.Add(2)
	go func() {
		defer srvWG.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sshSrv.Shutdown(sctx); err != nil {
			log.Warn().Err(err).Msg("ssh shutdown")
		}
	}()
	go func() {
		defer srvWG.Done()
		hctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(hctx); err != nil {
			log.Warn().Err(err).Msg("http shutdown")
		}
	}()
	srvWG.Wait()

	// Wait for background loops (webhook/mirror/recovery DB writes) to finish
	// before defer f.Close() closes SQLite, bounded to 15s so shutdown cannot hang.
	bgDone := make(chan struct{})
	go func() {
		bgWG.Wait()
		close(bgDone)
	}()
	select {
	case <-bgDone:
	case <-time.After(15 * time.Second):
		log.Warn().Msg("timed out waiting for background workers during shutdown")
	}
	return serveErr
}

func (cmd *runnerCmd) Run() error {
	if err := (logging.Options{Format: cmd.LogFormat, Level: cmd.LogLevel}).Validate(); err != nil {
		return err
	}
	var ls []string
	for _, l := range strings.Split(cmd.Labels, ",") {
		if l = strings.TrimSpace(l); l != "" {
			ls = append(ls, l)
		}
	}
	cacheMaxBytes := int64(-1)
	if cmd.CacheMaxMB > 0 {
		cacheMaxBytes = int64(cmd.CacheMaxMB) << 20
	}
	rcfg := runner.Config{
		Server: cmd.Server, Token: cmd.Token, TokenFile: cmd.TokenFile, Labels: ls, Concurrency: cmd.Concurrency, WorkDir: cmd.Workdir,
		CacheDir: cmd.CacheDir, CacheMaxBytes: cacheMaxBytes, CacheMaxEntryBytes: int64(cmd.CacheMaxEntryMB) << 20,
		Executor: cmd.Executor, Docker: cmd.Docker, SELinuxRelabel: cmd.SELinuxRelabel, Registry: cmd.Registry, Network: cmd.Network, DockerSocket: cmd.DockerSocket,
		Memory: cmd.Memory, CPUs: cmd.CPUs, PidsLimit: cmd.PidsLimit, StorageLimitMB: cmd.StorageLimitMB, CapDrop: cmd.CapDrop, CapAdd: cmd.CapAdd, Pull: cmd.Pull, Version: version,
		MaxDownloadMB: cmd.MaxDownloadMB, MaxDownloadFiles: cmd.MaxDownloadFiles,
		WorkspaceCleanup: cmd.WorkspaceCleanup, DrainTimeout: cmd.DrainTimeout,
		Kubernetes: runner.K8sConfig{Namespace: cmd.K8sNamespace, ServiceAccount: cmd.K8sServiceAcct},
	}
	if cmd.Config != "" {
		fc, err := runner.LoadConfigFile(cmd.Config)
		if err != nil {
			return err
		}
		if err := mergeRunnerFileConfig(&rcfg, fc); err != nil {
			return err
		}
	}
	log := newLogger(cmd.LogFormat, cmd.LogLevel, cmd.Debug)
	r, err := runner.New(rcfg, log)
	if err != nil {
		return err
	}
	warnLegacy(log, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	runDone := make(chan struct{})
	defer close(runDone)
	go func() {
		select {
		case <-sigCh:
		case <-runDone:
			return
		}
		log.Info().Msg("signal received: draining runner (send a second signal to force immediate shutdown)")
		r.Drain()
		if rcfg.DrainTimeout > 0 {
			timer := time.NewTimer(rcfg.DrainTimeout)
			defer timer.Stop()
			select {
			case <-sigCh:
				log.Warn().Msg("second signal received: aborting running jobs")
			case <-timer.C:
				log.Warn().Dur("drain_timeout", rcfg.DrainTimeout).Msg("drain timeout reached: aborting running jobs")
			case <-runDone:
				return
			}
		}
		r.ForceAbort()
		cancel()
	}()
	return r.Run(ctx)
}

func mergeRunnerFileConfig(dst *runner.Config, fc *runner.FileConfig) error {
	if dst.Server == "" {
		dst.Server = fc.Server
	}
	if dst.Token == "" {
		dst.Token = fc.Token
	}
	if dst.TokenFile == "" {
		dst.TokenFile = fc.TokenFile
	}
	if len(dst.Labels) == 0 && len(fc.Labels) > 0 {
		dst.Labels = append([]string(nil), fc.Labels...)
	}
	if fc.Concurrency > 0 && dst.Concurrency == 1 {
		dst.Concurrency = fc.Concurrency
	}
	if dst.WorkDir == "" {
		dst.WorkDir = fc.WorkDir
	}
	if dst.CacheDir == "" {
		dst.CacheDir = fc.CacheDir
	}
	if fc.CacheMaxMB != nil {
		if *fc.CacheMaxMB <= 0 {
			dst.CacheMaxBytes = -1
		} else {
			dst.CacheMaxBytes = int64(*fc.CacheMaxMB) << 20
		}
	}
	if fc.CacheMaxEntryMB != nil {
		if *fc.CacheMaxEntryMB < 1 {
			return fmt.Errorf("runner config: cache_max_entry_mb must be 1 or more")
		}
		if dst.CacheMaxEntryBytes == 256<<20 {
			dst.CacheMaxEntryBytes = int64(*fc.CacheMaxEntryMB) << 20
		}
	}
	if fc.Executor != "" && dst.Executor == "docker" {
		dst.Executor = fc.Executor
	}
	if dst.Docker == "" {
		dst.Docker = fc.Docker
	}
	if fc.SELinuxRelabel {
		dst.SELinuxRelabel = true
	}
	if dst.Registry == "" {
		dst.Registry = fc.Registry
	}
	if dst.DockerSocket == "" {
		dst.DockerSocket = fc.DockerSocket
	}
	if dst.Network == "" {
		dst.Network = fc.Network
	}
	if dst.Memory == "" {
		dst.Memory = fc.Memory
	}
	if dst.CPUs == "" {
		dst.CPUs = fc.CPUs
	}
	if fc.PidsLimit != 0 && dst.PidsLimit == 512 {
		dst.PidsLimit = fc.PidsLimit
	}
	if fc.StorageLimitMB > 0 && dst.StorageLimitMB == 0 {
		dst.StorageLimitMB = fc.StorageLimitMB
	}
	if len(dst.CapDrop) == 0 {
		dst.CapDrop = fc.CapDrop
	}
	if len(dst.CapAdd) == 0 {
		dst.CapAdd = fc.CapAdd
	}
	if fc.Pull != "" && dst.Pull == "always" {
		dst.Pull = fc.Pull
	}
	if fc.MaxDownloadMB > 0 && dst.MaxDownloadMB == 10240 {
		dst.MaxDownloadMB = fc.MaxDownloadMB
	}
	if fc.MaxDownloadFiles > 0 && dst.MaxDownloadFiles == 100000 {
		dst.MaxDownloadFiles = fc.MaxDownloadFiles
	}
	if fc.WorkspaceCleanup != "" && dst.WorkspaceCleanup == "always" {
		dst.WorkspaceCleanup = fc.WorkspaceCleanup
	}
	if fc.DrainTimeout != "" {
		d, err := time.ParseDuration(fc.DrainTimeout)
		if err != nil || d < 0 {
			return fmt.Errorf("runner config: invalid drain_timeout %q (expected non-negative duration like 10m)", fc.DrainTimeout)
		}
		dst.DrainTimeout = d
	}
	// Merge Kubernetes config (CLI flags override file config).
	k := fc.Kubernetes
	if dst.Kubernetes.Namespace != "" {
		k.Namespace = dst.Kubernetes.Namespace
	}
	if dst.Kubernetes.ServiceAccount != "" {
		k.ServiceAccount = dst.Kubernetes.ServiceAccount
	}
	dst.Kubernetes = k
	return nil
}

// admin runs CLI commands directly against the data directory with site-admin
// rights — for bootstrapping and recovery without SSH access.
func (cmd *adminCmd) Run() error {
	args := cmd.Args
	if len(args) > 0 {
		if c := dataCommand(args[0]); c != nil {
			return c.parseAndRun(cmd.Config, args)
		}
	}
	var rk rekeyCmd
	if len(args) > 0 && args[0] == "rekey" {
		p, err := kong.New(&rk, kong.Name("frg admin rekey"), kong.Description("Re-encrypt CI secrets, mirror credentials, webhook secrets, signing keys and authenticator secrets after changing the secret key."))
		if err != nil {
			return err
		}
		if _, err := p.Parse(args[1:]); err != nil {
			p.Errorf("%s", err)
			return exitCode(2)
		}
	}
	f, _, err := loadForge(cmd.Config, false)
	if err != nil {
		return err
	}
	defer f.Close()
	ctx := context.Background()
	if len(args) > 0 && args[0] == "rekey" {
		return exitCode(rekey(ctx, f, rk.OldKeyFile))
	}
	u := &store.User{Name: "local-admin", IsAdmin: true}
	// Use a real admin account if one exists so actions are attributed.
	if users, err := f.Store.ListUsers(ctx); err == nil {
		for _, x := range users {
			if x.IsAdmin && !x.IsOrg {
				u = x
				break
			}
		}
	}
	if u.ID == 0 && len(args) > 0 && args[0] != "user" && args[0] != "runner" && args[0] != "help" {
		return errors.New("no admin user exists yet; create one first: frg admin user create --admin <name> <ssh-key>")
	}
	c := &sshd.CLI{F: f, User: u, In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Ctx: ctx, Prog: "frg admin", Local: true}
	if code := c.Run(args); code != 0 {
		return exitCode(code)
	}
	return nil
}

// rekey re-encrypts CI secrets written with an old key (e.g. the default
// data/secret.key before secret_key_file was configured) under the current key.
func rekey(ctx context.Context, f *forge.Forge, oldFile string) int {
	var old []byte
	var err error
	if oldFile == "-" {
		old, err = io.ReadAll(os.Stdin)
	} else {
		old, err = os.ReadFile(oldFile)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "frg:", err)
		return 1
	}
	n, err := f.Rekey(ctx, old)
	if err != nil {
		fmt.Fprintln(os.Stderr, "frg: rekey:", err)
		return 1
	}
	fmt.Printf("re-encrypted %d secret(s) under key %s\n", n, f.SecretKeyID())
	return 0
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}
