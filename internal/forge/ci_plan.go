package forge

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// LintRawPipeline validates raw uncommitted pipeline YAML on behalf of actor
// (must have read access to r). External includes are not resolved for raw
// uncommitted snippets.
func (f *Forge) LintRawPipeline(ctx context.Context, actor *store.User, r *store.Repo, data []byte) (*ci.Pipeline, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, f.refused(ctx, actor, r)
	}
	if len(data) > 1<<20 {
		return nil, fmt.Errorf("pipeline YAML exceeds 1 MiB")
	}
	return ci.Parse(data)
}

// PlanPipelines runs a dry-run execution plan for either raw uncommitted YAML
// (when req.YAML is non-empty) or all pipeline files at ref (defaulting to
// r.DefaultBranch), annotating each non-skipped runnable job with eligible
// runner counts and capability notes.
func (f *Forge) PlanPipelines(ctx context.Context, actor *store.User, r *store.Repo, ref string, req ci.PlanRequest) ([]ci.PipelinePlan, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, f.refused(ctx, actor, r)
	}
	if req.Ref == "" {
		if ref != "" {
			req.Ref = ref
		} else {
			req.Ref = r.DefaultBranch
		}
	}
	if req.Event == "" {
		req.Event = "push"
	}

	// whoever can't read the variables could ask for them with a condition
	if f.AccessLevel(ctx, actor, r) >= store.AccessWrite {
		var err error
		if req.Variables, err = f.repoVariables(ctx, r); err != nil {
			return nil, err
		}
	} else {
		req.HideVariables = true
	}

	var plans []ci.PipelinePlan
	if strings.TrimSpace(req.YAML) != "" {
		p, err := f.LintRawPipeline(ctx, actor, r, []byte(req.YAML))
		if err != nil {
			return []ci.PipelinePlan{{File: "<stdin>", Error: err.Error()}}, nil
		}
		plans = append(plans, ci.Plan("<stdin>", p, req))
	} else {
		g := f.Git(r)
		_, sha, err := f.FindRef(ctx, r, ref)
		if err != nil {
			return nil, err
		}
		pipes, errs := f.CI.LintPipelines(ctx, g, sha)
		for _, file := range slices.Sorted(maps.Keys(pipes)) {
			p := pipes[file]
			if req.Pipeline != "" && req.Pipeline != file && req.Pipeline != p.Name {
				continue
			}
			plans = append(plans, ci.Plan(file, p, req))
		}
		for _, file := range slices.Sorted(maps.Keys(errs)) {
			if req.Pipeline != "" && req.Pipeline != file {
				continue
			}
			plans = append(plans, ci.PipelinePlan{File: file, Error: errs[file].Error()})
		}
	}

	// Annotate runnable jobs with eligible online runners.
	runners, _ := f.Store.Runners(ctx)
	for pi := range plans {
		for ji := range plans[pi].Jobs {
			job := &plans[pi].Jobs[ji]
			if job.Status == store.StatusSkipped || job.Trigger != nil {
				continue
			}
			eligible, note := f.eligibleRunnersForPlan(r, runners, job)
			job.EligibleRunners = eligible
			job.RunnerNote = note
		}
	}
	return plans, nil
}

func (f *Forge) eligibleRunnersForPlan(r *store.Repo, runners []*store.Runner, job *ci.PlannedJob) (int, string) {
	if len(runners) == 0 {
		return 0, "no runners registered"
	}
	needServices := slices.Contains(job.RequiredFeatures, ci.FeatureServices)
	eligible := 0
	var offline, disabled, wrongExec, wrongRepo int
	for _, rn := range runners {
		if !hasLabels(rn, job.Labels) {
			continue
		}
		if needServices && !rn.SupportsServices() {
			wrongExec++
			continue
		}
		if !f.serves(rn, r.FullName()) {
			wrongRepo++
			continue
		}
		if !rn.Enabled || rn.Draining {
			disabled++
			continue
		}
		if !rn.Online() {
			offline++
			continue
		}
		eligible++
	}
	if eligible > 0 {
		return eligible, ""
	}
	switch {
	case offline > 0:
		return 0, "matching runners are offline"
	case disabled > 0:
		return 0, "matching runners are disabled"
	case wrongExec > 0:
		return 0, "requires a docker runner for services"
	case wrongRepo > 0:
		return 0, "matching runners do not serve this repository"
	default:
		if len(job.Labels) > 0 {
			return 0, "no runner matches labels: " + strings.Join(job.Labels, ", ")
		}
		return 0, "no eligible runner"
	}
}

// RepoSchedules returns active scheduled pipelines on r's default branch along
// with each schedule's next firing time.
func (f *Forge) RepoSchedules(ctx context.Context, actor *store.User, r *store.Repo) ([]ci.ScheduleInfo, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, f.refused(ctx, actor, r)
	}
	rs, err := f.Store.RepoSchedulesByRepo(ctx, r.ID)
	if err != nil {
		if err == store.ErrNotFound {
			// Lazily parse if the repo has not yet been indexed.
			_ = f.indexSchedules(ctx, r)
			rs, err = f.Store.RepoSchedulesByRepo(ctx, r.ID)
			if err != nil {
				return nil, nil
			}
		} else {
			return nil, err
		}
	}
	now := time.Now()
	out := make([]ci.ScheduleInfo, 0, len(rs.Schedules))
	for _, sc := range rs.Schedules {
		info := ci.ScheduleInfo{File: sc.File, Cron: sc.Cron, Timezone: sc.Timezone}
		if parsed, perr := ci.NewSchedule(sc.Cron, sc.Timezone); perr == nil {
			if next := parsed.Next(now); !next.IsZero() {
				info.NextAt = &next
			}
		}
		out = append(out, info)
	}
	return out, nil
}
