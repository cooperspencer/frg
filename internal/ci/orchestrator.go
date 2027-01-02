package ci

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// DeploymentPlan is returned by PrepareDeployment when a job targeting an
// environment has its dependencies satisfied.
type DeploymentPlan struct {
	Environment store.Environment
	Wait        time.Duration
	NeedsReview bool
	Deployment  *store.Deployment
	Refuse      string
}

// Orchestrator turns repository events into pipeline runs and advances job
// state machines. It never executes anything itself.
type Orchestrator struct {
	Template          TemplateResolver
	PrepareDeployment func(ctx context.Context, run *store.Run, job *store.Job, spec JobSpec) (*DeploymentPlan, error)
	// Variables are those of the run's repository and owner, which conditions
	// see where the job doesn't set them (optional).
	Variables func(ctx context.Context, run *store.Run) (map[string]string, error)
	// ExecuteTrigger launches child or cross-project pipeline run(s) for a
	// trigger job. Called without holding any run lock.
	ExecuteTrigger func(ctx context.Context, parent *store.Run, job *store.Job, spec JobSpec) ([]*store.Run, error)
	// Step is set by tests to stop at a point where the server could.
	Step func(string)
	// runs serializes the state transitions of a run and the publication of
	// its attempt files. Runs don't wait for each other: concurrency groups are
	// checked in the database. Network reads (uploads, long polling) stay
	// outside these locks.
	runs   runLocks
	Store  *store.Store
	Logs   *LogStore
	Broker *Broker
	// Runners wakes waiting runners when a job they may take is queued.
	Runners  RunnerWaits
	RepoPath func(*store.Repo) string
	// ArtifactDir is where a job's artifacts are stored.
	ArtifactDir func(jobID int64) string
	Log         zerolog.Logger

	// Finished is told about a run that has just finished (optional).
	Finished func(ctx context.Context, run *store.Run)
	// JobEnded is told whenever a running job finishes, is reaped, or its run is cancelled (optional).
	JobEnded func(jobID int64)

	// StaleAfter is how long a running job may go without a heartbeat before
	// it is considered lost (runner crashed or lost connectivity).
	StaleAfter time.Duration

	wakeOnce sync.Once
	wake     chan struct{}
}

// Trigger describes why runs should be created.
type Trigger struct {
	Kind       string // push | tag | pull_request | manual | schedule
	Ref        string // full ref (refs/heads/x, refs/tags/v1, refs/pull/3/head, refs/pull/3/merge)
	SHA        string
	HeadSHA    string // merge-result run: PR head SHA
	BaseSHA    string // merge-result run: target base branch SHA
	PRNumber   int64
	BaseBranch string // pull_request target branch
	FromFork   bool   // PR from a fork: secrets are withheld
	// Hold: the code comes from someone without write access to the
	// repository; runs wait for approval before any job is queued.
	Hold         bool
	ActorID      int64
	ActorRepos   []string // see store.Run
	ChangedFiles []string
	Only         string // manual/pipeline: restrict to a single pipeline name or file (optional)
	ChangeID     int64  // the ref change that starts the runs; each starts once
	Protected    bool   // SHA is on a protected branch or tag: jobs may get protected secrets
	ParentRunID  int64  // parent pipeline run for child/cross-project runs
	ParentJobID  int64  // trigger job in parent run
	Depth        int    // nesting depth (0 = root run)
	Inputs       map[string]string
	Env          map[string]string // optional pipeline variable overrides (e.g. manual runs)
}

// LoadPipelines reads all pipeline definitions at sha.
func (o *Orchestrator) LoadPipelines(ctx context.Context, g *gitx.Repo, sha string) (map[string]*Pipeline, map[string]error) {
	pipes := map[string]*Pipeline{}
	errs := map[string]error{}
	found, err := g.ListPaths(ctx, sha, RootFile, LegacyRootFile, PipelineDir, LegacyPipelineDir)
	if err != nil || len(found) == 0 {
		return pipes, errs
	}
	var hasRoot, hasLegacyRoot bool
	var dirFiles, legacyDirFiles []string
	for _, f := range found {
		switch {
		case f == RootFile:
			hasRoot = true
		case f == LegacyRootFile:
			hasLegacyRoot = true
		case strings.HasPrefix(f, PipelineDir+"/") && IsPipelineFile(f):
			dirFiles = append(dirFiles, f)
		case strings.HasPrefix(f, LegacyPipelineDir+"/") && IsPipelineFile(f):
			legacyDirFiles = append(legacyDirFiles, f)
		}
	}
	var files []string
	if hasRoot {
		files = append(files, RootFile)
	} else if hasLegacyRoot {
		files = append(files, LegacyRootFile)
	}
	if len(dirFiles) > 0 {
		files = append(files, dirFiles...)
	} else if len(legacyDirFiles) > 0 {
		files = append(files, legacyDirFiles...)
	}
	if len(files) > MaxPipelineFiles {
		errs[PipelineDir] = fmt.Errorf("too many pipeline files (%d, max %d)", len(files), MaxPipelineFiles)
		files = files[:MaxPipelineFiles]
	}
	for _, f := range files {
		p, err := o.LoadPipelineFile(ctx, g, sha, f)
		if err != nil {
			errs[f] = err
			continue
		}
		pipes[f] = p
	}
	return pipes, errs
}

// LoadPipelineFile loads and validates a single pipeline file at sha.
func (o *Orchestrator) LoadPipelineFile(ctx context.Context, g *gitx.Repo, sha, file string) (*Pipeline, error) {
	loader := pipelineLoader{resolve: o.Template, stack: map[string]bool{}}
	return loader.load(ctx, g, sha, Include{File: file}, false)
}

// LintPipelines validates all standard pipeline files at sha and also checks
// local trigger.include targets that exist in the commit.
func (o *Orchestrator) LintPipelines(ctx context.Context, g *gitx.Repo, sha string) (map[string]*Pipeline, map[string]error) {
	pipes, errs := o.LoadPipelines(ctx, g, sha)
	visited := make(map[string]bool, len(pipes))
	for f := range pipes {
		visited[f] = true
	}
	var check func(source string, p *Pipeline)
	check = func(source string, p *Pipeline) {
		for _, spec := range p.Expand("") {
			if spec.Trigger == nil || spec.Trigger.Include == "" {
				continue
			}
			target := spec.Trigger.Include
			if visited[target] {
				continue
			}
			if _, _, err := g.Blob(ctx, sha, target, 1); err != nil {
				continue
			}
			visited[target] = true
			cp, err := o.LoadPipelineFile(ctx, g, sha, target)
			if err != nil {
				errs[target] = fmt.Errorf("triggered by %s: %w", source, err)
				continue
			}
			check(target, cp)
		}
	}
	for _, f := range slices.Sorted(maps.Keys(pipes)) {
		check(f, pipes[f])
	}
	return pipes, errs
}

