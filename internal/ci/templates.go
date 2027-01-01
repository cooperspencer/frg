package ci

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// MaxStages bounds the number of declared pipeline stages.
const MaxStages = 64

// MaxExtendsDepth bounds recursive `extends:` inheritance chains.
const MaxExtendsDepth = 8

// JobDefaults holds pipeline-level default settings inherited by jobs unless
// overridden on the job itself.
type JobDefaults struct {
	Stage            string              `yaml:"stage"`
	Image            string              `yaml:"image"`
	RunsOn           StringList          `yaml:"runs-on"`
	Env              map[string]string   `yaml:"env"`
	Variables        map[string]string   `yaml:"variables"`
	Timeout          string              `yaml:"timeout"`
	Retry            *Retry              `yaml:"retry"`
	Interruptible    *bool               `yaml:"interruptible"`
	Artifacts        ArtifactConfig      `yaml:"artifacts"`
	KeepArtifactDays int                 `yaml:"keep_artifact_days"`
	AutoArtifacts    bool                `yaml:"auto_artifacts"`
	Cache            CacheList           `yaml:"cache"`
	Services         map[string]*Service `yaml:"services"`
}

func mergeEnvAndVars(where string, env, vars map[string]string) (map[string]string, error) {
	if len(vars) == 0 {
		return env, nil
	}
	out := make(map[string]string, len(env)+len(vars))
	maps.Copy(out, env)
	for k, v := range vars {
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("%s: variable %q is defined in both env and variables", where, k)
		}
		out[k] = v
	}
	return out, nil
}

