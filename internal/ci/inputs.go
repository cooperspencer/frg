package ci

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// MaxPipelineInputs bounds the number of declared inputs per pipeline/template.
const MaxPipelineInputs = 64

// InputSpec describes one typed pipeline or template input.
// In YAML it accepts either the legacy scalar shorthand (`env: string`) or a
// structured definition with type, default, options, description, and required.
type InputSpec struct {
	Type        string   `yaml:"type" json:"type"`
	Description string   `yaml:"description" json:"description,omitempty"`
	Default     any      `yaml:"default" json:"default,omitempty"`
	Options     []string `yaml:"options" json:"options,omitempty"`
	Required    *bool    `yaml:"required" json:"required,omitempty"`
}

func (s *InputSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		s.Type = n.Value
		req := true
		s.Required = &req
		return nil
	}
	type plain InputSpec
	var raw plain
	if err := n.Decode(&raw); err != nil {
		return err
	}
	*s = InputSpec(raw)
	if s.Type == "" {
		if len(s.Options) > 0 {
			s.Type = "choice"
		} else {
			s.Type = "string"
		}
	}
	return nil
}

// CanonicalType normalizes input type aliases (bool/boolean, int/number).
func (s InputSpec) CanonicalType() string {
	switch strings.ToLower(strings.TrimSpace(s.Type)) {
	case "", "string":
		return "string"
	case "int":
		return "int"
	case "number":
		return "number"
	case "bool", "boolean":
		return "bool"
	case "choice":
		return "choice"
	default:
		return strings.ToLower(strings.TrimSpace(s.Type))
	}
}

// IsRequired reports whether the caller must supply a value for this input.
// When `required` is omitted, an input without a default is required and an
// input with a default is optional.
func (s InputSpec) IsRequired() bool {
	if s.Required != nil {
		return *s.Required
	}
	return s.Default == nil
}

// Validate checks that the input declaration itself is well-formed.
func (s InputSpec) Validate(name string) error {
	key := "INPUT_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	if name == "" || ValidEnvName(key) != nil {
		return fmt.Errorf("invalid input name %q", clip(name))
	}
	if len(s.Description) > 512 || strings.IndexByte(s.Description, 0) >= 0 {
		return fmt.Errorf("input %q: description too long or invalid", clip(name))
	}
	kind := s.CanonicalType()
	switch kind {
	case "string", "int", "number", "bool", "choice":
	default:
		return fmt.Errorf("input %q: unsupported type %q (want string, int, number, bool, or choice)", clip(name), clip(s.Type))
	}
	if kind == "choice" {
		if len(s.Options) == 0 {
			return fmt.Errorf("input %q: choice input requires non-empty options", clip(name))
		}
		if len(s.Options) > 64 {
			return fmt.Errorf("input %q: too many choice options (%d, max 64)", clip(name), len(s.Options))
		}
		for _, opt := range s.Options {
			if strings.IndexByte(opt, 0) >= 0 || len(opt) > 256 {
				return fmt.Errorf("input %q: invalid choice option %q", clip(name), clip(opt))
			}
		}
	} else if len(s.Options) > 0 {
		return fmt.Errorf("input %q: options is only valid for choice inputs", clip(name))
	}
	if s.Default != nil {
		if _, err := s.coerceAny(name, s.Default); err != nil {
			return fmt.Errorf("input %q default: %w", clip(name), err)
		}
	}
	return nil
}

func (s InputSpec) coerceAny(name string, v any) (string, error) {
	kind := s.CanonicalType()
	switch kind {
	case "string":
		str, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("input %q must be string", clip(name))
		}
		if strings.IndexByte(str, 0) >= 0 || len(str) > MaxTriggerInputBytes {
			return "", fmt.Errorf("input %q value is invalid or exceeds %d bytes", clip(name), MaxTriggerInputBytes)
		}
		return str, nil
	case "choice":
		str, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("input %q must be one of %s", clip(name), strings.Join(s.Options, ", "))
		}
		if !slices.Contains(s.Options, str) {
			return "", fmt.Errorf("input %q value %q must be one of: %s", clip(name), clip(str), strings.Join(s.Options, ", "))
		}
		return str, nil
	case "int":
		switch n := v.(type) {
		case int:
			return strconv.Itoa(n), nil
		case int64:
			return strconv.FormatInt(n, 10), nil
		case float64:
			if n != math.Trunc(n) || math.IsNaN(n) || math.IsInf(n, 0) {
				return "", fmt.Errorf("input %q must be int", clip(name))
			}
			return strconv.FormatInt(int64(n), 10), nil
		default:
			return "", fmt.Errorf("input %q must be int", clip(name))
		}
	case "number":
		switch n := v.(type) {
		case int:
			return strconv.Itoa(n), nil
		case int64:
			return strconv.FormatInt(n, 10), nil
		case float64:
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return "", fmt.Errorf("input %q must be a finite number", clip(name))
			}
			return strconv.FormatFloat(n, 'f', -1, 64), nil
		default:
			return "", fmt.Errorf("input %q must be number", clip(name))
		}
	case "bool":
		b, ok := v.(bool)
		if !ok {
			return "", fmt.Errorf("input %q must be bool", clip(name))
		}
		return strconv.FormatBool(b), nil
	default:
		return "", fmt.Errorf("input %q has unsupported type %q", clip(name), clip(s.Type))
	}
}

