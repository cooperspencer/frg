package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// DelayJob sets a deadline once, when dependencies first permit the job.
func (s *Store) DelayJob(ctx context.Context, id int64, due time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET status='delayed', due_at=? WHERE id=? AND archived=0 AND status='blocked' AND due_at=0`, due.UnixNano(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DelayEnvJob sets a deadline once for an environment wait timer.
func (s *Store) DelayEnvJob(ctx context.Context, id int64, due time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET status='delayed', due_at=?, env_waited=1 WHERE id=? AND archived=0 AND status='blocked' AND env_waited=0`, due.UnixNano(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// NextDelayed is indexed by deadline and returns ID zero when none wait.
func (s *Store) NextDelayed(ctx context.Context) (id, runID int64, due time.Time, err error) {
	var at int64
	err = s.read.QueryRowContext(ctx, `SELECT id, run_id, due_at FROM jobs WHERE archived=0 AND status='delayed' ORDER BY due_at LIMIT 1`).Scan(&id, &runID, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, time.Time{}, nil
	}
	return id, runID, time.Unix(0, at), err
}

// ReleaseJob moves a waiting manual or delayed job back to blocked so the
// orchestrator rechecks eligibility before queuing it. When actor is non-empty,
// either a manual job or a job-level delayed job (started early) is released
// and actor is recorded; environment wait timers cannot be bypassed manually.
// When actor is empty, only a due delayed job is released.
func (s *Store) ReleaseJob(ctx context.Context, runID, id int64, actor string) error {
	var q string
	var args []any
	if actor != "" {
		q = `UPDATE jobs SET status='blocked', manual_by=?, manual_user=(SELECT id FROM users WHERE name=?1) WHERE id=? AND run_id=? AND archived=0 AND (status='manual' OR (status='delayed' AND env_waited=0))`
		args = []any{actor, id, runID}
	} else {
		q = `UPDATE jobs SET status='blocked' WHERE id=? AND run_id=? AND archived=0 AND status='delayed' AND due_at<=?`
		args = []any{id, runID, time.Now().UnixNano()}
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrNotFound
	}
	return err
}
