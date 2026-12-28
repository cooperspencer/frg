package store

import "context"

// Prefer a run that already started, even if an older run is retried.
// Check again in AssignJob's transaction since two runners can race.
const groupReady = `(p.concurrency_group='' OR NOT EXISTS (
 SELECT 1 FROM pipeline_runs prior
 WHERE prior.repo_id=p.repo_id AND prior.ref=p.ref AND prior.pr_number=p.pr_number
 AND prior.protected=p.protected AND prior.concurrency_group=p.concurrency_group
 AND prior.status IN ('pending','running')
 AND (prior.started_at>0 AND p.started_at=0 OR (prior.started_at>0)=(p.started_at>0) AND prior.id<p.id)
))`

// SupersededRuns returns only older runs which also opted in to cancellation.
// Replaying a change after a crash must never cancel a newer run.
func (s *Store) SupersededRuns(ctx context.Context, r *Run) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id FROM pipeline_runs WHERE repo_id=? AND ref=? AND pr_number=? AND protected=? AND concurrency_group=? AND supersede AND id<? AND status IN ('pending','running')`, r.RepoID, r.Ref, r.PRNumber, r.Protected, r.Group, r.ID)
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

// StopMatrix cancels the remaining cells after a fail-fast failure.
func (s *Store) StopMatrix(ctx context.Context, runID int64, key string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET cancel_req=1,
 status=CASE WHEN status='running' THEN status ELSE 'cancelled' END
 WHERE run_id=? AND key=? AND archived=0 AND status IN ('queued','blocked','manual','delayed','review','running')`, runID, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE deployments SET status='cancelled', finished_at=?
 WHERE run_id=? AND status IN ('waiting','review','queued') AND job_id IN (SELECT id FROM jobs WHERE run_id=? AND key=? AND status='cancelled')`, now(), runID, runID, key); err != nil {
		return err
	}
	return tx.Commit()
}
