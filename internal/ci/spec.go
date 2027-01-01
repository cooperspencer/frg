// Package ci implements pipeline definitions, run orchestration and log
// streaming. Execution happens elsewhere (see package runner): the server only
// decides *what* runs and *when*; runners pull work and report back.
package ci

import (
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cooperspencer/frg/internal/store"
	"gopkg.in/yaml.v3"
)

// Pipeline files live at .frg.yml or .frg/pipelines/*.yml in the repository.
// Repositories with neither still use .forge.yml and .forge/pipelines, the
// names from before the rename to frg.
const (
	RootFile          = ".frg.yml"
	PipelineDir       = ".frg/pipelines"
	LegacyRootFile    = ".forge.yml"
	LegacyPipelineDir = ".forge/pipelines"

	MaxPipelineJobs    = 256 // total expanded jobs per pipeline
	MaxMatrixCells     = 128 // maximum matrix combinations per job
	MaxPipelineFiles   = 32  // maximum pipeline files loaded per commit
	MaxJobSteps        = 100 // maximum steps per job
	MaxJobPackages     = 32  // maximum package publish entries per job
	MaxJobServices     = 8   // maximum service containers per job
	MaxJobDownloads    = 32  // maximum download entries per job
	MaxDownloadNames   = 100 // maximum artifact names per download entry
	MaxJobTimeout      = 24 * time.Hour
	MaxPipelineTimeout = 24 * time.Hour
	MaxJobDelay        = 7 * 24 * time.Hour // 168h
	MaxRetryDelay      = time.Hour

	MaxTriggerDepth      = 3        // depth 0 -> 1 -> 2 -> 3; depth > 3 rejected
	MaxTriggerInputs     = 64       // maximum input entries per trigger job
	MaxTriggerInputBytes = 4096     // maximum bytes per trigger input value
	MaxTriggerInputsSum  = 64 << 10 // maximum total input bytes per trigger job
	MaxTriggerFanout     = 16       // maximum downstream runs created by one trigger job
)

func IsPipelineFile(p string) bool {
	if p == RootFile || p == LegacyRootFile {
		return true
	}
	for _, dir := range []string{PipelineDir, LegacyPipelineDir} {
		if name, ok := strings.CutPrefix(p, dir+"/"); ok && !strings.Contains(name, "/") &&
			(strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			return true
		}
	}
	return false
}

type Concurrency struct {
	Group  string `yaml:"group"`
	Cancel bool   `yaml:"cancel-in-progress"`
}

type Pipeline struct {
	Version     int                  `yaml:"version"`
	Include     []Include            `yaml:"include"`
	Inputs      map[string]InputSpec `yaml:"inputs"`
	Stages      []string             `yaml:"stages"`
	Defaults    *JobDefaults         `yaml:"defaults"`
	Templates   map[string]*Job      `yaml:"templates"`
	Concurrency *Concurrency         `yaml:"concurrency"`
	Timeout     string               `yaml:"timeout"`
	Name        string               `yaml:"name"`
	On          *Triggers            `yaml:"on"`
	Env         map[string]string    `yaml:"env"`
	Variables   map[string]string    `yaml:"variables"`
	Jobs        map[string]*Job      `yaml:"jobs"`

	// Warnings is retained for compatibility; strict validation now rejects
	// invalid pipeline constructs as errors instead of warnings.
	Warnings []string `yaml:"-"`

	order   []string   // job keys in file order
	envNode *yaml.Node // top-level env AST node for post-include matrix validation
}

// TimeoutDuration returns the configured pipeline-level timeout (0 if unset).
func (p *Pipeline) TimeoutDuration() time.Duration {
	if p == nil || p.Timeout == "" {
		return 0
	}
	d, err := time.ParseDuration(p.Timeout)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

type Triggers struct {
	Push        *RefFilter `yaml:"push"`
	PullRequest *RefFilter `yaml:"pull_request"`
	Manual      bool       `yaml:"manual"`
	// Schedule runs the pipeline on the default branch at cron times.
	Schedule []Schedule `yaml:"schedule"`
}

// Schedule is one cron entry: `- cron: "0 18 * * *"` (optionally with
// `timezone: Europe/Vienna`; default UTC), or just `- "0 18 * * *"`.
type Schedule struct {
	Cron     string `yaml:"cron"`
	Timezone string `yaml:"timezone"`

	cron *Cron
	loc  *time.Location
}

func (s *Schedule) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		s.Cron = n.Value
		return nil
	}
	type raw Schedule
	return n.Decode((*raw)(s))
}

func (s *Schedule) compile() error {
	c, err := ParseCron(s.Cron)
	if err != nil {
		return err
	}
	loc := time.UTC
	if s.Timezone != "" {
		if loc, err = time.LoadLocation(s.Timezone); err != nil {
			return fmt.Errorf("schedule timezone %q: %v", s.Timezone, err)
		}
	}
	s.cron, s.loc = c, loc
	return nil
}

// NewSchedule compiles a stored cron entry and timezone.
func NewSchedule(cron, timezone string) (Schedule, error) {
	s := Schedule{Cron: cron, Timezone: timezone}
	return s, s.compile()
}

// Matches reports whether s fires in the minute containing t.
func (s *Schedule) Matches(t time.Time) bool {
	return s.cron != nil && s.cron.Matches(t.In(s.loc))
}

// Next returns the first minute after the one containing t in which s fires,
// or the zero time if there is none within eight years (such as 30 February).
func (s *Schedule) Next(t time.Time) time.Time {
	if s.cron == nil {
		return time.Time{}
	}
	return s.cron.Next(t.In(s.loc))
}

// DueAt reports whether any schedule fires in the minute containing t.
func (p *Pipeline) DueAt(t time.Time) bool {
	if p.On == nil {
		return false
	}
	for i := range p.On.Schedule {
		if p.On.Schedule[i].Matches(t) {
			return true
		}
	}
	return false
}

type RefFilter struct {
	Branches []string `yaml:"branches"`
	Tags     []string `yaml:"tags"`
	Paths    []string `yaml:"paths"`
}

type Job struct {
	Extends       StringList          `yaml:"extends"`
	Stage         string              `yaml:"stage"`
	Include       []map[string]string `yaml:"include"`
	Exclude       []map[string]string `yaml:"exclude"`
	Parallel      int                 `yaml:"parallel"`
	FailFast      bool                `yaml:"fail-fast"`
	AllowFailure  bool                `yaml:"allow_failure"`
	Interruptible *bool               `yaml:"interruptible"`
	ResourceGroup string              `yaml:"resource_group"`
	Name          string              `yaml:"name"`
	Image         string              `yaml:"image"`
	Needs         StringList          `yaml:"needs"`
	RunsOn        StringList          `yaml:"runs-on"`
	Env           map[string]string   `yaml:"env"`
	Variables     map[string]string   `yaml:"variables"`
	Secrets       []string            `yaml:"secrets"`
	Matrix        map[string][]string `yaml:"matrix"`
	Paths         StringList          `yaml:"paths"`
	Steps         []Step              `yaml:"steps"`
	Artifacts     ArtifactConfig      `yaml:"artifacts"`
	AutoArtifacts bool                `yaml:"auto_artifacts"`
	Download      []Download          `yaml:"download"`
	Reports       *Reports            `yaml:"reports"`
	// KeepArtifactDays: delete them earlier than the server and repository do.
	KeepArtifactDays int              `yaml:"keep_artifact_days"`
	Packages         []PackagePublish `yaml:"packages"`
	// Release: on a tag, publish its release, which lists the generic packages.
	Release bool `yaml:"release"`
	// Services run beside the job, reachable by their key as host name.
	Services    map[string]*Service `yaml:"services"`
	Cache       CacheList           `yaml:"cache"`
	Timeout     string              `yaml:"timeout"`
	When        string              `yaml:"when"`
	Delay       string              `yaml:"delay"`
	Retry       *Retry              `yaml:"retry"`
	Environment *EnvironmentRef     `yaml:"environment"`
	Deployment  bool                `yaml:"deployment"`
	If          string              `yaml:"if"` // boolean condition expression
	Trigger     *JobTrigger         `yaml:"trigger"`

	needsSet      bool       // true when `needs:` was explicitly written (even as `needs: []`)
	needDownloads []Download // downloads declared via `needs: [{job: build, artifacts: true}]`
}

// NeedItem is the structured object form allowed inside a job's `needs:` list.
type NeedItem struct {
	Job       string `yaml:"job"`
	Artifacts *bool  `yaml:"artifacts"`
	Optional  bool   `yaml:"optional"`
	Path      string `yaml:"path"`
}

func (j *Job) UnmarshalYAML(n *yaml.Node) error {
	// Pre-extract structured `needs:` items before standard decode so `j.Needs`
	// remains a plain StringList while supporting `needs: [{job: build, artifacts: true}]`.
	var needsNode *yaml.Node
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if target(n.Content[i]).Value == "needs" {
				needsNode = n.Content[i+1]
				break
			}
		}
	}
	var parsedNeeds StringList
	var needDownloads []Download
	hasObjNeeds := false
	if needsNode != nil {
		tn := target(needsNode)
		if tn.Kind == yaml.SequenceNode {
			for _, item := range tn.Content {
				ti := target(item)
				if ti.Kind == yaml.MappingNode {
					hasObjNeeds = true
					break
				}
			}
			if hasObjNeeds {
				for _, item := range tn.Content {
					ti := target(item)
					switch ti.Kind {
					case yaml.ScalarNode:
						parsedNeeds = append(parsedNeeds, ti.Value)
					case yaml.MappingNode:
						var ni NeedItem
						if err := ti.Decode(&ni); err != nil {
							return err
						}
						parsedNeeds = append(parsedNeeds, ni.Job)
						if ni.Artifacts == nil || *ni.Artifacts {
							needDownloads = append(needDownloads, Download{
								Job:      ni.Job,
								Path:     ni.Path,
								Optional: ni.Optional,
							})
						}
					default:
						return fmt.Errorf("invalid needs entry")
					}
				}
			}
		}
	}
	type rawJob Job
	if hasObjNeeds {
		// Copy mapping node without `needs` so raw decode doesn't choke on mapping entries.
		cp := *n
		cp.Content = make([]*yaml.Node, 0, len(n.Content))
		for i := 0; i+1 < len(n.Content); i += 2 {
			if target(n.Content[i]).Value == "needs" {
				continue
			}
			cp.Content = append(cp.Content, n.Content[i], n.Content[i+1])
		}
		if err := cp.Decode((*rawJob)(j)); err != nil {
			return err
		}
		j.Needs = parsedNeeds
		j.needDownloads = needDownloads
		return nil
	}
	return n.Decode((*rawJob)(j))
}

