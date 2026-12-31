package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// Environment lifecycle states.
const (
	EnvStateAvailable = "available"
	EnvStateStopping  = "stopping"
	EnvStateStopped   = "stopped"
)

// Environment is a named deployment target for a repository. Policy changes,
// environment variable changes, and environment secret changes bump Revision,
// invalidating pending approvals before a runner can claim the job. Approvers
// are referenced by user ID so deleted user accounts cannot be impersonated by
// recreating the name.
type Environment struct {
	ID                int64     `json:"id"`
	RepoID            int64     `json:"-"`
	Revision          int64     `json:"-"`
	Name              string    `json:"name"`
	URL               string    `json:"url,omitempty"`
	Refs              []string  `json:"refs"`
	Approvers         []string  `json:"approvers"`
	RequiredApprovals int       `json:"required_approvals"`
	WaitSeconds       int       `json:"wait_seconds"`
	AllowSelfApprove  bool      `json:"allow_self_approve"`
	ProtectedOnly     bool      `json:"protected_only"`
	Locked            bool      `json:"locked"`
	State             string    `json:"state"`
	Ephemeral         bool      `json:"ephemeral,omitempty"`
	PRNumber          int64     `json:"pr_number,omitempty"`
	SourceRef         string    `json:"source_ref,omitempty"`
	OnStopJob         string    `json:"on_stop_job,omitempty"`
	OnStopRunID       int64     `json:"on_stop_run_id,omitempty"`
	AutoStopSeconds   int       `json:"auto_stop_seconds,omitempty"`
	ExpiresAt         time.Time `json:"expires_at,omitempty"`
	StoppedAt         time.Time `json:"stopped_at,omitempty"`
	StoppedBy         string    `json:"stopped_by,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// EnvironmentVariable is a non-secret configuration variable scoped to an environment.
type EnvironmentVariable struct {
	Name      string    `json:"name"`
	Value     string    `json:"value"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// DeploymentAuditEntry records one auditable environment/deployment lifecycle event.
type DeploymentAuditEntry struct {
	ID            int64     `json:"id"`
	RepoID        int64     `json:"-"`
	EnvironmentID int64     `json:"-"`
	Environment   string    `json:"environment"`
	DeploymentID  int64     `json:"deployment_id,omitempty"`
	Action        string    `json:"action"`
	Actor         string    `json:"actor,omitempty"`
	ActorID       int64     `json:"-"`
	Detail        string    `json:"detail,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// Deployment records one deployment attempt to an environment.
type Deployment struct {
	ID            int64     `json:"id"`
	RepoID        int64     `json:"-"`
	EnvironmentID int64     `json:"-"`
	Environment   string    `json:"environment"`
	RunID         int64     `json:"-"`
	RunNumber     int64     `json:"run"`
	JobID         int64     `json:"job_id"`
	Attempt       int       `json:"attempt"`
	SHA           string    `json:"sha"`
	Ref           string    `json:"ref"`
	URL           string    `json:"url,omitempty"`
	Action        string    `json:"action,omitempty"`
	StopReason    string    `json:"stop_reason,omitempty"`
	Actor         string    `json:"actor,omitempty"`
	ActorID       int64     `json:"-"`
	Approver      string    `json:"approver,omitempty"`
	ApproverID    int64     `json:"-"`
	RejectedBy    string    `json:"rejected_by,omitempty"`
	RejectComment string    `json:"reject_comment,omitempty"`
	RollbackOf    int64     `json:"rollback_of,omitempty"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	ApprovedAt    time.Time `json:"approved_at,omitempty"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	FinishedAt    time.Time `json:"finished_at,omitempty"`
}

const envSelect = `SELECT e.id, e.repo_id, e.name, e.url, e.refs, e.wait_seconds, e.allow_self_approve, e.protected_only, e.revision,
	e.state, e.ephemeral, e.pr_number, e.source_ref, e.on_stop_job, e.on_stop_run_id, e.auto_stop_seconds, e.expires_at, e.stopped_at, e.stopped_by,
	e.required_approvals, e.locked, e.created_at, e.updated_at,
	COALESCE((SELECT json_group_array(u.name) FROM environment_approvers a JOIN users u ON a.user_id=u.id WHERE a.environment_id=e.id), '[]')
	FROM environments e`

func scanEnvironment(sc interface{ Scan(...any) error }) (Environment, error) {
	var e Environment
	var refs, approvers string
	var created, updated, expiresAt, stoppedAt int64
	if err := sc.Scan(&e.ID, &e.RepoID, &e.Name, &e.URL, &refs, &e.WaitSeconds, &e.AllowSelfApprove, &e.ProtectedOnly, &e.Revision,
		&e.State, &e.Ephemeral, &e.PRNumber, &e.SourceRef, &e.OnStopJob, &e.OnStopRunID, &e.AutoStopSeconds, &expiresAt, &stoppedAt, &e.StoppedBy,
		&e.RequiredApprovals, &e.Locked, &created, &updated, &approvers); err != nil {
		return e, notFound(err)
	}
	if e.State == "" {
		e.State = EnvStateAvailable
	}
	if e.RequiredApprovals <= 0 {
		e.RequiredApprovals = 1
	}
	if err := json.Unmarshal([]byte(refs), &e.Refs); err != nil {
		return e, err
	}
	if e.Refs == nil {
		e.Refs = []string{}
	}
	if err := json.Unmarshal([]byte(approvers), &e.Approvers); err != nil {
		return e, err
	}
	if e.Approvers == nil {
		e.Approvers = []string{}
	}
	slices.Sort(e.Approvers)
	if expiresAt > 0 {
		e.ExpiresAt = time.Unix(expiresAt, 0)
	}
	if stoppedAt > 0 {
		e.StoppedAt = time.Unix(stoppedAt, 0)
	}
	e.CreatedAt, e.UpdatedAt = time.Unix(created, 0), time.Unix(updated, 0)
	return e, nil
}

func (s *Store) Environments(ctx context.Context, repoID int64) ([]Environment, error) {
	rows, err := s.read.QueryContext(ctx, envSelect+` WHERE e.repo_id=? ORDER BY e.name`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Environment{}
	for rows.Next() {
		e, err := scanEnvironment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) Environment(ctx context.Context, repoID int64, name string) (Environment, error) {
	return scanEnvironment(s.read.QueryRowContext(ctx, envSelect+` WHERE e.repo_id=? AND e.name=?`, repoID, name))
}

func (s *Store) EnvironmentByID(ctx context.Context, id int64) (Environment, error) {
	return scanEnvironment(s.read.QueryRowContext(ctx, envSelect+` WHERE e.id=?`, id))
}

func (s *Store) CountEnvironments(ctx context.Context, repoID int64) (int, error) {
	var n int
	err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM environments WHERE repo_id=?`, repoID).Scan(&n)
	return n, err
}

