package ci

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/cooperspencer/frg/internal/store"
)

// Safe, deterministic boolean expression engine for job and step `if:`
// conditions. No shell execution, no arbitrary regexes (uses bounded GlobMatch),
// capped at 512 bytes and nesting depth 16.
//
// Grammar:
//   expr   := orExpr
//   orExpr := andExpr ( '||' andExpr )*
//   andExpr:= notExpr ( '&&' notExpr )*
//   notExpr:= '!' notExpr | primary
//   primary:= '(' expr ')'
//           | 'always' | 'success' | 'failure' | 'on_failure'
//           | ident ( '==' | '!=' | '~=' ) stringLiteral
//
// Supported identifiers:
//   ref, branch, tag, event, needs.<job>.result, env.<NAME>, var.<NAME>, inputs.<name>

const maxExprDepth = 16

type results struct {
	run                  *store.Run
	deps                 map[string]string
	env                  map[string]string
	inputs               map[string]string
	failed, unsuccessful bool
}

func runInputsMap(run *store.Run) map[string]string {
	if run == nil || run.InputsJSON == "" {
		return nil
	}
	var m map[string]string
	if json.Unmarshal([]byte(run.InputsJSON), &m) != nil {
		return nil
	}
	return m
}

func (r results) matches(expr string, needs []string) (bool, error) {
	if len(expr) > 512 {
		return false, fmt.Errorf("if expression exceeds 512 bytes")
	}
	return r.evaluate(expr, needs, false)
}

func (r results) evaluate(expr string, needs []string, step bool) (bool, error) {
	if strings.TrimSpace(expr) == "" {
		return true, nil
	}
	if len(expr) > 512 {
		return false, fmt.Errorf("if expression exceeds 512 bytes")
	}
	p := exprParser{
		src:            expr,
		r:              r,
		needs:          needs,
		explicitResult: step,
	}
	val, err := p.parseOr(0)
	if err != nil {
		return false, err
	}
	p.skipSpace()
	if p.pos < len(p.src) {
		return false, fmt.Errorf("invalid if expression near %q", clip(p.src[p.pos:]))
	}
	return val && (p.explicitResult || !r.unsuccessful), nil
}

// isPureStepLifecycle reports whether expr only inspects step lifecycle
// keywords (`always`, `success`, `failure`, `on_failure`) without referencing
// upstream `needs`, `ref`, `event`, `env`, or `inputs`.
func isPureStepLifecycle(expr string) string {
	switch strings.TrimSpace(expr) {
	case "always":
		return "always"
	case "failure", "on_failure":
		return "failure"
	case "success":
		return "success"
	default:
		return ""
	}
}

type exprParser struct {
	src            string
	pos            int
	r              results
	needs          []string
	explicitResult bool
}

func (p *exprParser) skipSpace() {
	for p.pos < len(p.src) && unicode.IsSpace(rune(p.src[p.pos])) {
		p.pos++
	}
}

func (p *exprParser) consume(lit string) bool {
	p.skipSpace()
	if strings.HasPrefix(p.src[p.pos:], lit) {
		p.pos += len(lit)
		return true
	}
	return false
}

func (p *exprParser) parseOr(depth int) (bool, error) {
	if depth > maxExprDepth {
		return false, fmt.Errorf("if expression exceeds maximum nesting depth")
	}
	lhs, err := p.parseAnd(depth)
	if err != nil {
		return false, err
	}
	for p.consume("||") {
		rhs, err := p.parseAnd(depth)
		if err != nil {
			return false, err
		}
		lhs = lhs || rhs
	}
	return lhs, nil
}

func (p *exprParser) parseAnd(depth int) (bool, error) {
	lhs, err := p.parseNot(depth)
	if err != nil {
		return false, err
	}
	for p.consume("&&") {
		rhs, err := p.parseNot(depth)
		if err != nil {
			return false, err
		}
		lhs = lhs && rhs
	}
	return lhs, nil
}