// JobTrigger configures a job that launches a child pipeline (local file in
// the same repository and commit) or a cross-project pipeline (in another
// repository). Mutually exclusive with runner execution fields like steps and
// image.
type JobTrigger struct {
	Include  string            `yaml:"include" json:"include,omitempty"`
	Project  string            `yaml:"project" json:"project,omitempty"`
	Branch   string            `yaml:"branch" json:"branch,omitempty"`
	Pipeline string            `yaml:"pipeline" json:"pipeline,omitempty"`
	Strategy string            `yaml:"strategy" json:"strategy,omitempty"` // "" | "fire" | "depend"
	Inputs   map[string]string `yaml:"inputs" json:"inputs,omitempty"`
}

// Depend reports whether the trigger job waits for and mirrors the status of
// its child/downstream run(s).
func (t *JobTrigger) Depend() bool {
	return t != nil && t.Strategy == "depend"
}

func (t *JobTrigger) expand(cell map[string]string) *JobTrigger {
	if t == nil {
		return nil
	}
	cp := &JobTrigger{
		Include:  interpolate(t.Include, cell),
		Project:  interpolate(t.Project, cell),
		Branch:   interpolate(t.Branch, cell),
		Pipeline: interpolate(t.Pipeline, cell),
		Strategy: interpolate(t.Strategy, cell),
	}
	if len(t.Inputs) > 0 {
		cp.Inputs = make(map[string]string, len(t.Inputs))
		for k, v := range t.Inputs {
			cp.Inputs[k] = interpolate(v, cell)
		}
	}
	return cp
}

func (t *JobTrigger) validate() error {
	if t == nil {
		return nil
	}
	if t.Include == "" && t.Project == "" {
		return fmt.Errorf("trigger requires either include or project")
	}
	if t.Include != "" && t.Project != "" {
		return fmt.Errorf("trigger cannot set both include and project")
	}
	switch t.Strategy {
	case "", "depend", "fire":
	default:
		return fmt.Errorf("trigger strategy %q: want \"depend\" or \"fire\" (or omit)", clip(t.Strategy))
	}
	if t.Include != "" {
		if t.Branch != "" || t.Pipeline != "" {
			return fmt.Errorf("trigger branch and pipeline are only valid with trigger project")
		}
		if len(t.Include) > 512 || !fs.ValidPath(t.Include) || t.Include == "." || strings.ContainsAny(t.Include, "\\\x00") {
			return fmt.Errorf("trigger include %q must be a relative path inside the repository", clip(t.Include))
		}
	}
	if t.Project != "" {
		owner, repo, ok := strings.Cut(t.Project, "/")
		if !ok || strings.Contains(repo, "/") || store.ValidUserName(owner) != nil || store.ValidName(repo) != nil {
			return fmt.Errorf("trigger project %q must be owner/repo", clip(t.Project))
		}
		if t.Branch != "" {
			if len(t.Branch) > 256 || strings.HasPrefix(t.Branch, "-") || strings.Contains(t.Branch, "..") || strings.Contains(t.Branch, "@{") || strings.ContainsAny(t.Branch, " \t\r\n\x00~^:\\?*[") {
				return fmt.Errorf("trigger branch %q is invalid", clip(t.Branch))
			}
			for _, r := range t.Branch {
				if unicode.IsControl(r) {
					return fmt.Errorf("trigger branch %q contains control characters", clip(t.Branch))
				}
			}
		}
		if t.Pipeline != "" {
			if len(t.Pipeline) > 256 || strings.ContainsAny(t.Pipeline, "\r\n\x00\\") {
				return fmt.Errorf("trigger pipeline %q is invalid", clip(t.Pipeline))
			}
			for _, r := range t.Pipeline {
				if unicode.IsControl(r) {
					return fmt.Errorf("trigger pipeline %q contains control characters", clip(t.Pipeline))
				}
			}
			if strings.Contains(t.Pipeline, "/") && (!fs.ValidPath(t.Pipeline) || t.Pipeline == ".") {
				return fmt.Errorf("trigger pipeline %q must be a relative path inside the repository", clip(t.Pipeline))
			}
		}
	}
	if len(t.Inputs) > MaxTriggerInputs {
		return fmt.Errorf("trigger has too many inputs (%d, max %d)", len(t.Inputs), MaxTriggerInputs)
	}
	seen := make(map[string]bool, len(t.Inputs))
	total := 0
	for k, v := range t.Inputs {
		if err := ValidEnvName(k); err != nil {
			return fmt.Errorf("trigger input %q: %w", clip(k), err)
		}
		if len(k) > 100 {
			return fmt.Errorf("trigger input %q is too long (max 100 characters)", clip(k))
		}
		norm := "INPUT_" + strings.ToUpper(k)
		if err := ValidEnvName(norm); err != nil {
			return fmt.Errorf("trigger input %q: %w", clip(k), err)
		}
		if seen[norm] {
			return fmt.Errorf("duplicate trigger input %q", clip(k))
		}
		seen[norm] = true
		if strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("trigger input %q: value contains NUL byte", clip(k))
		}
		if len(v) > MaxTriggerInputBytes {
			return fmt.Errorf("trigger input %q: value too large (max %d bytes)", clip(k), MaxTriggerInputBytes)
		}
		total += len(v)
		if total > MaxTriggerInputsSum {
			return fmt.Errorf("trigger inputs exceed maximum total size (%d bytes)", MaxTriggerInputsSum)
		}
	}
	return nil
}

// ServiceHealthCheck configures a readiness/health probe for a service container.
type ServiceHealthCheck struct {
	Cmd      string `yaml:"cmd" json:"cmd,omitempty"`
	TCP      int    `yaml:"tcp" json:"tcp,omitempty"`
	HTTP     string `yaml:"http" json:"http,omitempty"`
	Interval string `yaml:"interval" json:"interval,omitempty"`
	Timeout  string `yaml:"timeout" json:"timeout,omitempty"`
}

// Service is a container that runs beside a job's own (docker, podman, or
// kubernetes executor), on an isolated job network, reachable by Name and
// any configured Aliases.
type Service struct {
	Name       string            `yaml:"-" json:"name"`
	Image      string            `yaml:"image" json:"image"`
	Aliases    StringList        `yaml:"aliases" json:"aliases,omitempty"`
	Entrypoint StringList        `yaml:"entrypoint" json:"entrypoint,omitempty"`
	Command    StringList        `yaml:"command" json:"command,omitempty"`
	Env        map[string]string `yaml:"env" json:"env,omitempty"`
	// Ready is a shell command run in the service container until it
	// succeeds; the steps start after that.
	Ready        string              `yaml:"ready" json:"ready,omitempty"`
	ReadyTimeout string              `yaml:"ready_timeout" json:"ready_timeout,omitempty"`
	HealthCheck  *ServiceHealthCheck `yaml:"healthcheck" json:"healthcheck,omitempty"`
	Memory       string              `yaml:"memory" json:"memory,omitempty"`
	CPUs         string              `yaml:"cpus" json:"cpus,omitempty"`
	// Logs controls service log capture: "on_failure" (default), "always", or "never".
	Logs string `yaml:"logs" json:"logs,omitempty"`
}

// DefaultReadyTimeout is how long a service may take to become ready.
const (
	DefaultReadyTimeout  = 2 * time.Minute
	MaxReadyTimeout      = 30 * time.Minute
	MaxServiceAliases    = 8
	DefaultReadyInterval = time.Second
)

var serviceNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidServiceName reports whether name can be a service's host name.
func ValidServiceName(name string) bool { return serviceNameRe.MatchString(name) }

// ReadyWithin is how long the service may take to become ready.
func (s *Service) ReadyWithin() time.Duration {
	if s.ReadyTimeout != "" {
		if d, err := time.ParseDuration(s.ReadyTimeout); err == nil && d > 0 {
			return d
		}
	}
	if s.HealthCheck != nil && s.HealthCheck.Timeout != "" {
		if d, err := time.ParseDuration(s.HealthCheck.Timeout); err == nil && d > 0 {
			return d
		}
	}
	return DefaultReadyTimeout
}

// ReadyInterval returns the delay between readiness probes.
func (s *Service) ReadyInterval() time.Duration {
	if s.HealthCheck != nil && s.HealthCheck.Interval != "" {
		if d, err := time.ParseDuration(s.HealthCheck.Interval); err == nil && d > 0 {
			return d
		}
	}
	return DefaultReadyInterval
}

// EffectiveReadyCommand returns the shell command to check service readiness,
// synthesizing a safe probe when healthcheck.tcp or healthcheck.http is set.
func (s *Service) EffectiveReadyCommand() string {
	if s.Ready != "" {
		return s.Ready
	}
	if s.HealthCheck == nil {
		return ""
	}
	if s.HealthCheck.Cmd != "" {
		return s.HealthCheck.Cmd
	}
	if s.HealthCheck.TCP > 0 {
		p := s.HealthCheck.TCP
		return fmt.Sprintf("nc -z 127.0.0.1 %d 2>/dev/null || (command -v bash >/dev/null && bash -c 'exec 3<>/dev/tcp/127.0.0.1/%d') 2>/dev/null", p, p)
	}
	if s.HealthCheck.HTTP != "" {
		u := strings.ReplaceAll(s.HealthCheck.HTTP, "'", "")
		return fmt.Sprintf("wget -q -O /dev/null '%s' 2>/dev/null || curl -fsS -o /dev/null '%s' 2>/dev/null", u, u)
	}
	return ""
}

