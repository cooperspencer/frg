package forge

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

const (
	MaxEnvironmentsPerRepo    = 64
	MaxEnvironmentRefs        = 32
	MaxEnvironmentApprovers   = 32
	MaxEnvironmentWaitSeconds = 7 * 24 * 3600 // 7 days
	MaxRejectComment          = 500
)

// NormalizeEnvironmentRef validates and normalizes an environment ref pattern.
// Bare branch names or globs (e.g. "main", "release/*") are normalized to
// "refs/heads/..."; explicit "refs/heads/..." and "refs/tags/..." are kept.
func NormalizeEnvironmentRef(raw string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" || len(ref) > 255 {
		return "", fmt.Errorf("invalid branch or tag pattern %q", raw)
	}
	if strings.ContainsAny(ref, "\x00\n\r\t ") {
		return "", fmt.Errorf("invalid branch or tag pattern %q", raw)
	}
	if !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + ref
	}
	if !strings.HasPrefix(ref, "refs/heads/") && !strings.HasPrefix(ref, "refs/tags/") {
		return "", fmt.Errorf("invalid branch or tag pattern %q (must match refs/heads/* or refs/tags/*)", raw)
	}
	if len(ref) > 255 {
		return "", fmt.Errorf("branch or tag pattern %q is too long", raw)
	}
	// Validate glob syntax on non-** segments.
	check := strings.ReplaceAll(ref, "**", "*")
	if _, err := path.Match(check, ""); err != nil {
		return "", fmt.Errorf("invalid branch or tag pattern %q: %w", raw, err)
	}
	return ref, nil
}

// ParseEnvironmentWait parses a wait duration ("5m", "30s", "0") or bare integer seconds.
func ParseEnvironmentWait(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		secs := int(d / time.Second)
		if d < 0 || d%time.Second != 0 || secs > MaxEnvironmentWaitSeconds {
			return 0, fmt.Errorf("wait timer must be whole seconds between 0 and %ds", MaxEnvironmentWaitSeconds)
		}
		return secs, nil
	}
	var secs int
	if _, err := fmt.Sscanf(s, "%d", &secs); err == nil && fmt.Sprint(secs) == s {
		if secs < 0 || secs > MaxEnvironmentWaitSeconds {
			return 0, fmt.Errorf("wait timer must be between 0 and %ds", MaxEnvironmentWaitSeconds)
		}
		return secs, nil
	}
	return 0, fmt.Errorf("invalid wait timer %q (use seconds or duration like 30s, 5m)", raw)
}

// Environments lists all configured deployment environments of r.
func (f *Forge) Environments(ctx context.Context, actor *store.User, r *store.Repo) ([]store.Environment, error) {
	if f.Store.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	return f.Store.Environments(ctx, r.ID)
}

// Environment returns one configured deployment environment of r.
func (f *Forge) Environment(ctx context.Context, actor *store.User, r *store.Repo, name string) (store.Environment, error) {
	if f.Store.AccessLevel(ctx, actor, r) < store.AccessRead {
		return store.Environment{}, ErrForbidden
	}
	return f.Store.Environment(ctx, r.ID, name)
}

