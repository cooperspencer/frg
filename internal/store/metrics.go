package store

import (
	"context"
	"database/sql"
)

// Counts are installation-wide totals for monitoring. They name no user or
// repository.
type Counts struct {
	Users, Orgs, Repos int
	Runners            int
	RunnersEnabled     int
	RunnersSeen        int            // asked for work in the last two minutes
	Jobs               map[string]int // blocked, queued and running jobs by status
	Runs               map[string]int // pending and running pipeline runs by status
	Writer, Reader     sql.DBStats
}

// Counts reads the totals in a single read transaction, so they agree with
// each other. Every query uses an index or a small table.
func (s *Store) Counts(ctx context.Context) (*Counts, error) {
	tx, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	c := &Counts{Jobs: map[string]int{}, Runs: map[string]int{}}
	seen := now() - 120
	if err := tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM users WHERE is_org=0), (SELECT COUNT(*) FROM users WHERE is_org=1), (SELECT COUNT(*) FROM repos),
		(SELECT COUNT(*) FROM runners), (SELECT COUNT(*) FROM runners WHERE enabled=1), (SELECT COUNT(*) FROM runners WHERE last_seen>=?)`, seen).
		Scan(&c.Users, &c.Orgs, &c.Repos, &c.Runners, &c.RunnersEnabled, &c.RunnersSeen); err != nil {
		return nil, err
	}
	for _, q := range []struct {
		sql string
		to  map[string]int
	}{
		{`SELECT status, COUNT(*) FROM jobs WHERE status IN ('blocked','queued','running','delayed','manual','review','approval') GROUP BY status`, c.Jobs},
		{`SELECT status, COUNT(*) FROM pipeline_runs WHERE status IN ('pending','running','approval') GROUP BY status`, c.Runs},
	} {
		rows, err := tx.QueryContext(ctx, q.sql)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var st string
			var n int
			if err := rows.Scan(&st, &n); err != nil {
				rows.Close()
				return nil, err
			}
			q.to[st] = n
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	c.Writer, c.Reader = s.db.Stats(), s.read.Stats()
	return c, nil
}