func pipelineName(file string, p *Pipeline) string {
	if p != nil && p.Name != "" {
		return p.Name
	}
	if file == RootFile || file == LegacyRootFile {
		return "default"
	}
	base := file[strings.LastIndex(file, "/")+1:]
	return strings.TrimSuffix(strings.TrimSuffix(base, ".yml"), ".yaml")
}

func matchPipelineOnly(only, file, name string) bool {
	if only == "" {
		return true
	}
	return only == file || only == name || only == path.Base(file)
}

// DispatchFile loads and starts a single pipeline file at t.SHA (used for
// local child pipelines).
func (o *Orchestrator) DispatchFile(ctx context.Context, repo *store.Repo, file string, t Trigger) (*store.Run, error) {
	g := gitx.Open(o.RepoPath(repo))
	p, err := o.LoadPipelineFile(ctx, g, t.SHA, file)
	if err != nil {
		return nil, err
	}
	r, err := o.createPipelineRun(ctx, repo, t, file, p)
	if err != nil {
		return nil, err
	}
	o.Broker.Publish(fmt.Sprintf("runs:%d", repo.ID))
	return r, nil
}

// Dispatch creates runs for every pipeline matching t. It returns the runs created.
func (o *Orchestrator) Dispatch(ctx context.Context, repo *store.Repo, t Trigger) ([]*store.Run, error) {
	if repo.Archived {
		return nil, nil
	}
	g := gitx.Open(o.RepoPath(repo))
	pipes, errs := o.LoadPipelines(ctx, g, t.SHA)
	ev := Event{Kind: t.Kind, Ref: t.Ref, BaseBranch: t.BaseBranch, ChangedFiles: t.ChangedFiles}
	var runs []*store.Run
	var inputsJSON string
	if len(t.Inputs) > 0 {
		if b, err := json.Marshal(t.Inputs); err == nil {
			inputsJSON = string(b)
		}
	}
	for file, perr := range errs {
		if !matchPipelineOnly(t.Only, file, pipelineName(file, nil)) {
			continue
		}
		if _, err := o.started(ctx, repo, t, file); err == nil {
			continue
		}
		// Surface broken definitions as errored runs so authors notice.
		r, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: pipelineName(file, nil), File: file, Trigger: t.Kind,
			Ref: t.Ref, SHA: t.SHA, HeadSHA: t.HeadSHA, BaseSHA: t.BaseSHA, PRNumber: t.PRNumber, Status: store.StatusError, Error: perr.Error(),
			IsFork: t.FromFork, ActorRepos: t.ActorRepos, ChangeID: t.ChangeID, ParentRunID: t.ParentRunID, ParentJobID: t.ParentJobID, Depth: t.Depth, InputsJSON: inputsJSON}, t.ActorID, nil)
		if err != nil {
			return runs, err
		}
		o.Store.SetRunStatus(ctx, r.ID, store.StatusError, perr.Error())
		if o.Finished != nil {
			r.Status, r.Error = store.StatusError, perr.Error()
			o.Finished(ctx, r)
		}
		runs = append(runs, r)
	}
	for file, p := range pipes {
		name := pipelineName(file, p)
		if !matchPipelineOnly(t.Only, file, name) {
			continue
		}
		if (t.Kind == "manual" || t.Kind == "pipeline") && t.Only != "" {
			// explicit manual or cross-project trigger of a named pipeline always runs
		} else if !p.Matches(ev) {
			continue
		}
		if r, err := o.started(ctx, repo, t, file); err == nil {
			// before the server stopped; only its event may be missing
			if err := o.supersede(ctx, r); err != nil {
				return runs, err
			}
			if err := o.recordStart(ctx, repo, t, r); err != nil {
				return runs, err
			}
			runs = append(runs, r)
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return runs, err
		}
		r, err := o.createPipelineRun(ctx, repo, t, file, p)
		if err != nil {
			return runs, err
		}
		runs = append(runs, r)
	}
	if len(runs) > 0 {
		o.Broker.Publish(fmt.Sprintf("runs:%d", repo.ID))
	}
	return runs, nil
}