func (s *Store) SetEnvironment(ctx context.Context, repoID int64, e Environment, approverIDs []int64) (Environment, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Environment{}, err
	}
	defer tx.Rollback()
	if e.Refs == nil {
		e.Refs = []string{}
	}
	refs, err := json.Marshal(e.Refs)
	if err != nil {
		return Environment{}, err
	}
	if e.RequiredApprovals <= 0 {
		e.RequiredApprovals = 1
	}
	ts := now()
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO environments(repo_id,name,url,refs,wait_seconds,allow_self_approve,protected_only,required_approvals,locked,state,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(repo_id,name) DO UPDATE SET
			url=excluded.url,
			refs=excluded.refs,
			wait_seconds=excluded.wait_seconds,
			allow_self_approve=excluded.allow_self_approve,
			protected_only=excluded.protected_only,
			required_approvals=excluded.required_approvals,
			locked=excluded.locked,
			revision=revision+1,
			updated_at=excluded.updated_at
		RETURNING id`,
		repoID, e.Name, e.URL, string(refs), e.WaitSeconds, b2i(e.AllowSelfApprove), b2i(e.ProtectedOnly), e.RequiredApprovals, b2i(e.Locked), EnvStateAvailable, ts, ts).Scan(&id); err != nil {
		return Environment{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM environment_approvers WHERE environment_id=?`, id); err != nil {
		return Environment{}, err
	}
	for _, uid := range approverIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO environment_approvers(environment_id,user_id) VALUES (?,?)`, id, uid); err != nil {
			return Environment{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Environment{}, err
	}
	return s.EnvironmentByID(ctx, id)
}

func (s *Store) DeleteEnvironment(ctx context.Context, repoID int64, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM environments WHERE repo_id=? AND name=?`, repoID, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpsertReviewEnvironment creates or refreshes a temporary review environment.
// It refuses to overwrite an existing non-ephemeral environment.
func (s *Store) UpsertReviewEnvironment(ctx context.Context, repoID int64, e Environment) (Environment, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Environment{}, err
	}
	defer tx.Rollback()
	var existingID int64
	var existingEphemeral bool
	err = tx.QueryRowContext(ctx, `SELECT id, ephemeral FROM environments WHERE repo_id=? AND name=?`, repoID, e.Name).Scan(&existingID, &existingEphemeral)
	if err == nil && !existingEphemeral {
		return Environment{}, fmt.Errorf("environment %q is a persistent environment and cannot be used as an ephemeral review environment", e.Name)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Environment{}, err
	}
	ts := now()
	var exp int64
	if !e.ExpiresAt.IsZero() {
		exp = e.ExpiresAt.Unix()
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO environments(repo_id,name,url,refs,wait_seconds,allow_self_approve,protected_only,state,ephemeral,pr_number,source_ref,on_stop_job,on_stop_run_id,auto_stop_seconds,expires_at,stopped_at,stopped_by,created_at,updated_at)
		VALUES (?,?,?,'[]',0,0,0,'available',1,?,?,?,?,?,?,0,'',?,?)
		ON CONFLICT(repo_id,name) DO UPDATE SET
			url=CASE WHEN excluded.url<>'' THEN excluded.url ELSE environments.url END,
			state='available',
			pr_number=excluded.pr_number,
			source_ref=excluded.source_ref,
			on_stop_job=CASE WHEN excluded.on_stop_job<>'' THEN excluded.on_stop_job ELSE environments.on_stop_job END,
			on_stop_run_id=CASE WHEN excluded.on_stop_run_id>0 THEN excluded.on_stop_run_id ELSE environments.on_stop_run_id END,
			auto_stop_seconds=excluded.auto_stop_seconds,
			expires_at=excluded.expires_at,
			stopped_at=0,
			stopped_by='',
			updated_at=excluded.updated_at
		RETURNING id`,
		repoID, e.Name, e.URL, e.PRNumber, e.SourceRef, e.OnStopJob, e.OnStopRunID, e.AutoStopSeconds, exp, ts, ts).Scan(&id); err != nil {
		return Environment{}, err
	}
	if err := tx.Commit(); err != nil {
		return Environment{}, err
	}
	return s.EnvironmentByID(ctx, id)
}

// MarkEnvironmentState updates an environment's lifecycle state (available, stopping, stopped).
func (s *Store) MarkEnvironmentState(ctx context.Context, envID int64, state, stoppedBy string) error {
	ts := now()
	var stoppedAt int64
	if state == EnvStateStopped {
		stoppedAt = ts
	}
	_, err := s.db.ExecContext(ctx, `UPDATE environments SET state=?, stopped_at=CASE WHEN ?>0 THEN ? ELSE stopped_at END, stopped_by=CASE WHEN ?<>'' THEN ? ELSE stopped_by END, updated_at=? WHERE id=?`,
		state, stoppedAt, stoppedAt, stoppedBy, stoppedBy, ts, envID)
	return err
}

// ReviewEnvironmentsForPR returns active ephemeral review environments for prNumber.
func (s *Store) ReviewEnvironmentsForPR(ctx context.Context, repoID, prNumber int64) ([]Environment, error) {
	rows, err := s.read.QueryContext(ctx, envSelect+` WHERE e.repo_id=? AND e.pr_number=? AND e.ephemeral=1 AND e.state='available' ORDER BY e.name`, repoID, prNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Environment
	for rows.Next() {
		e, err := scanEnvironment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReviewEnvironmentsForRef returns active ephemeral review environments for sourceRef.
func (s *Store) ReviewEnvironmentsForRef(ctx context.Context, repoID int64, sourceRef string) ([]Environment, error) {
	rows, err := s.read.QueryContext(ctx, envSelect+` WHERE e.repo_id=? AND e.source_ref=? AND e.ephemeral=1 AND e.state='available' ORDER BY e.name`, repoID, sourceRef)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Environment
	for rows.Next() {
		e, err := scanEnvironment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ExpiredEnvironments returns up to limit available environments whose expires_at <= before.
func (s *Store) ExpiredEnvironments(ctx context.Context, before time.Time, limit int) ([]Environment, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.read.QueryContext(ctx, envSelect+` WHERE e.expires_at > 0 AND e.expires_at <= ? AND e.state='available' ORDER BY e.expires_at ASC LIMIT ?`, before.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Environment
	for rows.Next() {
		e, err := scanEnvironment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PruneStoppedEnvironments deletes ephemeral environments stopped before cutoff.
func (s *Store) PruneStoppedEnvironments(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM environments WHERE ephemeral=1 AND state='stopped' AND stopped_at > 0 AND stopped_at <= ?`, cutoff.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EnvironmentVariables lists all plaintext variables scoped to envID.
func (s *Store) EnvironmentVariables(ctx context.Context, envID int64) ([]EnvironmentVariable, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT name, value, created_at, updated_at FROM environment_variables WHERE environment_id=? ORDER BY name`, envID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EnvironmentVariable{}
	for rows.Next() {
		var v EnvironmentVariable
		var c, u int64
		if err := rows.Scan(&v.Name, &v.Value, &c, &u); err != nil {
			return nil, err
		}
		v.CreatedAt, v.UpdatedAt = time.Unix(c, 0), time.Unix(u, 0)
		out = append(out, v)
	}
	return out, rows.Err()
}

// SetEnvironmentVariable sets a variable on envID and bumps the environment's revision.
func (s *Store) SetEnvironmentVariable(ctx context.Context, envID int64, name, value string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ts := now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO environment_variables(environment_id,name,value,created_at,updated_at)
		VALUES (?,?,?,?,?)
		ON CONFLICT(environment_id,name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		envID, name, value, ts, ts); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE environments SET revision=revision+1, updated_at=? WHERE id=?`, ts, envID); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteEnvironmentVariable deletes a variable on envID and bumps the environment's revision.
func (s *Store) DeleteEnvironmentVariable(ctx context.Context, envID int64, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM environment_variables WHERE environment_id=? AND name=?`, envID, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE environments SET revision=revision+1, updated_at=? WHERE id=?`, now(), envID); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordDeploymentAudit appends a structured audit record for an environment or deployment.
func (s *Store) RecordDeploymentAudit(ctx context.Context, entry DeploymentAuditEntry) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO deployment_audit(repo_id,environment_id,environment_name,deployment_id,action,actor,actor_id,detail,created_at)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		entry.RepoID, orNull(entry.EnvironmentID), entry.Environment, entry.DeploymentID, entry.Action, entry.Actor, orNull(entry.ActorID), entry.Detail, now())
	return err
}

