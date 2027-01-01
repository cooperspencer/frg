package store

import (
	"context"
	"database/sql"

	"github.com/cooperspencer/frg/internal/refs"
)

// Which issues a pull request closes is in its description ("Closes #12").
// The table pr_closes has the same by issue, and is written along with the
// description. Once the pull request is merged it stays as it is.

// closesVersion is the migration that creates the table pr_closes.
const closesVersion = 56

// maxClosers bounds how many pull requests are listed for an issue: anyone who
// can open one can refer to it.
const maxClosers = 50

// IssueLink is an issue that a pull request closes, or such a pull request.
type IssueLink struct {
	ID         int64
	Number     int64
	Title      string
	State      string
	BaseBranch string // of a pull request
	Closed     bool   // merging the pull request closed the issue
}

func addCloses(ctx context.Context, tx *sql.Tx, prID, repoID int64, numbers []int64) error {
	for _, n := range numbers {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pr_closes(pr_id,repo_id,number) VALUES (?,?,?)`, prID, repoID, n); err != nil {
			return err
		}
	}
	return nil
}

// updateCloses follows an edit of pull request i, unless it is merged by now.
func updateCloses(ctx context.Context, tx *sql.Tx, i *Issue) error {
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM issues WHERE id=?`, i.ID).Scan(&state); err != nil {
		return notFound(err)
	}
	if state == "merged" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pr_closes WHERE pr_id=?`, i.ID); err != nil {
		return err
	}
	return addCloses(ctx, tx, i.ID, i.RepoID, refs.Closing(i.Body))
}

// findCloses fills the new table pr_closes for the pull requests that can
// still be merged.
func findCloses(tx *sql.Tx) error {
	type pr struct {
		id, repo int64
		closes   []int64
	}
	rows, err := tx.Query(`SELECT id, repo_id, body FROM issues WHERE is_pr=1 AND state<>'merged' AND instr(body,'#')>0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var prs []pr
	for rows.Next() {
		var p pr
		var body string
		if err := rows.Scan(&p.id, &p.repo, &body); err != nil {
			return err
		}
		if p.closes = refs.Closing(body); p.closes != nil {
			prs = append(prs, p)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, p := range prs {
		if err := addCloses(context.Background(), tx, p.id, p.repo, p.closes); err != nil {
			return err
		}
	}
	return nil
}

// ClosedByPR returns the issues that pull request prID closes when it is
// merged, or closed.
func (s *Store) ClosedByPR(ctx context.Context, prID int64) ([]IssueLink, error) {
	return s.issueLinks(ctx, `SELECT i.id, i.number, i.title, i.state, '', x.done FROM pr_closes x
		JOIN issues i ON i.repo_id=x.repo_id AND i.number=x.number
		WHERE x.pr_id=? AND i.is_pr=0 ORDER BY i.number`, prID)
}

// PRsClosing returns the pull requests that close an issue of a repository,
// without those that were closed themselves. The newest are first.
func (s *Store) PRsClosing(ctx context.Context, repoID, number int64) ([]IssueLink, error) {
	return s.issueLinks(ctx, `SELECT i.id, i.number, i.title, i.state, p.base_branch, x.done FROM pr_closes x
		JOIN issues i ON i.id=x.pr_id JOIN pull_requests p ON p.issue_id=i.id
		WHERE x.repo_id=? AND x.number=? AND i.state<>'closed' ORDER BY x.done DESC, i.number DESC LIMIT ?`, repoID, number, maxClosers)
}

func (s *Store) issueLinks(ctx context.Context, q string, args ...any) ([]IssueLink, error) {
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IssueLink
	for rows.Next() {
		var l IssueLink
		if err := rows.Scan(&l.ID, &l.Number, &l.Title, &l.State, &l.BaseBranch, &l.Closed); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// CloseByPR closes an issue because pull request prID was merged. It does
// nothing if the issue isn't open.
func (s *Store) CloseByPR(ctx context.Context, prID int64, issue IssueLink) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE issues SET state='closed', updated_at=? WHERE id=? AND is_pr=0 AND state='open'`, now(), issue.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pr_closes SET done=1 WHERE pr_id=? AND number=?`, prID, issue.Number); err != nil {
		return err
	}
	return tx.Commit()
}