func (o *Orchestrator) createPipelineRun(ctx context.Context, repo *store.Repo, t Trigger, file string, p *Pipeline) (*store.Run, error) {
	name := pipelineName(file, p)
	resolvedInputs, inputErr := p.ResolveInputStrings(t.Inputs)
	if inputErr != nil {
		// Surface input validation errors clearly as an errored run.
		r, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: name, File: file, Trigger: t.Kind,
			Ref: t.Ref, SHA: t.SHA, HeadSHA: t.HeadSHA, BaseSHA: t.BaseSHA, PRNumber: t.PRNumber, Status: store.StatusError, Error: inputErr.Error(),
			IsFork: t.FromFork, ActorRepos: t.ActorRepos, ChangeID: t.ChangeID, ParentRunID: t.ParentRunID, ParentJobID: t.ParentJobID, Depth: t.Depth}, t.ActorID, nil)
		if err != nil {
			return nil, err
		}
		o.Store.SetRunStatus(ctx, r.ID, store.StatusError, inputErr.Error())
		if o.Finished != nil {
			r.Status, r.Error = store.StatusError, inputErr.Error()
			o.Finished(ctx, r)
		}
		return r, nil
	}
	var inputsJSON string
	if len(resolvedInputs) > 0 {
		if b, err := json.Marshal(resolvedInputs); err == nil {
			inputsJSON = string(b)
		}
	}
	specs := p.Expand(name)
	var jobs []store.NewJob
	gated := false
	for _, s := range specs {
		if t.FromFork {
			s.Secrets, s.Fork = nil, true
		}
		if len(t.Env) > 0 && s.Trigger == nil {
			if s.Env == nil {
				s.Env = map[string]string{}
			}
			for k, v := range t.Env {
				if ValidEnvName(k) == nil && strings.IndexByte(v, 0) < 0 {
					s.Env[k] = v
				}
			}
		}
		if len(resolvedInputs) > 0 && s.Trigger == nil {
			if s.Env == nil {
				s.Env = map[string]string{}
			}
			for k, v := range resolvedInputs {
				ek := inputEnvKey(k)
				if ValidEnvName(ek) == nil && strings.IndexByte(v, 0) < 0 {
					s.Env[ek] = v
				}
			}
		}
		if len(s.Paths) > 0 && (t.Kind == "push" || t.Kind == "pull_request") {
			if len(t.ChangedFiles) > 0 && !anyPathMatches(s.Paths, t.ChangedFiles) {
				s.SkipByPaths = true
			}
		}
		var triggerJSON string
		if s.Trigger != nil {
			tb, _ := json.Marshal(s.Trigger)
			triggerJSON = string(tb)
		}
		b, _ := json.Marshal(s)
		blocked := s.Condition != "" || s.When != "" || s.Delay > 0 || s.Environment != "" || s.Trigger != nil || s.SkipByPaths
		gated = gated || blocked
		intr := s.Interruptible
		jobs = append(jobs, store.NewJob{
			Blocked: blocked, Key: s.Key, Name: s.Name, Stage: s.Stage,
			ResourceGroup: s.ResourceGroup, Interruptible: &intr, AllowFailure: s.AllowFailure,
			RequiredFeatures: s.RequiredFeatures(),
			Spec:             string(b), Needs: s.Needs, Labels: s.Labels,
			Environment: s.Environment, EnvironmentURL: s.EnvironmentURL, TriggerJSON: triggerJSON,
		})
	}
	status := ""
	if t.Hold {
		status = store.StatusApproval
		// a newer push supersedes runs still waiting for approval
		if old, _ := o.Store.HeldRuns(ctx, repo.ID, t.PRNumber, name); len(old) > 0 {
			for _, id := range old {
				o.Cancel(ctx, id)
			}
		}
	}
	var group Concurrency
	if p.Concurrency != nil {
		group = *p.Concurrency
	}
	var timeoutAt time.Time
	if td := p.TimeoutDuration(); td > 0 {
		timeoutAt = time.Now().Add(td)
	}
	r, err := o.Store.CreateRun(ctx, &store.Run{Group: group.Group, Supersede: group.Cancel, RepoID: repo.ID, Pipeline: name, File: file, Trigger: t.Kind,
		Ref: t.Ref, SHA: t.SHA, HeadSHA: t.HeadSHA, BaseSHA: t.BaseSHA, PRNumber: t.PRNumber, Status: status, Warnings: p.Warnings,
		Protected: t.Protected, IsFork: t.FromFork, ActorRepos: t.ActorRepos, ChangeID: t.ChangeID, ParentRunID: t.ParentRunID, ParentJobID: t.ParentJobID, Depth: t.Depth, InputsJSON: inputsJSON, TimeoutAt: timeoutAt}, t.ActorID, jobs)
	if err != nil {
		return nil, err
	}
	if !timeoutAt.IsZero() {
		o.wakeTimer()
	}
	if gated && !t.Hold {
		if err := o.Advance(ctx, r.ID); err != nil { // wakes runners & executes triggers
			return nil, err
		}
		r, err = o.Store.RunByID(ctx, r.ID)
		if err != nil {
			return nil, err
		}
	} else if !t.Hold {
		o.wakeRunners(ctx, r)
	}
	if o.Step != nil {
		o.Step("run created")
	}
	if err := o.supersede(ctx, r); err != nil {
		return nil, err
	}
	if err := o.recordStart(ctx, repo, t, r); err != nil {
		return nil, err
	}
	return r, nil
}

// started returns the run of file that t's ref change started before.
func (o *Orchestrator) started(ctx context.Context, repo *store.Repo, t Trigger, file string) (*store.Run, error) {
	if t.ChangeID == 0 {
		return nil, store.ErrNotFound
	}
	return o.Store.RunByChange(ctx, t.ChangeID, repo.ID, t.Kind, t.PRNumber, file)
}

