package ci

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/store"
	"gopkg.in/yaml.v3"
)

// Parts of a pipeline file that have no effect — unknown keys, null triggers,
// unsupported conditions, unknown matrix references, and expressions in
// artifacts — are rejected as validation errors with line numbers.

// WarningNote introduces historical pipeline warnings stored on older runs.
const WarningNote = "Parts of this pipeline file had no effect:"

// maxValidationErrors bounds the number of issues reported for a single file.
const maxValidationErrors = 20

type validationErrors struct {
	list []string
	more int
}

func (v *validationErrors) add(n *yaml.Node, format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	if n != nil {
		s = fmt.Sprintf("line %d: ", n.Line) + s
	}
	switch {
	case slices.Contains(v.list, s): // an anchor used several times
	case len(v.list) < maxValidationErrors:
		v.list = append(v.list, s)
	default:
		v.more++
	}
}

func (v *validationErrors) err() error {
	if len(v.list) == 0 {
		return nil
	}
	lines := v.list
	if v.more > 0 {
		lines = append(slices.Clone(lines), fmt.Sprintf("and %d more", v.more))
	}
	return errors.New(strings.Join(lines, "\n"))
}

// lintFile rejects parts of a pipeline file (decoded from root) that would
// silently have no effect, preserving YAML line numbers.
func (p *Pipeline) lintFile(root *yaml.Node) error {
	if len(root.Content) == 0 {
		return nil
	}
	v := &validationErrors{}
	doc := root.Content[0]
	v.unknownKeys(doc, reflect.TypeFor[Pipeline](), "")

	on := child(doc, "on")
	for _, ev := range []string{"push", "pull_request"} {
		if n := child(on, ev); n != nil && n.Tag == "!!null" {
			v.add(n, "%q in \"on\" has no value, so it starts nothing: write %s: {}", ev, ev)
		}
	}
	jobs := child(doc, "jobs")
	cond := results{run: &store.Run{}}
	for _, key := range p.JobOrder() {
		if strings.HasPrefix(key, ".") {
			continue // hidden job template; validated after extends resolution
		}
		n, j := child(jobs, key), p.Jobs[key]
		where := "job \"" + clip(key) + "\""
		if len(j.Extends) == 0 {
			v.matrixRefs(n, where, func(key string) bool { _, ok := j.Matrix[key]; return ok })
		}
		if a := target(child(n, "artifacts")); a != nil && a.Kind == yaml.SequenceNode && len(a.Content) > 0 && target(a.Content[0]).Kind == yaml.ScalarNode {
			for _, s := range scalars(a) {
				if exprRe.MatchString(s.Value) {
					v.add(s, "%s: ${{ … }} is not replaced in artifacts", where)
				}
			}
		}
		if tn := child(n, "trigger"); tn != nil && tn.Tag == "!!null" {
			v.add(tn, "%s: trigger requires include or project", where)
		}
		// Skip early `needs.*` check when stage-based dependencies or extends
		// will populate Needs during validate().
		if len(j.Extends) == 0 && (j.Stage == "" || j.needsSet) {
			if j.If != "" {
				if _, err := cond.matches(j.If, j.Needs); err != nil {
					v.add(child(n, "if"), "%s: %v", where, err)
				}
			}
			if steps := target(child(n, "steps")); steps != nil && steps.Kind == yaml.SequenceNode {
				for i, s := range j.Steps {
					if s.If == "" {
						continue
					}
					if _, err := cond.matches(s.If, j.Needs); err != nil {
						var sn *yaml.Node
						if i < len(steps.Content) {
							sn = child(steps.Content[i], "if")
						}
						v.add(sn, "%s: %v", where, err)
					}
				}
			}
		}
	}
	return v.err()
}

// lintEnv checks top-level env ${{ matrix.* }} references against all jobs in
// p (including jobs imported via include).
func (p *Pipeline) lintEnv() error {
	if p.envNode == nil {
		return nil
	}
	v := &validationErrors{}
	v.matrixRefs(p.envNode, "env", func(key string) bool {
		for _, j := range p.Jobs {
			if _, ok := j.Matrix[key]; ok {
				return true
			}
		}
		return false
	})
	return v.err()
}

// clip keeps text from a pipeline file short, printable and on one line.
func clip(s string) string {
	s = strconv.Quote(s)
	s = s[1 : len(s)-1]
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60]) + "…"
	}
	return s
}

type visitKey struct {
	n *yaml.Node
	t reflect.Type
}

// unknownKeys walks n along the type it was decoded into. (KnownFields of
// yaml.Decoder stops at types with an UnmarshalYAML method.)
func (v *validationErrors) unknownKeys(n *yaml.Node, t reflect.Type, where string) {
	v.unknownKeysWalk(n, t, where, map[visitKey]bool{}, 0)
}