func (p *exprParser) parseNot(depth int) (bool, error) {
	p.skipSpace()
	if p.pos < len(p.src) && p.src[p.pos] == '!' && !strings.HasPrefix(p.src[p.pos:], "!=") {
		p.pos++
		v, err := p.parseNot(depth + 1)
		if err != nil {
			return false, err
		}
		return !v, nil
	}
	return p.parsePrimary(depth)
}

func (p *exprParser) parsePrimary(depth int) (bool, error) {
	p.skipSpace()
	if p.pos >= len(p.src) {
		return false, fmt.Errorf("unexpected end of if expression")
	}
	if p.src[p.pos] == '(' {
		p.pos++
		v, err := p.parseOr(depth + 1)
		if err != nil {
			return false, err
		}
		if !p.consume(")") {
			return false, fmt.Errorf("unclosed '(' in if expression")
		}
		return v, nil
	}
	start := p.pos
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' {
			p.pos++
		} else {
			break
		}
	}
	ident := p.src[start:p.pos]
	if ident == "" {
		return false, fmt.Errorf("invalid if expression %q", clip(p.src[start:]))
	}
	switch ident {
	case "always":
		p.explicitResult = true
		return true, nil
	case "success":
		return !p.r.unsuccessful, nil
	case "failure", "on_failure":
		p.explicitResult = true
		return p.r.failed, nil
	}

	p.skipSpace()
	var op string
	switch {
	case strings.HasPrefix(p.src[p.pos:], "=="):
		op = "=="
		p.pos += 2
	case strings.HasPrefix(p.src[p.pos:], "!="):
		op = "!="
		p.pos += 2
	case strings.HasPrefix(p.src[p.pos:], "~="):
		op = "~="
		p.pos += 2
	default:
		return false, fmt.Errorf("invalid if expression %q", clip(ident))
	}

	p.skipSpace()
	if p.pos >= len(p.src) || (p.src[p.pos] != '\'' && p.src[p.pos] != '"') {
		return false, fmt.Errorf("expected quoted string after %s in if expression", op)
	}
	quote := p.src[p.pos]
	p.pos++
	valStart := p.pos
	for p.pos < len(p.src) && p.src[p.pos] != quote {
		p.pos++
	}
	if p.pos >= len(p.src) {
		return false, fmt.Errorf("unterminated string literal in if expression")
	}
	value := p.src[valStart:p.pos]
	p.pos++ // closing quote

	var actual string
	switch {
	case ident == "ref":
		if p.r.run != nil {
			actual = p.r.run.Ref
		}
	case ident == "branch":
		if p.r.run != nil {
			if b, ok := strings.CutPrefix(p.r.run.Ref, "refs/heads/"); ok {
				actual = b
			}
		}
	case ident == "tag":
		if p.r.run != nil {
			if tg, ok := strings.CutPrefix(p.r.run.Ref, "refs/tags/"); ok {
				actual = tg
			}
		}
	case ident == "event":
		if op != "~=" && !slices.Contains([]string{"push", "pull_request", "manual", "tag", "schedule", "child", "pipeline"}, value) {
			return false, fmt.Errorf("unknown event %q", clip(value))
		}
		if p.r.run != nil {
			actual = p.r.run.Trigger
		}
	case strings.HasPrefix(ident, "needs.") && strings.HasSuffix(ident, ".result"):
		dep := strings.TrimSuffix(strings.TrimPrefix(ident, "needs."), ".result")
		if dep == "" || !slices.Contains(p.needs, dep) || (op != "~=" && !store.IsTerminal(value)) {
			return false, fmt.Errorf("invalid dependency or result in %q", clip(ident+" "+op+" '"+value+"'"))
		}
		p.explicitResult = true
		actual = p.r.deps[dep]
	case strings.HasPrefix(ident, "env."):
		k := strings.TrimPrefix(ident, "env.")
		if ValidEnvName(k) != nil {
			return false, fmt.Errorf("invalid env variable %q in if expression", clip(k))
		}
		actual = p.r.env[k]
	case strings.HasPrefix(ident, "var."):
		k := strings.TrimPrefix(ident, "var.")
		if ValidEnvName(k) != nil {
			return false, fmt.Errorf("invalid variable %q in if expression", clip(k))
		}
		actual = p.r.env[k]
	case strings.HasPrefix(ident, "inputs."):
		k := strings.TrimPrefix(ident, "inputs.")
		if k == "" || ValidEnvName(inputEnvKey(k)) != nil {
			return false, fmt.Errorf("invalid input %q in if expression", clip(k))
		}
		if v, ok := p.r.inputs[k]; ok {
			actual = v
		} else {
			actual = p.r.env[inputEnvKey(k)]
		}
	default:
		return false, fmt.Errorf("unknown identifier %q in if expression", clip(ident))
	}

	switch op {
	case "==":
		return actual == value, nil
	case "!=":
		return actual != value, nil
	case "~=":
		return globMatch(value, actual), nil
	default:
		return false, fmt.Errorf("unsupported operator %q", op)
	}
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
	r := results{run: run, deps: map[string]string{}, inputs: runInputsMap(run)}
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