func (o *Orchestrator) recordStart(ctx context.Context, repo *store.Repo, t Trigger, r *store.Run) error {
	msg := fmt.Sprintf("pipeline %s #%d started for %s (%s)", r.Pipeline, r.Number, shortRef(t.Ref), short(t.SHA))
	if t.HeadSHA != "" && t.BaseSHA != "" {
		msg = fmt.Sprintf("pipeline %s #%d started for PR #%d merge result (%s + %s)", r.Pipeline, r.Number, t.PRNumber, short(t.BaseSHA), short(t.HeadSHA))
	}
	if t.Hold {
		msg = fmt.Sprintf("pipeline %s #%d for PR #%d (%s) is waiting for approval: it runs code from a fork", r.Pipeline, r.Number, t.PRNumber, short(t.SHA))
	}
	return o.Store.RecordChangeEvent(ctx, t.ChangeID, repo.ID, t.ActorID, "pipeline", msg)
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

func shortRef(ref string) string {
	for _, p := range []string{"refs/heads/", "refs/tags/"} {
		if strings.HasPrefix(ref, p) {
			return strings.TrimPrefix(ref, p)
		}
	}
	return ref
}

type pendingTrigger struct {
	run  *store.Run
	job  *store.Job
	spec JobSpec
}

type advanceFollowUp struct {
	triggers     []pendingTrigger
	notifyParent int64
	cancelChilds []int64
}

// Advance recomputes blocked jobs and the overall run status after a job of
// the run changed. It is idempotent.
func (o *Orchestrator) Advance(ctx context.Context, runID int64) error {
	unlock := o.runs.lock(runID)
	fu, err := o.advance(ctx, runID, true)
	unlock()
	if err != nil {
		return err
	}
	o.doFollowUp(ctx, fu)
	return nil
}

func (o *Orchestrator) doFollowUp(ctx context.Context, fu advanceFollowUp) {
	for _, childID := range fu.cancelChilds {
		if err := o.Cancel(ctx, childID); err != nil && !errors.Is(err, store.ErrNotFound) {
			o.Log.Error().Err(err).Int64("child_run", childID).Msg("cancelling child run")
		}
	}
	for _, pt := range fu.triggers {
		o.runTriggerJob(ctx, pt)
	}
	if fu.notifyParent > 0 {
		if err := o.Advance(ctx, fu.notifyParent); err != nil && !errors.Is(err, store.ErrNotFound) {
			o.Log.Error().Err(err).Int64("parent_run", fu.notifyParent).Msg("advancing parent run")
		}
	}
}

func (o *Orchestrator) runTriggerJob(ctx context.Context, pt pendingTrigger) {
	j := pt.job
	cur, err := o.Store.JobByID(ctx, j.ID)
	if err != nil || cur.Archived || cur.Status != store.StatusRunning {
		return
	}
	if cur.CancelReq {
		o.Logs.Append(j.ID, []byte("[frg] trigger cancelled before starting downstream pipeline\n"))
		o.finishTriggerAndAdvance(ctx, cur, store.StatusCancelled)
		return
	}
	if o.ExecuteTrigger == nil {
		o.Logs.Append(j.ID, []byte("[frg] pipeline triggers are not configured\n"))
		o.finishTriggerAndAdvance(ctx, cur, store.StatusFailure)
		return
	}
	runs, err := o.ExecuteTrigger(ctx, pt.run, cur, pt.spec)
	if err != nil {
		o.Logs.Append(j.ID, []byte("\x1b[31m[frg] "+err.Error()+"\x1b[0m\n"))
		o.finishTriggerAndAdvance(ctx, cur, store.StatusFailure)
		return
	}
	if len(runs) == 0 {
		o.Logs.Append(j.ID, []byte("\x1b[31m[frg] trigger matched no pipelines\x1b[0m\n"))
		o.finishTriggerAndAdvance(ctx, cur, store.StatusFailure)
		return
	}
	if err := o.Store.SetJobChildRun(ctx, cur.ID, runs[0].ID); err != nil {
		o.Log.Error().Err(err).Int64("job", cur.ID).Msg("linking child run")
	}
	if !pt.spec.Trigger.Depend() {
		o.finishTriggerAndAdvance(ctx, cur, store.StatusSuccess)
		return
	}
	// strategy: depend — child may already be terminal, or parent may have been
	// cancelled while we were creating it.
	var cancelChilds []int64
	unlock := o.runs.lock(cur.RunID)
	if fresh, err := o.Store.JobByID(ctx, cur.ID); err == nil && fresh.CancelReq && !store.IsTerminal(fresh.Status) {
		for _, cr := range runs {
			if !store.IsTerminal(cr.Status) {
				cancelChilds = append(cancelChilds, cr.ID)
			}
		}
	}
	fu, err := o.advance(ctx, cur.RunID, true)
	unlock()
	if err != nil {
		o.Log.Error().Err(err).Int64("run", cur.RunID).Msg("advancing parent after trigger")
		return
	}
	fu.cancelChilds = append(fu.cancelChilds, cancelChilds...)
	o.doFollowUp(ctx, fu)
}

func (o *Orchestrator) finishTriggerAndAdvance(ctx context.Context, j *store.Job, status string) {
	unlock := o.runs.lock(j.RunID)
	ok, err := o.Store.FinishTriggerJob(ctx, j, status)
	var fu advanceFollowUp
	if err == nil {
		fu, err = o.advance(ctx, j.RunID, ok)
	}
	unlock()
	if err != nil {
		o.Log.Error().Err(err).Int64("run", j.RunID).Int64("job", j.ID).Msg("finishing trigger job")
		return
	}
	o.doFollowUp(ctx, fu)
}

// advance recomputes blocked jobs and the overall run status. If something
// changed, it notifies subscribers and wakes runners that may take what is
// queued now. changed indicates the caller already modified the run or its jobs.
// Caller must hold o.runs.lock(runID) and execute the returned followUp after
// releasing the lock.
func (o *Orchestrator) advance(ctx context.Context, runID int64, changed bool) (advanceFollowUp, error) {
	var fu advanceFollowUp
	run, err := o.Store.RunByID(ctx, runID)
	if err != nil {
		return fu, err
	}
	vars := o.runVariables(run)
	for pass := 0; ; pass++ { // unblocking/skipping can cascade through arbitrary DAG depths
		jobs, err := o.Store.Jobs(ctx, runID)
		if err != nil {
			return fu, err
		}
		byKey := map[string][]*store.Job{}
		for _, j := range jobs {
			byKey[j.Key] = append(byKey[j.Key], j)
		}
		progress := false
		// Reconcile running strategy: depend trigger jobs whose child run(s)
		// have reached a terminal state.
		for _, j := range jobs {
			if j.TriggerJSON == "" || j.Status != store.StatusRunning || j.ChildRunID == 0 {
				continue
			}
			children, err := o.Store.ChildRunsByParentJob(ctx, j.ID)
			if err != nil {
				return fu, err
			}
			if len(children) == 0 {
				next := store.StatusFailure
				if j.CancelReq {
					next = store.StatusCancelled
				}
				ok, err := o.Store.FinishTriggerJob(ctx, j, next)
				if err != nil {
					return fu, err
				}
				if ok {
					o.Logs.Append(j.ID, []byte("[frg] downstream pipeline run no longer exists\n"))
					progress = true
				}
				continue
			}
			allDone := true
			mirrored := store.StatusSuccess
			for _, cr := range children {
				if !store.IsTerminal(cr.Status) {
					allDone = false
					break
				}
				if cr.Status != store.StatusSuccess {
					mirrored = store.StatusFailure
				}
			}
			if !allDone {
				continue
			}
			ok, err := o.Store.FinishTriggerJob(ctx, j, mirrored)
			if err != nil {
				return fu, err
			}
			if ok {
				if len(children) == 1 {
					o.Logs.Append(j.ID, []byte(fmt.Sprintf("[frg] downstream pipeline #%d finished with status %s\n", children[0].Number, children[0].Status)))
				} else {
					o.Logs.Append(j.ID, []byte(fmt.Sprintf("[frg] %d downstream pipelines finished (%s)\n", len(children), mirrored)))
				}
				progress = true
			}
		}
		for key, cells := range byKey {
			if len(cells) < 2 {
				continue
			}
			for _, cell := range cells {
				if (cell.Status != store.StatusFailure && cell.Status != store.StatusError) || allowedFailure(cell) {
					continue
				}
				var spec JobSpec
				if err := json.Unmarshal([]byte(cell.Spec), &spec); err != nil {
					return fu, err
				}
				if spec.FailFast && slices.ContainsFunc(cells, func(j *store.Job) bool { return !store.IsTerminal(j.Status) && !j.CancelReq }) {
					if err := o.Store.StopMatrix(ctx, runID, key); err != nil {
						return fu, err
					}
					o.wakeTimer()
					progress = true
				}
				break
			}
		}
		for _, j := range jobs {
			if j.Status != store.StatusBlocked {
				continue
			}
			var spec JobSpec
			if err := json.Unmarshal([]byte(j.Spec), &spec); err != nil {
				return fu, err
			}
			res, ready := dependencyResults(run, j.Needs, byKey)
			if !ready {
				continue
			}
			if res.env, err = vars.under(ctx, spec.Env, spec.Condition); err != nil {
				return fu, err
			}
			next := store.StatusQueued
			if spec.When == "never" || spec.SkipByPaths {
				next = store.StatusSkipped
			} else {
				match, err := res.matches(spec.Condition, j.Needs)
				if err != nil {
					return fu, err
				}
				if !match || (spec.Condition == "" && res.unsuccessful && !spec.Always) {
					next = store.StatusSkipped
				}
			}
			if next == store.StatusQueued {
				switch {
				case spec.When == "manual" && j.ManualBy == "":
					next = store.StatusManual
				case spec.Delay > 0 && j.DueAt.IsZero():
					ok, err := o.Store.DelayJob(ctx, j.ID, time.Now().Add(spec.Delay))
					if err != nil {
						return fu, err
					}
					if ok {
						progress = true
						o.wakeTimer()
					}
					continue
				case spec.Trigger != nil:
					ok, err := o.Store.StartTriggerJob(ctx, j)
					if err != nil {
						return fu, err
					}
					if ok {
						jCopy := *j
						jCopy.Status = store.StatusRunning
						fu.triggers = append(fu.triggers, pendingTrigger{run: run, job: &jCopy, spec: spec})
						progress = true
					}
					continue
				case spec.Environment != "":
					if o.PrepareDeployment == nil {
						o.Logs.Append(j.ID, []byte("[frg] deployment environments are not configured\n"))
						next = store.StatusError
						break
					}
					plan, err := o.PrepareDeployment(ctx, run, j, spec)
					if err != nil {
						return fu, err
					}
					if plan.Refuse != "" {
						o.Logs.Append(j.ID, []byte("[frg] "+plan.Refuse+"\n"))
						next = store.StatusError
						break
					}
					if plan.Wait > 0 && !j.EnvWaited {
						if plan.Deployment != nil {
							plan.Deployment.Status = "waiting"
							if err := o.Store.RecordWaitingDeployment(ctx, plan.Deployment); err != nil {
								return fu, err
							}
						}
						ok, err := o.Store.DelayEnvJob(ctx, j.ID, time.Now().Add(plan.Wait))
						if err != nil {
							return fu, err
						}
						if ok {
							changed = true
							o.wakeTimer()
						}
						continue
					}
					stageNext := store.StatusQueued
					if plan.NeedsReview {
						stageNext = store.StatusReview
					}
					ok, err := o.Store.StageDeployment(ctx, j, plan.Environment, run.SHA, stageNext, plan.Deployment)
					if err != nil {
						return fu, err
					}
					changed = changed || ok
					continue
				}
			}
			ok, err := o.Store.UnblockJob(ctx, j, next)
			if err != nil {
				return fu, err
			}
			progress = progress || ok
		}
		changed = changed || progress
		if !progress || pass >= len(jobs) {
			break
		}
	}
	jobs, err := o.Store.Jobs(ctx, runID)
	if err != nil {
		return fu, err
	}
	status := aggregate(jobs)
	if status != run.Status {
		if err := o.Store.SetRunStatus(ctx, runID, status, ""); err != nil {
			return fu, err
		}
		if store.IsTerminal(status) {
			ev := store.IssueEvent{RepoID: run.RepoID, Kind: "pipeline", Summary: fmt.Sprintf("pipeline %s #%d %s", run.Pipeline, run.Number, status), For: store.ForWatchers}
			if status != store.StatusSuccess { // who waits for it to merge needn't watch the repository
				ev.Tell, _ = o.Store.AutoMergeUser(ctx, run.RepoID, cmp.Or(run.HeadSHA, run.SHA))
			}
			o.Store.RecordIssueEvent(ctx, ev)
			if o.Finished != nil {
				run.Status = status
				o.Finished(ctx, run)
			}
			if run.ParentRunID > 0 {
				fu.notifyParent = run.ParentRunID
			}
		}
		changed = true
	}
	if !changed {
		return fu, nil
	}
	o.Logs.StatusChanged(jobs)
	o.Broker.Publish(fmt.Sprintf("run:%d", runID))
	o.Broker.Publish(fmt.Sprintf("runs:%d", run.RepoID))
	run.Status = status
	o.wakeRunners(ctx, run)
	return fu, nil
}

// wakeRunners wakes runners that may take queued jobs of run or of runs in its
// concurrency group that may start once run has ended.
func (o *Orchestrator) wakeRunners(ctx context.Context, run *store.Run) {
	jobs, err := o.Store.QueuedJobsNear(ctx, run)
	if err != nil {
		o.Log.Error().Err(err).Int64("run", run.ID).Msg("waking runners")
		return
	}
	o.Runners.Queued(jobs)
}

func aggregate(jobs []*store.Job) string {
	if len(jobs) == 0 {
		return store.StatusError
	}
	running, waiting, approval := false, false, false
	var failure, cancelled, errored bool
	for _, j := range jobs {
		switch j.Status {
		case store.StatusApproval:
			approval = true
		case store.StatusRunning:
			running = true
		case store.StatusQueued, store.StatusBlocked, store.StatusManual, store.StatusDelayed, store.StatusReview:
			waiting = true
		case store.StatusFailure:
			failure = failure || !allowedFailure(j)
		case store.StatusCancelled:
			cancelled = true
		case store.StatusError:
			errored = true
		}
	}
	switch {
	case approval:
		return store.StatusApproval
	case running:
		return store.StatusRunning
	case waiting:
		// Some jobs done, others queued: still "running" from the user's view.
		for _, j := range jobs {
			if store.IsTerminal(j.Status) {
				return store.StatusRunning
			}
		}
		return store.StatusPending
	case errored:
		return store.StatusError
	case failure:
		return store.StatusFailure
	case cancelled:
		return store.StatusCancelled
	}
	return store.StatusSuccess
}

// Assign gives a queued job to a runner.
func (o *Orchestrator) Assign(ctx context.Context, runnerID, jobID int64) (*store.Job, error) {
	j, err := o.Store.JobByID(ctx, jobID)
	if err != nil {
		return nil, err
	}
	defer o.runs.lock(j.RunID)()
	return o.Store.AssignJob(ctx, runnerID, jobID)
}

// PublishJobFile checks the assignment again after the request body has
// arrived. Only the short local publication step runs under the lock.
func (o *Orchestrator) PublishJobFile(ctx context.Context, job *store.Job, publish func() error) error {
	defer o.runs.lock(job.RunID)()
	j, err := o.Store.JobByID(ctx, job.ID)
	if err != nil {
		return err
	}
	if j.Archived || j.Status != store.StatusRunning || j.RunnerID != job.RunnerID || j.Attempt != job.Attempt {
		return store.ErrNotFound
	}
	return publish()
}

// LogComplete waits until the log of a job of run that has ended has its last
// line: finish adds one after it has saved the status.
func (o *Orchestrator) LogComplete(runID int64) {
	o.runs.lock(runID)()
}

func (o *Orchestrator) JobFinished(ctx context.Context, j *store.Job, status string, exitCode int) error {
	return o.finish(ctx, j, status, exitCode, "", false)
}

// JobFinishedWithReason records a job's terminal status, exit code, and
// structured failure reason (e.g. script_failure, timeout, checkout_failed).
func (o *Orchestrator) JobFinishedWithReason(ctx context.Context, j *store.Job, status string, exitCode int, failureReason string) error {
	return o.finish(ctx, j, status, exitCode, failureReason, false)
}

func (o *Orchestrator) finish(ctx context.Context, j *store.Job, status string, exitCode int, failureReason string, stale bool) error {
	unlock := o.runs.lock(j.RunID)
	var spec JobSpec
	retryReason := ""
	var retryDelay time.Duration
	if (status == store.StatusFailure || status == store.StatusError) && j.Attempt < store.MaxAttempts &&
		json.Unmarshal([]byte(j.Spec), &spec) == nil && spec.AutoRetryReason(status, failureReason, stale, j.AutoCount) {
		if stale {
			retryReason = store.RetryRequeue
		} else {
			retryReason = store.RetryAuto
		}
		if spec.Retry != nil {
			retryDelay = spec.Retry.NextDelay(j.AutoCount)
		}
	}
	nextID, err := o.Store.FinishAttemptWithReason(ctx, j, status, exitCode, failureReason, stale, retryReason, retryDelay)
	if err != nil {
		unlock()
		return err
	}
	if retryDelay > 0 && nextID > 0 {
		o.wakeTimer()
	}
	if o.JobEnded != nil {
		o.JobEnded(j.ID)
	}
	if stale {
		msg := fmt.Sprintf("\n\x1b[31m[frg] runner %q stopped responding; job marked as error\x1b[0m\n", j.Runner)
		if nextID > 0 {
			if retryDelay > 0 {
				msg += fmt.Sprintf("\x1b[33m[frg] requeued as attempt %d (#%d) after %s backoff\x1b[0m\n", j.Attempt+1, nextID, retryDelay)
			} else {
				msg += fmt.Sprintf("\x1b[33m[frg] requeued as attempt %d (#%d)\x1b[0m\n", j.Attempt+1, nextID)
			}
		} else if spec.When == "manual" {
			msg += "\x1b[33m[frg] not requeued automatically: manual jobs must be retried and started manually\x1b[0m\n"
		} else if spec.Deploys() {
			msg += "\x1b[33m[frg] not requeued automatically: deployment and package publishing jobs must be retried manually\x1b[0m\n"
		}
		o.Logs.Append(j.ID, []byte(msg))
	} else if nextID > 0 {
		if retryDelay > 0 {
			o.Logs.Append(j.ID, []byte(fmt.Sprintf("\n\x1b[33m[frg] automatically retrying as attempt %d (#%d) after %s backoff\x1b[0m\n", j.Attempt+1, nextID, retryDelay)))
		} else {
			o.Logs.Append(j.ID, []byte(fmt.Sprintf("\n\x1b[33m[frg] automatically retrying as attempt %d (#%d)\x1b[0m\n", j.Attempt+1, nextID)))
		}
	}
	if nextID > 0 {
		// The archived job is excluded from Store.Jobs in advance(), so wake its
		// log followers explicitly.
		o.Logs.StatusChanged([]*store.Job{j})
	}
	fu, err := o.advance(ctx, j.RunID, true)
	unlock()
	if err != nil {
		return err
	}
	o.doFollowUp(ctx, fu)
	return nil
}

// Approve releases a run that is waiting for approval.
func (o *Orchestrator) Approve(ctx context.Context, runID int64) error {
	unlock := o.runs.lock(runID)
	if err := o.Store.ApproveRun(ctx, runID); err != nil {
		unlock()
		return err
	}
	fu, err := o.advance(ctx, runID, true) // also wakes waiting runners
	unlock()
	if err != nil {
		return err
	}
	o.doFollowUp(ctx, fu)
	return nil
}

func (o *Orchestrator) Cancel(ctx context.Context, runID int64) error {
	return o.CancelWithReason(ctx, runID, "", "")
}

// CancelWithReason cancels a run while recording cancel_reason and cancelled_by.
func (o *Orchestrator) CancelWithReason(ctx context.Context, runID int64, reason, actor string) error {
	unlock := o.runs.lock(runID)
	var jobIDs []int64
	if o.JobEnded != nil {
		if jobs, err := o.Store.Jobs(ctx, runID); err == nil {
			for _, j := range jobs {
				jobIDs = append(jobIDs, j.ID)
			}
		}
	}
	if err := o.Store.CancelRunWithReason(ctx, runID, reason, actor); err != nil {
		unlock()
		return err
	}
	cancelChilds, err := o.Store.ActiveDependChildRunIDs(ctx, runID)
	if err != nil {
		unlock()
		return err
	}
	for _, id := range jobIDs {
		o.JobEnded(id)
	}
	o.wakeTimer()
	fu, err := o.advance(ctx, runID, true)
	unlock()
	if err != nil {
		return err
	}
	fu.cancelChilds = append(fu.cancelChilds, cancelChilds...)
	o.doFollowUp(ctx, fu)
	return nil
}

// CancelJob cancels a single active job in runID.
func (o *Orchestrator) CancelJob(ctx context.Context, runID, jobID int64, reason string) error {
	unlock := o.runs.lock(runID)
	changed, err := o.Store.CancelJob(ctx, runID, jobID, reason)
	if err != nil {
		unlock()
		return err
	}
	if !changed {
		unlock()
		return store.ErrNotFound
	}
	if o.JobEnded != nil {
		o.JobEnded(jobID)
	}
	o.wakeTimer()
	fu, err := o.advance(ctx, runID, true)
	unlock()
	if err != nil {
		return err
	}
	o.doFollowUp(ctx, fu)
	return nil
}

// RemoveJobFiles deletes a job's log and artifacts from disk.
func (o *Orchestrator) RemoveJobFiles(jobID int64) {
	o.Logs.Reset(jobID)
	if err := os.RemoveAll(o.ArtifactDir(jobID)); err != nil {
		o.Log.Error().Err(err).Int64("job", jobID).Msg("removing artifacts")
	}
}

// Rerun starts new attempts for jobs of a finished run. failedOnly retries
// only non-successful jobs and their (skipped) dependents. Earlier attempts
// and their files remain intact.
func (o *Orchestrator) Rerun(ctx context.Context, runID int64, failedOnly bool) error {
	return o.RerunAs(ctx, runID, failedOnly, 0)
}

// RerunAs records who requested the rerun for deployment approval rules.
func (o *Orchestrator) RerunAs(ctx context.Context, runID int64, failedOnly bool, actorID int64) error {
	_, err := o.retry(ctx, runID, failedOnly, 0, actorID, "", 0)
	return err
}

// RetryJob starts a new attempt for a single finished job (one matrix cell)
// plus downstream jobs that were skipped because it failed. Earlier attempts
// and completed siblings keep their results and files.
func (o *Orchestrator) RetryJob(ctx context.Context, runID, jobID int64) (*store.Job, error) {
	return o.RetryJobAs(ctx, runID, jobID, 0, store.RetryManual, 0)
}

// RetryJobAs records who requested the retry/rollback and optional rollback target.
func (o *Orchestrator) RetryJobAs(ctx context.Context, runID, jobID, actorID int64, reason string, rollbackOf int64) (*store.Job, error) {
	if jobID <= 0 {
		return nil, store.ErrNotFound
	}
	newID, err := o.retry(ctx, runID, false, jobID, actorID, reason, rollbackOf)
	if err != nil {
		return nil, err
	}
	return o.Store.JobByID(ctx, newID)
}

func (o *Orchestrator) retry(ctx context.Context, runID int64, failedOnly bool, jobID, actorID int64, customReason string, rollbackOf int64) (int64, error) {
	unlock := o.runs.lock(runID)
	run, err := o.Store.RunByID(ctx, runID)
	if err != nil {
		unlock()
		return 0, err
	}
	if jobID == 0 && !store.IsTerminal(run.Status) {
		unlock()
		return 0, fmt.Errorf("run is still in progress")
	}
	jobs, err := o.Store.Jobs(ctx, runID)
	if err != nil {
		unlock()
		return 0, err
	}
	if len(jobs) == 0 {
		unlock()
		return 0, fmt.Errorf("run has no jobs (definition error?)")
	}
	var ids []int64
	changed := map[string]bool{}
	var target *store.Job
	for _, j := range jobs {
		if jobID == 0 {
			if !failedOnly || j.Status != store.StatusSuccess {
				ids = append(ids, j.ID)
				changed[j.Key] = true
			}
		} else if j.ID == jobID {
			target = j
		}
	}
	reason := store.RetryRerun
	if jobID != 0 {
		if target == nil {
			unlock()
			return 0, store.ErrNotFound
		}
		if !store.IsTerminal(target.Status) {
			unlock()
			return 0, fmt.Errorf("job %s is %s: only a finished job can be retried", target.Name, target.Status)
		}
		if target.Status == store.StatusSkipped {
			unlock()
			return 0, fmt.Errorf("job %s was skipped: retry the job it depends on", target.Name)
		}
		reason = store.RetryManual
		if customReason != "" {
			reason = customReason
		}
		ids = append(ids, target.ID)
		changed[target.Key] = true
		// A run must not pass just because a failed prerequisite once made
		// downstream checks skip. Already executed siblings retain their results.
		selected := map[int64]bool{target.ID: true}
		for again := true; again; {
			again = false
			for _, j := range jobs {
				if j.Status != store.StatusSkipped || selected[j.ID] {
					continue
				}
				for _, need := range j.Needs {
					if changed[need] {
						ids = append(ids, j.ID)
						selected[j.ID] = true
						changed[j.Key] = true
						again = true
						break
					}
				}
			}
		}
	}
	newIDs, err := o.Store.RetryJobsAs(ctx, runID, ids, reason, actorID, rollbackOf)
	if err != nil {
		unlock()
		return 0, err
	}
	fu, err := o.advance(ctx, runID, true)
	unlock()
	if err != nil {
		return 0, err
	}
	o.doFollowUp(ctx, fu)
	return newIDs[0], nil
}

// Reap fails running jobs whose runner stopped heartbeating. Run it periodically.
func (o *Orchestrator) Reap(ctx context.Context) {
	d := o.StaleAfter
	if d == 0 {
		d = 90 * time.Second
	}
	jobs, err := o.Store.StaleJobs(ctx, d)
	if err != nil {
		o.Log.Error().Err(err).Msg("reap")
		return
	}
	for _, j := range jobs {
		if err := o.finish(ctx, j, store.StatusError, -1, "runner_lost", true); err != nil && err != store.ErrNotFound {
			o.Log.Error().Err(err).Int64("job", j.ID).Msg("reap")
		}
	}
	// Recover any trigger jobs stranded by a server crash before linking their child run.
	o.recoverStrandedTriggers(ctx, d)
	// Sweep runs whose jobs were cancelled while blocked etc. Publish nothing
	// unless a run actually changed.
	ids, _ := o.Store.ActiveRunIDs(ctx)
	for _, id := range ids {
		unlock := o.runs.lock(id)
		fu, err := o.advance(ctx, id, false)
		unlock()
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			o.Log.Error().Err(err).Int64("run", id).Msg("reap")
			continue
		}
		o.doFollowUp(ctx, fu)
	}
}

