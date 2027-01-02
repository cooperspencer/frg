package forge

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

const (
	DefaultAnalyticsDays = 30
	MaxAnalyticsDays     = 365
	maxAnalyticsRuns     = 2000 // the newest ones count
	maxAnalyticsRows     = 50   // pipelines and jobs listed
)

// AnalyticsQuery says which finished runs to analyze.
type AnalyticsQuery struct {
	Days     int    // calendar days up to today, 0 = DefaultAnalyticsDays
	Ref      string // branch or full ref, without runs of pull requests; "" = everything
	Pipeline string
}

// PipelineAnalytics sums up the finished runs of a repository.
type PipelineAnalytics struct {
	Days      int             `json:"days"`
	Ref       string          `json:"ref,omitempty"`
	Pipeline  string          `json:"pipeline,omitempty"`
	Since     time.Time       `json:"since"`     // of the oldest run that could count
	Truncated bool            `json:"truncated"` // there were more runs: only the newest count
	Total     RunStats        `json:"total"`
	Pipelines []PipelineStats `json:"pipelines"` // those with most runs first
	Jobs      []JobStats      `json:"jobs"`      // those that used runners longest first
	Daily     []DayStats      `json:"daily"`     // every day, oldest first
}

// RunStats are about runs. Durations are in seconds, nil if there is none.
type RunStats struct {
	Runs      int `json:"runs"`
	Passed    int `json:"passed"`
	Failed    int `json:"failed"`
	Cancelled int `json:"cancelled"`
	// of passed runs (failures end early), from the first job to the last;
	// without those that waited for a person or were repeated by hand
	Median *int64 `json:"median_seconds"`
	P95    *int64 `json:"p95_seconds"`
	// until the first job started, without repeated runs
	Wait          *int64 `json:"median_wait_seconds"`
	RunnerSeconds int64  `json:"runner_seconds"` // of all attempts of all jobs
}

type PipelineStats struct {
	Name string `json:"name"`
	RunStats
}

// JobStats are about the attempts of a job, each matrix cell on its own.
type JobStats struct {
	Pipeline string `json:"pipeline"`
	Name     string `json:"name"`
	Attempts int    `json:"attempts"` // that passed or failed
	Failed   int    `json:"failed"`
	// runs in which it both failed and passed, so on the same commit
	Flaky         int    `json:"flaky"`
	Median        *int64 `json:"median_seconds"` // of passed attempts
	P95           *int64 `json:"p95_seconds"`
	RunnerSeconds int64  `json:"runner_seconds"`
}

type DayStats struct {
	Date      string `json:"date"` // in the server's time zone
	Passed    int    `json:"passed"`
	Failed    int    `json:"failed"`
	Cancelled int    `json:"cancelled"`
	Median    *int64 `json:"median_seconds"`
}

// SuccessRate is the share of passed among passed and failed runs, like "97%".
func (s RunStats) SuccessRate() string { return rate(s.Passed, s.Passed+s.Failed) }

// FailureRate is the share of attempts that failed.
func (s JobStats) FailureRate() string { return rate(s.Failed, s.Attempts) }

// rate rounds, but to 0% and 100% only what is exactly that.
func rate(n, of int) string {
	if of == 0 {
		return "—"
	}
	p := (200*n + of) / (2 * of)
	if n > 0 {
		p = max(p, 1)
	}
	if n < of {
		p = min(p, 99)
	}
	return fmt.Sprintf("%d%%", p)
}

// SecondsText is a duration of analytics for people, "—" without one.
func SecondsText(s *int64) string {
	switch {
	case s == nil:
		return "—"
	case *s < 60:
		return fmt.Sprintf("%ds", *s)
	case *s < 3600:
		return fmt.Sprintf("%dm%02ds", *s/60, *s%60)
	}
	return fmt.Sprintf("%dh%02dm", *s/3600, *s%3600/60)
}

// runTally collects what RunStats are made of.
type runTally struct {
	RunStats
	took, waited []int64
}

func (t *runTally) add(r store.RunTiming, runner int64, person bool) {
	t.Runs++
	switch r.Status {
	case store.StatusSuccess:
		t.Passed++
	case store.StatusCancelled:
		t.Cancelled++
	default:
		t.Failed++
	}
	t.RunnerSeconds += runner
	if person || r.StartedAt == 0 {
		return
	}
	t.waited = append(t.waited, max(r.StartedAt-r.CreatedAt, 0))
	if r.Status == store.StatusSuccess {
		t.took = append(t.took, max(r.FinishedAt-r.StartedAt, 0))
	}
}

func (t *runTally) stats() RunStats {
	t.Median, t.P95 = percentiles(t.took)
	t.Wait, _ = percentiles(t.waited)
	return t.RunStats
}

// percentiles are the 50th and 95th by nearest rank. It sorts v.
func percentiles(v []int64) (median, p95 *int64) {
	if len(v) == 0 {
		return nil, nil
	}
	slices.Sort(v)
	at := func(p int) *int64 { n := v[(len(v)*p+99)/100-1]; return &n }
	return at(50), at(95)
}

// PipelineAnalytics sums up how the pipelines of a repository did lately:
// how often and how long they ran, and which jobs fail or take time.
func (f *Forge) PipelineAnalytics(ctx context.Context, actor *store.User, r *store.Repo, q AnalyticsQuery) (*PipelineAnalytics, error) {
	return f.pipelineAnalytics(ctx, actor, r, q, time.Now(), maxAnalyticsRuns)
}

