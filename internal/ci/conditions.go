package ci

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// Deliberately small grammar. No shell, interpolation or regexes supplied by
// the author. Lint and dispatch parse exactly the same expressions.
var comparison = regexp.MustCompile(`^(ref|event|needs\.([a-zA-Z0-9_.-]+)\.result)\s*(==|!=)\s*('[^']+'|"[^"]+")$`)

type results struct {
	run                  *store.Run
	deps                 map[string]string
	failed, unsuccessful bool
}

func (r results) matches(expr string, needs []string) (bool, error) {
	if len(expr) > 512 {
		return false, fmt.Errorf("if expression exceeds 512 bytes")
	}
	return r.evaluate(expr, needs, false)
}

func (r results) evaluate(expr string, needs []string, step bool) (bool, error) {
	if expr == "" {
		return true, nil
	}
	match, explicitResult := true, step
	for term := range strings.SplitSeq(expr, "&&") {
		term = strings.TrimSpace(term)
		switch term {
		case "always":
			explicitResult = true
		case "success":
			match = match && !r.unsuccessful
		case "failure", "on_failure":
			explicitResult = true
			match = match && r.failed
		default:
			m := comparison.FindStringSubmatch(term)
			if m == nil {
				return false, fmt.Errorf("invalid if expression %q", clip(term))
			}
			value := m[4][1 : len(m[4])-1]
			var actual string
			switch m[1] {
			case "ref":
				actual = r.run.Ref
			case "event":
				if !slices.Contains([]string{"push", "pull_request", "manual", "tag", "schedule", "child", "pipeline"}, value) {
					return false, fmt.Errorf("unknown event %q", clip(value))
				}
				actual = r.run.Trigger
			default:
				if !slices.Contains(needs, m[2]) || !store.IsTerminal(value) {
					return false, fmt.Errorf("invalid dependency or result in %q", clip(term))
				}
				explicitResult = true
				actual = r.deps[m[2]]
			}
			match = match && ((actual == value) == (m[3] == "=="))
		}
	}
	return match && (explicitResult || !r.unsuccessful), nil
}

func allowedFailure(j *store.Job) bool {
	if j.Status != store.StatusFailure {
		return false
	}
	var flags struct {
		Allow bool `json:"allow_failure"`
	}
	return json.Unmarshal([]byte(j.Spec), &flags) == nil && flags.Allow
}

// For a matrix, report the worst result across its cells. An allowed
// failure remains visible on the job but satisfies dependencies.
func dependencyResults(run *store.Run, needs []string, byKey map[string][]*store.Job) (results, bool) {
	r := results{run: run, deps: map[string]string{}}
	rank := map[string]int{store.StatusSuccess: 1, store.StatusSkipped: 2, store.StatusCancelled: 3, store.StatusFailure: 4, store.StatusError: 5}
	for _, key := range needs {
		if len(byKey[key]) == 0 {
			return r, false
		}
		for _, dep := range byKey[key] {
			if !store.IsTerminal(dep.Status) {
				return r, false
			}
			status := dep.Status
			if allowedFailure(dep) {
				status = store.StatusSuccess
			}
			if rank[status] > rank[r.deps[key]] {
				r.deps[key] = status
			}
			r.failed = r.failed || status == store.StatusFailure || status == store.StatusError
			r.unsuccessful = r.unsuccessful || status != store.StatusSuccess
		}
	}
	return r, true
}

// FilterSteps evaluates step predicates on the server before issuing credentials.
func (o *Orchestrator) FilterSteps(ctx context.Context, run *store.Run, spec *JobSpec) error {
	if !slices.ContainsFunc(spec.Steps, func(s Step) bool { return s.If != "" }) {
		return nil
	}
	byKey := map[string][]*store.Job{}
	if len(spec.Needs) > 0 {
		jobs, err := o.Store.Jobs(ctx, run.ID)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			byKey[j.Key] = append(byKey[j.Key], j)
		}
	}
	res, ready := dependencyResults(run, spec.Needs, byKey)
	if !ready {
		return fmt.Errorf("job dependencies are not ready")
	}
	steps := spec.Steps[:0]
	// A step inherits its job’s permission to run after failure.
	for _, s := range spec.Steps {
		ok, err := res.evaluate(s.If, spec.Needs, true)
		if err != nil {
			return err
		}
		if ok {
			steps = append(steps, s)
		}
	}
	spec.Steps = steps
	return nil
}

func (j *Job) checkControls() error {
	r := results{run: &store.Run{}}
	if _, err := r.matches(j.If, j.Needs); err != nil {
		return err
	}
	for _, s := range j.Steps {
		if _, err := r.matches(s.If, j.Needs); err != nil {
			return err
		}
		if s.Timeout != "" {
			d, err := time.ParseDuration(s.Timeout)
			if err != nil || d <= 0 || d > MaxJobTimeout {
				return fmt.Errorf("invalid step timeout %q", s.Timeout)
			}
		}
	}
	if len(j.Include)+len(j.Exclude) > MaxMatrixCells {
		return fmt.Errorf("too many matrix rules")
	}
	for _, rules := range [][]map[string]string{j.Include, j.Exclude} {
		for _, rule := range rules {
			if len(rule) == 0 {
				return fmt.Errorf("empty matrix rule")
			}
			for k, v := range rule {
				if _, ok := j.Matrix[k]; !ok || strings.ContainsRune(v, 0) {
					return fmt.Errorf("invalid matrix rule for %q", k)
				}
			}
		}
	}
	for _, cell := range j.Include {
		if len(cell) != len(j.Matrix) {
			return fmt.Errorf("include must specify all matrix keys")
		}
	}
	for _, rule := range j.Exclude {
		for k, v := range rule {
			if !slices.Contains(j.Matrix[k], v) {
				return fmt.Errorf("unknown matrix value %q in exclude", v)
			}
		}
	}
	if n := len(j.cells()); n == 0 || n > MaxMatrixCells {
		return fmt.Errorf("matrix must produce 1 to %d cells", MaxMatrixCells)
	}
	return nil
}

func (j *Job) cells() []map[string]string {
	cells := matrixCells(j.Matrix)
	if len(j.Exclude) > 0 {
		cells = slices.DeleteFunc(cells, func(cell map[string]string) bool {
			for _, rule := range j.Exclude {
				if matchesCell(cell, rule) {
					return true
				}
			}
			return false
		})
	}
	for _, extra := range j.Include {
		if !slices.ContainsFunc(cells, func(cell map[string]string) bool { return matchesCell(cell, extra) }) {
			cells = append(cells, extra)
		}
	}
	return cells
}

func matchesCell(cell, rule map[string]string) bool {
	for k, v := range rule {
		if cell[k] != v {
			return false
		}
	}
	return true
}
