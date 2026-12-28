package ci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	ChangedFiles []string
	Only         string // manual: restrict to a single pipeline name (optional)
	ChangeID     int64  // the ref change that starts the runs; each starts once
	Protected    bool   // SHA is on a protected branch or tag: jobs may get protected secrets
}

// LoadPipelines reads all pipeline definitions at sha.
func (o *Orchestrator) LoadPipelines(ctx context.Context, g *gitx.Repo, sha string) (map[string]*Pipeline, map[string]error) {
	pipes := map[string]*Pipeline{}
	errs := map[string]error{}
	var files []string
	for _, root := range []string{RootFile, LegacyRootFile} {
		if _, _, err := g.Blob(ctx, sha, root, 1); err == nil {
			files = append(files, root)
			break
		}
	}
	for _, dir := range []string{PipelineDir, LegacyPipelineDir} {
		n := len(files)
		if list, err := g.ListFiles(ctx, sha, dir); err == nil {
			for _, f := range list {
				if IsPipelineFile(f) {
					files = append(files, f)
				}
			}
		}
		if len(files) > n {
			break
		}
	}
	if len(files) > MaxPipelineFiles {
		errs[PipelineDir] = fmt.Errorf("too many pipeline files (%d, max %d)", len(files), MaxPipelineFiles)
		files = files[:MaxPipelineFiles]
	}
	for _, f := range files {
		loader := pipelineLoader{resolve: o.Template, stack: map[string]bool{}}
		p, err := loader.load(ctx, g, sha, Include{File: f}, false)
		if err != nil {
			errs[f] = err
			continue
		}
		pipes[f] = p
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

// Dispatch creates runs for every pipeline matching t. It returns the runs created.
func (o *Orchestrator) Dispatch(ctx context.Context, repo *store.Repo, t Trigger) ([]*store.Run, error) {
	g := gitx.Open(o.RepoPath(repo))
	pipes, errs := o.LoadPipelines(ctx, g, t.SHA)
	ev := Event{Kind: t.Kind, Ref: t.Ref, BaseBranch: t.BaseBranch, ChangedFiles: t.ChangedFiles}
	var runs []*store.Run
	for file, perr := range errs {
		if t.Only != "" && t.Only != file && t.Only != pipelineName(file, nil) {
			continue
		}
		if _, err := o.started(ctx, repo, t, file); err == nil {
			continue
		}
		// Surface broken definitions as errored runs so authors notice.
		r, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: pipelineName(file, nil), File: file, Trigger: t.Kind,
			Ref: t.Ref, SHA: t.SHA, HeadSHA: t.HeadSHA, BaseSHA: t.BaseSHA, PRNumber: t.PRNumber, Status: store.StatusError, Error: perr.Error(), ChangeID: t.ChangeID}, t.ActorID, nil)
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
		if t.Only != "" && t.Only != name && t.Only != file {
			continue
		}
		if t.Kind == "manual" && t.Only != "" {
			// explicit manual trigger of a named pipeline always runs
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
		specs := p.Expand(name)
		var jobs []store.NewJob
		gated := false
		for _, s := range specs {
			if t.FromFork {
				s.Secrets, s.Fork = nil, true
			}
			b, _ := json.Marshal(s)
			blocked := s.Condition != "" || s.When != "" || s.Delay > 0 || s.Environment != ""
			gated = gated || blocked
			jobs = append(jobs, store.NewJob{Blocked: blocked, Key: s.Key, Name: s.Name, Spec: string(b), Needs: s.Needs, Labels: s.Labels, Environment: s.Environment, EnvironmentURL: s.EnvironmentURL})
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
		r, err := o.Store.CreateRun(ctx, &store.Run{Group: group.Group, Supersede: group.Cancel, RepoID: repo.ID, Pipeline: name, File: file, Trigger: t.Kind,
			Ref: t.Ref, SHA: t.SHA, HeadSHA: t.HeadSHA, BaseSHA: t.BaseSHA, PRNumber: t.PRNumber, Status: status, Warnings: p.Warnings, Protected: t.Protected, ChangeID: t.ChangeID}, t.ActorID, jobs)
		if err != nil {
			return runs, err
		}
		if gated && !t.Hold {
			if err := o.Advance(ctx, r.ID); err != nil { // wakes runners
				return runs, err
			}
			r, err = o.Store.RunByID(ctx, r.ID)
			if err != nil {
				return runs, err
			}
		} else if !t.Hold {
			o.wakeRunners(ctx, r)
		}
		runs = append(runs, r)
		if o.Step != nil {
			o.Step("run created")
		}
		if err := o.supersede(ctx, r); err != nil {
			return runs, err
		}
		if err := o.recordStart(ctx, repo, t, r); err != nil {
			return runs, err
		}
	}
	if len(runs) > 0 {
		o.Broker.Publish(fmt.Sprintf("runs:%d", repo.ID))
	}
	return runs, nil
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

// Advance recomputes blocked jobs and the overall run status after a job of
// the run changed. It is idempotent.
func (o *Orchestrator) Advance(ctx context.Context, runID int64) error {
	defer o.runs.lock(runID)()
	return o.advance(ctx, runID, true)
}

// advance recomputes blocked jobs and the overall run status. If something
// changed, it notifies subscribers and wakes runners that may take what is
// queued now. changed indicates the caller already modified the run or its jobs.
func (o *Orchestrator) advance(ctx context.Context, runID int64, changed bool) error {
	run, err := o.Store.RunByID(ctx, runID)
	if err != nil {
		return err
	}
	for pass := 0; ; pass++ { // unblocking/skipping can cascade through arbitrary DAG depths
		jobs, err := o.Store.Jobs(ctx, runID)
		if err != nil {
			return err
		}
		byKey := map[string][]*store.Job{}
		for _, j := range jobs {
			byKey[j.Key] = append(byKey[j.Key], j)
		}
		progress := false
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
					return err
				}
				if spec.FailFast && slices.ContainsFunc(cells, func(j *store.Job) bool { return !store.IsTerminal(j.Status) && !j.CancelReq }) {
					if err := o.Store.StopMatrix(ctx, runID, key); err != nil {
						return err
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
				return err
			}
			res, ready := dependencyResults(run, j.Needs, byKey)
			if !ready {
				continue
			}
			next := store.StatusQueued
			match, err := res.matches(spec.Condition, j.Needs)
			if err != nil {
				return err
			}
			if !match || (spec.Condition == "" && res.unsuccessful && !spec.Always) {
				next = store.StatusSkipped
			}
			if next == store.StatusQueued {
				switch {
				case spec.When == "manual" && j.ManualBy == "":
					next = store.StatusManual
				case spec.Delay > 0 && j.DueAt.IsZero():
					ok, err := o.Store.DelayJob(ctx, j.ID, time.Now().Add(spec.Delay))
					if err != nil {
						return err
					}
					if ok {
						progress = true
						o.wakeTimer()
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
						return err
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
								return err
							}
						}
						ok, err := o.Store.DelayEnvJob(ctx, j.ID, time.Now().Add(plan.Wait))
						if err != nil {
							return err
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
						return err
					}
					changed = changed || ok
					continue
				}
			}
			ok, err := o.Store.UnblockJob(ctx, j, next)
			if err != nil {
				return err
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
		return err
	}
	status := aggregate(jobs)
	if status != run.Status {
		if err := o.Store.SetRunStatus(ctx, runID, status, ""); err != nil {
			return err
		}
		if store.IsTerminal(status) {
			o.Store.RecordEvent(ctx, run.RepoID, 0, "pipeline", fmt.Sprintf("pipeline %s #%d %s", run.Pipeline, run.Number, status))
			if o.Finished != nil {
				run.Status = status
				o.Finished(ctx, run)
			}
		}
		changed = true
	}
	if !changed {
		return nil
	}
	o.Logs.StatusChanged(jobs)
	o.Broker.Publish(fmt.Sprintf("run:%d", runID))
	o.Broker.Publish(fmt.Sprintf("runs:%d", run.RepoID))
	run.Status = status
	o.wakeRunners(ctx, run)
	return nil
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
	return o.finish(ctx, j, status, exitCode, false)
}

func (o *Orchestrator) finish(ctx context.Context, j *store.Job, status string, exitCode int, stale bool) error {
	defer o.runs.lock(j.RunID)()
	var spec JobSpec
	retryReason := ""
	if (status == store.StatusFailure || status == store.StatusError) && j.Attempt < store.MaxAttempts &&
		json.Unmarshal([]byte(j.Spec), &spec) == nil && spec.AutoRetry(status, stale, j.AutoCount) {
		if stale {
			retryReason = store.RetryRequeue
		} else {
			retryReason = store.RetryAuto
		}
	}
	nextID, err := o.Store.FinishAttempt(ctx, j, status, exitCode, stale, retryReason)
	if err != nil {
		return err
	}
	if o.JobEnded != nil {
		o.JobEnded(j.ID)
	}
	if stale {
		msg := fmt.Sprintf("\n\x1b[31m[frg] runner %q stopped responding; job marked as error\x1b[0m\n", j.Runner)
		if nextID > 0 {
			msg += fmt.Sprintf("\x1b[33m[frg] requeued as attempt %d (#%d)\x1b[0m\n", j.Attempt+1, nextID)
		} else if spec.When == "manual" {
			msg += "\x1b[33m[frg] not requeued automatically: manual jobs must be retried and started manually\x1b[0m\n"
		} else if spec.Deploys() {
			msg += "\x1b[33m[frg] not requeued automatically: deployment and package publishing jobs must be retried manually\x1b[0m\n"
		}
		o.Logs.Append(j.ID, []byte(msg))
	} else if nextID > 0 {
		o.Logs.Append(j.ID, []byte(fmt.Sprintf("\n\x1b[33m[frg] automatically retrying as attempt %d (#%d)\x1b[0m\n", j.Attempt+1, nextID)))
	}
	if nextID > 0 {
		// The archived job is excluded from Store.Jobs in advance(), so wake its
		// log followers explicitly.
		o.Logs.StatusChanged([]*store.Job{j})
	}
	return o.advance(ctx, j.RunID, true)
}

// Approve releases a run that is waiting for approval.
func (o *Orchestrator) Approve(ctx context.Context, runID int64) error {
	defer o.runs.lock(runID)()
	if err := o.Store.ApproveRun(ctx, runID); err != nil {
		return err
	}
	return o.advance(ctx, runID, true) // also wakes waiting runners
}

func (o *Orchestrator) Cancel(ctx context.Context, runID int64) error {
	defer o.runs.lock(runID)()
	var jobIDs []int64
	if o.JobEnded != nil {
		if jobs, err := o.Store.Jobs(ctx, runID); err == nil {
			for _, j := range jobs {
				jobIDs = append(jobIDs, j.ID)
			}
		}
	}
	if err := o.Store.CancelRun(ctx, runID); err != nil {
		return err
	}
	for _, id := range jobIDs {
		o.JobEnded(id)
	}
	o.wakeTimer()
	return o.advance(ctx, runID, true)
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
	defer o.runs.lock(runID)()
	run, err := o.Store.RunByID(ctx, runID)
	if err != nil {
		return 0, err
	}
	if jobID == 0 && !store.IsTerminal(run.Status) {
		return 0, fmt.Errorf("run is still in progress")
	}
	jobs, err := o.Store.Jobs(ctx, runID)
	if err != nil {
		return 0, err
	}
	if len(jobs) == 0 {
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
			return 0, store.ErrNotFound
		}
		if !store.IsTerminal(target.Status) {
			return 0, fmt.Errorf("job %s is %s: only a finished job can be retried", target.Name, target.Status)
		}
		if target.Status == store.StatusSkipped {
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
		return 0, err
	}
	if err := o.advance(ctx, runID, true); err != nil {
		return 0, err
	}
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
		if err := o.finish(ctx, j, store.StatusError, -1, true); err != nil && err != store.ErrNotFound {
			o.Log.Error().Err(err).Int64("job", j.ID).Msg("reap")
		}
	}
	// Sweep runs whose jobs were cancelled while blocked etc. Publish nothing
	// unless a run actually changed.
	ids, _ := o.Store.ActiveRunIDs(ctx)
	for _, id := range ids {
		unlock := o.runs.lock(id)
		if err := o.advance(ctx, id, false); err != nil && !errors.Is(err, store.ErrNotFound) {
			o.Log.Error().Err(err).Int64("run", id).Msg("reap")
		}
		unlock()
	}
}

func (o *Orchestrator) Loop(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	wake := o.timerWake()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var id, runID int64
	var alarm <-chan time.Time
	refresh := true
	for {
		if refresh {
			var due time.Time
			var err error
			id, runID, due, err = o.Store.NextDelayed(ctx)
			refresh = err != nil
			alarm = nil
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				o.Log.Error().Err(err).Msg("finding next delayed job")
			} else if id != 0 {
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
		select {
		case <-wake:
			refresh = true
		case <-alarm:
			if err := o.releaseDelayed(ctx, runID, id); err != nil && !errors.Is(err, store.ErrNotFound) {
				o.Log.Error().Err(err).Msg("starting delayed job")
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
	defer o.runs.lock(runID)()
	j, err := o.Store.JobByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if j.RunID != runID || j.Archived {
		return nil, store.ErrNotFound
	}
	if j.Status == store.StatusApproval {
		return nil, fmt.Errorf("job %s is waiting for pull request approval", j.Name)
	}
	if j.Status == store.StatusReview {
		return nil, fmt.Errorf("job %s is waiting for deployment approval for %s", j.Name, j.Environment)
	}
	if j.Status == store.StatusDelayed && j.EnvWaited {
		return nil, fmt.Errorf("job %s is waiting for environment %s wait timer until %s", j.Name, j.Environment, j.DueAt.UTC().Format(time.RFC3339))
	}
	if j.Status != store.StatusManual && j.Status != store.StatusDelayed {
		return nil, fmt.Errorf("job %s is %s: only a waiting manual or delayed job can be started", j.Name, j.Status)
	}
	wasDelayed := j.Status == store.StatusDelayed
	if err := o.Store.ReleaseJob(ctx, runID, id, actor); err != nil {
		return nil, err
	}
	if err := o.advance(ctx, runID, true); err != nil {
		return nil, err
	}
	if wasDelayed {
		o.wakeTimer()
	}
	return o.Store.JobByID(ctx, id)
}

func (o *Orchestrator) releaseDelayed(ctx context.Context, runID, id int64) error {
	defer o.runs.lock(runID)()
	if err := o.Store.ReleaseJob(ctx, runID, id, ""); err != nil {
		return err
	}
	return o.advance(ctx, runID, true)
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
		if err := o.Cancel(ctx, id); err != nil {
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
