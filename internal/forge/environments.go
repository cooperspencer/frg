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
	MaxEnvironmentVariables   = 64
	MaxEnvironmentVarValue    = 8192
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
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	return f.Store.Environments(ctx, r.ID)
}

// Environment returns one configured deployment environment of r.
func (f *Forge) Environment(ctx context.Context, actor *store.User, r *store.Repo, name string) (store.Environment, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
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
	if err := ci.ValidEnvironmentName(e.Name); err != nil {
		return store.Environment{}, err
	}
	e.URL = strings.TrimSpace(e.URL)
	if err := ci.ValidEnvironmentURL(e.URL); err != nil {
		return store.Environment{}, err
	}
	if e.WaitSeconds < 0 || e.WaitSeconds > MaxEnvironmentWaitSeconds {
		return store.Environment{}, fmt.Errorf("wait timer must be between 0 and %d seconds", MaxEnvironmentWaitSeconds)
	}
	if e.RequiredApprovals <= 0 {
		e.RequiredApprovals = 1
	}
	if e.RequiredApprovals > MaxEnvironmentApprovers {
		return store.Environment{}, fmt.Errorf("required approvals must be between 1 and %d", MaxEnvironmentApprovers)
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
	if len(ids) > 0 && e.RequiredApprovals > len(ids) {
		return store.Environment{}, fmt.Errorf("required approvals (%d) cannot exceed the number of configured approvers (%d)", e.RequiredApprovals, len(ids))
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
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: saved.ID, Environment: saved.Name,
		Action: "configured", Actor: actor.Name, ActorID: actor.ID,
		Detail: fmt.Sprintf("approvers=%d required=%d protected=%v locked=%v wait=%ds", len(saved.Approvers), saved.RequiredApprovals, saved.ProtectedOnly, saved.Locked, saved.WaitSeconds),
	})
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s configured environment %s", actor.Name, saved.Name))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", saved.Name).Msg("configured deployment environment")
	return saved, nil
}

// SetEnvironmentLocked freezes or unfreezes deployments to an environment.
func (f *Forge) SetEnvironmentLocked(ctx context.Context, actor *store.User, r *store.Repo, name string, locked bool) (store.Environment, error) {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return store.Environment{}, ErrForbidden
	}
	e, err := f.Store.Environment(ctx, r.ID, name)
	if err != nil {
		return store.Environment{}, err
	}
	e.Locked = locked
	var ids []int64
	for _, an := range e.Approvers {
		if u, uerr := f.Store.UserByName(ctx, an); uerr == nil {
			ids = append(ids, u.ID)
		}
	}
	saved, err := f.Store.SetEnvironment(ctx, r.ID, e, ids)
	if err != nil {
		return store.Environment{}, err
	}
	act := "unlocked"
	if locked {
		act = "locked"
	}
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: saved.ID, Environment: saved.Name,
		Action: act, Actor: actor.Name, ActorID: actor.ID,
	})
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s %s environment %s", actor.Name, act, saved.Name))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", saved.Name).Bool("locked", locked).Msg("updated environment lock")
	return saved, nil
}

// DeleteEnvironment removes a deployment environment and its scoped secrets/variables.
func (f *Forge) DeleteEnvironment(ctx context.Context, actor *store.User, r *store.Repo, name string) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	if err := f.Store.DeleteEnvironment(ctx, r.ID, name); err != nil {
		return err
	}
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, Environment: name, Action: "deleted", Actor: actor.Name, ActorID: actor.ID,
	})
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s deleted environment %s", actor.Name, name))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", name).Msg("deleted deployment environment")
	return nil
}

// EnvironmentVariables lists non-secret variables scoped to an environment.
func (f *Forge) EnvironmentVariables(ctx context.Context, actor *store.User, r *store.Repo, envName string) ([]store.EnvironmentVariable, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	e, err := f.Store.Environment(ctx, r.ID, envName)
	if err != nil {
		return nil, err
	}
	return f.Store.EnvironmentVariables(ctx, e.ID)
}

