package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// SaveTestReport stores the bounded test/coverage summary of job, which the
// caller has verified is assigned to the calling runner. The report is always
// sanitized on the server as defense-in-depth and bound to job.Attempt.
func (f *Forge) SaveTestReport(ctx context.Context, job *store.Job, rep *ci.TestReport) error {
	var spec ci.JobSpec
	if err := json.Unmarshal([]byte(job.Spec), &spec); err != nil {
		return err
	}
	if spec.Reports == nil {
		return errors.New("this job does not declare reports")
	}
	rep.Sanitize()
	details, err := json.Marshal(struct {
		Failures []ci.TestFailure   `json:"failures,omitempty"`
		Security *ci.SecurityReport `json:"security,omitempty"`
		Problems []string           `json:"problems,omitempty"`
	}{rep.Failures, rep.Security, rep.Problems})
	if err != nil {
		return err
	}
	f.expireMu.Lock()
	defer f.expireMu.Unlock()
	return f.CI.PublishJobFile(ctx, job, func() error {
		return f.Store.SetJobReport(ctx, &store.JobReport{
			JobID:    job.ID,
			Attempt:  job.Attempt,
			HasTests: rep.HasTests,
			Tests:    rep.Tests,
			Failed:   rep.Failed,
			Skipped:  rep.Skipped,
			Covered:  rep.Covered,
			Lines:    rep.Lines,
			Details:  string(details),
		})
	})
}

// SecurityDelta compares a job's security findings against the target branch's
// latest successful push baseline.
type SecurityDelta struct {
	BaseCritical  int `json:"base_critical"`
	BaseHigh      int `json:"base_high"`
	BaseMedium    int `json:"base_medium"`
	BaseLow       int `json:"base_low"`
	BaseInfo      int `json:"base_info"`
	BaseTotal     int `json:"base_total"`
	Critical      int `json:"critical"` // current - base
	High          int `json:"high"`     // current - base
	Medium        int `json:"medium"`   // current - base
	Low           int `json:"low"`      // current - base
	Info          int `json:"info"`     // current - base
	Total         int `json:"total"`    // current - base
	NewFindings   int `json:"new_findings,omitempty"`
	FixedFindings int `json:"fixed_findings,omitempty"`
}

// JobReport is the display model for a single job's test, coverage, and security
// report, optionally paired with base-branch coverage and security baselines for
// delta display.
type JobReport struct {
	Run   *store.Run
	JobID int64
	Job   string
	ci.TestReport
	// BaseCovered / BaseLines from the target branch's latest successful push run.
	// BaseLines == 0 means no baseline coverage is available.
	BaseCovered int64
	BaseLines   int64
	// BaseSecurity holds the security delta against the target branch's latest
	// successful push run when both current and baseline have security reports.
	BaseSecurity *SecurityDelta
}

// HasAlerts reports whether the report has failing tests or high/critical security findings.
func (r *JobReport) HasAlerts() bool {
	return r.Failed > 0 || (r.Security != nil && r.Security.HighOrCritical() > 0)
}

// HasWarnings reports whether the report has any non-critical/high security findings.
func (r *JobReport) HasWarnings() bool {
	return r.Security != nil && r.Security.Total() > 0 && !r.HasAlerts()
}

// CoverageChange returns the coverage difference in percentage points relative
// to the target branch baseline, if both current and baseline coverage exist.
func (r *JobReport) CoverageChange() (float64, bool) {
	now, ok := r.Coverage()
	if !ok || r.BaseLines <= 0 {
		return 0, false
	}
	base := 100 * float64(r.BaseCovered) / float64(r.BaseLines)
	return now - base, true
}

// Summary returns a concise single-line summary shared across API, CLI, TUI, and Web UI,
// e.g. "12 tests, 1 failed · coverage 75.0% (-25.0 pp) · security: 1 critical, 2 high (+1 critical)".
func (r *JobReport) Summary() string {
	var parts []string
	if r.HasTests || r.Tests > 0 || (r.Lines == 0 && r.Security == nil && len(r.Problems) == 0) {
		unit := "tests"
		if r.Tests == 1 {
			unit = "test"
		}
		s := fmt.Sprintf("%d %s", r.Tests, unit)
		if r.Failed > 0 {
			s += fmt.Sprintf(", %d failed", r.Failed)
		}
		if r.Skipped > 0 {
			s += fmt.Sprintf(", %d skipped", r.Skipped)
		}
		parts = append(parts, s)
	}
	if cov, ok := r.Coverage(); ok {
		s := fmt.Sprintf("coverage %.1f%%", cov)
		if delta, ok := r.CoverageChange(); ok {
			s += fmt.Sprintf(" (%+.1f pp)", delta)
		}
		parts = append(parts, s)
	}
	if r.Security != nil {
		parts = append(parts, formatSecuritySummary(r.Security, r.BaseSecurity))
	}
	if len(parts) == 0 && len(r.Problems) > 0 {
		return "report error"
	}
	return strings.Join(parts, " · ")
}