// resolveTemplatesAndStages normalizes variables aliases, moves hidden `.job`
// entries into templates, resolves `extends:`, applies `defaults:`, and expands
// stage-based implicit dependencies for jobs that did not specify explicit `needs`.
func (p *Pipeline) resolveTemplatesAndStages() error {
	var err error
	if p.Env, err = mergeEnvAndVars("pipeline", p.Env, p.Variables); err != nil {
		return err
	}
	p.Variables = nil

	if p.Defaults != nil {
		if p.Defaults.Env, err = mergeEnvAndVars("defaults", p.Defaults.Env, p.Defaults.Variables); err != nil {
			return err
		}
		p.Defaults.Variables = nil
		for k, v := range p.Defaults.Env {
			if err := ValidEnvName(k); err != nil {
				return fmt.Errorf("defaults env: %w", err)
			}
			if strings.IndexByte(v, 0) >= 0 {
				return fmt.Errorf("defaults env %q: value contains NUL byte", k)
			}
		}
	}

	// Collect hidden `.name` jobs into p.Templates so authors can use either
	// top-level `templates:` or GitLab-style `.template:` entries in `jobs:`.
	for k, j := range p.Jobs {
		if strings.HasPrefix(k, ".") {
			if p.Templates == nil {
				p.Templates = map[string]*Job{}
			}
			if _, exists := p.Templates[k]; exists {
				return fmt.Errorf("duplicate template %q", clip(k))
			}
			p.Templates[k] = j
			delete(p.Jobs, k)
		}
	}
	if len(p.order) > 0 {
		p.order = slices.DeleteFunc(p.order, func(k string) bool { return strings.HasPrefix(k, ".") })
	}

	for name, tmpl := range p.Templates {
		if tmpl == nil {
			return fmt.Errorf("template %q is empty", clip(name))
		}
		if tmpl.Env, err = mergeEnvAndVars("template "+clip(name), tmpl.Env, tmpl.Variables); err != nil {
			return err
		}
		tmpl.Variables = nil
	}
	for name, j := range p.Jobs {
		if j == nil {
			return fmt.Errorf("job %q is empty", clip(name))
		}
		if j.Env, err = mergeEnvAndVars("job "+clip(name), j.Env, j.Variables); err != nil {
			return err
		}
		j.Variables = nil
	}

	// Resolve `extends:` inheritance on every runnable job.
	resolved := map[string]*Job{}
	var resolveTemplate func(name string, stack []string) (*Job, error)
	resolveTemplate = func(name string, stack []string) (*Job, error) {
		if r, ok := resolved[name]; ok {
			return r, nil
		}
		if len(stack) >= MaxExtendsDepth {
			return nil, fmt.Errorf("extends exceeds maximum depth %d at %q", MaxExtendsDepth, clip(name))
		}
		if slices.Contains(stack, name) {
			return nil, fmt.Errorf("extends cycle involving %q", clip(name))
		}
		tmpl, ok := p.Templates[name]
		if !ok {
			return nil, fmt.Errorf("extends unknown template %q", clip(name))
		}
		var base *Job
		nextStack := append(stack, name)
		for _, parent := range tmpl.Extends {
			parentJob, err := resolveTemplate(parent, nextStack)
			if err != nil {
				return nil, err
			}
			base = mergeJob(base, parentJob)
		}
		out := mergeJob(base, tmpl)
		resolved[name] = out
		return out, nil
	}

	for _, key := range p.JobOrder() {
		j := p.Jobs[key]
		if len(j.Extends) > 0 {
			var base *Job
			for _, parent := range j.Extends {
				parentJob, err := resolveTemplate(parent, []string{key})
				if err != nil {
					return fmt.Errorf("job %q: %w", key, err)
				}
				base = mergeJob(base, parentJob)
			}
			merged := mergeJob(base, j)
			merged.Extends = nil
			p.Jobs[key] = merged
			j = merged
		}
		if p.Defaults != nil {
			applyDefaults(j, p.Defaults)
		}
	}

	// Validate stages and wire stage-based implicit dependencies for jobs that
	// specify a stage without explicit `needs:`.
	if len(p.Stages) > MaxStages {
		return fmt.Errorf("pipeline declares too many stages (%d, max %d)", len(p.Stages), MaxStages)
	}
	stageIndex := make(map[string]int, len(p.Stages))
	for i, st := range p.Stages {
		st = strings.TrimSpace(st)
		if st == "" || len(st) > 64 || strings.ContainsAny(st, "\x00\n\r") {
			return fmt.Errorf("invalid stage name %q", clip(st))
		}
		if _, dup := stageIndex[st]; dup {
			return fmt.Errorf("duplicate stage %q", clip(st))
		}
		stageIndex[st] = i
		p.Stages[i] = st
	}

	stageJobs := make([][]string, len(p.Stages))
	for _, key := range p.JobOrder() {
		j := p.Jobs[key]
		if j.Stage == "" {
			continue
		}
		if len(p.Stages) == 0 {
			return fmt.Errorf("job %q sets stage %q, but pipeline declares no stages", key, clip(j.Stage))
		}
		idx, ok := stageIndex[j.Stage]
		if !ok {
			return fmt.Errorf("job %q references unknown stage %q (declared stages: %s)", key, clip(j.Stage), strings.Join(p.Stages, ", "))
		}
		stageJobs[idx] = append(stageJobs[idx], key)
	}

	// For each job in stage i > 0 that did NOT set explicit `needs:` (including
	// `needs: []`), depend on all jobs in the nearest preceding non-empty stage.
	for _, key := range p.JobOrder() {
		j := p.Jobs[key]
		if j.Stage == "" || j.needsSet {
			continue
		}
		idx := stageIndex[j.Stage]
		for prev := idx - 1; prev >= 0; prev-- {
			if len(stageJobs[prev]) > 0 {
				j.Needs = slices.Clone(stageJobs[prev])
				break
			}
		}
	}
	return nil
}

