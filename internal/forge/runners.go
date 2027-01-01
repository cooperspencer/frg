package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// Which jobs a runner gets. Its labels must cover the job's; it must serve the
// job's repository, by its own list (Runner.Repos) and by ci.runner_repos in
// the server's config, if they are set; and a protected runner only takes runs
// on protected branches and tags, by the same rules as protected secrets.

// RunnerAccess is what a runner may work for.
type RunnerAccess struct {
	Repos     []string // owner/name, or "*" for every repository; empty: not set
	Protected bool
}

// SplitRepos splits a list of repositories typed by a person.
func SplitRepos(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' })
}

func (f *Forge) runnerRepoIDs(ctx context.Context, repos []string) (all bool, ids []int64, err error) {
	for _, name := range repos {
		if name = strings.TrimSpace(name); name == "*" {
			all = true
			continue
		}
		owner, repo, _ := strings.Cut(name, "/")
		r, err := f.Store.RepoByName(ctx, owner, repo)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil, fmt.Errorf("no repository %q: give owner/name, or * for every repository", name)
		}
		if err != nil {
			return false, nil, err
		}
		ids = append(ids, r.ID)
	}
	return all, ids, nil
}

// SetRunnerRepos replaces the list of repositories a runner serves: owner/name,
// or "*" for all of them. An empty list unsets it.
func (f *Forge) SetRunnerRepos(ctx context.Context, actor *store.User, id int64, repos []string) error {
	return f.changeRunner(ctx, actor, id, fmt.Sprintf("repos=%q", repos), func() error {
		all, ids, err := f.runnerRepoIDs(ctx, repos)
		if err != nil {
			return err
		}
		return f.Store.SetRunnerRepos(ctx, id, all, ids)
	})
}

// SetRunnerProtected decides whether a runner only gets jobs on protected
// branches and tags.
func (f *Forge) SetRunnerProtected(ctx context.Context, actor *store.User, id int64, on bool) error {
	return f.changeRunner(ctx, actor, id, fmt.Sprintf("protected=%v", on), func() error {
		return f.Store.SetRunnerProtected(ctx, id, on)
	})
}

// SetRunnerAccess is both, as a form shows and saves them. A list that is
// still what the form showed is left alone: a runner whose repositories were
// all deleted has an empty one, and must not serve every repository because
// somebody saved the form.
func (f *Forge) SetRunnerAccess(ctx context.Context, actor *store.User, id int64, a RunnerAccess) error {
	rn, err := f.Store.RunnerByID(ctx, id)
	if err != nil {
		return err
	}
	if !f.CanManageRunner(ctx, actor, rn) {
		return ErrForbidden
	}
	if !slices.Equal(a.Repos, rn.Repos) {
		if err := f.SetRunnerRepos(ctx, actor, id, a.Repos); err != nil {
			return err
		}
	}
	if a.Protected == rn.Protected {
		return nil
	}
	return f.SetRunnerProtected(ctx, actor, id, a.Protected)
}

// RunnerRepos describes which repositories a runner serves.
func (f *Forge) RunnerRepos(rn *store.Runner) string {
	switch rn.Scope {
	case store.RunnerScopeRepo:
		if rn.RepoName != "" {
			return rn.RepoName + " (project)"
		}
		return "none: project deleted"
	case store.RunnerScopeOrg:
		if rn.OwnerName != "" {
			return rn.OwnerName + "/* (organization)"
		}
		return "none: organization deleted"
	}
	list := func(l []string) string {
		switch {
		case slices.Contains(l, "*"):
			return "every repository"
		case len(l) == 0:
			return "none: the ones listed were deleted"
		}
		return strings.Join(l, ", ")
	}
	conf := f.Cfg.CI.RunnerRepos[rn.Name]
	switch {
	case rn.Repos == nil && conf == nil && needsRepos(rn.Labels):
		return "none yet: shell and Docker socket runners need a list"
	case rn.Repos == nil && conf == nil:
		return "every repository"
	case rn.Repos == nil:
		return list(conf) + " (ci.runner_repos)"
	case conf == nil:
		return list(rn.Repos)
	}
	return list(rn.Repos) + ", as far as ci.runner_repos allows it: " + list(conf)
}