func formatSecuritySummary(sec *ci.SecurityReport, delta *SecurityDelta) string {
	var counts []string
	for _, kv := range []struct {
		n    int
		name string
	}{
		{sec.Critical, ci.SeverityCritical},
		{sec.High, ci.SeverityHigh},
		{sec.Medium, ci.SeverityMedium},
		{sec.Low, ci.SeverityLow},
		{sec.Info, ci.SeverityInfo},
	} {
		if kv.n > 0 {
			counts = append(counts, fmt.Sprintf("%d %s", kv.n, kv.name))
		}
	}
	s := "security: 0 findings"
	if len(counts) > 0 {
		s = "security: " + strings.Join(counts, ", ")
	}
	if delta == nil {
		return s
	}
	var diffs []string
	for _, dv := range []struct {
		n    int
		name string
	}{
		{delta.Critical, ci.SeverityCritical},
		{delta.High, ci.SeverityHigh},
		{delta.Medium, ci.SeverityMedium},
		{delta.Low, ci.SeverityLow},
		{delta.Info, ci.SeverityInfo},
	} {
		if dv.n != 0 {
			diffs = append(diffs, fmt.Sprintf("%+d %s", dv.n, dv.name))
		}
	}
	switch {
	case len(diffs) > 0:
		s += " (" + strings.Join(diffs, ", ") + ")"
	case delta.NewFindings > 0 || delta.FixedFindings > 0:
		var nf []string
		if delta.NewFindings > 0 {
			nf = append(nf, fmt.Sprintf("+%d new", delta.NewFindings))
		}
		if delta.FixedFindings > 0 {
			nf = append(nf, fmt.Sprintf("-%d fixed", delta.FixedFindings))
		}
		s += " (" + strings.Join(nf, ", ") + ")"
	default:
		s += " (no change)"
	}
	return s
}

func findingIdentity(f ci.SecurityFinding) string {
	return f.Tool + "\x00" + f.RuleID + "\x00" + f.Severity + "\x00" + f.File + "\x00" + f.Message
}

func compareSecurity(cur, base *ci.SecurityReport) *SecurityDelta {
	d := &SecurityDelta{
		BaseCritical: base.Critical,
		BaseHigh:     base.High,
		BaseMedium:   base.Medium,
		BaseLow:      base.Low,
		BaseInfo:     base.Info,
		BaseTotal:    base.Total(),
		Critical:     cur.Critical - base.Critical,
		High:         cur.High - base.High,
		Medium:       cur.Medium - base.Medium,
		Low:          cur.Low - base.Low,
		Info:         cur.Info - base.Info,
		Total:        cur.Total() - base.Total(),
	}
	if base.MoreFindings() == 0 {
		baseCounts := make(map[string]int, len(base.Findings))
		for _, bf := range base.Findings {
			baseCounts[findingIdentity(bf)]++
		}
		for i := range cur.Findings {
			key := findingIdentity(cur.Findings[i])
			if baseCounts[key] > 0 {
				baseCounts[key]--
			} else {
				cur.Findings[i].New = true
				d.NewFindings++
			}
		}
		if cur.MoreFindings() == 0 {
			for _, rem := range baseCounts {
				d.FixedFindings += rem
			}
		}
	}
	return d
}

const maxPRReports = 100

// PRReports returns the bounded test/coverage reports for a pull request's
// latest check runs, enforcing read authorization at the service layer.
func (f *Forge) PRReports(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue) ([]*JobReport, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	if i == nil || !i.IsPR || i.RepoID != r.ID {
		return nil, store.ErrNotFound
	}
	st, err := f.PRStatus(ctx, r, i)
	if err != nil {
		return nil, err
	}
	return st.Reports, nil
}

// RunReports returns the bounded test/coverage reports for a single pipeline
// run, enforcing read authorization at the service layer.
func (f *Forge) RunReports(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run) ([]*JobReport, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	if run == nil || run.RepoID != r.ID {
		return nil, store.ErrNotFound
	}
	rows, err := f.Store.RunReports(ctx, []int64{run.ID})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	var out []*JobReport
	for _, row := range rows {
		if len(out) >= maxPRReports {
			break
		}
		out = append(out, decodeJobReport(run, row))
	}
	return out, nil
}

