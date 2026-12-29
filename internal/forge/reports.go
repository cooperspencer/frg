package forge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// MaxTrendRowsPerRepo bounds historical trend rows retained per repository.
const MaxTrendRowsPerRepo = 500

// SaveTestReport stores the bounded test/coverage/security/SBOM/secret summary
// of job, which the caller has verified is assigned to the calling runner. The
// report is always sanitized on the server as defense-in-depth and bound to
// job.Attempt. For non-PR runs it also updates the bounded historical trend row.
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
		SBOM     *ci.SBOMReport     `json:"sbom,omitempty"`
		Secrets  *ci.SecretReport   `json:"secrets,omitempty"`
		Problems []string           `json:"problems,omitempty"`
	}{rep.Failures, rep.Security, rep.SBOM, rep.Secrets, rep.Problems})
	if err != nil {
		return err
	}
	f.expireMu.Lock()
	err = f.CI.PublishJobFile(ctx, job, func() error {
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
	f.expireMu.Unlock()
	if err != nil {
		return err
	}
	f.updateRunTrend(ctx, job.RunID)
	return nil
}

func (f *Forge) updateRunTrend(ctx context.Context, runID int64) {
	run, err := f.Store.RunByID(ctx, runID)
	if err != nil || run == nil || run.PRNumber != 0 {
		return
	}
	rows, err := f.Store.RunReports(ctx, []int64{run.ID})
	if err != nil || len(rows) == 0 {
		return
	}
	reps := make([]*JobReport, 0, len(rows))
	for _, row := range rows {
		reps = append(reps, decodeJobReport(run, row))
	}
	sum := SummarizeReports(reps)
	_ = f.Store.UpsertReportTrend(ctx, store.ReportTrend{
		RunID:          run.ID,
		RepoID:         run.RepoID,
		Ref:            run.Ref,
		Pipeline:       run.Pipeline,
		RunNumber:      run.Number,
		SHA:            run.SHA,
		Tests:          sum.Tests,
		Failed:         sum.Failed,
		Skipped:        sum.Skipped,
		Covered:        sum.Covered,
		Lines:          sum.Lines,
		VulnCritical:   sum.VulnCritical,
		VulnHigh:       sum.VulnHigh,
		VulnMedium:     sum.VulnMedium,
		VulnLow:        sum.VulnLow,
		Secrets:        sum.Secrets,
		SBOMComponents: sum.SBOMComponents,
		CreatedAt:      run.CreatedAt,
	})
	_, _ = f.Store.PruneReportTrends(ctx, run.RepoID, MaxTrendRowsPerRepo)
}

// TestDelta compares a job's test counts and failures against the base branch.
type TestDelta struct {
	BaseTests     int `json:"base_tests"`
	BaseFailed    int `json:"base_failed"`
	Tests         int `json:"tests"`          // current - base
	Failed        int `json:"failed"`         // current - base
	NewFailures   int `json:"new_failures"`   // newly failing tests
	FixedFailures int `json:"fixed_failures"` // previously failing tests now passing
}

// SecretDelta compares detected secrets against the base branch.
type SecretDelta struct {
	BaseTotal    int `json:"base_total"`
	Total        int `json:"total"` // current - base
	NewSecrets   int `json:"new_secrets,omitempty"`
	FixedSecrets int `json:"fixed_secrets,omitempty"`
}

// SBOMDelta compares SBOM component counts against the base branch.
type SBOMDelta struct {
	BaseComponents int `json:"base_components"`
	Components     int `json:"components"` // current - base
	Added          int `json:"added,omitempty"`
	Removed        int `json:"removed,omitempty"`
}

// PipelineReportSummary aggregates all job reports in a pipeline run or PR.
type PipelineReportSummary struct {
	Jobs           int      `json:"jobs"`
	HasTests       bool     `json:"has_tests,omitempty"`
	Tests          int      `json:"tests"`
	Passed         int      `json:"passed"`
	Failed         int      `json:"failed"`
	Skipped        int      `json:"skipped"`
	Covered        int64    `json:"covered,omitempty"`
	Lines          int64    `json:"lines,omitempty"`
	BaseCovered    int64    `json:"base_covered,omitempty"`
	BaseLines      int64    `json:"base_lines,omitempty"`
	HasSecurity    bool     `json:"has_security,omitempty"`
	VulnCritical   int      `json:"vuln_critical"`
	VulnHigh       int      `json:"vuln_high"`
	VulnMedium     int      `json:"vuln_medium"`
	VulnLow        int      `json:"vuln_low"`
	VulnInfo       int      `json:"vuln_info"`
	HasSecrets     bool     `json:"has_secrets,omitempty"`
	Secrets        int      `json:"secrets"`
	HasSBOM        bool     `json:"has_sbom,omitempty"`
	SBOMComponents int      `json:"sbom_components"`
	Problems       int      `json:"problems,omitempty"`
	Summary        string   `json:"summary"`
}

// Coverage returns the aggregated coverage percentage (0..100).
func (s PipelineReportSummary) Coverage() (float64, bool) {
	if s.Lines <= 0 {
		return 0, false
	}
	return 100 * float64(s.Covered) / float64(s.Lines), true
}

// CoverageChange returns the aggregated coverage delta in percentage points.
func (s PipelineReportSummary) CoverageChange() (float64, bool) {
	now, ok := s.Coverage()
	if !ok || s.BaseLines <= 0 {
		return 0, false
	}
	base := 100 * float64(s.BaseCovered) / float64(s.BaseLines)
	return now - base, true
}

// SummarizeReports computes a pipeline-level summary across multiple job reports.
func SummarizeReports(reports []*JobReport) PipelineReportSummary {
	var s PipelineReportSummary
	s.Jobs = len(reports)
	for _, r := range reports {
		if r.HasTests || r.Tests > 0 {
			s.HasTests = true
			s.Tests = min(s.Tests+r.Tests, ci.MaxReportCount)
			s.Failed = min(s.Failed+r.Failed, ci.MaxReportCount)
			s.Skipped = min(s.Skipped+r.Skipped, ci.MaxReportCount)
		}
		if r.Lines > 0 {
			s.Lines = min(s.Lines+r.Lines, ci.MaxReportCount)
			s.Covered = min(s.Covered+r.Covered, s.Lines)
			if r.BaseLines > 0 {
				s.BaseLines = min(s.BaseLines+r.BaseLines, ci.MaxReportCount)
				s.BaseCovered = min(s.BaseCovered+r.BaseCovered, s.BaseLines)
			}
		}
		if r.Security != nil {
			s.HasSecurity = true
			s.VulnCritical = min(s.VulnCritical+r.Security.Critical, ci.MaxReportCount)
			s.VulnHigh = min(s.VulnHigh+r.Security.High, ci.MaxReportCount)
			s.VulnMedium = min(s.VulnMedium+r.Security.Medium, ci.MaxReportCount)
			s.VulnLow = min(s.VulnLow+r.Security.Low, ci.MaxReportCount)
			s.VulnInfo = min(s.VulnInfo+r.Security.Info, ci.MaxReportCount)
		}
		if r.Secrets != nil {
			s.HasSecrets = true
			s.Secrets = min(s.Secrets+r.Secrets.Total, ci.MaxReportCount)
		}
		if r.SBOM != nil {
			s.HasSBOM = true
			s.SBOMComponents = min(s.SBOMComponents+r.SBOM.TotalComponents, ci.MaxReportCount)
		}
		s.Problems += len(r.Problems)
	}
	s.Passed = max(0, s.Tests-s.Failed-s.Skipped)
	var parts []string
	if s.HasTests {
		unit := "tests"
		if s.Tests == 1 {
			unit = "test"
		}
		t := fmt.Sprintf("%d %s", s.Tests, unit)
		if s.Failed > 0 {
			t += fmt.Sprintf(", %d failed", s.Failed)
		}
		if s.Skipped > 0 {
			t += fmt.Sprintf(", %d skipped", s.Skipped)
		}
		parts = append(parts, t)
	}
	if cov, ok := s.Coverage(); ok {
		c := fmt.Sprintf("coverage %.1f%%", cov)
		if d, ok := s.CoverageChange(); ok {
			c += fmt.Sprintf(" (%+.1f pp)", d)
		}
		parts = append(parts, c)
	}
	if s.HasSecurity {
		parts = append(parts, formatSecuritySummary(&ci.SecurityReport{
			Critical: s.VulnCritical, High: s.VulnHigh, Medium: s.VulnMedium, Low: s.VulnLow, Info: s.VulnInfo,
		}, nil))
	}
	if s.HasSecrets {
		if s.Secrets == 0 {
			parts = append(parts, "secrets: 0")
		} else {
			parts = append(parts, fmt.Sprintf("secrets: %d detected", s.Secrets))
		}
	}
	if s.HasSBOM {
		parts = append(parts, fmt.Sprintf("SBOM: %d component(s)", s.SBOMComponents))
	}
	if len(parts) == 0 && s.Problems > 0 {
		s.Summary = "report error"
	} else {
		s.Summary = strings.Join(parts, " · ")
	}
	return s
}

// PRAnnotation represents a single file/line finding mapped onto a pull request diff.
type PRAnnotation struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Severity string `json:"severity"` // critical | high | medium | low | info | error
	Kind     string `json:"kind"`     // security | secret | test
	Tool     string `json:"tool,omitempty"`
	RuleID   string `json:"rule_id,omitempty"`
	Title    string `json:"title"`
	Message  string `json:"message"`
	Job      string `json:"job"`
	New      bool   `json:"new,omitempty"`
}