// SetEnvironment creates or updates a deployment environment. Only repository
// admins may configure environments. Changing policy bumps the environment
// revision, expiring pending approvals before a runner can claim the job.
func (f *Forge) SetEnvironment(ctx context.Context, actor *store.User, r *store.Repo, e store.Environment) (store.Environment, error) {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return store.Environment{}, ErrForbidden
	}
	e.Name = strings.TrimSpace(e.Name)
	if err := store.ValidName(e.Name); err != nil {
		return store.Environment{}, fmt.Errorf("environment name: %w", err)
	}
	e.URL = strings.TrimSpace(e.URL)
	if err := ci.ValidEnvironmentURL(e.URL); err != nil {
		return store.Environment{}, err
	}
	if e.WaitSeconds < 0 || e.WaitSeconds > MaxEnvironmentWaitSeconds {
		return store.Environment{}, fmt.Errorf("wait timer must be between 0 and %d seconds", MaxEnvironmentWaitSeconds)
	}
	if len(e.Refs) > MaxEnvironmentRefs {
		return store.Environment{}, fmt.Errorf("at most %d allowed ref patterns", MaxEnvironmentRefs)
	}
	refs := make([]string, 0, len(e.Refs))
	for _, raw := range e.Refs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		norm, err := NormalizeEnvironmentRef(raw)
		if err != nil {
			return store.Environment{}, err
		}
		if !slices.Contains(refs, norm) {
			refs = append(refs, norm)
		}
	}
	e.Refs = refs

	if len(e.Approvers) > MaxEnvironmentApprovers {
		return store.Environment{}, fmt.Errorf("at most %d approvers", MaxEnvironmentApprovers)
	}
	var ids []int64
	for _, name := range e.Approvers {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		u, err := f.Store.UserByName(ctx, name)
		if err != nil || u.IsOrg || f.Store.AccessLevel(ctx, u, r) < store.AccessWrite {
			return store.Environment{}, fmt.Errorf("approver %q must be a user with write access to %s", name, r.FullName())
		}
		if !slices.Contains(ids, u.ID) {
			ids = append(ids, u.ID)
		}
	}
	// Enforce bounded number of environments per repository on creation.
	if _, err := f.Store.Environment(ctx, r.ID, e.Name); errors.Is(err, store.ErrNotFound) {
		n, err := f.Store.CountEnvironments(ctx, r.ID)
		if err != nil {
			return store.Environment{}, err
		}
		if n >= MaxEnvironmentsPerRepo {
			return store.Environment{}, fmt.Errorf("repository already has %d environments (max %d)", n, MaxEnvironmentsPerRepo)
		}
	} else if err != nil {
		return store.Environment{}, err
	}

	saved, err := f.Store.SetEnvironment(ctx, r.ID, e, ids)
	if err != nil {
		return store.Environment{}, err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s configured environment %s", actor.Name, saved.Name))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", saved.Name).Msg("configured deployment environment")
	return saved, nil
}

// DeleteEnvironment removes a deployment environment and its scoped secrets.
func (f *Forge) DeleteEnvironment(ctx context.Context, actor *store.User, r *store.Repo, name string) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	if err := f.Store.DeleteEnvironment(ctx, r.ID, name); err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s deleted environment %s", actor.Name, name))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", name).Msg("deleted deployment environment")
	return nil
}

// EnvironmentSecrets lists secret names scoped to an environment (never values).
func (f *Forge) EnvironmentSecrets(ctx context.Context, actor *store.User, r *store.Repo, envName string) ([]SecretInfo, error) {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return nil, ErrForbidden
	}
	e, err := f.Store.Environment(ctx, r.ID, envName)
	if err != nil {
		return nil, err
	}
	ss, err := f.Store.Secrets(ctx, store.SecretScope{EnvironmentID: e.ID})
	if err != nil {
		return nil, err
	}
	out := make([]SecretInfo, 0, len(ss))
	for _, s := range ss {
		out = append(out, SecretInfo{Name: s.Name, UpdatedAt: s.CreatedAt})
	}
	return out, nil
}

// SetEnvironmentSecret encrypts and saves an environment-scoped secret.
func (f *Forge) SetEnvironmentSecret(ctx context.Context, actor *store.User, r *store.Repo, envName, key, value string) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	e, err := f.Store.Environment(ctx, r.ID, envName)
	if err != nil {
		return err
	}
	prot := false
	if err := f.setSecret(ctx, store.SecretScope{EnvironmentID: e.ID}, key, value, &prot); err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s set secret %s on environment %s", actor.Name, secretName(key), e.Name))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", e.Name).Str("secret", secretName(key)).Msg("set environment secret")
	return nil
}

