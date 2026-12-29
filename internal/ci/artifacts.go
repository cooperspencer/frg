package ci

import (
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	MaxArtifactSpecs    = 16
	MaxArtifactPaths    = 64
	MaxArtifactExcludes = 64
	MaxArtifactExpire   = 3650 * 24 * time.Hour
	MinArtifactExpire   = time.Minute
)

// ArtifactSpec defines a named, structured CI artifact collection rule.
type ArtifactSpec struct {
	// Name is the artifact bundle name (without compression extension).
	// Optional; defaults to "artifacts" or the single matched file's basename.
	Name string `yaml:"name" json:"name,omitempty"`
	// Paths are workspace-relative files, directories, or glob patterns (including **).
	Paths StringList `yaml:"paths" json:"paths,omitempty"`
	// Exclude are workspace-relative glob patterns excluded from Paths.
	Exclude StringList `yaml:"exclude" json:"exclude,omitempty"`
	// When controls upload conditions: "on_success" (default), "on_failure", or "always".
	When string `yaml:"when" json:"when,omitempty"`
	// ExpireIn sets artifact retention duration (e.g. "30m", "12h", "7d", "2w", "never").
	ExpireIn string `yaml:"expire_in" json:"expire_in,omitempty"`
	// Compression selects archive compression: "gzip" (default) or "zstd".
	Compression string `yaml:"compression" json:"compression,omitempty"`
	// Untracked includes git-untracked workspace files in addition to Paths.
	Untracked bool `yaml:"untracked" json:"untracked,omitempty"`
}

// ArtifactConfig accepts three YAML forms on a Job or JobDefaults:
//   - legacy list of path patterns: artifacts: [dist/app, coverage.out]
//   - single structured artifact object: artifacts: {name: build, paths: [dist/**]}
//   - multiple named artifact objects: artifacts: [{name: bins, paths: [bin/**]}, ...]
type ArtifactConfig struct {
	Legacy []string
	Specs  []ArtifactSpec
}

// Empty reports whether no artifacts are configured.
func (a ArtifactConfig) Empty() bool {
	return len(a.Legacy) == 0 && len(a.Specs) == 0
}

// Clone returns a deep copy of a.
func (a ArtifactConfig) Clone() ArtifactConfig {
	out := ArtifactConfig{Legacy: slices.Clone(a.Legacy)}
	if len(a.Specs) > 0 {
		out.Specs = make([]ArtifactSpec, len(a.Specs))
		for i, s := range a.Specs {
			out.Specs[i] = ArtifactSpec{
				Name:        s.Name,
				Paths:       slices.Clone(s.Paths),
				Exclude:     slices.Clone(s.Exclude),
				When:        s.When,
				ExpireIn:    s.ExpireIn,
				Compression: s.Compression,
				Untracked:   s.Untracked,
			}
		}
	}
	return out
}

func (a *ArtifactConfig) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag == "!!null" || strings.TrimSpace(n.Value) == "" {
			return nil
		}
		a.Legacy = []string{n.Value}
		return nil
	case yaml.MappingNode:
		var spec ArtifactSpec
		if err := n.Decode(&spec); err != nil {
			return err
		}
		a.Specs = []ArtifactSpec{spec}
		return nil
	case yaml.SequenceNode:
		if len(n.Content) == 0 {
			return nil
		}
		hasMapping := false
		hasScalar := false
		for _, c := range n.Content {
			t := target(c)
			if t.Kind == yaml.MappingNode {
				hasMapping = true
			} else if t.Kind == yaml.ScalarNode {
				hasScalar = true
			}
		}
		if hasMapping && hasScalar {
			return fmt.Errorf("artifacts cannot mix plain path strings and structured artifact objects in the same list")
		}
		if hasMapping {
			var specs []ArtifactSpec
			if err := n.Decode(&specs); err != nil {
				return err
			}
			a.Specs = specs
			return nil
		}
		var legacy []string
		if err := n.Decode(&legacy); err != nil {
			return err
		}
		a.Legacy = legacy
		return nil
	default:
		return fmt.Errorf("invalid artifacts configuration")
	}
}

