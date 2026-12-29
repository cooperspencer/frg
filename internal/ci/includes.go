package ci

import (
	"context"
	"fmt"
	"io/fs"
	"strings"

	"github.com/cooperspencer/frg/internal/gitx"
	"gopkg.in/yaml.v3"
)

// Include imports jobs only. Inputs become environment variables, never
// substitutions into command text, repository paths or image names.
type Include struct {
	File string         `yaml:"file"`
	Repo string         `yaml:"repo"`
	Ref  string         `yaml:"ref"`
	With map[string]any `yaml:"with"`
}

func (i *Include) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		i.File = n.Value
		return nil
	}
	type plain Include
	return n.Decode((*plain)(i))
}

type TemplateResolver func(context.Context, string, string) (*gitx.Repo, string, error)

type pipelineLoader struct {
	resolve TemplateResolver
	stack   map[string]bool
	bytes   int64
	files   int
}

func (l *pipelineLoader) load(ctx context.Context, g *gitx.Repo, sha string, inc Include, external bool) (*Pipeline, error) {
	if !fs.ValidPath(inc.File) || inc.File == "." || strings.ContainsAny(inc.File, "\\\x00") {
		return nil, fmt.Errorf("invalid pipeline path %q", clip(inc.File))
	}
	if len(l.stack) >= 8 || l.files >= MaxPipelineFiles || l.bytes >= 1<<20 {
		return nil, fmt.Errorf("pipeline exceeds include limits")
	}
	if inc.Repo != "" {
		if l.resolve == nil {
			return nil, fmt.Errorf("external templates unavailable")
		}
		var err error
		g, sha, err = l.resolve(ctx, inc.Repo, inc.Ref)
		if err != nil {
			return nil, err
		}
		external = true
	} else if inc.Ref != "" {
		return nil, fmt.Errorf("local includes must use the pipeline commit")
	}
	id := g.Path + "\x00" + sha + "\x00" + inc.File
	if l.stack[id] {
		return nil, fmt.Errorf("include cycle at %s", clip(inc.File))
	}
	l.stack[id] = true
	defer delete(l.stack, id)
	data, truncated, err := g.Blob(ctx, sha, inc.File, 1<<20-l.bytes)
	if err != nil {
		return nil, err
	}
	if truncated {
		return nil, fmt.Errorf("pipeline exceeds 1 MiB including templates")
	}
	l.bytes += int64(len(data))
	l.files++
	p, err := decodePipeline(data)
	if err != nil {
		return nil, err
	}
	if len(l.stack) > 1 {
		if p.On != nil || p.Concurrency != nil || p.Name != "" || len(p.Env) > 0 || len(p.Variables) > 0 || p.Timeout != "" {
			return nil, fmt.Errorf("templates may contain only inputs, include, stages, defaults, templates and jobs")
		}
		if err := p.bind(inc.With, external); err != nil {
			return nil, err
		}
	}
	if p.Jobs == nil {
		p.Jobs = map[string]*Job{}
	}
	p.order = p.JobOrder()
	for _, sub := range p.Include {
		fragment, err := l.load(ctx, g, sha, sub, external)
		if err != nil {
			return nil, fmt.Errorf("include %s: %w", clip(sub.File), err)
		}
		for tk, tv := range fragment.Templates {
			if p.Templates == nil {
				p.Templates = map[string]*Job{}
			}
			if _, exists := p.Templates[tk]; exists {
				return nil, fmt.Errorf("duplicate included template %q", clip(tk))
			}
			p.Templates[tk] = tv
		}
		for _, key := range fragment.JobOrder() {
			if _, exists := p.Jobs[key]; exists {
				return nil, fmt.Errorf("duplicate included job %q", clip(key))
			}
			p.Jobs[key] = fragment.Jobs[key]
			p.order = append(p.order, key)
		}
	}
	if len(l.stack) == 1 {
		if err := p.validate(); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *Pipeline) bind(args map[string]any, external bool) error {
	for name, spec := range p.Inputs {
		if err := spec.Validate(name); err != nil {
			return err
		}
	}
	resolved, err := p.ResolveInputs(args)
	if err != nil {
		return err
	}
	env := make(map[string]string, len(resolved))
	for name, val := range resolved {
		key := inputEnvKey(name)
		if _, ok := env[key]; ok {
			return fmt.Errorf("duplicate input %q", clip(name))
		}
		env[key] = val
	}
	for _, t := range p.Templates {
		if t == nil {
			continue
		}
		if external && len(t.Secrets) > 0 {
			return fmt.Errorf("external template may not request secrets")
		}
	}
	for _, j := range p.Jobs {
		if j == nil {
			return fmt.Errorf("empty template job")
		}
		if external && len(j.Secrets) > 0 {
			return fmt.Errorf("external template may not request secrets")
		}
		if j.Env == nil {
			j.Env = map[string]string{}
		}
		for k, v := range env {
			if _, ok := j.Env[k]; ok {
				return fmt.Errorf("input conflicts with %s", k)
			}
			j.Env[k] = v
		}
	}
	return nil
}