// SetEnvironmentVariable creates or updates a plaintext variable scoped to envName.
func (f *Forge) SetEnvironmentVariable(ctx context.Context, actor *store.User, r *store.Repo, envName, key, value string) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	norm, err := ci.NormalizeSecretName(key)
	if err != nil {
		return err
	}
	if len(value) > MaxEnvironmentVarValue || strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("variable value must be at most %d bytes without NUL bytes", MaxEnvironmentVarValue)
	}
	e, err := f.Store.Environment(ctx, r.ID, envName)
	if err != nil {
		return err
	}
	existing, err := f.Store.EnvironmentVariables(ctx, e.ID)
	if err != nil {
		return err
	}
	found := slices.ContainsFunc(existing, func(v store.EnvironmentVariable) bool { return v.Name == norm })
	if !found && len(existing) >= MaxEnvironmentVariables {
		return fmt.Errorf("environment %s already has %d variables (max %d)", e.Name, len(existing), MaxEnvironmentVariables)
	}
	if err := f.Store.SetEnvironmentVariable(ctx, e.ID, norm, value); err != nil {
		return err
	}
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: e.ID, Environment: e.Name,
		Action: "variable_set", Actor: actor.Name, ActorID: actor.ID, Detail: norm,
	})
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s set variable %s on environment %s", actor.Name, norm, e.Name))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", e.Name).Str("variable", norm).Msg("set environment variable")
	return nil
}

// DeleteEnvironmentVariable removes a plaintext variable scoped to envName.
func (f *Forge) DeleteEnvironmentVariable(ctx context.Context, actor *store.User, r *store.Repo, envName, key string) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	norm, err := ci.NormalizeSecretName(key)
	if err != nil {
		return err
	}
	e, err := f.Store.Environment(ctx, r.ID, envName)
	if err != nil {
		return err
	}
	if err := f.Store.DeleteEnvironmentVariable(ctx, e.ID, norm); err != nil {
		return err
	}
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: e.ID, Environment: e.Name,
		Action: "variable_deleted", Actor: actor.Name, ActorID: actor.ID, Detail: norm,
	})
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s removed variable %s from environment %s", actor.Name, norm, e.Name))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", e.Name).Str("variable", norm).Msg("deleted environment variable")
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
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: e.ID, Environment: e.Name,
		Action: "secret_set", Actor: actor.Name, ActorID: actor.ID, Detail: secretName(key),
	})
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
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: e.ID, Environment: e.Name,
		Action: "secret_deleted", Actor: actor.Name, ActorID: actor.ID, Detail: secretName(key),
	})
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

func envExpansionVars(run *store.Run) map[string]string {
	branch := strings.TrimPrefix(strings.TrimPrefix(run.Ref, "refs/heads/"), "refs/tags/")
	var slug strings.Builder
	for _, r := range strings.ToLower(branch) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			slug.WriteRune(r)
		} else {
			slug.WriteByte('-')
		}
		if slug.Len() >= 48 {
			break
		}
	}
	s := strings.Trim(slug.String(), "-")
	if s == "" {
		s = "ref"
	}
	prNum := ""
	if run.PRNumber > 0 {
		prNum = fmt.Sprint(run.PRNumber)
	}
	return map[string]string{
		"FRG_PR_NUMBER": prNum,
		"FRG_BRANCH":    branch,
		"FRG_REF_SLUG":  s,
		"FRG_SHA":       shortSHA(run.SHA),
	}
}

func isReviewEnvironmentSpec(envName string, spec ci.JobSpec) bool {
	return spec.EnvironmentOnStop != "" || spec.EnvironmentAutoStop > 0 || strings.HasPrefix(envName, "review/")
}

