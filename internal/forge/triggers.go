package forge

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// RunLink describes a related parent or child pipeline run that the viewer is
// authorized to see.
type RunLink struct {
	RunID    int64
	Repo     string
	Number   int64
	Pipeline string
	Status   string
}

type ancestorKey struct {
	repoID int64
	file   string
}

func (f *Forge) runAncestors(ctx context.Context, run *store.Run) map[ancestorKey]bool {
	anc := map[ancestorKey]bool{{run.RepoID, run.File}: true}
	cur := run
	for i := 0; i < ci.MaxTriggerDepth+2 && cur.ParentRunID > 0; i++ {
		p, err := f.Store.RunByID(ctx, cur.ParentRunID)
		if err != nil {
			break
		}
		anc[ancestorKey{p.RepoID, p.File}] = true
		cur = p
	}
	return anc
}

// executeTrigger launches child or cross-project pipeline run(s) for a trigger
// job. Enforces nesting depth, cycle detection, fork PR restrictions, and
// service-layer write authorization on target repositories.
func (f *Forge) executeTrigger(ctx context.Context, parent *store.Run, job *store.Job, spec ci.JobSpec) ([]*store.Run, error) {
	tr := spec.Trigger
	if tr == nil {
		return nil, fmt.Errorf("missing trigger specification")
	}
	if parent.Depth >= ci.MaxTriggerDepth {
		return nil, fmt.Errorf("maximum trigger nesting depth (%d) exceeded", ci.MaxTriggerDepth)
	}
	ancestors := f.runAncestors(ctx, parent)
	if tr.Include != "" {
		return f.executeChildTrigger(ctx, parent, job, spec, ancestors)
	}
	return f.executeProjectTrigger(ctx, parent, job, spec, ancestors)
}

func (f *Forge) executeChildTrigger(ctx context.Context, parent *store.Run, job *store.Job, spec ci.JobSpec, ancestors map[ancestorKey]bool) ([]*store.Run, error) {
	parentRepo, err := f.Store.RepoByID(ctx, parent.RepoID)
	if err != nil {
		return nil, err
	}
	file := spec.Trigger.Include
	if ancestors[ancestorKey{parentRepo.ID, file}] {
		return nil, fmt.Errorf("trigger cycle detected: %s in %s is already an ancestor pipeline", file, parentRepo.FullName())
	}
	r, err := f.CI.DispatchFile(ctx, parentRepo, file, ci.Trigger{
		Kind:        "child",
		Ref:         parent.Ref,
		SHA:         parent.SHA,
		HeadSHA:     parent.HeadSHA,
		BaseSHA:     parent.BaseSHA,
		PRNumber:    parent.PRNumber,
		FromFork:    parent.IsFork || spec.Fork,
		ActorID:     parent.ActorID,
		ActorRepos:  parent.ActorRepos,
		Protected:   parent.Protected,
		ParentRunID: parent.ID,
		ParentJobID: job.ID,
		Depth:       parent.Depth + 1,
		Inputs:      spec.Trigger.Inputs,
	})
	if err != nil {
		return nil, err
	}
	f.Logs.Append(job.ID, []byte(fmt.Sprintf("[frg] triggered child pipeline %s #%d (%s)\n", r.Pipeline, r.Number, file)))
	return []*store.Run{r}, nil
}