// EffectiveLogs returns "on_failure", "always", or "never".
func (s *Service) EffectiveLogs() string {
	switch strings.ToLower(strings.TrimSpace(s.Logs)) {
	case "", "on_failure":
		return "on_failure"
	case "always":
		return "always"
	case "never":
		return "never"
	default:
		return s.Logs
	}
}

func (s *Service) check(name string) error {
	if !ValidServiceName(name) {
		return fmt.Errorf("service name %q must be a host name: lower-case letters, digits and -, at most 63", clip(name))
	}
	if s == nil {
		return fmt.Errorf("service %q is empty", name)
	}
	if !ValidImage(s.Image) {
		return fmt.Errorf("service %q: image is missing or invalid", name)
	}
	if len(s.Aliases) > MaxServiceAliases {
		return fmt.Errorf("service %q: at most %d aliases allowed", name, MaxServiceAliases)
	}
	for _, al := range s.Aliases {
		if !ValidServiceName(al) {
			return fmt.Errorf("service %q: invalid alias %q", name, clip(al))
		}
	}
	for _, arg := range append(slices.Clone(s.Entrypoint), s.Command...) {
		if strings.IndexByte(arg, 0) >= 0 {
			return fmt.Errorf("service %q: command/entrypoint contains NUL byte", name)
		}
	}
	for k, v := range s.Env {
		if err := ValidEnvName(k); err != nil {
			return fmt.Errorf("service %q env: %w", name, err)
		}
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("service %q env %q: the value must be one line without NUL bytes", name, k)
		}
	}
	if len(s.Ready) > 4096 || strings.IndexByte(s.Ready, 0) >= 0 {
		return fmt.Errorf("service %q: ready must be at most 4096 bytes without NUL bytes", name)
	}
	if s.HealthCheck != nil {
		hc := s.HealthCheck
		kinds := 0
		if hc.Cmd != "" {
			kinds++
			if len(hc.Cmd) > 4096 || strings.IndexByte(hc.Cmd, 0) >= 0 {
				return fmt.Errorf("service %q: healthcheck.cmd must be at most 4096 bytes without NUL bytes", name)
			}
		}
		if hc.TCP != 0 {
			kinds++
			if hc.TCP < 1 || hc.TCP > 65535 {
				return fmt.Errorf("service %q: healthcheck.tcp must be 1..65535", name)
			}
		}
		if hc.HTTP != "" {
			kinds++
			if (!strings.HasPrefix(hc.HTTP, "http://") && !strings.HasPrefix(hc.HTTP, "https://")) || strings.ContainsAny(hc.HTTP, " \t\r\n'\x00") {
				return fmt.Errorf("service %q: healthcheck.http must be a valid http:// or https:// URL", name)
			}
		}
		if kinds == 0 {
			return fmt.Errorf("service %q: healthcheck requires cmd, tcp, or http", name)
		}
		if kinds > 1 {
			return fmt.Errorf("service %q: healthcheck must specify at most one of cmd, tcp, or http", name)
		}
		if hc.Interval != "" {
			d, err := time.ParseDuration(hc.Interval)
			if err != nil || d < 100*time.Millisecond || d > 30*time.Second {
				return fmt.Errorf("service %q: healthcheck.interval must be between 100ms and 30s", name)
			}
		}
		if hc.Timeout != "" {
			d, err := time.ParseDuration(hc.Timeout)
			if err != nil || d < time.Second || d > MaxReadyTimeout {
				return fmt.Errorf("service %q: healthcheck.timeout must be between 1s and %s", name, MaxReadyTimeout)
			}
		}
	}
	if s.ReadyTimeout != "" {
		d, err := time.ParseDuration(s.ReadyTimeout)
		if err != nil || d < time.Second || d > MaxReadyTimeout {
			return fmt.Errorf("service %q: ready_timeout must be a duration between 1s and %s", name, MaxReadyTimeout)
		}
		if s.Ready == "" && s.HealthCheck == nil {
			return fmt.Errorf("service %q: ready_timeout needs a ready command", name)
		}
	}
	switch strings.ToLower(strings.TrimSpace(s.Logs)) {
	case "", "on_failure", "always", "never":
	default:
		return fmt.Errorf("service %q: logs must be on_failure, always, or never", name)
	}
	return nil
}

// MaxEnvironmentAutoStop caps a review environment's auto_stop_in duration.
const MaxEnvironmentAutoStop = 30 * 24 * time.Hour

// EnvironmentRef configures a job's deployment environment:
// `environment: production` or
// `environment: {name: review/pr-$FRG_PR_NUMBER, url: https://..., action: start, on_stop: stop_review, auto_stop_in: 72h}`.
type EnvironmentRef struct {
	Name       string `yaml:"name" json:"name"`
	URL        string `yaml:"url" json:"url,omitempty"`
	Action     string `yaml:"action" json:"action,omitempty"`             // start (default) | stop | prepare | verify
	OnStop     string `yaml:"on_stop" json:"on_stop,omitempty"`           // cleanup job key in the same pipeline
	AutoStopIn string `yaml:"auto_stop_in" json:"auto_stop_in,omitempty"` // duration e.g. 24h, 72h (max 30d)
}

func (e *EnvironmentRef) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		e.Name = n.Value
		return nil
	}
	type raw EnvironmentRef
	return n.Decode((*raw)(e))
}

// ValidEnvironmentName validates a static or hierarchical environment name
// (e.g. "production", "staging", "review/pr-42"). Up to two slash-separated
// segments are allowed, each matching store.ValidName.
func ValidEnvironmentName(raw string) error {
	name := strings.TrimSpace(raw)
	if name == "" || len(name) > 100 {
		return fmt.Errorf("environment name %q must be 1..100 characters", clip(raw))
	}
	segs := strings.Split(name, "/")
	if len(segs) > 2 {
		return fmt.Errorf("environment name %q may have at most one '/' separator", clip(raw))
	}
	for _, seg := range segs {
		if err := store.ValidName(seg); err != nil {
			return fmt.Errorf("environment name %q: %w", clip(raw), err)
		}
	}
	return nil
}

// ExpandEnvVars replaces supported runtime placeholders ($FRG_PR_NUMBER,
// $FRG_BRANCH, $FRG_REF_SLUG) inside dynamic environment names and URLs.
func ExpandEnvVars(s string, vars map[string]string) string {
	for k, v := range vars {
		s = strings.ReplaceAll(s, "${"+k+"}", v)
		s = strings.ReplaceAll(s, "$"+k, v)
	}
	return s
}

func replaceEnvPlaceholdersForCheck(s string) string {
	return ExpandEnvVars(s, map[string]string{
		"FRG_PR_NUMBER": "1",
		"FRG_BRANCH":    "branch",
		"FRG_REF_SLUG":  "branch",
		"FRG_SHA":       "abcdef0",
	})
}

// ValidEnvironmentURL validates an optional deployment environment URL.
func ValidEnvironmentURL(raw string) error {
	if raw == "" {
		return nil
	}
	if len(raw) > 2048 {
		return fmt.Errorf("environment url is too long (max 2048 bytes)")
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("environment url contains whitespace or control characters")
		}
	}
	probe := replaceEnvPlaceholdersForCheck(raw)
	u, err := url.Parse(probe)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("environment url %q must be an http:// or https:// URL", clip(raw))
	}
	return nil
}

// MaxRetries bounds a job's retry: setting.
const MaxRetries = 3

// Retry reasons accepted by Retry.When.
const (
	RetryFailure    = "failure"     // a step failed
	RetryError      = "error"       // runner/infrastructure error
	RetryRunnerLost = "runner_lost" // runner stopped responding
	RetryTimeout    = "timeout"     // job or step timed out
)

// Retry configures automatic retries for a job: `retry: 2`, or
// `retry: {max: 2, when: runner_lost, delay: 10s, backoff: exponential}`.
// Without it, a non-deployment job is requeued once if its runner stops responding.
type Retry struct {
	Max     int        `yaml:"max" json:"max"`
	When    StringList `yaml:"when" json:"when,omitempty"`       // default: failure, error, runner_lost, timeout
	Delay   string     `yaml:"delay" json:"delay,omitempty"`     // optional delay before retry (e.g. 10s)
	Backoff string     `yaml:"backoff" json:"backoff,omitempty"` // fixed (default) | exponential
}

func (r *Retry) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		return n.Decode(&r.Max)
	}
	type raw Retry
	return n.Decode((*raw)(r))
}

func (r *Retry) check() error {
	if r.Max < 0 || r.Max > MaxRetries {
		return fmt.Errorf("retry must be between 0 and %d", MaxRetries)
	}
	for _, w := range r.When {
		switch w {
		case RetryFailure, RetryError, RetryRunnerLost, RetryTimeout:
		default:
			return fmt.Errorf("retry when %q: want %s, %s, %s or %s", clip(w), RetryFailure, RetryError, RetryRunnerLost, RetryTimeout)
		}
	}
	if r.Max == 0 && (len(r.When) > 0 || r.Delay != "" || r.Backoff != "") {
		return fmt.Errorf("retry when/delay/backoff requires max > 0")
	}
	if r.Delay != "" {
		d, err := time.ParseDuration(r.Delay)
		if err != nil || d < time.Second || d > MaxRetryDelay {
			return fmt.Errorf("retry delay must be between 1s and %s", MaxRetryDelay)
		}
	}
	if r.Backoff != "" && r.Backoff != "fixed" && r.Backoff != "exponential" {
		return fmt.Errorf("retry backoff %q: want fixed or exponential", clip(r.Backoff))
	}
	if r.Backoff != "" && r.Delay == "" {
		return fmt.Errorf("retry backoff requires delay")
	}
	return nil
}

// NextDelay returns the wait duration before retry attempt autoCount (0-based),
// capped at MaxRetryDelay. Returns 0 when no retry delay is configured.
func (r *Retry) NextDelay(autoCount int) time.Duration {
	if r == nil || r.Delay == "" {
		return 0
	}
	d, err := time.ParseDuration(r.Delay)
	if err != nil || d <= 0 {
		return 0
	}
	if r.Backoff == "exponential" && autoCount > 0 {
		shift := min(autoCount, 10)
		d <<= shift
	}
	return min(d, MaxRetryDelay)
}