func (v *validationErrors) unknownKeysWalk(n *yaml.Node, t reflect.Type, where string, seen map[visitKey]bool, depth int) {
	if n == nil || depth > 64 {
		return
	}
	n = target(n)
	if n == nil {
		return
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	vk := visitKey{n: n, t: t}
	if seen[vk] {
		return
	}
	seen[vk] = true
	defer delete(seen, vk)
	switch {
	case t == reflect.TypeFor[ArtifactConfig]():
		if n.Kind == yaml.MappingNode {
			v.unknownKeysWalk(n, reflect.TypeFor[ArtifactSpec](), where, seen, depth+1)
		} else if n.Kind == yaml.SequenceNode {
			for _, c := range n.Content {
				if target(c).Kind == yaml.MappingNode {
					v.unknownKeysWalk(c, reflect.TypeFor[ArtifactSpec](), where, seen, depth+1)
				}
			}
		}
	case t == reflect.TypeFor[CacheList]():
		if n.Kind == yaml.MappingNode {
			v.unknownKeysWalk(n, reflect.TypeFor[Cache](), where, seen, depth+1)
		} else if n.Kind == yaml.SequenceNode {
			for _, c := range n.Content {
				v.unknownKeysWalk(c, reflect.TypeFor[Cache](), where, seen, depth+1)
			}
		}
	case t == reflect.TypeFor[StringList]() && strings.HasSuffix(where, ".needs") && n.Kind == yaml.SequenceNode:
		for _, c := range n.Content {
			if target(c).Kind == yaml.MappingNode {
				v.unknownKeysWalk(c, reflect.TypeFor[NeedItem](), where, seen, depth+1)
			}
		}
	case t.Kind() == reflect.Slice && n.Kind == yaml.SequenceNode:
		for _, c := range n.Content {
			v.unknownKeysWalk(c, t.Elem(), where, seen, depth+1)
		}
	case t.Kind() == reflect.Map && n.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, val := n.Content[i], n.Content[i+1]
			if k.Tag == "!!merge" {
				v.mergedWalk(val, t, where, seen, depth+1)
				continue
			}
			v.unknownKeysWalk(val, t.Elem(), where+"."+clip(target(k).Value), seen, depth+1)
		}
	case t.Kind() == reflect.Struct && n.Kind == yaml.MappingNode:
		fields := map[string]reflect.Type{}
		for i := range t.NumField() {
			if name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); name != "" && name != "-" {
				fields[name] = t.Field(i).Type
			}
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, val := n.Content[i], n.Content[i+1]
			key := target(k)
			switch ft, ok := fields[key.Value]; {
			case k.Tag == "!!merge":
				v.mergedWalk(val, t, where, seen, depth+1)
			case ok:
				v.unknownKeysWalk(val, ft, strings.TrimPrefix(where+"."+key.Value, "."), seen, depth+1)
			case where == "" && strings.HasPrefix(key.Value, "x-"):
				// a place for anchors
			case where == "":
				v.add(k, "unknown key \"%s\"", clip(key.Value))
			default:
				v.add(k, "unknown key \"%s\" in %s", clip(key.Value), where)
			}
		}
	}
}

// mergedWalk handles the value of "<<": a mapping, or a list of them.
func (v *validationErrors) mergedWalk(n *yaml.Node, t reflect.Type, where string, seen map[visitKey]bool, depth int) {
	if depth > 64 {
		return
	}
	if n = target(n); n != nil && n.Kind == yaml.SequenceNode {
		for _, c := range n.Content {
			v.unknownKeysWalk(c, t, where, seen, depth+1)
		}
		return
	}
	v.unknownKeysWalk(n, t, where, seen, depth+1)
}

// matrixRefs reports ${{ matrix.x }} without such a matrix key: the text would
// reach the job as it is.
func (v *validationErrors) matrixRefs(n *yaml.Node, where string, known func(string) bool) {
	for _, s := range scalars(n) {
		for _, m := range exprRe.FindAllStringSubmatch(s.Value, -1) {
			if m[1] == "matrix" && !known(m[2]) {
				v.add(s, "%s: there is no matrix value \"%s\"", where, clip(m[2]))
			}
		}
	}
}

// target follows an alias to its anchor.
func target(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	for n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// child returns the value of key in a mapping, or nil. A key of the mapping
// itself wins over one it merges, and an earlier merge over a later one.
func child(n *yaml.Node, key string) *yaml.Node {
	return childWalk(n, key, map[*yaml.Node]bool{}, 0)
}

func childWalk(n *yaml.Node, key string, seen map[*yaml.Node]bool, depth int) *yaml.Node {
	if n == nil || depth > 64 {
		return nil
	}
	n = target(n)
	if n == nil || n.Kind != yaml.MappingNode || seen[n] {
		return nil
	}
	seen[n] = true
	var merge *yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Tag == "!!merge" {
			merge = target(n.Content[i+1])
		} else if target(n.Content[i]).Value == key {
			return n.Content[i+1]
		}
	}
	if merge != nil && merge.Kind == yaml.SequenceNode {
		for _, c := range merge.Content {
			if v := childWalk(c, key, seen, depth+1); v != nil {
				return v
			}
		}
		return nil
	}
	return childWalk(merge, key, seen, depth+1)
}

// scalars lists the scalar values below n, each node once even if anchors
// repeat it.
func scalars(n *yaml.Node) []*yaml.Node {
	var out []*yaml.Node
	seen := map[*yaml.Node]bool{}
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		n = target(n)
		if seen[n] {
			return
		}
		seen[n] = true
		switch n.Kind {
		case yaml.ScalarNode:
			out = append(out, n)
		case yaml.SequenceNode:
			for _, c := range n.Content {
				walk(c)
			}
		case yaml.MappingNode:
			for i := 1; i < len(n.Content); i += 2 {
				walk(n.Content[i])
			}
		}
	}
	if n != nil {
		walk(n)
	}
	return out
}