func (f *Forge) executeProjectTrigger(ctx context.Context, parent *store.Run, job *store.Job, spec ci.JobSpec, ancestors map[ancestorKey]bool) ([]*store.Run, error) {
	tr := spec.Trigger
	if parent.IsFork || spec.Fork {
		return nil, fmt.Errorf("cross-project pipeline triggers are not allowed from fork pull requests")
	}
	if parent.PRNumber != 0 {
		return nil, fmt.Errorf("cross-project pipeline triggers are not allowed from pull requests")
	}
	if parent.ActorID == 0 {
		return nil, fmt.Errorf("cross-project pipeline trigger to %s requires an authenticated actor with write access", tr.Project)
	}
	actor, err := f.Store.UserByID(ctx, parent.ActorID)
	if err != nil {
		return nil, fmt.Errorf("cross-project pipeline trigger: actor not found")
	}
	if actor.Suspended {
		return nil, fmt.Errorf("cross-project pipeline trigger denied: actor %s is suspended", actor.Name)
	}
	targetRepo, _, err := f.ResolveRepo(ctx, actor, tr.Project, store.AccessWrite)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			return nil, fmt.Errorf("permission denied: user %s does not have write access to %s", actor.Name, tr.Project)
		}
		if errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("target repository %s not found or not accessible", tr.Project)
		}
		return nil, err
	}
	if !parent.ActorCovers(targetRepo) {
		return nil, fmt.Errorf("permission denied: the access token that started this pipeline isn't for %s", tr.Project)
	}
	branch := tr.Branch
	if branch == "" {
		branch = targetRepo.DefaultBranch
	}
	fullRef := branch
	if !strings.HasPrefix(branch, "refs/") {
		fullRef = "refs/heads/" + branch
	}
	g := f.Git(targetRepo)
	sha, err := g.ResolveRef(ctx, fullRef)
	if err != nil {
		return nil, fmt.Errorf("branch %q not found in %s", branch, targetRepo.FullName())
	}

	// Pre-check matching pipelines for ancestor cycles and fanout bounds before
	// creating any runs.
	pipes, perrs := f.CI.LoadPipelines(ctx, g, sha)
	ev := ci.Event{Kind: "pipeline", Ref: fullRef}
	matched := 0
	for file := range perrs {
		if matchTriggerPipeline(tr.Pipeline, file, "") {
			if ancestors[ancestorKey{targetRepo.ID, file}] {
				return nil, fmt.Errorf("trigger cycle detected: %s in %s is already an ancestor pipeline", file, targetRepo.FullName())
			}
			matched++
		}
	}
	for file, p := range pipes {
		if !matchTriggerPipeline(tr.Pipeline, file, p.Name) {
			continue
		}
		if tr.Pipeline == "" && !p.Matches(ev) {
			continue
		}
		if ancestors[ancestorKey{targetRepo.ID, file}] {
			return nil, fmt.Errorf("trigger cycle detected: %s in %s is already an ancestor pipeline", file, targetRepo.FullName())
		}
		matched++
	}
	if matched == 0 {
		return nil, fmt.Errorf("no matching pipeline found in %s on %s", targetRepo.FullName(), branch)
	}
	if matched > ci.MaxTriggerFanout {
		return nil, fmt.Errorf("cross-project trigger matches %d pipelines in %s (max %d)", matched, targetRepo.FullName(), ci.MaxTriggerFanout)
	}

	protected := f.onProtected(ctx, targetRepo, fullRef, sha)
	runs, err := f.CI.Dispatch(ctx, targetRepo, ci.Trigger{
		Kind:        "pipeline",
		Ref:         fullRef,
		SHA:         sha,
		ActorID:     actor.ID,
		ActorRepos:  parent.ActorRepos,
		Only:        tr.Pipeline,
		Protected:   protected,
		ParentRunID: parent.ID,
		ParentJobID: job.ID,
		Depth:       parent.Depth + 1,
		Inputs:      tr.Inputs,
	})
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, fmt.Errorf("no matching pipeline found in %s on %s", targetRepo.FullName(), branch)
	}
	for _, r := range runs {
		f.Logs.Append(job.ID, []byte(fmt.Sprintf("[frg] triggered downstream pipeline %s %s #%d (%s @ %s)\n", targetRepo.FullName(), r.Pipeline, r.Number, branch, shortSHA(sha))))
	}
	return runs, nil
}

func matchTriggerPipeline(only, file, name string) bool {
	if only == "" {
		return true
	}
	if name == "" {
		if file == ci.RootFile || file == ci.LegacyRootFile {
			name = "default"
		} else {
			base := path.Base(file)
			name = strings.TrimSuffix(strings.TrimSuffix(base, ".yml"), ".yaml")
		}
	}
	return only == file || only == name || only == path.Base(file)
}

// ParentRunLink returns the parent pipeline run of run if it exists and actor
// has read access to the parent repository.
func (f *Forge) ParentRunLink(ctx context.Context, actor *store.User, run *store.Run) *RunLink {
	if run == nil || run.ParentRunID == 0 {
		return nil
	}
	parent, err := f.Store.RunByID(ctx, run.ParentRunID)
	if err != nil {
		return nil
	}
	repo, err := f.Store.RepoByID(ctx, parent.RepoID)
	if err != nil || f.AccessLevel(ctx, actor, repo) < store.AccessRead {
		return nil
	}
	return &RunLink{
		RunID:    parent.ID,
		Repo:     repo.FullName(),
		Number:   parent.Number,
		Pipeline: parent.Pipeline,
		Status:   parent.Status,
	}
}

// ChildRunLinks returns child/downstream runs triggered by jobs that actor has
// read access to, keyed by trigger job ID.
func (f *Forge) ChildRunLinks(ctx context.Context, actor *store.User, jobs []*store.Job) map[int64][]*RunLink {
	out := map[int64][]*RunLink{}
	repoCache := map[int64]*store.Repo{}
	allowedCache := map[int64]bool{}
	for _, j := range jobs {
		if j.TriggerJSON == "" && j.ChildRunID == 0 {
			continue
		}
		runs, err := f.Store.ChildRunsByParentJob(ctx, j.ID)
		if err != nil || len(runs) == 0 {
			continue
		}
		for _, cr := range runs {
			repo, seen := repoCache[cr.RepoID]
			if !seen {
				repo, err = f.Store.RepoByID(ctx, cr.RepoID)
				if err != nil {
					repoCache[cr.RepoID] = nil
					continue
				}
				repoCache[cr.RepoID] = repo
				allowedCache[cr.RepoID] = f.AccessLevel(ctx, actor, repo) >= store.AccessRead
			}
			if repo == nil || !allowedCache[cr.RepoID] {
				continue
			}
			out[j.ID] = append(out[j.ID], &RunLink{
				RunID:    cr.ID,
				Repo:     repo.FullName(),
				Number:   cr.Number,
				Pipeline: cr.Pipeline,
				Status:   cr.Status,
			})
		}
	}
	return out
}