// needsRepos: jobs can take over the machine of such a runner, so it serves
// nobody until somebody says whom. Check both labels and persisted executor/
// reported labels so a compromised runner cannot bypass the guard by omitting
// "shell" or "docker-socket" from a claim request.
func needsRepos(labels []string) bool {
	return slices.Contains(labels, "shell") || slices.Contains(labels, "docker-socket")
}

func runnerNeedsRepos(rn *store.Runner) bool {
	return strings.EqualFold(rn.Executor, "shell") || needsRepos(rn.Labels) || needsRepos(rn.Reported) || needsRepos(rn.Extra)
}

// Approval permits scheduling fork code. It never grants access to a host
// executor. Require a known container executor even on repo-bound runners.
func acceptsFork(rn *store.Runner) bool {
	switch rn.Executor {
	case "docker", "podman", "kubernetes":
		return !runnerNeedsRepos(rn) && !rn.Protected
	}
	return false
}

func hasLabels(rn *store.Runner, labels []string) bool {
	return !slices.ContainsFunc(labels, func(l string) bool { return !slices.Contains(rn.Labels, l) })
}

func (f *Forge) serves(rn *store.Runner, repo string) bool {
	switch rn.Scope {
	case store.RunnerScopeRepo:
		if rn.RepoName == "" || !strings.EqualFold(rn.RepoName, repo) {
			return false
		}
	case store.RunnerScopeOrg:
		owner, _, ok := strings.Cut(repo, "/")
		if !ok || rn.OwnerName == "" || !strings.EqualFold(rn.OwnerName, owner) {
			return false
		}
	}
	conf := f.Cfg.CI.RunnerRepos[rn.Name]
	if rn.Repos == nil && conf == nil {
		if rn.Scope == store.RunnerScopeRepo {
			return true // explicitly bound to a single repository
		}
		return !runnerNeedsRepos(rn)
	}
	for _, l := range [][]string{rn.Repos, conf} {
		if l != nil && !slices.ContainsFunc(l, func(s string) bool { return s == "*" || strings.EqualFold(s, repo) }) {
			return false
		}
	}
	return true
}

// ClaimJob assigns the oldest queued job the runner may take. labels are the
// ones it reports (nil: as last time). The runner's settings are read again on
// every call, because it waits for jobs for a while.
func (f *Forge) ClaimJob(ctx context.Context, runnerID int64, labels []string) (*store.Job, error) {
	return f.ClaimJobWithFeatures(ctx, runnerID, labels, nil)
}

// ClaimJobWithFeatures claims the oldest eligible queued job whose labels and
// required runner capabilities (e.g. services, cache, download) are supported
// by the runner.
func (f *Forge) ClaimJobWithFeatures(ctx context.Context, runnerID int64, labels, features []string) (*store.Job, error) {
	rn, err := f.claimer(ctx, runnerID, labels)
	if err != nil {
		return nil, err
	}
	if rn == nil {
		return nil, store.ErrNotFound
	}
	limit := 1
	if rn.Protected {
		limit = 0 // the first ones may turn out not to be on a protected branch any more
	}
	baseMatch := f.mayTakeWithFeatures(rn, features)
	match := func(q *store.QueuedJob) bool {
		if _, busy := f.claiming.Load(q.ID); busy {
			return false
		}
		return baseMatch(q)
	}
	refused := map[int64]bool{}
	for range 8 {
		jobs, err := f.Store.QueuedJobs(ctx, limit, match)
		if err != nil {
			return nil, err
		}
		if len(jobs) == 0 {
			return nil, store.ErrNotFound
		}
		contended := false
		for _, q := range jobs {
			if rn.Protected {
				no, seen := refused[q.RunID]
				if !seen {
					why, err := f.runNotProtected(ctx, q.RunID)
					if err != nil {
						return nil, err
					}
					no = why != ""
					refused[q.RunID] = no
				}
				if no {
					continue
				}
			}
			if _, loaded := f.claiming.LoadOrStore(q.ID, struct{}{}); loaded {
				contended = true
				continue
			}
			j, err := f.CI.Assign(ctx, rn.ID, q.ID)
			f.claiming.Delete(q.ID)
			if errors.Is(err, store.ErrNotFound) {
				contended = true
				continue
			}
			return j, err
		}
		if !contended || rn.Protected {
			break
		}
	}
	return nil, store.ErrNotFound
}