func (f *Forge) pipelineAnalytics(ctx context.Context, actor *store.User, r *store.Repo, q AnalyticsQuery, now time.Time, limit int) (*PipelineAnalytics, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, f.refused(ctx, actor, r)
	}
	if q.Days == 0 {
		q.Days = DefaultAnalyticsDays
	}
	if q.Days < 1 || q.Days > MaxAnalyticsDays {
		return nil, fmt.Errorf("days must be 1 to %d", MaxAnalyticsDays)
	}
	ref := q.Ref
	if ref != "" && !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + ref
	}
	y, m, d := now.Date()
	first := time.Date(y, m, d-q.Days+1, 0, 0, 0, 0, now.Location())
	filter := store.RunFilter{RepoID: r.ID, Since: first, Ref: ref, Pipeline: q.Pipeline, Limit: limit + 1}
	runs, err := f.Store.RunTimings(ctx, filter)
	if err != nil {
		return nil, err
	}
	out := &PipelineAnalytics{Days: q.Days, Ref: q.Ref, Pipeline: q.Pipeline, Since: first,
		Pipelines: []PipelineStats{}, Jobs: []JobStats{}, Daily: make([]DayStats, q.Days)}
	if len(runs) > limit {
		runs = runs[:limit]
		out.Truncated, out.Since = true, time.Unix(runs[limit-1].CreatedAt, 0).In(now.Location())
	}

	// the jobs first: they say which runs to leave out of the durations
	type runInfo struct {
		pipeline string
		runner   int64
		person   bool
	}
	infos := make(map[int64]*runInfo, len(runs))
	for _, x := range runs {
		infos[x.ID] = &runInfo{pipeline: x.Pipeline}
	}
	type jobID struct{ pipeline, name string }
	type jobTally struct {
		JobStats
		took []int64
	}
	jobs := map[jobID]*jobTally{}
	type outcome struct {
		job            *jobTally
		passed, failed bool
	}
	retried := map[int64]outcome{}
	err = f.Store.EachJobTiming(ctx, filter, func(j store.JobTiming) {
		run := infos[j.RunID]
		if run == nil { // beyond the limit, or only finished now
			return
		}
		run.runner += j.Seconds
		run.person = run.person || j.Person
		id := jobID{run.pipeline, j.Name}
		t := jobs[id]
		if t == nil {
			t = &jobTally{JobStats: JobStats{Pipeline: id.pipeline, Name: id.name}}
			jobs[id] = t
		}
		t.RunnerSeconds += j.Seconds
		passed, failed := j.Status == store.StatusSuccess, j.Status == store.StatusFailure || j.Status == store.StatusError
		if passed || failed {
			t.Attempts++
		}
		if passed {
			t.took = append(t.took, j.Seconds)
		}
		if failed {
			t.Failed++
		}
		if j.Retried {
			o := retried[j.Chain]
			retried[j.Chain] = outcome{t, o.passed || passed, o.failed || failed}
		}
	})
	if err != nil {
		return nil, err
	}
	for _, o := range retried {
		if o.passed && o.failed {
			o.job.Flaky++
		}
	}

	total, pipelines, days := &runTally{}, map[string]*runTally{}, map[string]*runTally{}
	for _, x := range runs {
		day := time.Unix(x.CreatedAt, 0).In(now.Location()).Format(time.DateOnly)
		if pipelines[x.Pipeline] == nil {
			pipelines[x.Pipeline] = &runTally{}
		}
		if days[day] == nil {
			days[day] = &runTally{}
		}
		for _, t := range []*runTally{total, pipelines[x.Pipeline], days[day]} {
			t.add(x, infos[x.ID].runner, infos[x.ID].person)
		}
	}
	out.Total = total.stats()
	for name, t := range pipelines {
		out.Pipelines = append(out.Pipelines, PipelineStats{name, t.stats()})
	}
	slices.SortFunc(out.Pipelines, func(a, b PipelineStats) int {
		return cmp.Or(cmp.Compare(b.Runs, a.Runs), cmp.Compare(a.Name, b.Name))
	})
	for _, t := range jobs {
		t.Median, t.P95 = percentiles(t.took)
		out.Jobs = append(out.Jobs, t.JobStats)
	}
	slices.SortFunc(out.Jobs, func(a, b JobStats) int {
		return cmp.Or(cmp.Compare(b.RunnerSeconds, a.RunnerSeconds), cmp.Compare(a.Pipeline, b.Pipeline), cmp.Compare(a.Name, b.Name))
	})
	out.Pipelines = out.Pipelines[:min(len(out.Pipelines), maxAnalyticsRows)]
	out.Jobs = out.Jobs[:min(len(out.Jobs), maxAnalyticsRows)]
	for i := range out.Daily {
		out.Daily[i].Date = first.AddDate(0, 0, i).Format(time.DateOnly)
		if t := days[out.Daily[i].Date]; t != nil {
			s := t.stats()
			out.Daily[i] = DayStats{out.Daily[i].Date, s.Passed, s.Failed, s.Cancelled, s.Median}
		}
	}
	return out, nil
}