// DeleteEnvironmentSecret removes an environment-scoped secret.
func (f *Forge) DeleteEnvironmentSecret(ctx context.Context, actor *store.User, r *store.Repo, envName, key string) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	e, err := f.Store.Environment(ctx, r.ID, envName)
	if err != nil {
		return err
	}
	if err := f.deleteSecret(ctx, store.SecretScope{EnvironmentID: e.ID}, key); err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s removed secret %s from environment %s", actor.Name, secretName(key), e.Name))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", e.Name).Str("secret", secretName(key)).Msg("deleted environment secret")
	return nil
}

func (f *Forge) checkDeploymentPolicy(ctx context.Context, r *store.Repo, run *store.Run, e store.Environment) error {
	if run.RepoID != r.ID {
		return ErrForbidden
	}
	if run.PRNumber != 0 {
		return fmt.Errorf("deployments to %s are not allowed from pull requests", e.Name)
	}
	if !strings.HasPrefix(run.Ref, "refs/heads/") && !strings.HasPrefix(run.Ref, "refs/tags/") {
		return fmt.Errorf("environment %s only allows branch or tag refs (got %s)", e.Name, run.Ref)
	}
	if len(e.Refs) > 0 && !slices.ContainsFunc(e.Refs, func(pattern string) bool { return ci.GlobMatch(pattern, run.Ref) }) {
		return fmt.Errorf("environment %s does not allow deployments from %s", e.Name, run.Ref)
	}
	if e.ProtectedOnly {
		why, err := f.notProtected(ctx, r, run)
		if err != nil {
			return err
		}
		if why != "" {
			return fmt.Errorf("environment %s requires a protected branch or tag: %s", e.Name, why)
		}
	}
	return nil
}

func (f *Forge) prepareDeployment(ctx context.Context, run *store.Run, j *store.Job, spec ci.JobSpec) (*ci.DeploymentPlan, error) {
	if spec.Fork || run.PRNumber != 0 {
		return &ci.DeploymentPlan{Refuse: fmt.Sprintf("deployment to %s refused: pull requests cannot deploy to environments", spec.Environment)}, nil
	}
	r, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return nil, err
	}
	e, err := f.Store.Environment(ctx, r.ID, spec.Environment)
	if errors.Is(err, store.ErrNotFound) {
		return &ci.DeploymentPlan{Refuse: fmt.Sprintf("deployment environment %q is not configured for %s", spec.Environment, r.FullName())}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := f.checkDeploymentPolicy(ctx, r, run, e); err != nil {
		return &ci.DeploymentPlan{Refuse: err.Error()}, nil
	}
	actorName, actorID := run.Actor, run.ActorID
	if j.RetryUser > 0 {
		actorID = j.RetryUser
		if u, err := f.Store.UserByID(ctx, j.RetryUser); err == nil {
			actorName = u.Name
		}
	} else if j.ManualUser > 0 {
		actorID = j.ManualUser
		actorName = j.ManualBy
	}
	depURL := spec.EnvironmentURL
	if depURL == "" {
		depURL = e.URL
	}
	dep := &store.Deployment{
		RepoID:        r.ID,
		EnvironmentID: e.ID,
		Environment:   e.Name,
		RunID:         run.ID,
		RunNumber:     run.Number,
		JobID:         j.ID,
		Attempt:       j.Attempt,
		SHA:           run.SHA,
		Ref:           run.Ref,
		URL:           depURL,
		Actor:         actorName,
		ActorID:       actorID,
		RollbackOf:    j.RollbackOf,
	}
	return &ci.DeploymentPlan{
		Environment: e,
		Wait:        time.Duration(e.WaitSeconds) * time.Second,
		NeedsReview: len(e.Approvers) > 0,
		Deployment:  dep,
	}, nil
}