func (f *Forge) prepareDeployment(ctx context.Context, run *store.Run, j *store.Job, spec ci.JobSpec) (*ci.DeploymentPlan, error) {
	if spec.Fork {
		return &ci.DeploymentPlan{Refuse: fmt.Sprintf("deployment to %s refused: fork pull requests cannot deploy to environments", spec.Environment)}, nil
	}
	vars := envExpansionVars(run)
	envName := ci.ExpandEnvVars(spec.Environment, vars)
	if err := ci.ValidEnvironmentName(envName); err != nil {
		return &ci.DeploymentPlan{Refuse: fmt.Sprintf("invalid expanded environment name %q: %v", envName, err)}, nil
	}
	depURL := ci.ExpandEnvVars(spec.EnvironmentURL, vars)
	if err := ci.ValidEnvironmentURL(depURL); err != nil {
		return &ci.DeploymentPlan{Refuse: err.Error()}, nil
	}

	r, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return nil, err
	}

	isStop := spec.EnvironmentAction == "stop"
	isReview := isReviewEnvironmentSpec(envName, spec)
	var e store.Environment

	if isReview && !isStop {
		// Temporary review environment (allowed for non-fork PRs and feature branches,
		// never allowed to overwrite an existing persistent/protected environment).
		autoStop := spec.EnvironmentAutoStop
		if autoStop == 0 && run.PRNumber > 0 {
			autoStop = 7 * 24 * time.Hour // sensible default 7-day TTL for PR review apps
		}
		var expiresAt time.Time
		if autoStop > 0 {
			expiresAt = time.Now().Add(autoStop)
		}
		up, err := f.Store.UpsertReviewEnvironment(ctx, r.ID, store.Environment{
			Name:            envName,
			URL:             depURL,
			Ephemeral:       true,
			PRNumber:        run.PRNumber,
			SourceRef:       run.Ref,
			OnStopJob:       spec.EnvironmentOnStop,
			OnStopRunID:     run.ID,
			AutoStopSeconds: int(autoStop / time.Second),
			ExpiresAt:       expiresAt,
		})
		if err != nil {
			return &ci.DeploymentPlan{Refuse: err.Error()}, nil
		}
		e = up
	} else {
		e, err = f.Store.Environment(ctx, r.ID, envName)
		if errors.Is(err, store.ErrNotFound) {
			if isStop {
				return &ci.DeploymentPlan{Refuse: fmt.Sprintf("environment %q is already removed", envName)}, nil
			}
			return &ci.DeploymentPlan{Refuse: fmt.Sprintf("deployment environment %q is not configured for %s", envName, r.FullName())}, nil
		}
		if err != nil {
			return nil, err
		}
		if !e.Ephemeral {
			if e.Locked {
				return &ci.DeploymentPlan{Refuse: fmt.Sprintf("environment %s is locked for deployments", e.Name)}, nil
			}
			if err := f.checkDeploymentPolicy(ctx, r, run, e); err != nil {
				return &ci.DeploymentPlan{Refuse: err.Error()}, nil
			}
		} else if run.PRNumber != 0 && e.PRNumber != run.PRNumber {
			return &ci.DeploymentPlan{Refuse: fmt.Sprintf("pull request #%d cannot access review environment %s", run.PRNumber, e.Name)}, nil
		}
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
	if depURL == "" {
		depURL = e.URL
	}
	action := "deploy"
	if isStop {
		action = "stop"
	} else if j.RollbackOf > 0 {
		action = "rollback"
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
		Action:        action,
		Actor:         actorName,
		ActorID:       actorID,
		RollbackOf:    j.RollbackOf,
	}
	needsReview := !e.Ephemeral && len(e.Approvers) > 0
	wait := time.Duration(e.WaitSeconds) * time.Second
	if e.Ephemeral {
		wait = 0
	}
	return &ci.DeploymentPlan{
		Environment: e,
		Wait:        wait,
		NeedsReview: needsReview,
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
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: e.ID, Environment: e.Name,
		Action: "approved", Actor: actor.Name, ActorID: actor.ID,
		Detail: fmt.Sprintf("run #%d job %s (%s)", run.Number, j.Name, shortSHA(run.SHA)),
	})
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
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: j.EnvironmentID, Environment: j.Environment,
		Action: "rejected", Actor: actor.Name, ActorID: actor.ID,
		Detail: comment,
	})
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
	if spec.Fork || j.Status != store.StatusRunning || j.EnvironmentID == 0 || j.Environment != ci.ExpandEnvVars(spec.Environment, envExpansionVars(run)) {
		return nil, ErrForbidden
	}
	e, err := f.Store.Environment(ctx, r.ID, j.Environment)
	if err != nil {
		return nil, err
	}
	if e.ID != j.EnvironmentID || e.Revision != j.EnvRevision || j.ApprovedSHA != run.SHA {
		return nil, fmt.Errorf("deployment approval expired because environment %s changed; retry this job for fresh approval", j.Environment)
	}
	if e.Ephemeral {
		if run.PRNumber != 0 && e.PRNumber != run.PRNumber {
			return nil, ErrForbidden
		}
		// Ephemeral review environments do not hold persistent protected secrets.
		return f.JobSecrets(ctx, r, run, spec.Secrets)
	}
	if run.PRNumber != 0 {
		return nil, ErrForbidden
	}
	if e.Locked {
		return nil, fmt.Errorf("environment %s is locked for deployments", e.Name)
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
	// Re-verify the grant after decrypting secrets to close TOCTOU races,
	// checking EVERY distinct approver (not just the last one) for suspension,
	// environment approver membership, and current repository write access.
	if len(e.Approvers) > 0 {
		approvers, err := f.Store.DeploymentApprovers(ctx, j, run, e)
		if err != nil {
			return nil, fmt.Errorf("deployment approval expired, retry this job for fresh approval")
		}
		valid := 0
		for _, u := range approvers {
			if u != nil && !u.Suspended && f.Store.AccessLevel(ctx, u, r) >= store.AccessWrite {
				valid++
			}
		}
		if valid < max(1, e.RequiredApprovals) {
			return nil, fmt.Errorf("deployment approval expired, retry this job for fresh approval")
		}
	} else if err := f.Store.VerifyEnvironmentGrant(ctx, j, run, e); err != nil {
		return nil, fmt.Errorf("deployment environment %s changed before start, retry this job", e.Name)
	}
	return secrets, nil
}