// Deploys reports whether the job may have external side effects (targets an
// environment, is marked as a deployment, or publishes packages or a release) and must not
// be retried or requeued automatically.
func (s *JobSpec) Deploys() bool {
	return s.Deployment || s.Environment != "" || len(s.Packages) > 0 || s.Release
}

// AutoRetry reports whether a job that ended with status should automatically
// get another attempt after autoCount previous automatic attempts. stale is
// true when its runner stopped responding.
func (s *JobSpec) AutoRetry(status string, stale bool, autoCount int) bool {
	return s.AutoRetryReason(status, "", stale, autoCount)
}

// AutoRetryReason extends AutoRetry with a structured failure reason (such as
// "timeout") so retry.when can match timeout failures specifically.
func (s *JobSpec) AutoRetryReason(status, failureReason string, stale bool, autoCount int) bool {
	if s.Deploys() || s.When == "manual" {
		return false
	}
	r := Retry{Max: 1, When: StringList{RetryRunnerLost}}
	if s.Retry != nil {
		r = *s.Retry
	}
	if autoCount >= r.Max {
		return false
	}
	var reasons []string
	switch {
	case stale:
		reasons = []string{RetryRunnerLost}
	case status == store.StatusError:
		reasons = []string{RetryError}
	case status == store.StatusFailure:
		if failureReason == "timeout" {
			reasons = []string{RetryTimeout, RetryFailure}
		} else {
			reasons = []string{RetryFailure}
		}
	default:
		return false
	}
	if len(r.When) == 0 {
		return true
	}
	for _, want := range reasons {
		if slices.Contains(r.When, want) {
			return true
		}
	}
	return false
}

// PackagePublish declares files produced by a job to upload to frg's package
// registry after its steps succeed. A bare string ("- dist/*.deb") is shorthand
// for {files: ["dist/*.deb"]} with the registry type inferred from each file's
// extension (.deb -> debian, .rpm -> rpm, .apk -> alpine, otherwise generic).
type PackagePublish struct {
	Type       string     `yaml:"type" json:"type,omitempty"`
	Files      StringList `yaml:"files" json:"files"`
	Dist       string     `yaml:"dist" json:"dist,omitempty"`
	Component  string     `yaml:"component" json:"component,omitempty"`
	Group      string     `yaml:"group" json:"group,omitempty"`
	Branch     string     `yaml:"branch" json:"branch,omitempty"`
	Repository string     `yaml:"repository" json:"repository,omitempty"`
	Name       string     `yaml:"name" json:"name,omitempty"`
	Version    string     `yaml:"version" json:"version,omitempty"`
	Replace    bool       `yaml:"replace" json:"replace,omitempty"`
}

// UnmarshalYAML accepts either a bare glob string or a mapping.
func (p *PackagePublish) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		p.Files = StringList{n.Value}
		return nil
	}
	type raw PackagePublish
	return n.Decode((*raw)(p))
}

// NormalizePackageType validates and normalizes a PackagePublish type.
// Empty means auto-detect from each matched file's extension.
func NormalizePackageType(t string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "":
		return "", nil
	case "debian", "deb", "apt":
		return "debian", nil
	case "rpm", "yum", "dnf":
		return "rpm", nil
	case "alpine", "apk":
		return "alpine", nil
	case "generic":
		return "generic", nil
	default:
		return "", fmt.Errorf("unknown package type %q (want debian, rpm, alpine, or generic)", t)
	}
}

// Download takes artifacts of a job that this one needs into the workspace
// before the first step. A bare string ("- build") is shorthand for
// {job: build}: every artifact of every matrix cell of build.
type Download struct {
	// Project optionally targets another repository ("owner/repo") for
	// authorized cross-project artifact retrieval.
	Project string `yaml:"project" json:"project,omitempty"`
	// Ref optionally targets a branch, tag, or full ref (e.g. "main" or
	// "refs/heads/main") for cross-pipeline or cross-project retrieval.
	Ref string `yaml:"ref" json:"ref,omitempty"`
	// Pipeline optionally filters the upstream pipeline name for cross-pipeline retrieval.
	Pipeline string `yaml:"pipeline" json:"pipeline,omitempty"`
	// Run optionally selects an explicit pipeline run number.
	Run int64 `yaml:"run" json:"run,omitempty"`
	// Job is the key of the job whose artifacts are downloaded.
	Job string `yaml:"job" json:"job"`
	// Artifacts are names as they are listed for the run (a directory is
	// "<name>.tar.gz" or "<name>.tar.zst"); none means all.
	Artifacts StringList `yaml:"artifacts" json:"artifacts,omitempty"`
	// Matrix selects cells of the job; values may use ${{ matrix.x }} of this
	// job. None means all cells.
	Matrix map[string]string `yaml:"matrix" json:"matrix,omitempty"`
	// Path is the directory in the workspace to put them in; default its root.
	Path string `yaml:"path" json:"path,omitempty"`
	// Optional avoids failing the job when the upstream job produced no matching artifacts.
	Optional bool `yaml:"optional" json:"optional,omitempty"`
}

// IsCrossPipeline reports whether d retrieves artifacts from another pipeline
// run or another repository rather than a job of the current run.
func (d *Download) IsCrossPipeline() bool {
	return d.Project != "" || d.Ref != "" || d.Pipeline != "" || d.Run > 0
}

func (d *Download) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		d.Job = n.Value
		return nil
	}
	type raw Download
	return n.Decode((*raw)(d))
}

// Selects reports whether d asks for artifacts of a job with this key and
// matrix cell.
func (d *Download) Selects(key string, cell map[string]string) bool {
	if d.Job != key {
		return false
	}
	for k, v := range d.Matrix {
		if cv, ok := cell[k]; !ok || cv != v {
			return false
		}
	}
	return true
}

// Wants reports whether d asks for the artifact with this name.
func (d *Download) Wants(name string) bool {
	return len(d.Artifacts) == 0 || slices.Contains(d.Artifacts, name)
}

// ValidArtifactName is what an artifact can be called: a file name.
func ValidArtifactName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 255 && !strings.ContainsAny(name, "/\\\x00")
}

// ValidWorkspacePath reports whether p is a relative path that stays inside
// the workspace and does not target .git metadata.
func ValidWorkspacePath(p string) bool {
	if p == "" {
		return true
	}
	if len(p) > 1024 || strings.ContainsAny(p, "\\\x00") || strings.HasPrefix(p, "/") {
		return false
	}
	c := path.Clean(p)
	if c == ".." || strings.HasPrefix(c, "../") {
		return false
	}
	for _, seg := range strings.Split(c, "/") {
		// Treat Git metadata as reserved on every runner, including
		// case-insensitive filesystems and Windows filename aliases.
		base, _, _ := strings.Cut(seg, ":")
		base = strings.TrimRight(base, ". ")
		if strings.EqualFold(base, ".git") || strings.EqualFold(base, "git~1") {
			return false
		}
	}
	return true
}

func (p *Pipeline) checkDownloads(k string, j *Job) error {
	// Merge downloads declared via `needs: [{job: build, artifacts: true}]` and
	// `auto_artifacts: true` without duplicating explicit `download:` entries.
	if len(j.needDownloads) > 0 {
		for _, nd := range j.needDownloads {
			if !slices.ContainsFunc(j.Download, func(e Download) bool { return !e.IsCrossPipeline() && e.Job == nd.Job }) {
				j.Download = append(j.Download, nd)
			}
		}
	}
	if j.AutoArtifacts {
		for _, dep := range j.Needs {
			if !slices.ContainsFunc(j.Download, func(e Download) bool { return !e.IsCrossPipeline() && e.Job == dep }) {
				j.Download = append(j.Download, Download{Job: dep, Optional: true})
			}
		}
	}
	if len(j.Download) > MaxJobDownloads {
		return fmt.Errorf("too many download entries (%d, max %d)", len(j.Download), MaxJobDownloads)
	}
	own := j.cells()
	for i := range j.Download {
		d := &j.Download[i]
		where := fmt.Sprintf("download[%d]", i)
		if strings.TrimSpace(d.Job) == "" {
			return fmt.Errorf("%s: job name is required", where)
		}
		if len(d.Artifacts) > MaxDownloadNames {
			return fmt.Errorf("%s: too many artifact names (%d, max %d)", where, len(d.Artifacts), MaxDownloadNames)
		}
		for _, name := range d.Artifacts {
			if !ValidArtifactName(name) {
				return fmt.Errorf("%s: invalid artifact name %q", where, name)
			}
		}
		if !ValidWorkspacePath(d.Path) {
			return fmt.Errorf("%s: path %q must be a relative path inside the workspace", where, d.Path)
		}
		if d.Run < 0 {
			return fmt.Errorf("%s: run number can't be negative", where)
		}
		if d.IsCrossPipeline() {
			if d.Project != "" {
				owner, repo, ok := strings.Cut(d.Project, "/")
				if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || strings.ContainsAny(d.Project, " \t\r\n\x00") {
					return fmt.Errorf("%s: project %q must be owner/repo", where, clip(d.Project))
				}
			}
			if strings.ContainsAny(d.Ref, "\x00\r\n") {
				return fmt.Errorf("%s: invalid ref %q", where, clip(d.Ref))
			}
			if strings.ContainsAny(d.Pipeline, "\x00\r\n") {
				return fmt.Errorf("%s: invalid pipeline %q", where, clip(d.Pipeline))
			}
			for _, cell := range own {
				sel := d.expand(cell)
				for mk, mv := range sel.Matrix {
					if exprRe.MatchString(mv) {
						return fmt.Errorf("%s: matrix %q: %s is not a matrix value of job %q", where, mk, mv, k)
					}
				}
			}
			continue
		}
		if !slices.Contains(j.Needs, d.Job) {
			return fmt.Errorf("%s: job %q is not in needs: artifacts can only come from jobs this one needs", where, d.Job)
		}
		src := p.Jobs[d.Job].cells()
		for mk := range d.Matrix {
			if !slices.ContainsFunc(src, func(c map[string]string) bool { _, ok := c[mk]; return ok }) {
				return fmt.Errorf("%s: job %q has no matrix key %q", where, d.Job, mk)
			}
		}
		for _, cell := range own {
			sel := d.expand(cell)
			for mk, mv := range sel.Matrix {
				if exprRe.MatchString(mv) {
					return fmt.Errorf("%s: matrix %q: %s is not a matrix value of job %q", where, mk, mv, k)
				}
			}
			if !slices.ContainsFunc(src, func(c map[string]string) bool { return sel.Selects(d.Job, c) }) {
				return fmt.Errorf("%s: no matrix cell of job %q matches %s", where, d.Job, cellLabel(sel.Matrix))
			}
		}
	}
	return nil
}