const maxPRAnnotations = 200

// PRAnnotations extracts all bounded file/line report findings from a PR's latest reports.
func (f *Forge) PRAnnotations(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue) ([]PRAnnotation, error) {
	reps, err := f.PRReports(ctx, actor, r, i)
	if err != nil {
		return nil, err
	}
	return AnnotationsFromReports(reps), nil
}

// AnnotationsFromReports extracts file/line annotations from job reports, ordered
// highest-severity first and capped at maxPRAnnotations.
func AnnotationsFromReports(reports []*JobReport) []PRAnnotation {
	var out []PRAnnotation
	for _, rep := range reports {
		if rep.Secrets != nil {
			for _, sf := range rep.Secrets.Findings {
				if sf.File == "" || sf.Line <= 0 {
					continue
				}
				title := "Potential secret detected"
				if sf.RuleID != "" {
					title = "Secret: " + sf.RuleID
				}
				out = append(out, PRAnnotation{
					File: sf.File, Line: sf.Line, Severity: ci.SeverityCritical, Kind: "secret",
					Tool: sf.Tool, RuleID: sf.RuleID, Title: title, Message: sf.Message, Job: rep.Job, New: sf.New,
				})
			}
		}
		if rep.Security != nil {
			for _, f := range rep.Security.Findings {
				if f.File == "" || f.Line <= 0 {
					continue
				}
				title := f.RuleID
				if title == "" {
					title = "Security finding"
				}
				out = append(out, PRAnnotation{
					File: f.File, Line: f.Line, Severity: f.Severity, Kind: "security",
					Tool: f.Tool, RuleID: f.RuleID, Title: title, Message: f.Message, Job: rep.Job, New: f.New,
				})
			}
		}
		for _, tf := range rep.Failures {
			if tf.File == "" || tf.Line <= 0 {
				continue
			}
			out = append(out, PRAnnotation{
				File: tf.File, Line: tf.Line, Severity: ci.SeverityHigh, Kind: "test",
				Tool: "junit", Title: "Test failed: " + tf.Title(), Message: tf.Message, Job: rep.Job,
			})
		}
	}
	slices.SortStableFunc(out, func(a, b PRAnnotation) int {
		if c := cmp.Compare(ci.SeverityRank(b.Severity), ci.SeverityRank(a.Severity)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.File, b.File); c != 0 {
			return c
		}
		return cmp.Compare(a.Line, b.Line)
	})
	if len(out) > maxPRAnnotations {
		out = out[:maxPRAnnotations]
	}
	return out
}