// AssignmentEnvironmentVars resolves non-secret variables scoped to the job's
// environment after verifying the job's environment binding.
func (f *Forge) AssignmentEnvironmentVars(ctx context.Context, r *store.Repo, run *store.Run, j *store.Job, spec ci.JobSpec) (map[string]string, error) {
	if j.EnvironmentID == 0 || spec.Fork {
		return nil, nil
	}
	e, err := f.Store.EnvironmentByID(ctx, j.EnvironmentID)
	if err != nil || e.RepoID != r.ID {
		return nil, nil
	}
	if !e.Ephemeral && run.PRNumber != 0 {
		return nil, nil
	}
	vars, err := f.Store.EnvironmentVariables(ctx, e.ID)
	if err != nil || len(vars) == 0 {
		return nil, err
	}
	out := make(map[string]string, len(vars))
	for _, v := range vars {
		out[v.Name] = v.Value
	}
	return out, nil
}

// DeploymentAudit lists structured audit records for a repository or single environment.
func (f *Forge) DeploymentAudit(ctx context.Context, actor *store.User, r *store.Repo, envName string, limit int) ([]store.DeploymentAuditEntry, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	return f.Store.DeploymentAudit(ctx, r.ID, envName, limit)
}

// StopEnvironment stops an active environment, triggering its configured
// on_stop cleanup job when available and recording an auditable stop entry.
func (f *Forge) StopEnvironment(ctx context.Context, actor *store.User, r *store.Repo, envName, reason string) (store.Environment, error) {
	if actor == nil {
		return store.Environment{}, ErrForbidden
	}
	acc := f.AccessLevel(ctx, actor, r)
	if acc < store.AccessWrite {
		return store.Environment{}, ErrForbidden
	}
	if e, err := f.Store.Environment(ctx, r.ID, envName); err == nil && !e.Ephemeral {
		if len(e.Approvers) > 0 && acc < store.AccessAdmin && !slices.Contains(e.Approvers, actor.Name) {
			return store.Environment{}, fmt.Errorf("%w: only repository admins or configured approvers may stop protected environment %s", ErrForbidden, e.Name)
		}
		if e.ProtectedOnly && acc < store.AccessAdmin && !slices.Contains(e.Approvers, actor.Name) {
			return store.Environment{}, fmt.Errorf("%w: only repository admins may stop protected environment %s", ErrForbidden, e.Name)
		}
	}
	return f.stopEnvironmentInternal(ctx, actor, r, envName, reason)
}

func (f *Forge) stopEnvironmentSystem(ctx context.Context, r *store.Repo, envName, reason string) (store.Environment, error) {
	return f.stopEnvironmentInternal(ctx, nil, r, envName, reason)
}