func (s InputSpec) coerceString(name, raw string) (string, error) {
	if strings.IndexByte(raw, 0) >= 0 || len(raw) > MaxTriggerInputBytes {
		return "", fmt.Errorf("input %q value is invalid or exceeds %d bytes", clip(name), MaxTriggerInputBytes)
	}
	switch s.CanonicalType() {
	case "string":
		return raw, nil
	case "choice":
		if !slices.Contains(s.Options, raw) {
			return "", fmt.Errorf("input %q value %q must be one of: %s", clip(name), clip(raw), strings.Join(s.Options, ", "))
		}
		return raw, nil
	case "int":
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return "", fmt.Errorf("input %q value %q must be an integer", clip(name), clip(raw))
		}
		return strconv.FormatInt(n, 10), nil
	case "number":
		n, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return "", fmt.Errorf("input %q value %q must be a number", clip(name), clip(raw))
		}
		return strconv.FormatFloat(n, 'f', -1, 64), nil
	case "bool":
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "true", "1", "yes":
			return "true", nil
		case "false", "0", "no":
			return "false", nil
		default:
			return "", fmt.Errorf("input %q value %q must be true or false", clip(name), clip(raw))
		}
	default:
		return "", fmt.Errorf("input %q has unsupported type %q", clip(name), clip(s.Type))
	}
}

// ResolveInputs validates structured YAML/JSON input arguments against p.Inputs,
// applying defaults and rejecting unknown or missing required inputs.
func (p *Pipeline) ResolveInputs(provided map[string]any) (map[string]string, error) {
	if len(p.Inputs) == 0 {
		if len(provided) > 0 {
			for k := range provided {
				return nil, fmt.Errorf("unknown input %q", clip(k))
			}
		}
		return nil, nil
	}
	for k := range provided {
		if _, ok := p.Inputs[k]; !ok {
			return nil, fmt.Errorf("unknown input %q", clip(k))
		}
	}
	out := make(map[string]string, len(p.Inputs))
	for name, spec := range p.Inputs {
		if v, ok := provided[name]; ok && v != nil {
			s, err := spec.coerceAny(name, v)
			if err != nil {
				return nil, err
			}
			out[name] = s
			continue
		}
		if spec.Default != nil {
			s, err := spec.coerceAny(name, spec.Default)
			if err != nil {
				return nil, err
			}
			out[name] = s
			continue
		}
		if spec.IsRequired() {
			return nil, fmt.Errorf("missing required input %q", clip(name))
		}
	}
	return out, nil
}

// ResolveInputStrings validates string-encoded inputs (from CLI flags, HTTP
// query/forms, or trigger.inputs) against p.Inputs, applying defaults.
// When p declares no inputs, provided values are returned validated as-is so
// legacy untyped trigger inputs continue to work.
func (p *Pipeline) ResolveInputStrings(provided map[string]string) (map[string]string, error) {
	if len(p.Inputs) == 0 {
		if len(provided) == 0 {
			return nil, nil
		}
		out := make(map[string]string, len(provided))
		for k, v := range provided {
			ek := "INPUT_" + strings.ToUpper(strings.ReplaceAll(k, "-", "_"))
			if k == "" || ValidEnvName(ek) != nil {
				return nil, fmt.Errorf("invalid input name %q", clip(k))
			}
			if strings.IndexByte(v, 0) >= 0 || len(v) > MaxTriggerInputBytes {
				return nil, fmt.Errorf("invalid input value for %q", clip(k))
			}
			out[k] = v
		}
		return out, nil
	}
	for k := range provided {
		if _, ok := p.Inputs[k]; !ok {
			return nil, fmt.Errorf("unknown input %q", clip(k))
		}
	}
	out := make(map[string]string, len(p.Inputs))
	for name, spec := range p.Inputs {
		if raw, ok := provided[name]; ok {
			s, err := spec.coerceString(name, raw)
			if err != nil {
				return nil, err
			}
			out[name] = s
			continue
		}
		if spec.Default != nil {
			s, err := spec.coerceAny(name, spec.Default)
			if err != nil {
				return nil, err
			}
			out[name] = s
			continue
		}
		if spec.IsRequired() {
			return nil, fmt.Errorf("missing required input %q", clip(name))
		}
	}
	return out, nil
}

func inputEnvKey(name string) string {
	return "INPUT_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}