// expand replaces ${{ matrix.x }} in the selection with this job's cell.
func (d Download) expand(cell map[string]string) Download {
	if len(d.Matrix) > 0 {
		m := make(map[string]string, len(d.Matrix))
		for k, v := range d.Matrix {
			m[k] = interpolate(v, cell)
		}
		d.Matrix = m
	}
	if len(d.Path) > 0 {
		d.Path = interpolate(d.Path, cell)
	}
	if len(d.Ref) > 0 {
		d.Ref = interpolate(d.Ref, cell)
	}
	if len(d.Artifacts) > 0 {
		a := make(StringList, len(d.Artifacts))
		for i, name := range d.Artifacts {
			a[i] = interpolate(name, cell)
		}
		d.Artifacts = a
	}
	return d
}

type Step struct {
	If      string `yaml:"if" json:"if,omitempty"`
	Timeout string `yaml:"timeout" json:"timeout,omitempty"`
	Name    string `yaml:"name"`
	Run     string `yaml:"run"`
}

// StringList accepts either a scalar or a sequence in YAML.
type StringList []string

func (s *StringList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*s = []string{n.Value}
		return nil
	}
	var l []string
	if err := n.Decode(&l); err != nil {
		return err
	}
	*s = l
	return nil
}

// Step also accepts a bare string ("- go test ./...").
func (s *Step) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		s.Run = n.Value
		return nil
	}
	type raw Step
	return n.Decode((*raw)(s))
}

// JobSpec is a fully resolved job (one matrix cell) as handed to a runner.
type JobSpec struct {
	Condition           string            `json:"condition,omitempty"`
	FailFast            bool              `json:"fail_fast,omitempty"`
	AllowFailure        bool              `json:"allow_failure,omitempty"`
	Interruptible       bool              `json:"interruptible,omitempty"`
	ResourceGroup       string            `json:"resource_group,omitempty"`
	Stage               string            `json:"stage,omitempty"`
	Paths               []string          `json:"paths,omitempty"`
	SkipByPaths         bool              `json:"skip_by_paths,omitempty"`
	ParallelIndex       int               `json:"parallel_index,omitempty"`
	ParallelTotal       int               `json:"parallel_total,omitempty"`
	Pipeline            string            `json:"pipeline"`
	Key                 string            `json:"key"`
	Name                string            `json:"name"`
	Image               string            `json:"image"`
	Steps               []Step            `json:"steps"`
	Env                 map[string]string `json:"env"`
	Secrets             []string          `json:"secrets"`
	Artifacts           []string          `json:"artifacts"`
	ArtifactSpecs       []ArtifactSpec    `json:"artifact_specs,omitempty"`
	Downloads           []Download        `json:"downloads,omitempty"`
	Reports             *Reports          `json:"reports,omitempty"`
	KeepArtifactDays    int               `json:"keep_artifact_days,omitempty"`
	Packages            []PackagePublish  `json:"packages,omitempty"`
	Release             bool              `json:"release,omitempty"`
	Services            []Service         `json:"services,omitempty"` // sorted by name
	Cache               *Cache            `json:"cache,omitempty"`
	Caches              []Cache           `json:"caches,omitempty"`
	Timeout             time.Duration     `json:"timeout"`
	Labels              []string          `json:"labels"`
	Needs               []string          `json:"needs"`
	Matrix              map[string]string `json:"matrix,omitempty"`
	When                string            `json:"when,omitempty"`
	Delay               time.Duration     `json:"delay,omitempty"`
	Retry               *Retry            `json:"retry,omitempty"`
	Environment         string            `json:"environment,omitempty"`
	EnvironmentURL      string            `json:"environment_url,omitempty"`
	EnvironmentAction   string            `json:"environment_action,omitempty"`
	EnvironmentOnStop   string            `json:"environment_on_stop,omitempty"`
	EnvironmentAutoStop time.Duration     `json:"environment_auto_stop,omitempty"`
	Deployment          bool              `json:"deployment,omitempty"`
	Always              bool              `json:"always,omitempty"`
	Trigger             *JobTrigger       `json:"trigger,omitempty"`
	// Fork: the job runs code from a fork's pull request — no secrets, and
	// its job token may not push packages.
	Fork bool `json:"fork,omitempty"`
}

