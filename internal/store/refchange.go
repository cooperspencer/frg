package store

import (
	"context"
	"strings"
)

// RefChange is a change of a branch or tag whose consequences are due.
type RefChange struct {
	ID       int64
	RepoID   int64
	ActorID  int64    // 0: nobody, or an account that is gone
	Repos    []string // the only repositories the actor's token is for; see Run.ActorRepos
	Who      string   // names the actor in events if there is none
	NoCI     bool     // start no pipelines
	Wiki     bool     // it is in the wiki, not in the repository
	Ref      string
	Old, New string // New "" is what a new tag points at
	MergedPR int64  // the issue ID of the pull request it merges
	Push     string // the push it comes from ("" if frg made it itself)
	Moved    bool   // known to have happened
	Attempts int
	// Auto: the merge was asked for earlier, so the actor is told of it. Not
	// stored: after a crash, they aren't.
	Auto bool
}

// AddRefChanges records changes, all or none, and sets their IDs. One that is
// recorded for the same push already stays as it is.
func (s *Store) AddRefChanges(ctx context.Context, cs []RefChange) error {
	if len(cs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i := range cs {
		c := &cs[i]
		err := tx.QueryRowContext(ctx, `INSERT INTO ref_changes(repo_id,actor_id,who,no_ci,wiki,ref,old_sha,new_sha,merged_pr,push,moved,created_at,actor_repos) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(push, ref) WHERE push <> '' DO UPDATE SET moved=max(moved, excluded.moved) RETURNING id`,
			c.RepoID, orNull(c.ActorID), c.Who, c.NoCI, c.Wiki, c.Ref, c.Old, c.New, orNull(c.MergedPR), c.Push, c.Moved, now(), strings.Join(c.Repos, " ")).Scan(&c.ID)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RefChanges lists the changes that aren't finished, oldest first.
func (s *Store) RefChanges(ctx context.Context) ([]RefChange, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, repo_id, COALESCE(actor_id,0), who, no_ci, wiki, ref, old_sha, new_sha, COALESCE(merged_pr,0), push, moved, attempts, actor_repos
		FROM ref_changes ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RefChange
	for rows.Next() {
		var c RefChange
		var repos string
		if err := rows.Scan(&c.ID, &c.RepoID, &c.ActorID, &c.Who, &c.NoCI, &c.Wiki, &c.Ref, &c.Old, &c.New, &c.MergedPR, &c.Push, &c.Moved, &c.Attempts, &repos); err != nil {
			return nil, err
		}
		c.Repos = strings.Fields(repos)
		out = append(out, c)
	}
	return out, rows.Err()
}

// StartRefChange notes that a change has happened and that work on what
// follows from it starts, or starts again.
func (s *Store) StartRefChange(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE ref_changes SET moved=1, attempts=attempts+1 WHERE id=?`, id)
	return err
}

// FinishRefChange forgets a change: all is done, or it never happened.
func (s *Store) FinishRefChange(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM ref_changes WHERE id=?`, id)
	return err
}