func decodeJobReport(run *store.Run, row *store.JobReport) *JobReport {
	rep := &JobReport{
		Run:   run,
		JobID: row.JobID,
		Job:   row.Name,
		TestReport: ci.TestReport{
			HasTests: row.HasTests,
			Tests:    row.Tests,
			Failed:   row.Failed,
			Skipped:  row.Skipped,
			Covered:  row.Covered,
			Lines:    row.Lines,
		},
	}
	var details struct {
		Failures []ci.TestFailure   `json:"failures,omitempty"`
		Security *ci.SecurityReport `json:"security,omitempty"`
		Problems []string           `json:"problems,omitempty"`
	}
	if err := json.Unmarshal([]byte(row.Details), &details); err == nil {
		rep.Failures = details.Failures
		rep.Security = details.Security
		rep.Problems = details.Problems
	}
	rep.Sanitize()
	return rep
}

func (f *Forge) prReports(ctx context.Context, r *store.Repo, baseBranch string, runs []*store.Run) ([]*JobReport, error) {
	if len(runs) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(runs))
	byID := make(map[int64]*store.Run, len(runs))
	for i, run := range runs {
		ids[i] = run.ID
		byID[run.ID] = run
	}
	rows, err := f.Store.RunReports(ctx, ids)
	if err != nil || len(rows) == 0 {
		return nil, err
	}

	// Lazily load base-branch coverage and security baselines per pipeline file only when needed.
	baseRef := "refs/heads/" + baseBranch
	type baseMap struct {
		byName map[string]*JobReport
		byKey  map[string]*JobReport
	}
	baseByFile := map[string]*baseMap{}
	loadBase := func(file string) (*baseMap, error) {
		if m, ok := baseByFile[file]; ok {
			return m, nil
		}
		m := &baseMap{byName: map[string]*JobReport{}, byKey: map[string]*JobReport{}}
		baseByFile[file] = m
		baseID, err := f.Store.BaseReportRun(ctx, r.ID, baseRef, file)
		if err != nil || baseID == 0 {
			return m, err
		}
		brows, err := f.Store.RunReports(ctx, []int64{baseID})
		if err != nil {
			return m, err
		}
		keyCount := map[string]int{}
		for _, br := range brows {
			dec := decodeJobReport(nil, br)
			if dec.Lines <= 0 && dec.Security == nil {
				continue
			}
			m.byName[br.Name] = dec
			keyCount[br.Key]++
			m.byKey[br.Key] = dec
		}
		for k, n := range keyCount {
			if n > 1 {
				delete(m.byKey, k)
			}
		}
		return m, nil
	}

	var out []*JobReport
	for _, row := range rows {
		if len(out) >= maxPRReports {
			break
		}
		run := byID[row.RunID]
		rep := decodeJobReport(run, row)
		if (rep.Lines > 0 || rep.Security != nil) && run != nil {
			bm, err := loadBase(run.File)
			if err != nil {
				return nil, err
			}
			base := bm.byName[row.Name]
			if base == nil {
				base = bm.byKey[row.Key]
			}
			if base != nil {
				if rep.Lines > 0 && base.Lines > 0 {
					rep.BaseCovered, rep.BaseLines = base.Covered, base.Lines
				}
				if rep.Security != nil && base.Security != nil {
					rep.BaseSecurity = compareSecurity(rep.Security, base.Security)
				}
			}
		}
		out = append(out, rep)
	}
	return out, nil
}

// ExpireJobReports deletes stored test/coverage summaries of runs that finished
// longer ago than the server, repository, or job keeps artifacts, while keeping
// the latest successful push baseline per branch/pipeline and open PR reports.
func (f *Forge) ExpireJobReports(ctx context.Context) (deleted int, err error) {
	var after int64
	var errs []error
	for {
		if ctx.Err() != nil {
			return deleted, errors.Join(append(errs, ctx.Err())...)
		}
		ids, err := f.Store.ReportJobIDsAfter(ctx, after, 500)
		if err != nil {
			return deleted, errors.Join(append(errs, err)...)
		}
		if len(ids) == 0 {
			return deleted, errors.Join(errs...)
		}
		for _, id := range ids {
			after = id
			if ctx.Err() != nil {
				return deleted, errors.Join(append(errs, ctx.Err())...)
			}
			ok, err := f.expireReport(ctx, id)
			if err != nil {
				errs = append(errs, fmt.Errorf("report of job %d: %w", id, err))
			} else if ok {
				deleted++
			}
		}
	}
}

func (f *Forge) expireReport(ctx context.Context, jobID int64) (bool, error) {
	f.expireMu.Lock()
	defer f.expireMu.Unlock()
	job, err := f.Store.JobFiles(ctx, jobID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	days := keepDays(f.Cfg.CI.KeepArtifactDays, job.RepoArtifactDays, artifactDays(job.Spec))
	if job.RunFinished.IsZero() || !expired(job.RunFinished, days) {
		return false, nil
	}
	keep, err := f.Store.LatestReport(ctx, jobID)
	if err != nil || keep {
		return false, err
	}
	if err := f.Store.DeleteJobReport(ctx, jobID); err != nil {
		return false, err
	}
	return true, nil
}
