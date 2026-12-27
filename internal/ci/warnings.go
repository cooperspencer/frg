package ci

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Parts of a pipeline file that have no effect: unknown keys, unsupported
// conditions, matrix values that don't exist. They are warnings for one
// release, so that existing pipelines keep running, and errors after that.

// WarningNote introduces a pipeline's warnings.
const WarningNote = "Parts of this pipeline file have no effect. The next release of frg will refuse it:"

// maxWarnings bounds what is stored with every run.
const maxWarnings = 20

type warnings struct {
	list []string
	more int
}

func (w *warnings) add(n *yaml.Node, format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	if n != nil {
		s = fmt.Sprintf("line %d: ", n.Line) + s
	}
	switch {
	case slices.Contains(w.list, s): // an anchor used several times
	case len(w.list) < maxWarnings:
		w.list = append(w.list, s)
	default:
		w.more++
	}
}

// lint finds what p, decoded from root, silently leaves out.
func (p *Pipeline) lint(root *yaml.Node) []string {
	if len(root.Content) == 0 {
		return nil
	}
	w := &warnings{}
	doc := root.Content[0]
	w.unknownKeys(doc, reflect.TypeFor[Pipeline](), "")

	on := child(doc, "on")
	for _, ev := range []string{"push", "pull_request"} {
		if n := child(on, ev); n != nil && n.Tag == "!!null" {
			w.add(n, "%q in \"on\" has no value, so it starts nothing: write %s: {}", ev, ev)
		}
	}
	w.matrixRefs(child(doc, "env"), "env", func(key string) bool {
		for _, j := range p.Jobs {
			if _, ok := j.Matrix[key]; ok {
				return true
			}
		}
		return false
	})
	jobs := child(doc, "jobs")
	for _, key := range p.JobOrder() {
		n, j := child(jobs, key), p.Jobs[key]
		where := "job \"" + clip(key) + "\""
		if j.If != "" && j.If != "always" {
			w.add(child(n, "if"), "%s: \"if: %s\" is not supported, only \"if: always\" is", where, clip(j.If))
		}
		w.matrixRefs(n, where, func(key string) bool { _, ok := j.Matrix[key]; return ok })
		if a := child(n, "artifacts"); a != nil {
			for _, s := range scalars(a) {
				if exprRe.MatchString(s.Value) {
					w.add(s, "%s: ${{ … }} is not replaced in artifacts", where)
				}
			}
		}
	}
	if w.more > 0 {
		w.list = append(w.list, fmt.Sprintf("and %d more", w.more))
	}
	return w.list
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

// unknownKeys walks n along the type it was decoded into. (KnownFields of
// yaml.Decoder stops at types with an UnmarshalYAML method.)
func (w *warnings) unknownKeys(n *yaml.Node, t reflect.Type, where string) {
	n = target(n)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t.Kind() == reflect.Slice && n.Kind == yaml.SequenceNode:
		for _, c := range n.Content {
			w.unknownKeys(c, t.Elem(), where)
		}
	case t.Kind() == reflect.Map && n.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Tag == "!!merge" {
				w.merged(v, t, where)
				continue
			}
			w.unknownKeys(v, t.Elem(), where+"."+clip(k.Value))
		}
	case t.Kind() == reflect.Struct && n.Kind == yaml.MappingNode:
		fields := map[string]reflect.Type{}
		for i := range t.NumField() {
			if name := t.Field(i).Tag.Get("yaml"); name != "" && name != "-" {
				fields[name] = t.Field(i).Type
			}
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			switch ft, ok := fields[k.Value]; {
			case k.Tag == "!!merge":
				w.merged(v, t, where)
			case ok:
				w.unknownKeys(v, ft, strings.TrimPrefix(where+"."+k.Value, "."))
			case where == "" && strings.HasPrefix(k.Value, "x-"):
				// a place for anchors
			case where == "":
				w.add(k, "unknown key \"%s\"", clip(k.Value))
			default:
				w.add(k, "unknown key \"%s\" in %s", clip(k.Value), where)
			}
		}
	}
}

// merged handles the value of "<<": a mapping, or a list of them.
func (w *warnings) merged(n *yaml.Node, t reflect.Type, where string) {
	if n = target(n); n.Kind == yaml.SequenceNode {
		for _, c := range n.Content {
			w.unknownKeys(c, t, where)
		}
		return
	}
	w.unknownKeys(n, t, where)
}

// matrixRefs reports ${{ matrix.x }} without such a matrix key: the text would
// reach the job as it is.
func (w *warnings) matrixRefs(n *yaml.Node, where string, known func(string) bool) {
	for _, s := range scalars(n) {
		for _, m := range exprRe.FindAllStringSubmatch(s.Value, -1) {
			if m[1] == "matrix" && !known(m[2]) {
				w.add(s, "%s: there is no matrix value \"%s\"", where, clip(m[2]))
			}
		}
	}
}

// target follows an alias to its anchor.
func target(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// child returns the value of key in a mapping, or nil. A key of the mapping
// itself wins over one it merges, and an earlier merge over a later one.
func child(n *yaml.Node, key string) *yaml.Node {
	if n == nil {
		return nil
	}
	n = target(n)
	if n.Kind != yaml.MappingNode {
		return nil
	}
	var merge *yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Tag == "!!merge" {
			merge = target(n.Content[i+1])
		} else if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	if merge != nil && merge.Kind == yaml.SequenceNode {
		for _, c := range merge.Content {
			if v := child(c, key); v != nil {
				return v
			}
		}
		return nil
	}
	return child(merge, key)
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