// claimer reads a runner asking for work, returning nil if it is disabled or draining.
func (f *Forge) claimer(ctx context.Context, runnerID int64, labels []string) (*store.Runner, error) {
	rn, err := f.Store.RunnerByID(ctx, runnerID)
	if err != nil {
		return nil, err
	}
	if !rn.Enabled || rn.Draining {
		return nil, nil
	}
	if labels != nil {
		rn.Labels = store.MergeLabels(labels, rn.Extra)
	}
	if rn.Scope != store.RunnerScopeRepo && rn.Repos == nil && f.Cfg.CI.RunnerRepos[rn.Name] == nil && runnerNeedsRepos(rn) {
		return nil, fmt.Errorf("shell and docker-socket runners need a list of repositories: `runner repos %s owner/name`, or ci.runner_repos in the server's config", rn.Name)
	}
	return rn, nil
}

func hasFeatures(have, need []string) bool {
	for _, req := range need {
		if !slices.Contains(have, req) {
			return false
		}
	}
	return true
}

func (f *Forge) mayTakeWithFeatures(rn *store.Runner, features []string) func(*store.QueuedJob) bool {
	return func(q *store.QueuedJob) bool {
		// Trust is bidirectional. Labels alone must never let a general
		// runner consume a protected job, its cache, or its credentials.
		if q.Protected != rn.Protected || (q.IsFork && !acceptsFork(rn)) {
			return false
		}
		if !hasLabels(rn, q.Labels) || !f.serves(rn, q.Repo) || (rn.Protected && q.PRNumber != 0) {
			return false
		}
		if features != nil && len(q.RequiredFeatures) > 0 && !hasFeatures(features, q.RequiredFeatures) {
			return false
		}
		return true
	}
}

// CanDeliverJob rechecks eligibility after payload preparation. A runner's
// repository list, trust settings or capabilities may have changed since claim.
func (f *Forge) CanDeliverJob(ctx context.Context, rn *store.Runner, j *store.Job, fork bool) bool {
	if rn == nil || !rn.Enabled || rn.Draining || j == nil || rn.ID != j.RunnerID {
		return false
	}
	run, err := f.Store.RunByID(ctx, j.RunID)
	if err != nil {
		return false
	}
	repo, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return false
	}
	q := store.QueuedJob{Repo: repo.FullName(), Labels: j.Labels, IsFork: fork || run.IsFork, PRNumber: run.PRNumber, Protected: run.Protected}
	if !f.mayTakeWithFeatures(rn, nil)(&q) {
		return false
	}
	if rn.Protected {
		why, err := f.notProtected(ctx, repo, run)
		return err == nil && why == ""
	}
	return true
}

// WaitForJob registers a runner waiting for work before it checks ClaimJob.
// wake signals when a matching job is queued or the runner's settings change.
// A disabled runner is woken only when its settings change. Call stop when done.
func (f *Forge) WaitForJob(ctx context.Context, runnerID int64, labels []string) (wake <-chan struct{}, stop func(), err error) {
	return f.WaitForJobWithFeatures(ctx, runnerID, labels, nil)
}

// WaitForJobWithFeatures registers a runner with capability-filtered wakeups.
func (f *Forge) WaitForJobWithFeatures(ctx context.Context, runnerID int64, labels, features []string) (wake <-chan struct{}, stop func(), err error) {
	rn, err := f.claimer(ctx, runnerID, labels)
	if err != nil {
		return nil, nil, err
	}
	match := func(*store.QueuedJob) bool { return false }
	if rn != nil {
		match = f.mayTakeWithFeatures(rn, features)
	}
	wake, stop = f.CI.Runners.Wait(runnerID, match)
	return wake, stop, nil
}

func (f *Forge) runNotProtected(ctx context.Context, runID int64) (string, error) {
	run, err := f.Store.RunByID(ctx, runID)
	if err != nil {
		return "", err
	}
	r, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return "", err
	}
	return f.notProtected(ctx, r, run)
}