func (o *Orchestrator) recoverStrandedTriggers(ctx context.Context, minAge time.Duration) {
	stranded, err := o.Store.StaleUnlinkedTriggerJobs(ctx, minAge)
	if err != nil {
		return
	}
	for _, j := range stranded {
		if children, err := o.Store.ChildRunsByParentJob(ctx, j.ID); err == nil && len(children) > 0 {
			_ = o.Store.SetJobChildRun(ctx, j.ID, children[0].ID)
			continue
		}
		o.Logs.Append(j.ID, []byte("\x1b[31m[frg] trigger did not complete before server restart\x1b[0m\n"))
		o.finishTriggerAndAdvance(ctx, j, store.StatusError)
	}
}

func (o *Orchestrator) expirePipelineTimeout(ctx context.Context, runID int64) error {
	if jobs, err := o.Store.Jobs(ctx, runID); err == nil {
		for _, j := range jobs {
			if !store.IsTerminal(j.Status) {
				o.Logs.Append(j.ID, []byte("\n\x1b[31m[frg] pipeline exceeded its configured timeout; cancelling run\x1b[0m\n"))
			}
		}
	}
	return o.CancelWithReason(ctx, runID, "pipeline_timeout", "system")
}

func (o *Orchestrator) Loop(ctx context.Context) {
	// Immediately recover any trigger jobs stranded by a prior crash.
	o.recoverStrandedTriggers(ctx, 0)

	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	wake := o.timerWake()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var nextKind string // "delay" | "timeout"
	var id, runID int64
	var alarm <-chan time.Time
	refresh := true
	for {
		if refresh {
			delayJobID, delayRunID, delayDue, derr := o.Store.NextDelayed(ctx)
			toRunID, toDue, terr := o.Store.NextPipelineTimeout(ctx)
			refresh = derr != nil || terr != nil
			alarm = nil
			nextKind = ""
			if derr != nil || terr != nil {
				if ctx.Err() != nil {
					return
				}
				if derr != nil {
					o.Log.Error().Err(derr).Msg("finding next delayed job")
				}
				if terr != nil {
					o.Log.Error().Err(terr).Msg("finding next pipeline timeout")
				}
			} else {
				var due time.Time
				if delayJobID != 0 {
					nextKind, id, runID, due = "delay", delayJobID, delayRunID, delayDue
				}
				if toRunID != 0 && (nextKind == "" || toDue.Before(due)) {
					nextKind, id, runID, due = "timeout", 0, toRunID, toDue
				}
				if nextKind != "" {
					d := time.Until(due)
					if d < 0 {
						d = 0
					}
					timer.Reset(d)
					alarm = timer.C
				} else {
					timer.Stop()
				}
			}
		}
		select {
		case <-wake:
			refresh = true
		case <-alarm:
			var err error
			if nextKind == "timeout" {
				err = o.expirePipelineTimeout(ctx, runID)
			} else {
				err = o.releaseDelayed(ctx, runID, id)
			}
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				o.Log.Error().Err(err).Str("kind", nextKind).Msg("timer action failed")
				// Don't spin if the database is temporarily unwritable.
				timer.Reset(time.Second)
			} else {
				refresh = true
			}
		case <-ctx.Done():
			return
		case <-t.C:
			o.Reap(ctx)
		}
	}
}