// DeploymentAudit returns structured deployment audit records newest first.
func (s *Store) DeploymentAudit(ctx context.Context, repoID int64, envName string, limit int) ([]DeploymentAuditEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		rows *sql.Rows
		err  error
	)
	if envName != "" {
		rows, err = s.read.QueryContext(ctx, `SELECT id, repo_id, COALESCE(environment_id,0), environment_name, deployment_id, action, actor, COALESCE(actor_id,0), detail, created_at
			FROM deployment_audit WHERE repo_id=? AND environment_name=? ORDER BY id DESC LIMIT ?`, repoID, envName, limit)
	} else {
		rows, err = s.read.QueryContext(ctx, `SELECT id, repo_id, COALESCE(environment_id,0), environment_name, deployment_id, action, actor, COALESCE(actor_id,0), detail, created_at
			FROM deployment_audit WHERE repo_id=? ORDER BY id DESC LIMIT ?`, repoID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeploymentAuditEntry{}
	for rows.Next() {
		var e DeploymentAuditEntry
		var ts int64
		if err := rows.Scan(&e.ID, &e.RepoID, &e.EnvironmentID, &e.Environment, &e.DeploymentID, &e.Action, &e.Actor, &e.ActorID, &e.Detail, &ts); err != nil {
			return nil, err
		}
		if ts > 0 {
			e.CreatedAt = time.Unix(ts, 0)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ApprovalsForJob returns the usernames who have approved jobID so far.
func (s *Store) ApprovalsForJob(ctx context.Context, jobID int64) ([]string, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT user_name FROM deployment_approvals WHERE job_id=? ORDER BY approved_at, user_name`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// StageDeployment binds a blocked job attempt to its target environment and
// revision, transitions it to nextStatus (StatusReview or StatusQueued), and
// persists its deployment history row.
func (s *Store) StageDeployment(ctx context.Context, j *Job, env Environment, approvedSHA, nextStatus string, dep *Deployment) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status=?, environment=?, environment_url=?, environment_id=?, env_revision=?, approved_sha=?
		WHERE id=? AND attempt=? AND archived=0 AND status='blocked'`,
		nextStatus, env.Name, depURLOrEmpty(dep), env.ID, env.Revision, approvedSHA, j.ID, j.Attempt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if dep != nil {
		action := dep.Action
		if action == "" {
			action = "deploy"
			if dep.RollbackOf > 0 {
				action = "rollback"
			}
		}
		ts := now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO deployments(repo_id,environment_id,environment_name,run_id,run_number,job_id,attempt,sha,ref,url,action,stop_reason,actor,actor_id,rollback_of,status,created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(job_id) DO UPDATE SET status=excluded.status, url=excluded.url, action=excluded.action, stop_reason=excluded.stop_reason`,
			dep.RepoID, env.ID, env.Name, dep.RunID, dep.RunNumber, j.ID, j.Attempt, dep.SHA, dep.Ref, dep.URL, action, dep.StopReason, dep.Actor, orNull(dep.ActorID), dep.RollbackOf, nextStatus, ts); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// RecordWaitingDeployment records a deployment row before a wait timer finishes
// so deployment history reflects deployments waiting on a timer.
func (s *Store) RecordWaitingDeployment(ctx context.Context, dep *Deployment) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO deployments(repo_id,environment_id,environment_name,run_id,run_number,job_id,attempt,sha,ref,url,actor,actor_id,rollback_of,status,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(job_id) DO UPDATE SET status=excluded.status`,
		dep.RepoID, dep.EnvironmentID, dep.Environment, dep.RunID, dep.RunNumber, dep.JobID, dep.Attempt, dep.SHA, dep.Ref, dep.URL, dep.Actor, orNull(dep.ActorID), dep.RollbackOf, dep.Status, now())
	return err
}

// ApproveDeployment atomically checks the environment policy revision,
// configured approver, run, commit SHA, PR status and self-approval rule.
// Supports multi-approver gates (e.RequiredApprovals): each distinct eligible
// approver is recorded in deployment_approvals and the job transitions to
// queued once the required count is reached.
func (s *Store) ApproveDeployment(ctx context.Context, run *Run, id int64, e Environment, actor *User) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ts := now()
	var eligible int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs
		WHERE id=?1 AND run_id=?2 AND archived=0 AND status='review'
		AND (?3=1 OR (COALESCE(manual_user,0)<>?4 AND COALESCE(retry_user,0)<>?4))
		AND EXISTS(SELECT 1 FROM pipeline_runs r JOIN environments e ON e.repo_id=r.repo_id
		JOIN environment_approvers a ON a.environment_id=e.id
		WHERE r.id=?2 AND r.repo_id=?5 AND r.sha=?6 AND r.pr_number=0
		AND (?3=1 OR COALESCE(r.actor_id,0)<>?4)
		AND e.id=?7 AND e.name=jobs.environment AND e.revision=?8 AND e.locked=0 AND a.user_id=?4)`,
		id, run.ID, b2i(e.AllowSelfApprove), actor.ID, run.RepoID, run.SHA, e.ID, e.Revision).Scan(&eligible); err != nil {
		return err
	}
	if eligible != 1 {
		return fmt.Errorf("deployment needs a current approval from an eligible approver")
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO deployment_approvals(job_id,user_id,user_name,approved_at) VALUES (?,?,?,?)`,
		id, actor.ID, actor.Name, ts); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM deployment_approvals da
		JOIN environment_approvers a ON a.environment_id=? AND a.user_id=da.user_id
		WHERE da.job_id=?`, e.ID, id).Scan(&count); err != nil {
		return err
	}
	need := max(1, e.RequiredApprovals)
	if count < need {
		// Record partial approver list on deployments while staying in review.
		var names string
		_ = tx.QueryRowContext(ctx, `SELECT group_concat(user_name, ', ') FROM deployment_approvals WHERE job_id=?`, id).Scan(&names)
		_, _ = tx.ExecContext(ctx, `UPDATE deployments SET approver=? WHERE job_id=?`, names, id)
		return tx.Commit()
	}
	var names string
	_ = tx.QueryRowContext(ctx, `SELECT group_concat(user_name, ', ') FROM deployment_approvals WHERE job_id=?`, id).Scan(&names)
	if names == "" {
		names = actor.Name
	}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status='queued', environment_id=?1, env_revision=?2,
		approver_id=?3, approved_sha=?4, approved_by=?5, approved_at=?6
		WHERE id=?7 AND run_id=?8 AND archived=0 AND status='review'`,
		e.ID, e.Revision, actor.ID, run.SHA, names, ts, id, run.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("deployment needs a current approval from an eligible approver")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE deployments SET status='queued', approver=?, approver_id=?, approved_at=? WHERE job_id=?`,
		names, actor.ID, ts, id); err != nil {
		return err
	}
	return tx.Commit()
}

// RejectDeployment atomically rejects a deployment waiting for approval.
func (s *Store) RejectDeployment(ctx context.Context, runID, jobID int64, actor *User, comment string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ts := now()
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status='cancelled', finished_at=? WHERE id=? AND run_id=? AND archived=0 AND status='review'`, ts, jobID, runID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE deployments SET status='rejected', rejected_by=?, reject_comment=?, finished_at=? WHERE job_id=?`,
		actor.Name, comment, ts, jobID); err != nil {
		return err
	}
	return tx.Commit()
}

// DeploymentApprover re-verifies the approval grant at runner claim time,
// including that the environment policy and secrets have not changed since
// approval and the approver is still listed and not suspended.
func (s *Store) DeploymentApprover(ctx context.Context, j *Job, r *Run, e Environment) (*User, error) {
	return scanUser(s.read.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE suspended=0 AND id=(
		SELECT j.approver_id FROM jobs j JOIN environments e ON e.id=j.environment_id
		JOIN environment_approvers a ON a.environment_id=e.id AND a.user_id=j.approver_id
		WHERE j.id=? AND j.run_id=? AND j.attempt=? AND j.archived=0 AND j.status='running' AND j.cancel_req=0
		AND j.approved_sha=? AND e.repo_id=? AND e.id=? AND e.revision=? AND j.env_revision=e.revision)`,
		j.ID, r.ID, j.Attempt, r.SHA, r.RepoID, e.ID, e.Revision))
}

// DeploymentApprovers returns all distinct non-suspended eligible approvers who
// approved this deployment attempt and remain listed in environment_approvers
// at the same environment revision and commit SHA.
func (s *Store) DeploymentApprovers(ctx context.Context, j *Job, r *Run, e Environment) ([]*User, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT DISTINCT u.id, u.name, u.full_name, u.email, u.email_notifications, u.is_admin, u.is_org, u.suspended, u.suspended_at, u.created_at
		FROM jobs j
		JOIN environments e ON e.id=j.environment_id
		JOIN deployment_approvals da ON da.job_id=j.id
		JOIN environment_approvers a ON a.environment_id=e.id AND a.user_id=da.user_id
		JOIN users u ON u.id=da.user_id
		WHERE j.id=? AND j.run_id=? AND j.attempt=? AND j.archived=0 AND j.status='running' AND j.cancel_req=0
		AND j.approved_sha=? AND e.repo_id=? AND e.id=? AND e.revision=? AND j.env_revision=e.revision
		AND u.suspended=0`,
		j.ID, r.ID, j.Attempt, r.SHA, r.RepoID, e.ID, e.Revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Backwards-compatibility fallback for jobs approved prior to
	// deployment_approvals tracking (when j.approver_id is set directly).
	if len(out) == 0 && j.ApproverID != 0 {
		if u, err := s.DeploymentApprover(ctx, j, r, e); err == nil && u != nil {
			out = append(out, u)
		}
	}
	return out, nil
}

// VerifyEnvironmentGrant re-verifies a running deployment attempt when the
// environment has no required approvers.
func (s *Store) VerifyEnvironmentGrant(ctx context.Context, j *Job, r *Run, e Environment) error {
	var ok int
	err := s.read.QueryRowContext(ctx, `SELECT 1 FROM jobs j JOIN environments e ON e.id=j.environment_id
		WHERE j.id=? AND j.run_id=? AND j.attempt=? AND j.archived=0 AND j.status='running' AND j.cancel_req=0
		AND j.approved_sha=? AND e.repo_id=? AND e.id=? AND e.revision=? AND j.env_revision=e.revision`,
		j.ID, r.ID, j.Attempt, r.SHA, r.RepoID, e.ID, e.Revision).Scan(&ok)
	return notFound(err)
}

// EnvironmentBusy reports whether another deployment to envID is currently running.
func (s *Store) EnvironmentBusy(ctx context.Context, envID, excludeJobID int64) (bool, error) {
	if envID == 0 {
		return false, nil
	}
	var id int64
	err := s.read.QueryRowContext(ctx, `SELECT id FROM jobs WHERE archived=0 AND status='running' AND environment_id IS NOT NULL AND environment_id=? AND id<>? LIMIT 1`, envID, excludeJobID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

const deploymentSelect = `SELECT d.id, d.repo_id, d.environment_id, d.environment_name, d.run_id, d.run_number, d.job_id, d.attempt,
	d.sha, d.ref, d.url, d.action, d.stop_reason, d.actor, COALESCE(d.actor_id,0), d.approver, COALESCE(d.approver_id,0), d.rejected_by, d.reject_comment, d.rollback_of,
	d.status, d.created_at, d.approved_at, d.started_at, d.finished_at FROM deployments d`

func depURLOrEmpty(d *Deployment) string {
	if d == nil {
		return ""
	}
	return d.URL
}

func scanDeployment(sc interface{ Scan(...any) error }) (*Deployment, error) {
	var d Deployment
	var created, approved, started, finished int64
	if err := sc.Scan(&d.ID, &d.RepoID, &d.EnvironmentID, &d.Environment, &d.RunID, &d.RunNumber, &d.JobID, &d.Attempt,
		&d.SHA, &d.Ref, &d.URL, &d.Action, &d.StopReason, &d.Actor, &d.ActorID, &d.Approver, &d.ApproverID, &d.RejectedBy, &d.RejectComment, &d.RollbackOf,
		&d.Status, &created, &approved, &started, &finished); err != nil {
		return nil, notFound(err)
	}
	if created > 0 {
		d.CreatedAt = time.Unix(created, 0)
	}
	if approved > 0 {
		d.ApprovedAt = time.Unix(approved, 0)
	}
	if started > 0 {
		d.StartedAt = time.Unix(started, 0)
	}
	if finished > 0 {
		d.FinishedAt = time.Unix(finished, 0)
	}
	return &d, nil
}

// Deployments lists deployment history newest first. When envID > 0 it filters
// to that environment; otherwise it returns deployments across repoID.
func (s *Store) Deployments(ctx context.Context, repoID, envID int64, limit int, before int64) ([]Deployment, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if before <= 0 {
		before = math.MaxInt64
	}
	var rows *sql.Rows
	var err error
	if envID > 0 {
		rows, err = s.read.QueryContext(ctx, deploymentSelect+` WHERE d.environment_id=? AND d.id<? ORDER BY d.id DESC LIMIT ?`, envID, before, limit)
	} else {
		rows, err = s.read.QueryContext(ctx, deploymentSelect+` WHERE d.repo_id=? AND d.id<? ORDER BY d.id DESC LIMIT ?`, repoID, before, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ds := []Deployment{}
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		ds = append(ds, *d)
	}
	return ds, rows.Err()
}

func (s *Store) DeploymentByID(ctx context.Context, id int64) (*Deployment, error) {
	return scanDeployment(s.read.QueryRowContext(ctx, deploymentSelect+` WHERE d.id=?`, id))
}

func (s *Store) DeploymentByJob(ctx context.Context, jobID int64) (*Deployment, error) {
	return scanDeployment(s.read.QueryRowContext(ctx, deploymentSelect+` WHERE d.job_id=?`, jobID))
}

// RollbackTarget resolves a previous successful deployment to the current
// non-archived job attempt in its run so a fresh deployment attempt can be
// started for that commit and saved job spec.
func (s *Store) RollbackTarget(ctx context.Context, envID, deploymentID int64) (*Deployment, int64, error) {
	dep, err := scanDeployment(s.read.QueryRowContext(ctx, deploymentSelect+` WHERE d.id=? AND d.environment_id=? AND d.status='success'`, deploymentID, envID))
	if err != nil {
		return nil, 0, err
	}
	var origID int64
	if err := s.read.QueryRowContext(ctx, `SELECT COALESCE(original_id, id) FROM jobs WHERE id=?`, dep.JobID).Scan(&origID); err != nil {
		return nil, 0, notFound(err)
	}
	var currentID int64
	if err := s.read.QueryRowContext(ctx, `SELECT id FROM jobs WHERE run_id=? AND archived=0 AND COALESCE(original_id, id)=? LIMIT 1`, dep.RunID, origID).Scan(&currentID); err != nil {
		return nil, 0, notFound(err)
	}
	return dep, currentID, nil
}