// mergeJob returns a new Job combining base with override (override wins).
func mergeJob(base, over *Job) *Job {
	if base == nil {
		cp := cloneJob(over)
		return cp
	}
	out := cloneJob(base)
	if over == nil {
		return out
	}
	if over.Name != "" {
		out.Name = over.Name
	}
	if over.Stage != "" {
		out.Stage = over.Stage
	}
	if over.Image != "" {
		out.Image = over.Image
	}
	if over.needsSet {
		out.Needs = slices.Clone(over.Needs)
		out.needDownloads = slices.Clone(over.needDownloads)
		out.needsSet = true
	}
	if len(over.RunsOn) > 0 {
		out.RunsOn = slices.Clone(over.RunsOn)
	}
	if len(over.Env) > 0 {
		if out.Env == nil {
			out.Env = map[string]string{}
		}
		maps.Copy(out.Env, over.Env)
	}
	if len(over.Secrets) > 0 {
		out.Secrets = slices.Clone(over.Secrets)
	}
	if len(over.Matrix) > 0 {
		out.Matrix = make(map[string][]string, len(over.Matrix))
		for k, vs := range over.Matrix {
			out.Matrix[k] = slices.Clone(vs)
		}
	}
	if len(over.Include) > 0 {
		out.Include = cloneMapSlice(over.Include)
	}
	if len(over.Exclude) > 0 {
		out.Exclude = cloneMapSlice(over.Exclude)
	}
	if over.Parallel > 0 {
		out.Parallel = over.Parallel
	}
	if over.FailFast {
		out.FailFast = true
	}
	if over.AllowFailure {
		out.AllowFailure = true
	}
	if len(over.Steps) > 0 {
		out.Steps = slices.Clone(over.Steps)
	}
	if !over.Artifacts.Empty() {
		out.Artifacts = over.Artifacts.Clone()
	}
	if over.AutoArtifacts {
		out.AutoArtifacts = true
	}
	if len(over.Download) > 0 {
		out.Download = slices.Clone(over.Download)
	}
	if over.Reports != nil {
		r := *over.Reports
		out.Reports = &r
	}
	if over.KeepArtifactDays != 0 {
		out.KeepArtifactDays = over.KeepArtifactDays
	}
	if len(over.Packages) > 0 {
		out.Packages = slices.Clone(over.Packages)
	}
	if over.Release {
		out.Release = true
	}
	if len(over.Services) > 0 {
		if out.Services == nil {
			out.Services = map[string]*Service{}
		}
		for k, s := range over.Services {
			if s != nil {
				out.Services[k] = cloneService(s)
			}
		}
	}
	if len(over.Cache) > 0 {
		out.Cache = over.Cache.Clone()
	}
	if over.Timeout != "" {
		out.Timeout = over.Timeout
	}
	if over.When != "" {
		out.When = over.When
	}
	if over.Delay != "" {
		out.Delay = over.Delay
	}
	if over.Retry != nil {
		r := *over.Retry
		r.When = slices.Clone(r.When)
		out.Retry = &r
	}
	if over.Environment != nil {
		e := *over.Environment
		out.Environment = &e
	}
	if over.Deployment {
		out.Deployment = true
	}
	if over.If != "" {
		out.If = over.If
	}
	if len(over.Paths) > 0 {
		out.Paths = slices.Clone(over.Paths)
	}
	if over.Interruptible != nil {
		v := *over.Interruptible
		out.Interruptible = &v
	}
	if over.ResourceGroup != "" {
		out.ResourceGroup = over.ResourceGroup
	}
	if over.Trigger != nil {
		t := *over.Trigger
		t.Inputs = maps.Clone(t.Inputs)
		out.Trigger = &t
	}
	return out
}

