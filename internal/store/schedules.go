package store

import (
	"context"
	"encoding/json"
)

// Schedule is one cron entry of a pipeline file on a repository's default branch.
type Schedule struct {
	File     string `json:"file"`
	Cron     string `json:"cron"`
	Timezone string `json:"timezone,omitempty"`
}

// RepoSchedules stores the schedules parsed at commit SHA of a repository's
// default branch (empty SHA if the repository has no default branch commit).
type RepoSchedules struct {
	RepoID    int64
	SHA       string
	Schedules []Schedule
}

// SetRepoSchedules replaces the stored schedules for a repository.
func (s *Store) SetRepoSchedules(ctx context.Context, rs RepoSchedules) error {
	b, err := json.Marshal(rs.Schedules)
	if err != nil {
		return err
	}
	if rs.Schedules == nil {
		b = []byte("[]")
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO repo_schedules(repo_id, sha, schedules) VALUES (?,?,?)
		ON CONFLICT(repo_id) DO UPDATE SET sha=excluded.sha, schedules=excluded.schedules`, rs.RepoID, rs.SHA, string(b))
	return err
}

// RepoSchedulesByRepo returns the indexed schedules for one repository.
func (s *Store) RepoSchedulesByRepo(ctx context.Context, repoID int64) (RepoSchedules, error) {
	var rs RepoSchedules
	var js string
	err := s.read.QueryRowContext(ctx, `SELECT repo_id, sha, schedules FROM repo_schedules WHERE repo_id=?`, repoID).Scan(&rs.RepoID, &rs.SHA, &js)
	if err != nil {
		return RepoSchedules{}, notFound(err)
	}
	if err := json.Unmarshal([]byte(js), &rs.Schedules); err != nil {
		return RepoSchedules{}, err
	}
	return rs, nil
}

// AllRepoSchedules returns all repositories that have at least one schedule.
func (s *Store) AllRepoSchedules(ctx context.Context) ([]RepoSchedules, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT repo_id, sha, schedules FROM repo_schedules WHERE schedules<>'[]' ORDER BY repo_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepoSchedules
	for rows.Next() {
		var rs RepoSchedules
		var js string
		if err := rows.Scan(&rs.RepoID, &rs.SHA, &js); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(js), &rs.Schedules); err != nil {
			return nil, err
		}
		out = append(out, rs)
	}
	return out, rows.Err()
}

// ReposWithoutSchedules returns repository IDs that have never had schedules
// indexed (for example, existing repositories right after an upgrade).
func (s *Store) ReposWithoutSchedules(ctx context.Context) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id FROM repos WHERE id NOT IN (SELECT repo_id FROM repo_schedules) ORDER BY id`)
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