// WaitingFor says for the queued jobs of a run what they wait for, by job ID,
// so that a job no runner may take doesn't just wait in silence. It names no
// runners: everybody who sees the run may read it.
func (f *Forge) WaitingFor(ctx context.Context, r *store.Repo, run *store.Run, jobs []*store.Job) map[int64]string {
	out := map[int64]string{}
	var runners []*store.Runner
	why, checked := "", false
	for _, j := range jobs {
		if j.Status == store.StatusReview {
			out[j.ID] = "Waiting for deployment approval for " + j.Environment + "."
			continue
		}
		if j.Status == store.StatusManual {
			out[j.ID] = "Waiting for a writer to start this job."
			continue
		}
		if j.Status == store.StatusDelayed {
			if j.EnvWaited && j.Environment != "" {
				out[j.ID] = "Waiting for environment " + j.Environment + " timer until " + j.DueAt.UTC().Format(time.RFC3339) + "."
			} else {
				out[j.ID] = "Waiting until " + j.DueAt.UTC().Format(time.RFC3339) + "."
			}
			continue
		}
		if j.Status != store.StatusQueued {
			continue
		}
		if j.Environment != "" {
			if j.EnvironmentID == 0 {
				out[j.ID] = "Environment " + j.Environment + " no longer exists."
				continue
			}
			if busy, err := f.Store.EnvironmentBusy(ctx, j.EnvironmentID, j.ID); err == nil && busy {
				out[j.ID] = "Waiting for an active deployment to " + j.Environment + " to finish."
				continue
			}
		}
		if j.ResourceGroup != "" {
			if busy, err := f.Store.ResourceGroupBusy(ctx, r.ID, j.ResourceGroup, j.ID); err == nil && busy {
				out[j.ID] = "Waiting for resource lock " + j.ResourceGroup + " to be released."
				continue
			}
		}
		if run != nil && run.Group != "" {
			if busy, err := f.Store.ConcurrencyGroupBusy(ctx, run); err == nil && busy {
				out[j.ID] = "Waiting for an earlier run in concurrency group " + run.Group + " to finish."
				continue
			}
		}
		if runners == nil {
			var err error
			if runners, err = f.Store.Runners(ctx); err != nil {
				return out
			}
		}
		needServices := slices.Contains(j.RequiredFeatures, "services")
		// the runner that comes closest to taking the job decides the answer
		best, note := -1, "there are no runners"
		if len(runners) > 0 {
			note = "no runner has the labels it needs: " + strings.Join(j.Labels, ", ")
		}
		closer := func(rank int, s string) {
			if rank > best {
				best, note = rank, s
			}
		}
		for _, rn := range runners {
			switch {
			case !hasLabels(rn, j.Labels):
				continue
			case run != nil && run.Protected && !rn.Protected:
				closer(0, "protected branches and tags require a protected runner")
				continue
			case run != nil && run.IsFork && !acceptsFork(rn):
				closer(0, "fork pull requests need a container runner without host socket access")
				continue
			case needServices && !rn.SupportsServices():
				closer(0, "this job uses services:, which requires a docker, podman, or kubernetes runner")
				continue
			case !f.serves(rn, r.FullName()):
				closer(0, "the runners that fit don't serve this repository")
				continue
			case rn.Protected:
				if !checked {
					var err error
					if why, err = f.notProtected(ctx, r, run); err != nil {
						why = "that can't be checked right now"
					}
					checked = true
				}
				if why != "" {
					closer(1, "the runners that fit are only for protected branches and tags: "+why)
					continue
				}
			}
			switch {
			case !rn.Enabled:
				closer(2, "the runners that fit are disabled")
			case rn.Draining:
				closer(2, "the runners that fit are draining")
			case !rn.Online():
				closer(3, "the runners that fit are offline")
			default:
				closer(4, "")
			}
		}
		if note == "" {
			out[j.ID] = "Waiting for a runner to pick up this job…"
		} else {
			out[j.ID] = "Waiting, but no runner can take this job now: " + note + "."
		}
	}
	return out
}
