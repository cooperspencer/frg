package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// JobReport is the persisted bounded summary of a job's test and coverage reports.
type JobReport struct {
	JobID     int64
	RunID     int64
	Key       string // job key
	Name      string // job display name
	Attempt   int
	HasTests  bool
	Tests     int
	Failed    int
	Skipped   int
	Covered   int64  // covered lines (Cobertura) or statements (Go)
	Lines     int64  // total lines/statements; 0 means no coverage
	Details   string // bounded JSON with failures and problems
	CreatedAt time.Time
}

// SetJobReport inserts or replaces the bounded report summary for a job.
func (s *Store) SetJobReport(ctx context.Context, r *JobReport) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO job_reports
		(job_id, attempt, has_tests, tests, failed, skipped, covered, lines, details, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.JobID, r.Attempt, r.HasTests, r.Tests, r.Failed, r.Skipped, r.Covered, r.Lines, r.Details, now())
	return err
}

const jobReportSelect = `SELECT jr.job_id, j.run_id, j.key, j.name, jr.attempt, jr.has_tests, jr.tests, jr.failed, jr.skipped, jr.covered, jr.lines, jr.details, jr.created_at
	FROM jobs j JOIN job_reports jr ON jr.job_id=j.id`

// RunReports returns the persisted job reports for the given runs, in run/job order.
func (s *Store) RunReports(ctx context.Context, runIDs []int64) ([]*JobReport, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	args := make([]any, len(runIDs))
	for i, id := range runIDs {
		args[i] = id
	}
	q := jobReportSelect + ` WHERE j.archived=0 AND j.run_id IN (?` + strings.Repeat(",?", len(runIDs)-1) + `) ORDER BY j.run_id, j.id`
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*JobReport
	for rows.Next() {
		var r JobReport
		var ts int64
		if err := rows.Scan(&r.JobID, &r.RunID, &r.Key, &r.Name, &r.Attempt, &r.HasTests, &r.Tests, &r.Failed, &r.Skipped, &r.Covered, &r.Lines, &r.Details, &ts); err != nil {
			return nil, err
		}
		if ts > 0 {
			r.CreatedAt = time.Unix(ts, 0)
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// BaseReportRun returns the ID of the latest successful push run for this
// repository, ref, and pipeline file. Manual and pull-request runs cannot serve
// as a branch coverage baseline. Returns 0 if none exists.
func (s *Store) BaseReportRun(ctx context.Context, repoID int64, ref, file string) (int64, error) {
	var id int64
	err := s.read.QueryRowContext(ctx, `SELECT id FROM pipeline_runs
		WHERE repo_id=? AND ref=? AND pr_number=0 AND file=? AND trigger='push' AND status='success'
		ORDER BY id DESC LIMIT 1`, repoID, ref, file).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// ReportJobIDsAfter returns up to limit job IDs in job_reports strictly greater
// than afterID, ordered by job_id. Used for bounded retention sweeps.
func (s *Store) ReportJobIDsAfter(ctx context.Context, afterID int64, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.read.QueryContext(ctx, `SELECT job_id FROM job_reports WHERE job_id>? ORDER BY job_id LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// LatestReport reports whether jobID's report must be kept by retention: either
// it belongs to the latest successful push run with reports for its branch and
// pipeline (the base-branch coverage baseline), or it belongs to an open PR.
func (s *Store) LatestReport(ctx context.Context, jobID int64) (bool, error) {
	var keep bool
	err := s.read.QueryRowContext(ctx, `SELECT j.archived=0 AND ((
		p.status='success' AND p.trigger='push' AND p.pr_number=0
		AND NOT EXISTS (
			SELECT 1 FROM pipeline_runs n
			WHERE n.repo_id=p.repo_id AND n.ref=p.ref AND n.pr_number=0 AND n.file=p.file
				AND n.trigger='push' AND n.status='success' AND n.id>p.id
				AND EXISTS (SELECT 1 FROM jobs nj JOIN job_reports nr ON nr.job_id=nj.id WHERE nj.run_id=n.id AND nj.archived=0)
		)
	) OR (
		p.pr_number>0 AND EXISTS (
			SELECT 1 FROM issues i WHERE i.repo_id=p.repo_id AND i.number=p.pr_number AND i.state='open'
		)
	))
	FROM jobs j JOIN pipeline_runs p ON p.id=j.run_id WHERE j.id=?`, jobID).Scan(&keep)
	return keep, notFound(err)
}

// DeleteJobReport removes the stored report summary for jobID.
func (s *Store) DeleteJobReport(ctx context.Context, jobID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM job_reports WHERE job_id=?`, jobID)
	return err
}

// ReportTrend is one bounded pipeline-level rollup row for historical trend views.
type ReportTrend struct {
	RunID          int64     `json:"-"`
	RepoID         int64     `json:"-"`
	Ref            string    `json:"ref"`
	Pipeline       string    `json:"pipeline"`
	RunNumber      int64     `json:"run"`
	SHA            string    `json:"sha"`
	Tests          int       `json:"tests"`
	Failed         int       `json:"failed"`
	Skipped        int       `json:"skipped"`
	Covered        int64     `json:"covered"`
	Lines          int64     `json:"lines"`
	VulnCritical   int       `json:"vuln_critical"`
	VulnHigh       int       `json:"vuln_high"`
	VulnMedium     int       `json:"vuln_medium"`
	VulnLow        int       `json:"vuln_low"`
	Secrets        int       `json:"secrets"`
	SBOMComponents int       `json:"sbom_components"`
	CreatedAt      time.Time `json:"created_at"`
}

// Coverage returns coverage percentage (0..100) if line coverage is present.
func (t ReportTrend) Coverage() (float64, bool) {
	if t.Lines <= 0 {
		return 0, false
	}
	return 100 * float64(t.Covered) / float64(t.Lines), true
}

// UpsertReportTrend stores or updates the aggregated report trend point for a run.
func (s *Store) UpsertReportTrend(ctx context.Context, t ReportTrend) error {
	ts := t.CreatedAt.Unix()
	if ts <= 0 {
		ts = now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO report_trends
		(run_id, repo_id, ref, pipeline, run_number, sha, tests, failed, skipped, covered, lines,
		 vuln_critical, vuln_high, vuln_medium, vuln_low, secrets, sbom_components, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.RunID, t.RepoID, t.Ref, t.Pipeline, t.RunNumber, t.SHA,
		t.Tests, t.Failed, t.Skipped, t.Covered, t.Lines,
		t.VulnCritical, t.VulnHigh, t.VulnMedium, t.VulnLow, t.Secrets, t.SBOMComponents, ts)
	return err
}

// ReportTrends returns the newest limit trend points for repoID, optionally
// filtered by ref and/or pipeline name.
func (s *Store) ReportTrends(ctx context.Context, repoID int64, ref, pipeline string, limit int) ([]ReportTrend, error) {
	if limit <= 0 {
		limit = 30
	}
	if limit > 200 {
		limit = 200
	}
	var (
		q    string
		args []any
	)
	if ref != "" {
		q = `SELECT run_id, repo_id, ref, pipeline, run_number, sha, tests, failed, skipped, covered, lines,
			vuln_critical, vuln_high, vuln_medium, vuln_low, secrets, sbom_components, created_at
			FROM report_trends WHERE repo_id=? AND ref=?`
		args = []any{repoID, ref}
	} else {
		q = `SELECT run_id, repo_id, ref, pipeline, run_number, sha, tests, failed, skipped, covered, lines,
			vuln_critical, vuln_high, vuln_medium, vuln_low, secrets, sbom_components, created_at
			FROM report_trends WHERE repo_id=?`
		args = []any{repoID}
	}
	if pipeline != "" {
		q += ` AND pipeline=?`
		args = append(args, pipeline)
	}
	q += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReportTrend{}
	for rows.Next() {
		var t ReportTrend
		var ts int64
		if err := rows.Scan(&t.RunID, &t.RepoID, &t.Ref, &t.Pipeline, &t.RunNumber, &t.SHA,
			&t.Tests, &t.Failed, &t.Skipped, &t.Covered, &t.Lines,
			&t.VulnCritical, &t.VulnHigh, &t.VulnMedium, &t.VulnLow, &t.Secrets, &t.SBOMComponents, &ts); err != nil {
			return nil, err
		}
		if ts > 0 {
			t.CreatedAt = time.Unix(ts, 0)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PruneReportTrends caps stored trend rows per repository to keepPerRepo newest entries.
func (s *Store) PruneReportTrends(ctx context.Context, repoID int64, keepPerRepo int) (int64, error) {
	if keepPerRepo <= 0 {
		keepPerRepo = 500
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM report_trends
		WHERE repo_id=? AND run_id NOT IN (
			SELECT run_id FROM report_trends WHERE repo_id=? ORDER BY created_at DESC LIMIT ?
		)`, repoID, repoID, keepPerRepo)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