// EffectiveWhen returns the normalized upload condition ("on_success", "on_failure", or "always").
func (s ArtifactSpec) EffectiveWhen() string {
	switch strings.ToLower(strings.TrimSpace(s.When)) {
	case "", "on_success", "success":
		return "on_success"
	case "on_failure", "failure":
		return "on_failure"
	case "always":
		return "always"
	default:
		return s.When
	}
}

// ShouldUpload reports whether this artifact spec should upload given a job status.
func (s ArtifactSpec) ShouldUpload(status string) bool {
	switch s.EffectiveWhen() {
	case "always":
		return true
	case "on_failure":
		return status == "failure" || status == "error"
	default:
		return status == "success"
	}
}

// EffectiveCompression returns "gzip" or "zstd".
func (s ArtifactSpec) EffectiveCompression() string {
	switch strings.ToLower(strings.TrimSpace(s.Compression)) {
	case "zstd", "zst":
		return "zstd"
	default:
		return "gzip"
	}
}

// Expand substitutes ${{ matrix.* }} expressions in s for a single matrix cell.
func (s ArtifactSpec) Expand(cell map[string]string) ArtifactSpec {
	out := ArtifactSpec{
		Name:        interpolate(s.Name, cell),
		When:        s.EffectiveWhen(),
		ExpireIn:    strings.TrimSpace(s.ExpireIn),
		Compression: s.EffectiveCompression(),
		Untracked:   s.Untracked,
	}
	if len(s.Paths) > 0 {
		out.Paths = make(StringList, len(s.Paths))
		for i, p := range s.Paths {
			out.Paths[i] = interpolate(p, cell)
		}
	}
	if len(s.Exclude) > 0 {
		out.Exclude = make(StringList, len(s.Exclude))
		for i, p := range s.Exclude {
			out.Exclude[i] = interpolate(p, cell)
		}
	}
	return out
}

// ValidArtifactPattern validates a workspace-relative artifact path/glob pattern.
func ValidArtifactPattern(p string) bool {
	if hasUnsafePathPart(p) {
		return false
	}
	c := path.Clean(p)
	if !fs.ValidPath(c) || c == "." || c == ".git" || strings.HasPrefix(c, ".git/") {
		return false
	}
	if !strings.Contains(c, "${{") {
		for _, seg := range strings.Split(c, "/") {
			if seg == "**" {
				continue
			}
			if _, err := path.Match(seg, ""); err != nil {
				return false
			}
		}
	}
	return true
}

// ParseExpireIn parses an artifact or cache retention duration string.
// Supported forms: "never", standard Go durations ("30m", "12h"), or
// day/week shorthands ("7d", "2w", "30 days", "2 weeks").
func ParseExpireIn(raw string) (d time.Duration, never bool, err error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, false, nil
	}
	if s == "never" {
		return 0, true, nil
	}
	// Handle day/week shorthands: "7d", "7 days", "2w", "2 weeks".
	fields := strings.Fields(s)
	if len(fields) == 2 {
		n, perr := strconv.Atoi(fields[0])
		if perr != nil || n <= 0 {
			return 0, false, fmt.Errorf("invalid expire_in %q", raw)
		}
		switch fields[1] {
		case "m", "min", "mins", "minute", "minutes":
			d = time.Duration(n) * time.Minute
		case "h", "hr", "hrs", "hour", "hours":
			d = time.Duration(n) * time.Hour
		case "d", "day", "days":
			d = time.Duration(n) * 24 * time.Hour
		case "w", "wk", "wks", "week", "weeks":
			d = time.Duration(n) * 7 * 24 * time.Hour
		default:
			return 0, false, fmt.Errorf("invalid expire_in %q", raw)
		}
	} else if strings.HasSuffix(s, "d") && len(s) > 1 {
		n, perr := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if perr != nil || n <= 0 {
			return 0, false, fmt.Errorf("invalid expire_in %q", raw)
		}
		d = time.Duration(n) * 24 * time.Hour
	} else if strings.HasSuffix(s, "w") && len(s) > 1 {
		n, perr := strconv.Atoi(strings.TrimSuffix(s, "w"))
		if perr != nil || n <= 0 {
			return 0, false, fmt.Errorf("invalid expire_in %q", raw)
		}
		d = time.Duration(n) * 7 * 24 * time.Hour
	} else {
		var perr error
		d, perr = time.ParseDuration(s)
		if perr != nil {
			return 0, false, fmt.Errorf("invalid expire_in %q: use e.g. 30m, 12h, 7d, 2w, or never", raw)
		}
	}
	if d < MinArtifactExpire || d > MaxArtifactExpire {
		return 0, false, fmt.Errorf("expire_in %q must be between 1m and 3650d", raw)
	}
	return d, false, nil
}