// runVariables are the variables of a run's repository and owner, read when a
// condition needs them: most don't.
type runVariables struct {
	o    *Orchestrator
	run  *store.Run
	vars map[string]string
}

func (o *Orchestrator) runVariables(run *store.Run) *runVariables {
	return &runVariables{o: o, run: run}
}

// under is env with the variables that it doesn't set itself, if cond looks at
// any.
func (v *runVariables) under(ctx context.Context, env map[string]string, cond string) (map[string]string, error) {
	if v.o.Variables == nil || !usesVariables(cond) {
		return env, nil
	}
	if v.vars == nil {
		vars, err := v.o.Variables(ctx, v.run)
		if err != nil {
			return nil, err
		}
		if vars == nil {
			vars = map[string]string{}
		}
		v.vars = vars
	}
	return withDefaults(env, v.vars), nil
}

func usesVariables(cond string) bool {
	return strings.Contains(cond, "env.") || strings.Contains(cond, "var.")
}

func withDefaults(env, defaults map[string]string) map[string]string {
	out := make(map[string]string, len(env)+len(defaults))
	maps.Copy(out, defaults)
	maps.Copy(out, env)
	return out
}

// FilterSteps evaluates upstream/pipeline step predicates on the server before
// issuing credentials, while preserving pure step-level lifecycle conditions
// (`always`, `failure`/`on_failure`, `success`) so the runner can run cleanup
// steps after an earlier step in the same job fails.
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
	vars := o.runVariables(run)
	steps := spec.Steps[:0]
	// A step inherits its job’s permission to run after failure.
	for _, s := range spec.Steps {
		if life := isPureStepLifecycle(s.If); life != "" {
			if life == "failure" && res.failed {
				// Upstream failure already satisfied this step; run normally on runner.
				s.If = ""
			} else {
				// Defer to runner so it evaluates against earlier steps in this job.
				s.If = life
			}
			steps = append(steps, s)
			continue
		}
		var err error
		if res.env, err = vars.under(ctx, spec.Env, s.If); err != nil {
			return err
		}
		ok, err := res.evaluate(s.If, spec.Needs, true)
		if err != nil {
			return err
		}
		if ok {
			s.If = "" // already satisfied on server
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
	if j.Parallel < 0 || j.Parallel > MaxMatrixCells {
		return fmt.Errorf("parallel must be between 1 and %d", MaxMatrixCells)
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
	n := len(j.cells())
	mult := max(1, j.Parallel)
	if n == 0 || n > MaxMatrixCells || n*mult > MaxMatrixCells {
		return fmt.Errorf("matrix/parallel must produce 1 to %d cells", MaxMatrixCells)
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
