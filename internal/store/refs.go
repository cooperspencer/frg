package store

import (
	"context"
	"strings"
)

// IssueTitle is what a link to an issue or pull request needs.
type IssueTitle struct {
	Title string
	IsPR  bool
}

// IssueTitles returns those of numbers that a repository has.
func (s *Store) IssueTitles(ctx context.Context, repoID int64, numbers []int64) (map[int64]IssueTitle, error) {
	out := map[int64]IssueTitle{}
	err := s.byNumber(ctx, `SELECT number, title, is_pr FROM issues`, repoID, numbers, func(scan func(...any) error) error {
		var n int64
		var t IssueTitle
		err := scan(&n, &t.Title, &t.IsPR)
		out[n] = t
		return err
	})
	return out, err
}

// RunsExist tells which of the pipeline runs with these numbers there are.
func (s *Store) RunsExist(ctx context.Context, repoID int64, numbers []int64) (map[int64]bool, error) {
	out := map[int64]bool{}
	err := s.byNumber(ctx, `SELECT number FROM pipeline_runs`, repoID, numbers, func(scan func(...any) error) error {
		var n int64
		err := scan(&n)
		out[n] = true
		return err
	})
	return out, err
}

func (s *Store) byNumber(ctx context.Context, sel string, repoID int64, numbers []int64, row func(scan func(...any) error) error) error {
	if len(numbers) == 0 {
		return nil
	}
	args := []any{repoID}
	for _, n := range numbers {
		args = append(args, n)
	}
	rows, err := s.read.QueryContext(ctx, sel+` WHERE repo_id=? AND number IN (?`+strings.Repeat(",?", len(numbers)-1)+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}