// Validate checks a structured ArtifactSpec.
func (s *ArtifactSpec) Validate() error {
	if s.Name != "" && !strings.Contains(s.Name, "${{") && !ValidArtifactName(s.Name) {
		return fmt.Errorf("invalid artifact name %q", clip(s.Name))
	}
	if len(s.Paths) == 0 && !s.Untracked {
		return fmt.Errorf("artifact requires at least one path or untracked: true")
	}
	if len(s.Paths) > MaxArtifactPaths {
		return fmt.Errorf("artifact allows at most %d paths", MaxArtifactPaths)
	}
	for _, p := range s.Paths {
		if !ValidArtifactPattern(p) {
			return fmt.Errorf("invalid artifact path pattern %q", clip(p))
		}
	}
	if len(s.Exclude) > MaxArtifactExcludes {
		return fmt.Errorf("artifact allows at most %d exclude patterns", MaxArtifactExcludes)
	}
	for _, e := range s.Exclude {
		if !ValidArtifactPattern(e) {
			return fmt.Errorf("invalid artifact exclude pattern %q", clip(e))
		}
	}
	switch strings.ToLower(strings.TrimSpace(s.When)) {
	case "", "on_success", "success", "on_failure", "failure", "always":
	default:
		return fmt.Errorf("invalid artifact when %q: want on_success, on_failure, or always", clip(s.When))
	}
	switch strings.ToLower(strings.TrimSpace(s.Compression)) {
	case "", "gzip", "zstd", "zst":
	default:
		return fmt.Errorf("invalid artifact compression %q: want gzip or zstd", clip(s.Compression))
	}
	if s.ExpireIn != "" {
		if _, _, err := ParseExpireIn(s.ExpireIn); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks ArtifactConfig.
func (a *ArtifactConfig) Validate() error {
	if len(a.Specs) > MaxArtifactSpecs {
		return fmt.Errorf("job allows at most %d artifact definitions", MaxArtifactSpecs)
	}
	seenNames := map[string]bool{}
	for i := range a.Specs {
		if err := a.Specs[i].Validate(); err != nil {
			return fmt.Errorf("artifacts[%d]: %w", i, err)
		}
		if name := a.Specs[i].Name; name != "" && !strings.Contains(name, "${{") {
			if seenNames[name] {
				return fmt.Errorf("duplicate artifact name %q", clip(name))
			}
			seenNames[name] = true
		}
	}
	return nil
}

// ExpandSpecs returns matrix-expanded ArtifactSpecs for a job cell.
func (a ArtifactConfig) ExpandSpecs(cell map[string]string) []ArtifactSpec {
	if len(a.Specs) == 0 {
		return nil
	}
	out := make([]ArtifactSpec, len(a.Specs))
	for i, s := range a.Specs {
		out[i] = s.Expand(cell)
	}
	return out
}