// Wakeups coalesce. A single server timer tracks the earliest persisted deadline.
func (o *Orchestrator) timerWake() chan struct{} {
	o.wakeOnce.Do(func() { o.wake = make(chan struct{}, 1) })
	return o.wake
}

func (o *Orchestrator) wakeTimer() {
	select {
	case o.timerWake() <- struct{}{}:
	default:
	}
}

// StartManual releases a waiting manual or delayed job on behalf of actor.
func (o *Orchestrator) StartManual(ctx context.Context, runID, id int64, actor string) (*store.Job, error) {
	if actor == "" || id <= 0 {
		return nil, store.ErrNotFound
	}
	unlock := o.runs.lock(runID)
	j, err := o.Store.JobByID(ctx, id)
	if err != nil {
		unlock()
		return nil, err
	}
	if j.RunID != runID || j.Archived {
		unlock()
		return nil, store.ErrNotFound
	}
	if j.Status == store.StatusApproval {
		unlock()
		return nil, fmt.Errorf("job %s is waiting for pull request approval", j.Name)
	}
	if j.Status == store.StatusReview {
		unlock()
		return nil, fmt.Errorf("job %s is waiting for deployment approval for %s", j.Name, j.Environment)
	}
	if j.Status == store.StatusDelayed && j.EnvWaited {
		unlock()
		return nil, fmt.Errorf("job %s is waiting for environment %s wait timer until %s", j.Name, j.Environment, j.DueAt.UTC().Format(time.RFC3339))
	}
	if j.Status != store.StatusManual && j.Status != store.StatusDelayed {
		unlock()
		return nil, fmt.Errorf("job %s is %s: only a waiting manual or delayed job can be started", j.Name, j.Status)
	}
	wasDelayed := j.Status == store.StatusDelayed
	if err := o.Store.ReleaseJob(ctx, runID, id, actor); err != nil {
		unlock()
		return nil, err
	}
	fu, err := o.advance(ctx, runID, true)
	unlock()
	if err != nil {
		return nil, err
	}
	if wasDelayed {
		o.wakeTimer()
	}
	o.doFollowUp(ctx, fu)
	return o.Store.JobByID(ctx, id)
}