// ApproveDeployment approves a deployment job waiting in StatusReview.
// Approval is bound to the exact attempt ID, commit SHA and environment
// revision. Self-approval is refused unless the environment explicitly opts in.
func (f *Forge) ApproveDeployment(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, jobID int64) (*store.Job, error) {
	if actor == nil || run.RepoID != r.ID || f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
	}
	j, err := f.Store.JobByID(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if j.RunID != run.ID || j.Archived {
		return nil, store.ErrNotFound
	}
	if j.Status != store.StatusReview {
		return nil, fmt.Errorf("job %s is %s: only a deployment waiting for approval can be approved", j.Name, j.Status)
	}
	e, err := f.Store.Environment(ctx, r.ID, j.Environment)
	if err != nil {
		return nil, err
	}
	if err := f.checkDeploymentPolicy(ctx, r, run, e); err != nil {
		return nil, err
	}
	if !slices.Contains(e.Approvers, actor.Name) {
		return nil, fmt.Errorf("%w: %s is not a configured approver for environment %s", ErrForbidden, actor.Name, e.Name)
	}
	if !e.AllowSelfApprove {
		if actor.ID == run.ActorID || (j.ManualUser > 0 && actor.ID == j.ManualUser) || (j.RetryUser > 0 && actor.ID == j.RetryUser) {
			return nil, fmt.Errorf("%w: self-approval is disabled for environment %s", ErrForbidden, e.Name)
		}
	}
	if err := f.Store.ApproveDeployment(ctx, run, jobID, e, actor); err != nil {
		return nil, err
	}
	f.Logs.Append(j.ID, []byte(fmt.Sprintf("\x1b[2m[frg] deployment to %s approved by %s at %s\x1b[0m\n", e.Name, actor.Name, time.Now().UTC().Format(time.RFC3339))))
	if err := f.CI.Advance(ctx, run.ID); err != nil {
		return nil, err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "pipeline", fmt.Sprintf("%s approved deployment of %s #%d to %s (%s)", actor.Name, run.Pipeline, run.Number, e.Name, shortSHA(run.SHA)))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", e.Name).Int64("job", j.ID).Str("sha", run.SHA).Msg("approved deployment")
	return f.Store.JobByID(ctx, jobID)
}

