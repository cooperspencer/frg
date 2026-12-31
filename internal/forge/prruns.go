package forge

import (
	"context"

	"github.com/cooperspencer/frg/internal/store"
)

// PRRun is a pipeline run of a pull request.
type PRRun struct {
	*store.Run
	// Current: it is about the latest version of the pull request.
	Current bool
	Jobs    []*store.Job // of the newest runs only
}

const (
	maxPRRuns     = 100
	maxPRRunsJobs = 20 // runs whose jobs are loaded, a query each
)

// PRRuns lists the pipeline runs of a pull request, newest first, also those of
// its earlier versions. PRStatus.Checks are the ones that count for a merge.
func (f *Forge) PRRuns(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue) ([]PRRun, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead || i.RepoID != r.ID || !i.IsPR {
		return nil, ErrNotFound
	}
	runs, err := f.Store.RunsForPR(ctx, i, maxPRRuns)
	if err != nil {
		return nil, err
	}
	out := make([]PRRun, len(runs))
	for n, run := range runs {
		head := run.SHA
		if run.HeadSHA != "" { // it ran on the merge result
			head = run.HeadSHA
		}
		out[n] = PRRun{Run: run, Current: head == i.PR.HeadSHA}
		if n < maxPRRunsJobs {
			if out[n].Jobs, err = f.Store.Jobs(ctx, run.ID); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// PRRunList lists the runs of pull request number n of r, newest first.
func (f *Forge) PRRunList(ctx context.Context, actor *store.User, r *store.Repo, n int64, limit int) ([]*store.Run, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrNotFound
	}
	i, err := f.Store.IssueByNumber(ctx, r.ID, n)
	if err != nil {
		return nil, err
	}
	if !i.IsPR {
		return nil, ErrNotFound
	}
	return f.Store.RunsForPR(ctx, i, limit)
}
