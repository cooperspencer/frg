package ci

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// PlanRequest describes a hypothetical event for dry-run pipeline planning.
type PlanRequest struct {
	Event        string            `json:"event"` // push | pull_request | manual | tag | schedule | child | pipeline
	Ref          string            `json:"ref"`   // branch, tag, or full refs/...
	BaseBranch   string            `json:"base_branch,omitempty"`
	ChangedFiles []string          `json:"changed_files,omitempty"`
	Inputs       map[string]string `json:"inputs,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Pipeline     string            `json:"pipeline,omitempty"` // optional filter
	YAML         string            `json:"yaml,omitempty"`     // optional raw uncommitted pipeline YAML
	// Variables are those of the repository and its owner. The server fills
	// them in; HideVariables says instead that the caller may not know them.
	Variables     map[string]string `json:"-"`
	HideVariables bool              `json:"-"`
}

// PipelinePlan is the resolved dry-run execution plan for one pipeline file.
type PipelinePlan struct {
	File        string               `json:"file"`
	Name        string               `json:"name"`
	Version     int                  `json:"version,omitempty"`
	Matched     bool                 `json:"matched"`
	SkipReason  string               `json:"skip_reason,omitempty"`
	Error       string               `json:"error,omitempty"`
	Stages      []string             `json:"stages,omitempty"`
	Timeout     string               `json:"timeout,omitempty"`
	Concurrency *Concurrency         `json:"concurrency,omitempty"`
	Inputs      map[string]InputSpec `json:"inputs,omitempty"`
	ResolvedIn  map[string]string    `json:"resolved_inputs,omitempty"`
	Warnings    []string             `json:"warnings,omitempty"`
	Jobs        []PlannedJob         `json:"jobs,omitempty"`
}

// PlannedJob is one expanded job in a dry-run execution plan.
type PlannedJob struct {
	Key              string            `json:"key"`
	Name             string            `json:"name"`
	Stage            string            `json:"stage,omitempty"`
	Depth            int               `json:"depth"`
	Needs            []string          `json:"needs,omitempty"`
	Status           string            `json:"status"` // queued | blocked | manual | delayed | skipped
	Reason           string            `json:"reason,omitempty"`
	Labels           []string          `json:"labels,omitempty"`
	RequiredFeatures []string          `json:"required_features,omitempty"`
	Image            string            `json:"image,omitempty"`
	When             string            `json:"when,omitempty"`
	Delay            string            `json:"delay,omitempty"`
	AllowFailure     bool              `json:"allow_failure,omitempty"`
	Interruptible    bool              `json:"interruptible"`
	ResourceGroup    string            `json:"resource_group,omitempty"`
	Environment      string            `json:"environment,omitempty"`
	Trigger          *JobTrigger       `json:"trigger,omitempty"`
	Matrix           map[string]string `json:"matrix,omitempty"`
	ParallelIndex    int               `json:"parallel_index,omitempty"`
	ParallelTotal    int               `json:"parallel_total,omitempty"`
	EligibleRunners  int               `json:"eligible_runners,omitempty"`
	RunnerNote       string            `json:"runner_note,omitempty"`
}

// Plan simulates pipeline matching, input validation, stage/DAG dependency
// resolution, and job conditions without creating database state or running
// any workload.
func Plan(file string, p *Pipeline, req PlanRequest) PipelinePlan {
	name := pipelineName(file, p)
	out := PipelinePlan{
		File:        file,
		Name:        name,
		Version:     p.Version,
		Stages:      slices.Clone(p.Stages),
		Timeout:     p.Timeout,
		Concurrency: p.Concurrency,
		Inputs:      p.Inputs,
		Warnings:    slices.Clone(p.Warnings),
	}
	kind := strings.TrimSpace(req.Event)
	if kind == "" {
		kind = "push"
	}
	ref := strings.TrimSpace(req.Ref)
	if ref != "" && !strings.HasPrefix(ref, "refs/") {
		if kind == "tag" {
			ref = "refs/tags/" + ref
		} else {
			ref = "refs/heads/" + ref
		}
	}

	ev := Event{
		Kind:         kind,
		Ref:          ref,
		BaseBranch:   req.BaseBranch,
		ChangedFiles: req.ChangedFiles,
	}
	if (kind == "manual" || kind == "pipeline") && req.Pipeline != "" && matchPipelineOnly(req.Pipeline, file, name) {
		out.Matched = true
	} else {
		out.Matched = p.Matches(ev)
	}
	if !out.Matched {
		out.SkipReason = fmt.Sprintf("trigger %q on %q does not match pipeline `on:` rules", kind, ref)
		return out
	}

	resolvedIn, err := p.ResolveInputStrings(req.Inputs)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.ResolvedIn = resolvedIn

	var inputsJSON string
	if len(resolvedIn) > 0 {
		if b, merr := json.Marshal(resolvedIn); merr == nil {
			inputsJSON = string(b)
		}
	}
	simRun := &store.Run{
		Pipeline:   name,
		File:       file,
		Trigger:    kind,
		Ref:        ref,
		InputsJSON: inputsJSON,
	}

	specs := p.Expand(name)
	depths := computeSpecDepths(specs)

	if req.HideVariables && slices.ContainsFunc(specs, func(s JobSpec) bool { return usesVariables(s.Condition) }) {
		out.Warnings = append(out.Warnings, "conditions don't consider the variables in the settings, which only people with write access can see")
	}

	// Track predicted key-level outcomes to cascade skips cleanly in topological order.
	statusByKey := map[string]string{}
	// Sort indices by depth (stable) so upstream keys are decided before dependents.
	order := make([]int, len(specs))
	for i := range specs {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if depths[specs[a].Key] != depths[specs[b].Key] {
			return depths[specs[a].Key] - depths[specs[b].Key]
		}
		return a - b
	})

	planned := make([]PlannedJob, len(specs))
	for _, idx := range order {
		s := specs[idx]
		env := withDefaults(s.Env, req.Variables)
		for k, v := range req.Env {
			if ValidEnvName(k) == nil {
				env[k] = v
			}
		}
		for k, v := range resolvedIn {
			env[inputEnvKey(k)] = v
		}

		pj := PlannedJob{
			Key:              s.Key,
			Name:             s.Name,
			Stage:            s.Stage,
			Depth:            depths[s.Key],
			Needs:            slices.Clone(s.Needs),
			Labels:           slices.Clone(s.Labels),
			RequiredFeatures: s.RequiredFeatures(),
			Image:            s.Image,
			When:             s.When,
			AllowFailure:     s.AllowFailure,
			Interruptible:    s.Interruptible,
			ResourceGroup:    s.ResourceGroup,
			Environment:      s.Environment,
			Trigger:          s.Trigger,
			Matrix:           maps.Clone(s.Matrix),
			ParallelIndex:    s.ParallelIndex,
			ParallelTotal:    s.ParallelTotal,
		}
		if s.Delay > 0 {
			pj.Delay = s.Delay.String()
		}

		// Evaluate dependency state & conditions assuming non-skipped upstream jobs succeed.
		deps := map[string]string{}
		unsuccessful := false
		for _, dep := range s.Needs {
			if statusByKey[dep] == store.StatusSkipped {
				deps[dep] = store.StatusSkipped
				unsuccessful = true
			} else {
				deps[dep] = store.StatusSuccess
			}
		}
		r := results{
			run:          simRun,
			deps:         deps,
			env:          env,
			inputs:       resolvedIn,
			unsuccessful: unsuccessful,
		}

		switch {
		case s.When == "never":
			pj.Status = store.StatusSkipped
			pj.Reason = "when: never"
		case len(s.Paths) > 0 && (kind == "push" || kind == "pull_request") && len(req.ChangedFiles) > 0 && !anyPathMatches(s.Paths, req.ChangedFiles):
			pj.Status = store.StatusSkipped
			pj.Reason = "changed paths did not match job paths"
		default:
			ok, cerr := r.matches(s.Condition, s.Needs)
			if cerr != nil {
				pj.Status = store.StatusSkipped
				pj.Reason = cerr.Error()
			} else if !ok || (s.Condition == "" && unsuccessful && !s.Always) {
				pj.Status = store.StatusSkipped
				if unsuccessful {
					pj.Reason = "dependency skipped"
				} else {
					pj.Reason = "condition did not match: " + s.Condition
				}
			} else if s.When == "manual" {
				pj.Status = store.StatusManual
				pj.Reason = "waits for manual start"
			} else if s.Delay > 0 {
				pj.Status = store.StatusDelayed
				pj.Reason = "delayed by " + s.Delay.String()
			} else if len(s.Needs) > 0 {
				pj.Status = store.StatusBlocked
				pj.Reason = "waits for: " + strings.Join(s.Needs, ", ")
			} else {
				pj.Status = store.StatusQueued
			}
		}

		if prev, exists := statusByKey[s.Key]; !exists || prev == store.StatusSkipped {
			statusByKey[s.Key] = pj.Status
		}
		planned[idx] = pj
	}
	out.Jobs = planned
	return out
}

func computeSpecDepths(specs []JobSpec) map[string]int {
	byKey := map[string][]string{}
	for _, s := range specs {
		if _, ok := byKey[s.Key]; !ok {
			byKey[s.Key] = s.Needs
		}
	}
	depths := map[string]int{}
	var visit func(k string) int
	visit = func(k string) int {
		if d, ok := depths[k]; ok {
			return d
		}
		d := 0
		for _, dep := range byKey[k] {
			if nd := visit(dep) + 1; nd > d {
				d = nd
			}
		}
		depths[k] = d
		return d
	}
	for k := range byKey {
		visit(k)
	}
	return depths
}

// ScheduleInfo describes a parsed pipeline schedule and its next firing time.
type ScheduleInfo struct {
	File     string     `json:"file"`
	Cron     string     `json:"cron"`
	Timezone string     `json:"timezone,omitempty"`
	NextAt   *time.Time `json:"next_at,omitempty"`
}