// RejectDeployment rejects a deployment job waiting in StatusReview.
func (f *Forge) RejectDeployment(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, jobID int64, comment string) (*store.Job, error) {
	if actor == nil || run.RepoID != r.ID {
		return nil, ErrForbidden
	}
	acc := f.Store.AccessLevel(ctx, actor, r)
	if acc < store.AccessWrite {
		return nil, ErrForbidden
	}
	j, err := f.Store.JobByID(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if j.RunID != run.ID || j.Archived {
		return nil, store.ErrNotFound
	}
	if j.Status != store.StatusReview {
		return nil, fmt.Errorf("job %s is %s: only a deployment waiting for approval can be rejected", j.Name, j.Status)
	}
	e, err := f.Store.Environment(ctx, r.ID, j.Environment)
	if err == nil {
		if acc < store.AccessAdmin && !slices.Contains(e.Approvers, actor.Name) {
			return nil, fmt.Errorf("%w: %s is not an approver for environment %s", ErrForbidden, actor.Name, e.Name)
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	} else if acc < store.AccessAdmin {
		return nil, ErrForbidden
	}
	comment = strings.TrimSpace(comment)
	if len(comment) > MaxRejectComment {
		comment = comment[:MaxRejectComment]
	}
	if err := f.Store.RejectDeployment(ctx, run.ID, jobID, actor, comment); err != nil {
		return nil, err
	}
	msg := fmt.Sprintf("[frg] deployment to %s rejected by %s", j.Environment, actor.Name)
	if comment != "" {
		msg += ": " + comment
	}
	f.Logs.Append(j.ID, []byte("\x1b[31m"+msg+"\x1b[0m\n"))
	if err := f.CI.Advance(ctx, run.ID); err != nil {
		return nil, err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "pipeline", fmt.Sprintf("%s rejected deployment of %s #%d to %s (%s)", actor.Name, run.Pipeline, run.Number, j.Environment, shortSHA(run.SHA)))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", j.Environment).Int64("job", j.ID).Str("sha", run.SHA).Msg("rejected deployment")
	return f.Store.JobByID(ctx, jobID)
}

// AssignmentSecrets resolves secrets for a claimed, running job. For
// environment deployments it verifies policy and approval before AND after
// reading environment secrets so a concurrent policy or secret change fails
// closed without releasing credentials to the runner.
func (f *Forge) AssignmentSecrets(ctx context.Context, r *store.Repo, run *store.Run, j *store.Job, spec ci.JobSpec) (*JobSecrets, error) {
	if spec.Environment == "" && j.Environment == "" {
		return f.JobSecrets(ctx, r, run, spec.Secrets)
	}
	if spec.Fork || run.PRNumber != 0 || j.Environment != spec.Environment || j.Status != store.StatusRunning || j.EnvironmentID == 0 {
		return nil, ErrForbidden
	}
	e, err := f.Store.Environment(ctx, r.ID, j.Environment)
	if err != nil {
		return nil, err
	}
	if e.ID != j.EnvironmentID || e.Revision != j.EnvRevision || j.ApprovedSHA != run.SHA {
		return nil, fmt.Errorf("deployment approval expired because environment %s changed; retry this job for fresh approval", j.Environment)
	}
	if err := f.checkDeploymentPolicy(ctx, r, run, e); err != nil {
		return nil, err
	}
	if len(e.Approvers) > 0 && j.ApprovedBy == "" {
		return nil, ErrForbidden
	}
	secrets, err := f.jobSecrets(ctx, r, run, spec.Secrets, e.ID)
	if err != nil {
		return nil, err
	}
	// Re-verify the grant after decrypting secrets to close TOCTOU races.
	if len(e.Approvers) > 0 {
		u, err := f.Store.DeploymentApprover(ctx, j, run, e)
		if err != nil || f.Store.AccessLevel(ctx, u, r) < store.AccessWrite {
			return nil, fmt.Errorf("deployment approval expired, retry this job for fresh approval")
		}
	} else if err := f.Store.VerifyEnvironmentGrant(ctx, j, run, e); err != nil {
		return nil, fmt.Errorf("deployment environment %s changed before start, retry this job", e.Name)
	}
	return secrets, nil
}

// Deployments returns deployment history for r, optionally filtered to envName.
func (f *Forge) Deployments(ctx context.Context, actor *store.User, r *store.Repo, envName string, limit int, before int64) ([]store.Deployment, error) {
	if f.Store.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	var envID int64
	if envName != "" {
		e, err := f.Store.Environment(ctx, r.ID, envName)
		if err != nil {
			return nil, err
		}
		envID = e.ID
	}
	return f.Store.Deployments(ctx, r.ID, envID, limit, before)
}

// RollbackDeployment triggers a new deployment attempt for a previous
// successful deployment from the environment's history. All current
// environment rules (allowed refs, wait timer, required approvers, no
// self-approval, and serialization) are enforced on the rollback deployment.
func (f *Forge) RollbackDeployment(ctx context.Context, actor *store.User, r *store.Repo, envName string, deploymentID int64) (*store.Deployment, error) {
	if actor == nil || f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
	}
	e, err := f.Store.Environment(ctx, r.ID, envName)
	if err != nil {
		return nil, err
	}
	target, currentJobID, err := f.Store.RollbackTarget(ctx, e.ID, deploymentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: no successful deployment #%d in environment %s", ErrNotFound, deploymentID, e.Name)
		}
		return nil, err
	}
	run, err := f.Store.RunByID(ctx, target.RunID)
	if err != nil {
		return nil, err
	}
	if err := f.checkDeploymentPolicy(ctx, r, run, e); err != nil {
		return nil, err
	}
	nj, err := f.CI.RetryJobAs(ctx, run.ID, currentJobID, actor.ID, store.RetryRollback, target.ID)
	if err != nil {
		return nil, err
	}
	dep, err := f.Store.DeploymentByJob(ctx, nj.ID)
	if err != nil {
		return nil, err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "pipeline", fmt.Sprintf("%s triggered rollback of %s to deployment #%d (%s)", actor.Name, e.Name, target.ID, shortSHA(target.SHA)))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", e.Name).Int64("target_deployment", target.ID).Int64("deployment", dep.ID).Str("sha", target.SHA).Msg("triggered deployment rollback")
	return dep, nil
}