func cloneJob(j *Job) *Job {
	if j == nil {
		return &Job{}
	}
	cp := *j
	cp.Needs = slices.Clone(j.Needs)
	cp.needDownloads = slices.Clone(j.needDownloads)
	cp.RunsOn = slices.Clone(j.RunsOn)
	cp.Extends = slices.Clone(j.Extends)
	cp.Env = maps.Clone(j.Env)
	cp.Variables = maps.Clone(j.Variables)
	cp.Secrets = slices.Clone(j.Secrets)
	if len(j.Matrix) > 0 {
		cp.Matrix = make(map[string][]string, len(j.Matrix))
		for k, vs := range j.Matrix {
			cp.Matrix[k] = slices.Clone(vs)
		}
	}
	cp.Include = cloneMapSlice(j.Include)
	cp.Exclude = cloneMapSlice(j.Exclude)
	cp.Steps = slices.Clone(j.Steps)
	cp.Artifacts = j.Artifacts.Clone()
	cp.Download = slices.Clone(j.Download)
	if j.Reports != nil {
		r := *j.Reports
		cp.Reports = &r
	}
	cp.Packages = slices.Clone(j.Packages)
	if len(j.Services) > 0 {
		cp.Services = make(map[string]*Service, len(j.Services))
		for k, s := range j.Services {
			if s != nil {
				cp.Services[k] = cloneService(s)
			}
		}
	}
	cp.Cache = j.Cache.Clone()
	if j.Retry != nil {
		r := *j.Retry
		r.When = slices.Clone(r.When)
		cp.Retry = &r
	}
	if j.Environment != nil {
		e := *j.Environment
		cp.Environment = &e
	}
	cp.Paths = slices.Clone(j.Paths)
	if j.Interruptible != nil {
		v := *j.Interruptible
		cp.Interruptible = &v
	}
	if j.Trigger != nil {
		t := *j.Trigger
		t.Inputs = maps.Clone(t.Inputs)
		cp.Trigger = &t
	}
	return &cp
}

func cloneService(s *Service) *Service {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Aliases = slices.Clone(s.Aliases)
	cp.Entrypoint = slices.Clone(s.Entrypoint)
	cp.Command = slices.Clone(s.Command)
	cp.Env = maps.Clone(s.Env)
	if s.HealthCheck != nil {
		hc := *s.HealthCheck
		cp.HealthCheck = &hc
	}
	return &cp
}

func cloneMapSlice(ms []map[string]string) []map[string]string {
	if len(ms) == 0 {
		return nil
	}
	out := make([]map[string]string, len(ms))
	for i, m := range ms {
		out[i] = maps.Clone(m)
	}
	return out
}

func applyDefaults(j *Job, d *JobDefaults) {
	if d == nil {
		return
	}
	if j.Stage == "" && d.Stage != "" {
		j.Stage = d.Stage
	}
	if len(d.Env) > 0 {
		merged := make(map[string]string, len(d.Env)+len(j.Env))
		maps.Copy(merged, d.Env)
		maps.Copy(merged, j.Env)
		j.Env = merged
	}
	if j.Interruptible == nil && d.Interruptible != nil {
		v := *d.Interruptible
		j.Interruptible = &v
	}
	if j.Trigger != nil {
		return // trigger jobs cannot have image, runs-on, timeout, cache, or services
	}
	if j.Image == "" && d.Image != "" {
		j.Image = d.Image
	}
	if len(j.RunsOn) == 0 && len(d.RunsOn) > 0 {
		j.RunsOn = slices.Clone(d.RunsOn)
	}
	if j.Timeout == "" && d.Timeout != "" {
		j.Timeout = d.Timeout
	}
	if j.Retry == nil && d.Retry != nil {
		r := *d.Retry
		r.When = slices.Clone(r.When)
		j.Retry = &r
	}
	if j.Artifacts.Empty() && !d.Artifacts.Empty() {
		j.Artifacts = d.Artifacts.Clone()
	}
	if j.KeepArtifactDays == 0 && d.KeepArtifactDays > 0 {
		j.KeepArtifactDays = d.KeepArtifactDays
	}
	if !j.AutoArtifacts && d.AutoArtifacts {
		j.AutoArtifacts = true
	}
	if len(j.Cache) == 0 && len(d.Cache) > 0 {
		j.Cache = d.Cache.Clone()
	}
	if len(j.Services) == 0 && len(d.Services) > 0 {
		j.Services = make(map[string]*Service, len(d.Services))
		for k, s := range d.Services {
			if s != nil {
				j.Services[k] = cloneService(s)
			}
		}
	}
}