func (o *Orchestrator) releaseDelayed(ctx context.Context, runID, id int64) error {
	unlock := o.runs.lock(runID)
	if err := o.Store.ReleaseJob(ctx, runID, id, ""); err != nil {
		unlock()
		return err
	}
	fu, err := o.advance(ctx, runID, true)
	unlock()
	if err != nil {
		return err
	}
	o.doFollowUp(ctx, fu)
	return nil
}

func (o *Orchestrator) supersede(ctx context.Context, r *store.Run) error {
	if !r.Supersede || r.Group == "" || r.Status == store.StatusApproval || store.IsTerminal(r.Status) {
		return nil
	}
	ids, err := o.Store.SupersededRuns(ctx, r)
	if err != nil {
		return err
	}
	for _, id := range ids {
		// Respect non-interruptible running jobs: once a job with
		// `interruptible: false` is running, superseded auto-cancel will not
		// abort the older pipeline.
		if protected, err := o.Store.RunHasNonInterruptibleRunning(ctx, id); err == nil && protected {
			continue
		}
		if err := o.CancelWithReason(ctx, id, "superseded", "system"); err != nil {
			return err
		}
	}
	return nil
}

// runLocks holds a mutex per run, created on demand and removed when the last
// holder or waiter leaves so memory stays bounded by active operations.
type runLocks struct {
	mu sync.Mutex
	m  map[int64]*runLock
}

type runLock struct {
	sync.Mutex
	users int
}

// lock locks run id and returns the unlock function.
func (l *runLocks) lock(id int64) (unlock func()) {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[int64]*runLock{}
	}
	rl := l.m[id]
	if rl == nil {
		rl = &runLock{}
		l.m[id] = rl
	}
	rl.users++
	l.mu.Unlock()
	rl.Lock()
	return func() {
		rl.Unlock()
		l.mu.Lock()
		if rl.users--; rl.users == 0 {
			delete(l.m, id)
		}
		l.mu.Unlock()
	}
}

// held returns the number of runs currently locked or waited on.
func (l *runLocks) held() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.m)
}