func Parse(data []byte) (*Pipeline, error) {
	p, err := decodePipeline(data)
	if err != nil {
		return nil, err
	}
	if len(p.Include) > 0 {
		return nil, fmt.Errorf("includes require a repository and commit")
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	return p, nil
}
func decodePipeline(data []byte) (*Pipeline, error) {
	var p Pipeline
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	if err := root.Decode(&p); err != nil {
		return nil, err
	}
	// Recover declaration order of jobs and track whether `needs:` was
	// explicitly specified (even as `needs: []` to bypass stage barriers).
	if len(root.Content) > 0 {
		m := root.Content[0]
		if jm := child(m, "jobs"); jm != nil {
			jm = target(jm)
			for k := 0; k+1 < len(jm.Content); k += 2 {
				key := target(jm.Content[k]).Value
				if j := p.Jobs[key]; j != nil {
					p.order = append(p.order, key)
					if child(jm.Content[k+1], "needs") != nil {
						j.needsSet = true
					}
				}
			}
		}
		if tm := child(m, "templates"); tm != nil {
			tm = target(tm)
			for k := 0; k+1 < len(tm.Content); k += 2 {
				key := target(tm.Content[k]).Value
				if j := p.Templates[key]; j != nil && child(tm.Content[k+1], "needs") != nil {
					j.needsSet = true
				}
			}
		}
	}
	for k, j := range p.Jobs {
		if j == nil {
			return nil, fmt.Errorf("job %q is empty", k)
		}
	}
	if err := p.lintFile(&root); err != nil {
		return nil, err
	}
	if len(root.Content) > 0 {
		p.envNode = child(root.Content[0], "env")
	}
	return &p, nil
}

func (p *Pipeline) validate() error {
	if p.Version != 0 && p.Version != 1 {
		return fmt.Errorf("unsupported pipeline version %d (supported: 1)", p.Version)
	}
	if p.Timeout != "" {
		d, err := time.ParseDuration(p.Timeout)
		if err != nil || d < time.Second || d > MaxPipelineTimeout {
			return fmt.Errorf("pipeline timeout must be between 1s and %s", MaxPipelineTimeout)
		}
	}
	if len(p.Inputs) > MaxPipelineInputs {
		return fmt.Errorf("pipeline declares too many inputs (%d, max %d)", len(p.Inputs), MaxPipelineInputs)
	}
	seenInputEnv := map[string]bool{}
	for name, spec := range p.Inputs {
		if err := spec.Validate(name); err != nil {
			return err
		}
		ek := inputEnvKey(name)
		if seenInputEnv[ek] {
			return fmt.Errorf("duplicate input %q", clip(name))
		}
		seenInputEnv[ek] = true
	}
	if err := p.resolveTemplatesAndStages(); err != nil {
		return err
	}
	if c := p.Concurrency; c != nil && (strings.TrimSpace(c.Group) == "" || len(c.Group) > 128 || strings.ContainsAny(c.Group, "\x00\n\r")) {
		return fmt.Errorf("concurrency group must be 1 to 128 bytes on one line")
	}
	if len(p.Jobs) == 0 {
		return fmt.Errorf("pipeline has no jobs")
	}
	if err := p.lintEnv(); err != nil {
		return err
	}
	for k, v := range p.Env {
		if err := ValidEnvName(k); err != nil {
			return fmt.Errorf("pipeline env: %w", err)
		}
		if strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("pipeline env %q: value contains NUL byte", k)
		}
	}
	if p.On != nil {
		for i := range p.On.Schedule {
			if err := p.On.Schedule[i].compile(); err != nil {
				return err
			}
		}
	}
	totalJobs := 0
	for k, j := range p.Jobs {
		if j == nil {
			return fmt.Errorf("job %q is empty", k)
		}
		if j.Trigger != nil {
			switch {
			case j.Image != "":
				return fmt.Errorf("job %q: trigger cannot be combined with image", k)
			case len(j.Steps) > 0:
				return fmt.Errorf("job %q: trigger cannot be combined with steps", k)
			case len(j.Services) > 0:
				return fmt.Errorf("job %q: trigger cannot be combined with services", k)
			case len(j.Cache) > 0:
				return fmt.Errorf("job %q: trigger cannot be combined with cache", k)
			case !j.Artifacts.Empty():
				return fmt.Errorf("job %q: trigger cannot be combined with artifacts", k)
			case j.Reports != nil:
				return fmt.Errorf("job %q: trigger cannot be combined with reports", k)
			case len(j.Download) > 0:
				return fmt.Errorf("job %q: trigger cannot be combined with download", k)
			case len(j.Packages) > 0:
				return fmt.Errorf("job %q: trigger cannot be combined with packages", k)
			case j.Release:
				return fmt.Errorf("job %q: trigger cannot be combined with release", k)
			case len(j.Secrets) > 0:
				return fmt.Errorf("job %q: trigger cannot be combined with secrets", k)
			case len(j.RunsOn) > 0:
				return fmt.Errorf("job %q: trigger cannot be combined with runs-on", k)
			case j.Environment != nil || j.Deployment:
				return fmt.Errorf("job %q: trigger cannot be combined with environment or deployment", k)
			case j.KeepArtifactDays > 0:
				return fmt.Errorf("job %q: trigger cannot be combined with keep_artifact_days", k)
			case j.Timeout != "":
				return fmt.Errorf("job %q: trigger cannot be combined with timeout", k)
			}
		} else {
			if j.Image == "" {
				return fmt.Errorf("job %q: image is required", k)
			}
			if !ValidImage(j.Image) {
				return fmt.Errorf("job %q: invalid image %q", k, j.Image)
			}
			if len(j.Steps) == 0 {
				return fmt.Errorf("job %q: at least one step is required", k)
			}
		}
		if len(j.Steps) > MaxJobSteps {
			return fmt.Errorf("job %q: too many steps (%d, max %d)", k, len(j.Steps), MaxJobSteps)
		}
		if len(j.Packages) > MaxJobPackages {
			return fmt.Errorf("job %q: too many packages entries (%d, max %d)", k, len(j.Packages), MaxJobPackages)
		}
		for pi := range j.Packages {
			pk := &j.Packages[pi]
			if len(pk.Files) == 0 {
				return fmt.Errorf("job %q packages[%d]: files is required", k, pi)
			}
			for _, f := range pk.Files {
				if strings.TrimSpace(f) == "" || strings.IndexByte(f, 0) >= 0 {
					return fmt.Errorf("job %q packages[%d]: invalid file pattern %q", k, pi, f)
				}
			}
			if pk.Type != "" && !strings.Contains(pk.Type, "${{") {
				norm, err := NormalizePackageType(pk.Type)
				if err != nil {
					return fmt.Errorf("job %q packages[%d]: %w", k, pi, err)
				}
				pk.Type = norm
			}
			for _, field := range []string{pk.Type, pk.Dist, pk.Component, pk.Group, pk.Branch, pk.Repository, pk.Name, pk.Version} {
				if strings.IndexByte(field, 0) >= 0 {
					return fmt.Errorf("job %q packages[%d]: field contains NUL byte", k, pi)
				}
			}
		}
		if len(j.Services) > MaxJobServices {
			return fmt.Errorf("job %q: too many services (%d, max %d)", k, len(j.Services), MaxJobServices)
		}
		for name, svc := range j.Services {
			if err := svc.check(name); err != nil {
				return fmt.Errorf("job %q: %w", k, err)
			}
		}
		for ek, ev := range j.Env {
			if err := ValidEnvName(ek); err != nil {
				return fmt.Errorf("job %q env: %w", k, err)
			}
			if strings.IndexByte(ev, 0) >= 0 {
				return fmt.Errorf("job %q env %q: value contains NUL byte", k, ek)
			}
		}
		cells := 1
		for mk, mvs := range j.Matrix {
			if err := ValidEnvName("MATRIX_" + strings.ToUpper(strings.ReplaceAll(mk, "-", "_"))); err != nil {
				return fmt.Errorf("job %q matrix key %q: %w", k, mk, err)
			}
			if len(mvs) == 0 { // would leave out the job, and run the ones that need it
				return fmt.Errorf("job %q: matrix %q has no values", k, mk)
			}
			for _, mv := range mvs {
				if strings.IndexByte(mv, 0) >= 0 {
					return fmt.Errorf("job %q matrix %q: value contains NUL byte", k, mk)
				}
			}
			if len(mvs) > MaxMatrixCells || cells > MaxMatrixCells/len(mvs) {
				return fmt.Errorf("job %q: matrix expands beyond %d combinations", k, MaxMatrixCells)
			}
			cells *= len(mvs)
		}
		if err := j.checkControls(); err != nil {
			return fmt.Errorf("job %q: %w", k, err)
		}
		if j.Trigger != nil {
			for _, cell := range j.cells() {
				if err := j.Trigger.expand(cell).validate(); err != nil {
					return fmt.Errorf("job %q: %w", k, err)
				}
			}
		}
		switch j.When {
		case "", "manual", "delayed", "always", "on_failure", "on_success", "never":
		default:
			return fmt.Errorf("job %q: when must be manual, delayed, always, on_failure, on_success, or never", k)
		}
		if j.When == "delayed" && j.Delay == "" {
			return fmt.Errorf("job %q: when: delayed requires delay", k)
		}
		if j.Delay != "" {
			delay, err := time.ParseDuration(j.Delay)
			if err != nil || delay < time.Second || delay > MaxJobDelay {
				return fmt.Errorf("job %q: delay must be between 1s and %s", k, MaxJobDelay)
			}
			if j.When != "" && j.When != "delayed" {
				return fmt.Errorf("job %q: choose either when: %s or delay", k, j.When)
			}
		}
		if j.ResourceGroup != "" {
			if err := store.ValidName(j.ResourceGroup); err != nil {
				return fmt.Errorf("job %q resource_group %q: %w", k, j.ResourceGroup, err)
			}
		}
		for _, pat := range j.Paths {
			if strings.TrimSpace(pat) == "" || strings.IndexByte(pat, 0) >= 0 {
				return fmt.Errorf("job %q: invalid path pattern %q", k, clip(pat))
			}
		}
		if j.Environment != nil {
			if strings.TrimSpace(j.Environment.Name) == "" {
				return fmt.Errorf("job %q: environment name is required", k)
			}
			if strings.IndexByte(j.Environment.Name, 0) >= 0 || strings.IndexByte(j.Environment.URL, 0) >= 0 {
				return fmt.Errorf("job %q: environment contains NUL byte", k)
			}
			switch j.Environment.Action {
			case "", "start", "stop", "prepare", "verify":
			default:
				return fmt.Errorf("job %q: environment.action must be start, stop, prepare, or verify", k)
			}
			if j.Environment.OnStop != "" {
				stopJob, ok := p.Jobs[j.Environment.OnStop]
				if !ok {
					return fmt.Errorf("job %q: environment.on_stop references unknown job %q", k, j.Environment.OnStop)
				}
				if stopJob.Environment == nil || stopJob.Environment.Action != "stop" {
					return fmt.Errorf("job %q: environment.on_stop job %q must declare environment.action: stop", k, j.Environment.OnStop)
				}
			}
			if j.Environment.AutoStopIn != "" {
				d, err := time.ParseDuration(j.Environment.AutoStopIn)
				if err != nil || d < time.Minute || d > MaxEnvironmentAutoStop {
					return fmt.Errorf("job %q: environment.auto_stop_in must be between 1m and %s", k, MaxEnvironmentAutoStop)
				}
			}
			for _, cell := range j.cells() {
				en := replaceEnvPlaceholdersForCheck(interpolate(j.Environment.Name, cell))
				if err := ValidEnvironmentName(en); err != nil {
					return fmt.Errorf("job %q environment %q: %w", k, en, err)
				}
				eu := interpolate(j.Environment.URL, cell)
				if err := ValidEnvironmentURL(eu); err != nil {
					return fmt.Errorf("job %q: %w", k, err)
				}
			}
		}
		if j.Retry != nil {
			if err := j.Retry.check(); err != nil {
				return fmt.Errorf("job %q: %w", k, err)
			}
			if j.Retry.Max > 0 && (j.When == "manual" || j.Deployment || j.Environment != nil || len(j.Packages) > 0 || j.Release) {
				return fmt.Errorf("job %q: manual jobs, deployments and publishing packages or releases cannot be automatically retried", k)
			}
		}
		if err := j.Artifacts.Validate(); err != nil {
			return fmt.Errorf("job %q: %w", k, err)
		}
		if len(j.Cache) > MaxJobCaches {
			return fmt.Errorf("job %q: too many cache entries (%d, max %d)", k, len(j.Cache), MaxJobCaches)
		}
		for _, c := range j.Cache {
			if err := c.Validate(); err != nil {
				return fmt.Errorf("job %q: %w", k, err)
			}
		}
		if err := j.Reports.Validate(); err != nil {
			return fmt.Errorf("job %q: %w", k, err)
		}
		if len(j.Cache) > 0 || j.Reports != nil || len(j.Artifacts.Specs) > 0 {
			for _, cell := range j.cells() {
				if len(j.Cache) > 0 {
					first, multi := j.caches(cell)
					if len(multi) > 0 {
						for i := range multi {
							if err := multi[i].Validate(); err != nil {
								return fmt.Errorf("job %q: %w", k, err)
							}
						}
					} else if first != nil {
						if err := first.Validate(); err != nil {
							return fmt.Errorf("job %q: %w", k, err)
						}
					}
				}
				if j.Reports != nil {
					if err := j.Reports.Expand(cell).Validate(); err != nil {
						return fmt.Errorf("job %q: %w", k, err)
					}
				}
				if len(j.Artifacts.Specs) > 0 {
					for i, as := range j.Artifacts.ExpandSpecs(cell) {
						if err := as.Validate(); err != nil {
							return fmt.Errorf("job %q artifacts[%d]: %w", k, i, err)
						}
					}
				}
			}
		}
		for _, n := range j.Needs {
			if _, ok := p.Jobs[n]; !ok {
				return fmt.Errorf("job %q needs unknown job %q", k, n)
			}
		}
		if err := p.checkDownloads(k, j); err != nil {
			return fmt.Errorf("job %q: %w", k, err)
		}
		totalJobs += len(j.cells()) * max(1, j.Parallel)
		if totalJobs > MaxPipelineJobs {
			return fmt.Errorf("pipeline expands to more than %d jobs", MaxPipelineJobs)
		}
		for i, name := range j.Secrets {
			n, err := NormalizeSecretName(name)
			if err != nil {
				return fmt.Errorf("job %q: %v", k, err)
			}
			j.Secrets[i] = n
		}
		if j.KeepArtifactDays < 0 {
			return fmt.Errorf("job %q: keep_artifact_days can't be negative", k)
		}
		if j.Timeout != "" {
			d, err := time.ParseDuration(j.Timeout)
			if err != nil {
				return fmt.Errorf("job %q: bad timeout: %v", k, err)
			}
			if d <= 0 || d > MaxJobTimeout {
				return fmt.Errorf("job %q: timeout must be between 1s and %s", k, MaxJobTimeout)
			}
		}
	}
	// cycle detection
	state := map[string]int{}
	var visit func(string) error
	visit = func(k string) error {
		switch state[k] {
		case 1:
			return fmt.Errorf("dependency cycle involving job %q", k)
		case 2:
			return nil
		}
		state[k] = 1
		for _, n := range p.Jobs[k].Needs {
			if err := visit(n); err != nil {
				return err
			}
		}
		state[k] = 2
		return nil
	}
	for k := range p.Jobs {
		if err := visit(k); err != nil {
			return err
		}
	}
	return nil
}