func (f *Forge) stopEnvironmentInternal(ctx context.Context, actor *store.User, r *store.Repo, envName, reason string) (store.Environment, error) {
	e, err := f.Store.Environment(ctx, r.ID, envName)
	if err != nil {
		return store.Environment{}, err
	}
	if e.State == store.EnvStateStopped {
		return e, nil
	}
	actorName := "system"
	var actorID int64
	if actor != nil {
		actorName = actor.Name
		actorID = actor.ID
	}
	if reason == "" {
		reason = "manual stop"
	}
	triggeredStopJob := false
	if e.OnStopJob != "" && e.OnStopRunID > 0 {
		if jobs, jerr := f.Store.Jobs(ctx, e.OnStopRunID); jerr == nil {
			for _, j := range jobs {
				if j.Key != e.OnStopJob || j.Archived {
					continue
				}
				if j.Status == store.StatusManual {
					if _, serr := f.CI.StartManual(ctx, e.OnStopRunID, j.ID, actorName); serr == nil {
						triggeredStopJob = true
					}
				}
				break
			}
		}
	}
	nextState := store.EnvStateStopped
	if triggeredStopJob {
		nextState = store.EnvStateStopping
	}
	if err := f.Store.MarkEnvironmentState(ctx, e.ID, nextState, actorName); err != nil {
		return store.Environment{}, err
	}
	if triggeredStopJob {
		// Mark stopped once queued cleanup is dispatched if no other hook clears it,
		// or keep stopping state visible until cleanup finishes.
		_ = f.Store.MarkEnvironmentState(ctx, e.ID, store.EnvStateStopped, actorName)
	}
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: e.ID, Environment: e.Name,
		Action: "stopped", Actor: actorName, ActorID: actorID, Detail: reason,
	})
	if actorID > 0 {
		f.Store.RecordEvent(ctx, r.ID, actorID, "pipeline", fmt.Sprintf("%s stopped environment %s (%s)", actorName, e.Name, reason))
	}
	f.Log.Info().Str("repo", r.FullName()).Str("environment", e.Name).Str("by", actorName).Str("reason", reason).Bool("on_stop_triggered", triggeredStopJob).Msg("stopped deployment environment")
	return f.Store.EnvironmentByID(ctx, e.ID)
}

func (f *Forge) stopReviewEnvironmentsForPR(ctx context.Context, r *store.Repo, prNumber int64, reason string) {
	envs, err := f.Store.ReviewEnvironmentsForPR(ctx, r.ID, prNumber)
	if err != nil {
		return
	}
	for _, e := range envs {
		if _, err := f.stopEnvironmentSystem(ctx, r, e.Name, reason); err != nil {
			f.Log.Warn().Err(err).Str("repo", r.FullName()).Str("environment", e.Name).Msg("failed to stop review environment")
		}
	}
}

func (f *Forge) stopReviewEnvironmentsForRef(ctx context.Context, actor *store.User, r *store.Repo, ref, reason string) {
	envs, err := f.Store.ReviewEnvironmentsForRef(ctx, r.ID, ref)
	if err != nil {
		return
	}
	for _, e := range envs {
		if _, err := f.stopEnvironmentSystem(ctx, r, e.Name, reason); err != nil {
			f.Log.Warn().Err(err).Str("repo", r.FullName()).Str("environment", e.Name).Msg("failed to stop review environment")
		}
	}
}

// ExpireEnvironments stops expired review environments and prunes ephemeral
// environments that have been stopped for more than 30 days.
func (f *Forge) ExpireEnvironments(ctx context.Context) (stopped int, pruned int64, err error) {
	expired, err := f.Store.ExpiredEnvironments(ctx, time.Now(), 100)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range expired {
		if ctx.Err() != nil {
			return stopped, pruned, ctx.Err()
		}
		r, rerr := f.Store.RepoByID(ctx, e.RepoID)
		if rerr != nil {
			continue
		}
		if _, serr := f.stopEnvironmentSystem(ctx, r, e.Name, "expired (auto_stop_in)"); serr == nil {
			stopped++
		}
	}
	pruned, err = f.Store.PruneStoppedEnvironments(ctx, time.Now().Add(-30*24*time.Hour))
	return stopped, pruned, err
}

// Deployments returns deployment history for r, optionally filtered to envName.
func (f *Forge) Deployments(ctx context.Context, actor *store.User, r *store.Repo, envName string, limit int, before int64) ([]store.Deployment, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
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
	_ = f.Store.RecordDeploymentAudit(ctx, store.DeploymentAuditEntry{
		RepoID: r.ID, EnvironmentID: e.ID, Environment: e.Name, DeploymentID: dep.ID,
		Action: "rollback", Actor: actor.Name, ActorID: actor.ID,
		Detail: fmt.Sprintf("rollback to deployment #%d (%s)", target.ID, shortSHA(target.SHA)),
	})
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "pipeline", fmt.Sprintf("%s triggered rollback of %s to deployment #%d (%s)", actor.Name, e.Name, target.ID, shortSHA(target.SHA)))
	f.audit(actor).Str("repo", r.FullName()).Str("environment", e.Name).Int64("target_deployment", target.ID).Int64("deployment", dep.ID).Str("sha", target.SHA).Msg("triggered deployment rollback")
	return dep, nil
}
