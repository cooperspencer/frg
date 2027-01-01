package store

import (
	"context"
	"time"
)

// RunFilter picks the finished runs that pipeline analytics count: the newest
// Limit ones of a repository since a moment.
type RunFilter struct {
	RepoID   int64
	Since    time.Time
	Ref      string // full ref; then without runs of pull requests, whose ref is the branch they come from, maybe in a fork
	Pipeline string
	Limit    int
}

// RunTiming is how a finished run went. Times are Unix seconds, 0 = never.
type RunTiming struct {
	ID                               int64
	Number                           int64
	Pipeline, Status                 string
	CreatedAt, StartedAt, FinishedAt int64
}

// JobTiming is how one attempt of a job in a finished run went. Attempts that
// never ran and trigger jobs, which use no runner, aren't among them.
type JobTiming struct {
	RunID   int64
	Chain   int64 // the same for all attempts of a job
	Name    string
	Status  string
	Seconds int64
	Retried bool // there is more than one attempt
	// Person: somebody started, approved or repeated it, or it had a delay. The
	// time its run took says nothing about the pipeline then.
	Person bool
}

// query selects columns of the runs, without reading older ones, however many
// there are.
func (f RunFilter) query(columns string) (string, []any) {
	q := `SELECT ` + columns + ` FROM pipeline_runs WHERE repo_id=? AND created_at>=? AND status IN ('success','failure','error','cancelled')`
	args := []any{f.RepoID, f.Since.Unix()}
	if f.Ref != "" {
		q += ` AND ref=? AND pr_number=0`
		args = append(args, f.Ref)
	}
	if f.Pipeline != "" {
		q += ` AND pipeline=?`
		args = append(args, f.Pipeline)
	}
	return q + ` ORDER BY created_at DESC, id DESC LIMIT ?`, append(args, f.Limit)
}

// RunTimings lists the runs of f, newest first.
func (s *Store) RunTimings(ctx context.Context, f RunFilter) ([]RunTiming, error) {
	q, args := f.query(`id, number, pipeline, status, created_at, started_at, finished_at`)
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunTiming
	for rows.Next() {
		var r RunTiming
		if err := rows.Scan(&r.ID, &r.Number, &r.Pipeline, &r.Status, &r.CreatedAt, &r.StartedAt, &r.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EachJobTiming calls fn for the job attempts in the runs of f, in no order.
func (s *Store) EachJobTiming(ctx context.Context, f RunFilter, fn func(JobTiming)) error {
	q, args := f.query(`id`)
	rows, err := s.read.QueryContext(ctx, `SELECT j.run_id, COALESCE(j.original_id,j.id), j.name, j.status, j.finished_at-j.started_at,
		j.archived OR j.attempt>1,
		j.manual_by<>'' OR j.approved_by<>'' OR j.due_at>0 OR j.retry_reason IN ('`+RetryManual+`','`+RetryRerun+`','`+RetryRollback+`')
		FROM jobs j WHERE j.run_id IN (`+q+`) AND j.started_at>0 AND j.finished_at>=j.started_at AND j.trigger_json=''`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var j JobTiming
		if err := rows.Scan(&j.RunID, &j.Chain, &j.Name, &j.Status, &j.Seconds, &j.Retried, &j.Person); err != nil {
			return err
		}
		fn(j)
	}
	return rows.Err()
}