// ReportTrends returns bounded historical report trend points for a repository.
func (f *Forge) ReportTrends(ctx context.Context, actor *store.User, r *store.Repo, ref, pipeline string, limit int) ([]store.ReportTrend, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	if ref != "" && !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + ref
	}
	return f.Store.ReportTrends(ctx, r.ID, ref, pipeline, limit)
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
	BaseTests    *TestDelta
	BaseSecrets  *SecretDelta
	BaseSBOM     *SBOMDelta
}

// HasAlerts reports whether the report has failing tests, detected secrets, or high/critical security findings.
func (r *JobReport) HasAlerts() bool {
	return r.Failed > 0 || (r.Security != nil && r.Security.HighOrCritical() > 0) || (r.Secrets != nil && r.Secrets.Total > 0)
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
	if r.Secrets != nil {
		sec := fmt.Sprintf("secrets: %d", r.Secrets.Total)
		if r.Secrets.Total > 0 {
			sec += " detected"
		}
		if r.BaseSecrets != nil && r.BaseSecrets.Total != 0 {
			sec += fmt.Sprintf(" (%+d)", r.BaseSecrets.Total)
		}
		parts = append(parts, sec)
	}
	if r.SBOM != nil {
		sb := fmt.Sprintf("SBOM: %d component(s)", r.SBOM.TotalComponents)
		if r.BaseSBOM != nil && r.BaseSBOM.Components != 0 {
			sb += fmt.Sprintf(" (%+d)", r.BaseSBOM.Components)
		}
		parts = append(parts, sb)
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
	if f.Fingerprint != "" {
		return "fp:" + f.Tool + "\x00" + f.Fingerprint
	}
	return f.Tool + "\x00" + f.RuleID + "\x00" + f.Severity + "\x00" + f.File + "\x00" + f.Message
}

func compareTests(cur, base *JobReport) *TestDelta {
	d := &TestDelta{
		BaseTests:  base.Tests,
		BaseFailed: base.Failed,
		Tests:      cur.Tests - base.Tests,
		Failed:     cur.Failed - base.Failed,
	}
	baseFails := map[string]int{}
	for _, bf := range base.Failures {
		baseFails[bf.Suite+"\x00"+bf.Name]++
	}
	for _, cf := range cur.Failures {
		k := cf.Suite + "\x00" + cf.Name
		if baseFails[k] > 0 {
			baseFails[k]--
		} else {
			d.NewFailures++
		}
	}
	for _, rem := range baseFails {
		d.FixedFailures += rem
	}
	return d
}

func compareSecrets(cur, base *ci.SecretReport) *SecretDelta {
	d := &SecretDelta{
		BaseTotal: base.Total,
		Total:     cur.Total - base.Total,
	}
	key := func(f ci.SecretFinding) string {
		if f.Fingerprint != "" {
			return f.Tool + "\x00" + f.Fingerprint
		}
		return f.Tool + "\x00" + f.RuleID + "\x00" + f.File
	}
	baseMap := map[string]int{}
	for _, bf := range base.Findings {
		baseMap[key(bf)]++
	}
	for i := range cur.Findings {
		k := key(cur.Findings[i])
		if baseMap[k] > 0 {
			baseMap[k]--
		} else {
			cur.Findings[i].New = true
			d.NewSecrets++
		}
	}
	for _, rem := range baseMap {
		d.FixedSecrets += rem
	}
	return d
}

func compareSBOM(cur, base *ci.SBOMReport) *SBOMDelta {
	d := &SBOMDelta{
		BaseComponents: base.TotalComponents,
		Components:     cur.TotalComponents - base.TotalComponents,
	}
	key := func(p ci.SBOMComponent) string {
		if p.PURL != "" {
			return p.PURL
		}
		return p.Name + "@" + p.Version
	}
	baseMap := map[string]int{}
	for _, bp := range base.Packages {
		baseMap[key(bp)]++
	}
	for i := range cur.Packages {
		k := key(cur.Packages[i])
		if baseMap[k] > 0 {
			baseMap[k]--
		} else {
			cur.Packages[i].New = true
			d.Added++
		}
	}
	for _, rem := range baseMap {
		d.Removed += rem
	}
	return d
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
		SBOM     *ci.SBOMReport     `json:"sbom,omitempty"`
		Secrets  *ci.SecretReport   `json:"secrets,omitempty"`
		Problems []string           `json:"problems,omitempty"`
	}
	if err := json.Unmarshal([]byte(row.Details), &details); err == nil {
		rep.Failures = details.Failures
		rep.Security = details.Security
		rep.SBOM = details.SBOM
		rep.Secrets = details.Secrets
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
		if run != nil {
			bm, err := loadBase(run.File)
			if err != nil {
				return nil, err
			}
			base := bm.byName[row.Name]
			if base == nil {
				base = bm.byKey[row.Key]
			}
			if base != nil {
				if (rep.HasTests || rep.Tests > 0) && (base.HasTests || base.Tests > 0) {
					rep.BaseTests = compareTests(rep, base)
				}
				if rep.Lines > 0 && base.Lines > 0 {
					rep.BaseCovered, rep.BaseLines = base.Covered, base.Lines
				}
				if rep.Security != nil && base.Security != nil {
					rep.BaseSecurity = compareSecurity(rep.Security, base.Security)
				}
				if rep.Secrets != nil && base.Secrets != nil {
					rep.BaseSecrets = compareSecrets(rep.Secrets, base.Secrets)
				}
				if rep.SBOM != nil && base.SBOM != nil {
					rep.BaseSBOM = compareSBOM(rep.SBOM, base.SBOM)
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