func (p *Pipeline) JobOrder() []string {
	if len(p.order) == len(p.Jobs) {
		return p.order
	}
	keys := make([]string, 0, len(p.Jobs))
	for k := range p.Jobs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Event describes what happened in the repository.
type Event struct {
	Kind         string // push | tag | pull_request | manual | schedule
	Ref          string // full ref name
	BaseBranch   string // pull_request: the target branch (filters match this)
	ChangedFiles []string
}

// Matches reports whether the pipeline should run for ev.
// Without an `on:` section, pipelines run on every push, PR and manual trigger.
func (p *Pipeline) Matches(ev Event) bool {
	if ev.Kind == "schedule" { // only pipelines that ask for it
		return p.On != nil && len(p.On.Schedule) > 0
	}
	if p.On == nil {
		return true
	}
	switch ev.Kind {
	case "child":
		return true
	case "pipeline":
		return p.On.Manual || (p.On.Push != nil && p.On.Push.match(ev))
	case "manual":
		return p.On.Manual
	case "push", "tag":
		return p.On.Push != nil && p.On.Push.match(ev)
	case "pull_request":
		if p.On.PullRequest == nil {
			return false
		}
		// branch filters on pull_request refer to the base branch
		pe := ev
		pe.Ref = "refs/heads/" + ev.BaseBranch
		return p.On.PullRequest.match(pe)
	}
	return false
}

func (f *RefFilter) match(ev Event) bool {
	if ev.Kind == "tag" || strings.HasPrefix(ev.Ref, "refs/tags/") {
		if len(f.Tags) == 0 {
			return false
		}
		if !globAny(f.Tags, strings.TrimPrefix(ev.Ref, "refs/tags/")) {
			return false
		}
	} else {
		// No branch filter means all branches; tags-only filters skip branches.
		if len(f.Branches) == 0 && len(f.Tags) > 0 {
			return false
		}
		if len(f.Branches) > 0 && !globAny(f.Branches, strings.TrimPrefix(ev.Ref, "refs/heads/")) {
			return false
		}
	}
	if len(f.Paths) > 0 && ev.ChangedFiles != nil {
		hit := false
		for _, cf := range ev.ChangedFiles {
			if globAny(f.Paths, cf) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// anyPathMatches reports whether any changed file matches any glob pattern.
func anyPathMatches(patterns, files []string) bool {
	for _, cf := range files {
		if globAny(patterns, cf) {
			return true
		}
	}
	return false
}

// globAny matches name against patterns; "**" matches across slashes.
func globAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if globMatch(p, name) {
			return true
		}
	}
	return false
}

// GlobMatch matches name against pattern, supporting "**" across path
// separators alongside standard path.Match syntax (*, ?, [...], \).
func GlobMatch(pattern, name string) bool { return globMatch(pattern, name) }

// globMatch matches name against pattern, supporting "**" across path
// separators alongside standard path.Match syntax (*, ?, [...], \).
func globMatch(pattern, name string) bool {
	if len(pattern) > 512 || len(name) > 4096 {
		return false
	}
	if !strings.Contains(pattern, "**") {
		ok, _ := path.Match(pattern, name)
		return ok
	}
	cols := len(name) + 1
	if (len(pattern)+1)*cols > 262144 {
		return MatchGlob(pattern, name)
	}
	memo := make([]uint8, (len(pattern)+1)*cols) // 0=unknown, 1=false, 2=true
	var match func(pi, ni int) bool
	match = func(pi, ni int) bool {
		idx := pi*cols + ni
		if v := memo[idx]; v != 0 {
			return v == 2
		}
		var ok bool
		switch {
		case pi == len(pattern):
			ok = ni == len(name)
		case strings.HasPrefix(pattern[pi:], "**/"):
			// Match zero directory segments, or advance past one directory segment.
			if match(pi+3, ni) {
				ok = true
			} else if slash := strings.IndexByte(name[ni:], '/'); slash >= 0 {
				ok = match(pi, ni+slash+1)
			}
		case strings.HasPrefix(pattern[pi:], "**"):
			ok = match(pi+2, ni) || (ni < len(name) && match(pi, ni+1))
		case pattern[pi] == '*':
			ok = match(pi+1, ni) || (ni < len(name) && name[ni] != '/' && match(pi, ni+1))
		case pattern[pi] == '?':
			if ni < len(name) && name[ni] != '/' {
				_, sz := utf8.DecodeRuneInString(name[ni:])
				ok = match(pi+1, ni+sz)
			}
		case pattern[pi] == '[':
			end := globClassEnd(pattern, pi)
			if end < 0 {
				ok = false
			} else if ni < len(name) && name[ni] != '/' {
				_, sz := utf8.DecodeRuneInString(name[ni:])
				if m, err := path.Match(pattern[pi:end+1], name[ni:ni+sz]); err == nil && m {
					ok = match(end+1, ni+sz)
				}
			}
		case pattern[pi] == '\\' && pi+1 < len(pattern):
			ok = ni < len(name) && name[ni] == pattern[pi+1] && match(pi+2, ni+1)
		default:
			ok = ni < len(name) && name[ni] == pattern[pi] && match(pi+1, ni+1)
		}
		if ok {
			memo[idx] = 2
		} else {
			memo[idx] = 1
		}
		return ok
	}
	return match(0, 0)
}

func globClassEnd(pattern string, start int) int {
	i := start + 1
	if i < len(pattern) && (pattern[i] == '^' || pattern[i] == '!') {
		i++
	}
	if i < len(pattern) && pattern[i] == ']' {
		i++
	}
	for i < len(pattern) {
		if pattern[i] == '\\' && i+1 < len(pattern) {
			i += 2
			continue
		}
		if pattern[i] == ']' {
			return i
		}
		i++
	}
	return -1
}

var exprRe = regexp.MustCompile(`\$\{\{\s*([a-zA-Z_]+)\.([a-zA-Z0-9_\-]+)\s*\}\}`)

func interpolate(s string, matrix map[string]string) string {
	return exprRe.ReplaceAllStringFunc(s, func(m string) string {
		g := exprRe.FindStringSubmatch(m)
		if g[1] == "matrix" {
			if v, ok := matrix[g[2]]; ok {
				return v
			}
		}
		return m
	})
}

// Expand resolves matrices and parallel shards into concrete job specs, in declaration order.
func (p *Pipeline) Expand(pipelineName string) []JobSpec {
	var out []JobSpec
	for _, key := range p.JobOrder() {
		j := p.Jobs[key]
		shards := max(1, j.Parallel)
		for _, cell := range j.cells() {
			for shard := 1; shard <= shards; shard++ {
				name := j.Name
				if name == "" {
					name = key
				}
				name = interpolate(name, cell)
				if len(cell) > 0 && !strings.Contains(j.Name, "${{") {
					name += " (" + cellLabel(cell) + ")"
				}
				if shards > 1 {
					name += fmt.Sprintf(" [%d/%d]", shard, shards)
				}
				env := map[string]string{}
				for k, v := range p.Env {
					env[k] = interpolate(v, cell)
				}
				for k, v := range j.Env {
					env[k] = interpolate(v, cell)
				}
				for k, v := range cell {
					env["MATRIX_"+strings.ToUpper(strings.ReplaceAll(k, "-", "_"))] = v
				}
				if shards > 1 {
					env["CI_NODE_INDEX"] = fmt.Sprintf("%d", shard)
					env["CI_NODE_TOTAL"] = fmt.Sprintf("%d", shards)
					env["FRG_NODE_INDEX"] = fmt.Sprintf("%d", shard)
					env["FRG_NODE_TOTAL"] = fmt.Sprintf("%d", shards)
				}
				steps := make([]Step, len(j.Steps))
				for i, s := range j.Steps {
					steps[i] = Step{If: s.If, Timeout: s.Timeout, Name: interpolate(s.Name, cell), Run: interpolate(s.Run, cell)}
					if steps[i].Name == "" {
						first, _, _ := strings.Cut(strings.TrimSpace(steps[i].Run), "\n")
						steps[i].Name = first
					}
				}
				labels := make([]string, len(j.RunsOn))
				for i, l := range j.RunsOn {
					labels[i] = interpolate(l, cell)
				}
				var pkgs []PackagePublish
				if len(j.Packages) > 0 {
					pkgs = make([]PackagePublish, len(j.Packages))
					for i, pk := range j.Packages {
						files := make(StringList, len(pk.Files))
						for fi, f := range pk.Files {
							files[fi] = interpolate(f, cell)
						}
						typ := interpolate(pk.Type, cell)
						if norm, err := NormalizePackageType(typ); err == nil {
							typ = norm
						}
						pkgs[i] = PackagePublish{
							Type:       typ,
							Files:      files,
							Dist:       interpolate(pk.Dist, cell),
							Component:  interpolate(pk.Component, cell),
							Group:      interpolate(pk.Group, cell),
							Branch:     interpolate(pk.Branch, cell),
							Repository: interpolate(pk.Repository, cell),
							Name:       interpolate(pk.Name, cell),
							Version:    interpolate(pk.Version, cell),
							Replace:    pk.Replace,
						}
					}
				}
				var services []Service
				for _, name := range slices.Sorted(maps.Keys(j.Services)) {
					svc := j.Services[name]
					senv := make(map[string]string, len(svc.Env))
					for k, v := range svc.Env {
						senv[k] = interpolate(v, cell)
					}
					var aliases StringList
					if len(svc.Aliases) > 0 {
						aliases = make(StringList, len(svc.Aliases))
						for ai, a := range svc.Aliases {
							aliases[ai] = interpolate(a, cell)
						}
					}
					var entrypoint StringList
					if len(svc.Entrypoint) > 0 {
						entrypoint = make(StringList, len(svc.Entrypoint))
						for ei, e := range svc.Entrypoint {
							entrypoint[ei] = interpolate(e, cell)
						}
					}
					var command StringList
					if len(svc.Command) > 0 {
						command = make(StringList, len(svc.Command))
						for ci, c := range svc.Command {
							command[ci] = interpolate(c, cell)
						}
					}
					var hc *ServiceHealthCheck
					if svc.HealthCheck != nil {
						hc = &ServiceHealthCheck{
							Cmd:      interpolate(svc.HealthCheck.Cmd, cell),
							TCP:      svc.HealthCheck.TCP,
							HTTP:     interpolate(svc.HealthCheck.HTTP, cell),
							Interval: svc.HealthCheck.Interval,
							Timeout:  svc.HealthCheck.Timeout,
						}
					}
					services = append(services, Service{
						Name:         name,
						Image:        interpolate(svc.Image, cell),
						Aliases:      aliases,
						Entrypoint:   entrypoint,
						Command:      command,
						Env:          senv,
						Ready:        interpolate(svc.Ready, cell),
						ReadyTimeout: svc.ReadyTimeout,
						HealthCheck:  hc,
						Memory:       interpolate(svc.Memory, cell),
						CPUs:         interpolate(svc.CPUs, cell),
						Logs:         svc.Logs,
					})
				}
				var downloads []Download
				for _, d := range j.Download {
					downloads = append(downloads, d.expand(cell))
				}
				delay, _ := time.ParseDuration(j.Delay)
				timeout := time.Hour
				if j.Trigger != nil {
					timeout = 0
				} else if j.Timeout != "" {
					timeout, _ = time.ParseDuration(j.Timeout)
				}
				envName, envURL, envAction, envOnStop := "", "", "", ""
				var envAutoStop time.Duration
				if j.Environment != nil {
					envName = interpolate(j.Environment.Name, cell)
					envURL = interpolate(j.Environment.URL, cell)
					envAction = j.Environment.Action
					envOnStop = j.Environment.OnStop
					if j.Environment.AutoStopIn != "" {
						envAutoStop, _ = time.ParseDuration(j.Environment.AutoStopIn)
					}
				}
				cond := j.If
				when := j.When
				switch when {
				case "always":
					when = ""
					if cond == "" {
						cond = "always"
					} else {
						cond = "always && (" + cond + ")"
					}
				case "on_failure":
					when = ""
					if cond == "" {
						cond = "failure"
					} else {
						cond = "failure && (" + cond + ")"
					}
				case "on_success":
					when = ""
					if cond == "" {
						cond = "success"
					} else {
						cond = "success && (" + cond + ")"
					}
				case "delayed":
					when = "" // delay duration controls delayed scheduling
				}
				interruptible := !(j.Deployment || envName != "")
				if j.Interruptible != nil {
					interruptible = *j.Interruptible
				}
				pIdx, pTot := 0, 0
				if shards > 1 {
					pIdx, pTot = shard, shards
				}
				firstCache, multiCaches := j.caches(cell)
				out = append(out, JobSpec{
					Pipeline: pipelineName, Key: key, Name: name, Stage: j.Stage, Image: interpolate(j.Image, cell),
					Steps: steps, Env: env, Secrets: j.Secrets, Artifacts: j.Artifacts.Legacy, ArtifactSpecs: j.Artifacts.ExpandSpecs(cell), Downloads: downloads, Reports: j.Reports.Expand(cell), KeepArtifactDays: j.KeepArtifactDays, Packages: pkgs, Release: j.Release, Services: services, Cache: firstCache, Caches: multiCaches, Timeout: timeout,
					Labels: labels, Needs: j.Needs, Matrix: cell, Paths: j.Paths, ParallelIndex: pIdx, ParallelTotal: pTot,
					Condition: cond, FailFast: j.FailFast, AllowFailure: j.AllowFailure, Interruptible: interruptible, ResourceGroup: j.ResourceGroup,
					Always: cond == "always" || j.When == "always",
					When:   when, Delay: delay, Retry: j.Retry, Environment: envName, EnvironmentURL: envURL, EnvironmentAction: envAction, EnvironmentOnStop: envOnStop, EnvironmentAutoStop: envAutoStop, Deployment: j.Deployment, Trigger: j.Trigger.expand(cell),
				})
			}
		}
	}
	return out
}

func cellLabel(cell map[string]string) string {
	keys := make([]string, 0, len(cell))
	for k := range cell {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + cell[k]
	}
	return strings.Join(parts, ", ")
}

// matrixCells computes the cartesian product; an empty matrix yields one empty cell.
func matrixCells(m map[string][]string) []map[string]string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	cells := []map[string]string{{}}
	for _, k := range keys {
		var next []map[string]string
		for _, c := range cells {
			for _, v := range m[k] {
				if len(next) >= MaxMatrixCells {
					break
				}
				n := make(map[string]string, len(c)+1)
				for kk, vv := range c {
					n[kk] = vv
				}
				n[k] = v
				next = append(next, n)
			}
		}
		cells = next
	}
	if len(m) == 0 {
		return []map[string]string{nil}
	}
	return cells
}

// RunnerProtocol 2 requires the attempt number on all job updates.
// MinRunnerProtocol is the oldest runner protocol version this server accepts.
const (
	MinRunnerProtocol = 2
	RunnerProtocol    = 2
)

// Features that a runner names in its claim. A job that needs one fails at
// once on a runner without it, instead of running without what it asked for.
const (
	FeatureServices = "services"
	FeatureCache    = "cache"
	FeatureDebug    = "debug"
	FeatureRelease  = "release"
)

// RunnerFeatures are the features of this version's runner.
var RunnerFeatures = []string{FeatureServices, RunnerFeatureDownload, FeatureCache, FeatureDebug, FeatureRelease}

// RunnerNeeds describes what a runner must offer for the job beyond its labels, for
// ci lint.
func (s *JobSpec) RunnerNeeds() string {
	if len(s.Services) == 0 {
		return ""
	}
	names := make([]string, len(s.Services))
	for i, svc := range s.Services {
		names[i] = svc.Name
	}
	return "services " + strings.Join(names, ", ") + " need a runner with the docker executor (docker or podman)"
}

// HasArtifacts reports whether this job declares legacy or structured artifacts.
func (s *JobSpec) HasArtifacts() bool {
	return len(s.Artifacts) > 0 || len(s.ArtifactSpecs) > 0
}

// AllCaches returns every configured Cache block on this job (supporting both
// single-cache Cache and multi-cache Caches fields).
func (s *JobSpec) AllCaches() []Cache {
	if len(s.Caches) > 0 {
		return s.Caches
	}
	if s.Cache != nil {
		return []Cache{*s.Cache}
	}
	return nil
}

// HasCaches reports whether this job declares one or more dependency caches.
func (s *JobSpec) HasCaches() bool {
	return s.Cache != nil || len(s.Caches) > 0
}

// RequiredFeatures lists the runner capabilities required to execute this job.
func (s *JobSpec) RequiredFeatures() []string {
	var out []string
	if len(s.Services) > 0 {
		out = append(out, FeatureServices)
	}
	if len(s.Downloads) > 0 {
		out = append(out, RunnerFeatureDownload)
	}
	if s.HasCaches() {
		out = append(out, FeatureCache)
	}
	if s.Release {
		out = append(out, FeatureRelease)
	}
	return out
}

// Missing lists the features that the job needs and a runner with have lacks.
func (s *JobSpec) Missing(have []string) []string {
	var out []string
	if len(s.Services) > 0 && !slices.Contains(have, FeatureServices) {
		out = append(out, FeatureServices)
	}
	if s.HasCaches() && !slices.Contains(have, FeatureCache) {
		out = append(out, FeatureCache)
	}
	if s.Release && !slices.Contains(have, FeatureRelease) {
		out = append(out, FeatureRelease)
	}
	return out
}

// ReleasePackage is a generic package version that a job published, for the
// release of its tag.
type ReleasePackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// JobPayload is what the server hands to a runner when it claims a job.
type JobPayload struct {
	Attempt    int               `json:"attempt"`
	JobID      int64             `json:"job_id"`
	RunID      int64             `json:"run_id"`
	RunNumber  int64             `json:"run_number"`
	Repo       string            `json:"repo"`
	CloneURL   string            `json:"clone_url"`
	CloneUser  string            `json:"clone_user"`
	CloneToken string            `json:"clone_token"`
	LFS        bool              `json:"lfs,omitempty"` // fetch Git LFS objects after checkout
	Ref        string            `json:"ref"`
	SHA        string            `json:"sha"`
	Spec       JobSpec           `json:"spec"`
	Secrets    map[string]string `json:"secrets"`
	Env        map[string]string `json:"env"`
	// Downloads are the artifacts that Spec.Downloads selects, in order.
	Downloads []ArtifactDownload `json:"downloads,omitempty"`
	Cache     *CacheScope        `json:"cache,omitempty"`
}

// ArtifactDownload is one artifact a runner fetches for a job before its
// steps: GET /api/v1/runner/jobs/{job}/artifacts/{ID}.
type ArtifactDownload struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Job         string `json:"job"` // name of the job that uploaded it
	Size        int64  `json:"size"`
	Archive     bool   `json:"archive,omitempty"`     // a .tar.gz or .tar.zst to unpack
	Compression string `json:"compression,omitempty"` // "" | "gzip" | "zstd"
	SHA256      string `json:"sha256,omitempty"`      // expected hex digest for verification
	Path        string `json:"path,omitempty"`        // directory in the workspace
}

// RunnerFeatureDownload is announced by runners that fetch
// JobPayload.Downloads; others can't take jobs that have some.
const RunnerFeatureDownload = "download"

// ValidImage rejects image references that a container CLI could parse as an
// option (leading "-") or that contain whitespace or control characters.
// `${{ matrix.x }}` placeholders are allowed; the runner re-checks the
// interpolated value.
func ValidImage(img string) bool {
	if img == "" || strings.HasPrefix(img, "-") || len(img) > 512 {
		return false
	}
	for _, c := range strings.ReplaceAll(strings.ReplaceAll(img, "${{ ", ""), " }}", "") {
		if c <= ' ' || c == 0x7f {
			return false
		}
	}
	return true
}
