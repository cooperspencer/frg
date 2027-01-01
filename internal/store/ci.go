package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Run and job states.
const (
	StatusReview  = "review"
	StatusManual  = "manual"
	StatusDelayed = "delayed"
	StatusBlocked = "blocked"
	// StatusApproval: the run (and its jobs) waits for someone with write
	// access to approve it, e.g. a pull request from a fork by an outsider.
	StatusApproval  = "approval"
	StatusQueued    = "queued"
	StatusPending   = "pending"
	StatusRunning   = "running"
	StatusSuccess   = "success"
	StatusFailure   = "failure"
	StatusCancelled = "cancelled"
	StatusSkipped   = "skipped"
	StatusError     = "error"
)

func IsTerminal(status string) bool {
	switch status {
	case StatusSuccess, StatusFailure, StatusCancelled, StatusSkipped, StatusError:
		return true
	}
	return false
}

// ------------------------------------------------------------------ secrets
//
// The store keeps secret values opaque; encryption and name rules live in the
// forge service layer.

// SecretScope selects repository secrets (RepoID), owner secrets (OwnerID), or
// deployment environment secrets (EnvironmentID). Exactly one is set.
type SecretScope struct {
	EnvironmentID int64
	RepoID        int64
	OwnerID       int64
}

func (sc SecretScope) sql() (table, col string, id int64) {
	if sc.EnvironmentID != 0 {
		return "environment_secrets", "environment_id", sc.EnvironmentID
	}
	if sc.RepoID != 0 {
		return "secrets", "repo_id", sc.RepoID
	}
	return "owner_secrets", "owner_id", sc.OwnerID
}

// Binding is the AEAD additional data tying a ciphertext to its row.
func (sc SecretScope) Binding(name string) string {
	if sc.EnvironmentID != 0 {
		return fmt.Sprintf("environment:%d:%s", sc.EnvironmentID, name)
	}
	if sc.RepoID != 0 {
		return fmt.Sprintf("repo:%d:%s", sc.RepoID, name)
	}
	return fmt.Sprintf("owner:%d:%s", sc.OwnerID, name)
}

type Secret struct {
	Scope     SecretScope
	Name      string
	CreatedAt time.Time
	Value     string // as stored: ciphertext when Encrypted
	Encrypted bool
	Protected bool // only for runs on protected branches and tags
}

// SetSecret saves a value. protected nil keeps what a secret that exists
// already has; a new one is then unprotected. Changing an environment secret
// bumps the environment's revision so pending approvals expire.
func (s *Store) SetSecret(ctx context.Context, sc SecretScope, name, value string, encrypted bool, protected *bool) error {
	table, col, id := sc.sql()
	if sc.EnvironmentID == 0 {
		_, err := s.db.ExecContext(ctx, `INSERT INTO `+table+`(`+col+`,name,value,encrypted,created_at,protected) VALUES (?1,?2,?3,?4,?5,COALESCE(?6,0))
			ON CONFLICT(`+col+`,name) DO UPDATE SET value=excluded.value, encrypted=excluded.encrypted, created_at=excluded.created_at, protected=COALESCE(?6,protected)`,
			id, name, value, encrypted, now(), protected)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ts := now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(`+col+`,name,value,encrypted,created_at,protected) VALUES (?1,?2,?3,?4,?5,COALESCE(?6,0))
		ON CONFLICT(`+col+`,name) DO UPDATE SET value=excluded.value, encrypted=excluded.encrypted, created_at=excluded.created_at, protected=COALESCE(?6,protected)`,
		id, name, value, encrypted, ts, protected); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE environments SET revision=revision+1, updated_at=? WHERE id=?`, ts, sc.EnvironmentID); err != nil {
		return err
	}
	return tx.Commit()
}

// ProtectSecret changes only whether a secret is protected.
func (s *Store) ProtectSecret(ctx context.Context, sc SecretScope, name string, on bool) error {
	table, col, id := sc.sql()
	res, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET protected=? WHERE `+col+`=? AND name=?`, on, id, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateSecretValue rewrites a value in place (re-encryption) without
// touching its timestamp or invalidating environment approvals.
func (s *Store) UpdateSecretValue(ctx context.Context, sc SecretScope, name, value string, encrypted bool) error {
	table, col, id := sc.sql()
	_, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET value=?, encrypted=? WHERE `+col+`=? AND name=?`, value, encrypted, id, name)
	return err
}

func (s *Store) DeleteSecret(ctx context.Context, sc SecretScope, name string) error {
	table, col, id := sc.sql()
	if sc.EnvironmentID == 0 {
		res, err := s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+col+`=? AND name=?`, id, name)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+col+`=? AND name=?`, id, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE environments SET revision=revision+1, updated_at=? WHERE id=?`, now(), sc.EnvironmentID); err != nil {
		return err
	}
	return tx.Commit()
}

// Secrets lists the secrets of one scope, sorted by name, values included.
func (s *Store) Secrets(ctx context.Context, sc SecretScope) ([]Secret, error) {
	table, col, id := sc.sql()
	out, err := s.scanSecrets(ctx, `SELECT 0, 0, 0, name, value, encrypted, protected, created_at FROM `+table+` WHERE `+col+`=? ORDER BY name`, id)
	for i := range out {
		out[i].Scope = sc
	}
	return out, err
}

// AllSecrets returns every secret of every scope (for key migration and backup verification).
func (s *Store) AllSecrets(ctx context.Context) ([]Secret, error) {
	return s.scanSecrets(ctx, `SELECT repo_id, 0, 0, name, value, encrypted, protected, created_at FROM secrets
		UNION ALL SELECT 0, owner_id, 0, name, value, encrypted, protected, created_at FROM owner_secrets
		UNION ALL SELECT 0, 0, environment_id, name, value, encrypted, protected, created_at FROM environment_secrets`)
}

func (s *Store) scanSecrets(ctx context.Context, q string, args ...any) ([]Secret, error) {
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Secret
	for rows.Next() {
		var sc Secret
		var ts int64
		if err := rows.Scan(&sc.Scope.RepoID, &sc.Scope.OwnerID, &sc.Scope.EnvironmentID, &sc.Name, &sc.Value, &sc.Encrypted, &sc.Protected, &ts); err != nil {
			return nil, err
		}
		sc.CreatedAt = time.Unix(ts, 0)
		out = append(out, sc)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ runners

const (
	RunnerScopeInstance = "instance"
	RunnerScopeOrg      = "org"
	RunnerScopeRepo     = "repo"
)

type Runner struct {
	ID   int64
	Name string
	// Labels is what jobs are matched against: Reported plus Extra.
	Labels []string
	// Reported are the labels the runner sends when it connects (executor,
	// OS, architecture and its --labels); Extra are set on the server by an
	// admin (runner create, runner labels) and survive reconnects.
	Reported, Extra []string
	// Repos are the repositories the runner serves (owner/name): nil if that
	// isn't set, "*" for all of them. Empty means none: the ones listed were
	// deleted. ci.runner_repos can restrict it further.
	Repos []string
	// Scope is "instance", "org", or "repo".
	Scope     string
	OwnerID   int64  // set when Scope == "org"
	OwnerName string // org login name when Scope == "org"
	RepoID    int64  // set when Scope == "repo"
	RepoName  string // "owner/repo" when Scope == "repo"
	// Protected: only jobs on protected branches and tags.
	Protected bool
	Enabled   bool
	Draining  bool
	// Capability and host metadata reported by the runner on claim.
	Features    []string
	OS          string
	Arch        string
	Executor    string
	Concurrency int
	MaxMemory   string
	MaxCPUs     string
	ActiveJobs  int
	LastSeen    time.Time
	Version     string
	CreatedAt   time.Time
}

// RunnerMeta holds the capability and host metadata a runner reports on claim.
type RunnerMeta struct {
	Version     string
	Labels      []string
	Features    []string
	OS          string
	Arch        string
	Executor    string
	Concurrency int
	MaxMemory   string
	MaxCPUs     string
}

// HasFeature reports whether the runner advertises capability f.
func (r *Runner) HasFeature(f string) bool {
	return slices.Contains(r.Features, f)
}

// SupportsServices reports whether this runner can execute jobs with service containers.
func (r *Runner) SupportsServices() bool {
	if len(r.Features) > 0 {
		return r.HasFeature("services")
	}
	if r.Executor == "shell" {
		return false
	}
	if r.Executor == "docker" || r.Executor == "podman" || r.Executor == "kubernetes" {
		return true
	}
	return !(slices.Contains(r.Labels, "shell") && !slices.Contains(r.Labels, "docker") && !slices.Contains(r.Labels, "podman") && !slices.Contains(r.Labels, "kubernetes"))
}

// RunnerSeenEvery is how often a waiting runner's last_seen is written at most.
const RunnerSeenEvery = 30 * time.Second

// Online reports whether the runner asked for work recently. Idle runners
// update last_seen at most every RunnerSeenEvery and long-poll for up to 25s.
func (r *Runner) Online() bool { return time.Since(r.LastSeen) < 3*RunnerSeenEvery }

// MergeLabels returns a's labels followed by b's that a lacks.
func MergeLabels(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range append(append([]string{}, a...), b...) {
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	return out
}

// CleanLabels trims labels, drops empty and duplicate ones and checks each
// is a single word (no commas or spaces: they are stored comma separated).
func CleanLabels(labels []string) ([]string, error) {
	var out []string
	for _, l := range labels {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if strings.ContainsAny(l, ", \t\n") {
			return nil, fmt.Errorf("invalid label %q: no spaces or commas", l)
		}
		out = append(out, l)
	}
	return MergeLabels(out, nil), nil
}

// ParseLabels splits a comma-separated label list (see CleanLabels).
func ParseLabels(s string) ([]string, error) {
	return CleanLabels(strings.Split(s, ","))
}

const runnerCols = `runners.id, runners.name, runners.labels, runners.extra_labels, runners.enabled, runners.draining,
	runners.last_seen, runners.version, runners.created_at, runners.protected, runners.repo_access,
	runners.scope, COALESCE(runners.owner_id, 0), COALESCE((SELECT u.name FROM users u WHERE u.id=runners.owner_id), ''),
	COALESCE(runners.repo_id, 0), COALESCE((SELECT u.name || '/' || r.name FROM repos r JOIN users u ON u.id=r.owner_id WHERE r.id=runners.repo_id), ''),
	runners.features, runners.os, runners.arch, runners.executor, runners.concurrency, runners.max_memory, runners.max_cpus,
	(SELECT COUNT(*) FROM jobs j WHERE j.runner_id=runners.id AND j.archived=0 AND j.status='running'),
	(SELECT COALESCE(group_concat(u.name || '/' || r.name), '') FROM runner_repos x JOIN repos r ON r.id=x.repo_id JOIN users u ON u.id=r.owner_id WHERE x.runner_id=runners.id)`

func scanRunner(sc interface{ Scan(...any) error }) (*Runner, error) {
	var r Runner
	var labels, extra, access, repos, features string
	var ls, c int64
	if err := sc.Scan(
		&r.ID, &r.Name, &labels, &extra, &r.Enabled, &r.Draining,
		&ls, &r.Version, &c, &r.Protected, &access,
		&r.Scope, &r.OwnerID, &r.OwnerName, &r.RepoID, &r.RepoName,
		&features, &r.OS, &r.Arch, &r.Executor, &r.Concurrency, &r.MaxMemory, &r.MaxCPUs,
		&r.ActiveJobs, &repos,
	); err != nil {
		return nil, notFound(err)
	}
	if r.Scope == "" {
		r.Scope = RunnerScopeInstance
	}
	r.Reported, r.Extra = splitList(labels), splitList(extra)
	r.Labels = MergeLabels(r.Reported, r.Extra)
	r.Features = splitList(features)
	switch access {
	case "all":
		r.Repos = []string{"*"}
	case "listed":
		r.Repos = append([]string{}, splitList(repos)...)
		slices.Sort(r.Repos)
	}
	r.LastSeen, r.CreatedAt = time.Unix(ls, 0), time.Unix(c, 0)
	return &r, nil
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// CreateRunner registers an instance-scoped runner and returns its plaintext auth token.
func (s *Store) CreateRunner(ctx context.Context, name string, labels []string) (string, error) {
	return s.CreateScopedRunner(ctx, name, RunnerScopeInstance, 0, 0, labels)
}

// CreateScopedRunner registers a runner scoped to instance, org (ownerID), or repo (repoID).
func (s *Store) CreateScopedRunner(ctx context.Context, name, scope string, ownerID, repoID int64, labels []string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	labels, err := CleanLabels(labels)
	if err != nil {
		return "", err
	}
	if scope == "" {
		scope = RunnerScopeInstance
	}
	var oid, rid any
	if ownerID > 0 {
		oid = ownerID
	}
	if repoID > 0 {
		rid = repoID
	}
	tok, hash := RandomToken("fgr_")
	_, err = s.db.ExecContext(ctx, `INSERT INTO runners(name,token_hash,extra_labels,scope,owner_id,repo_id,created_at) VALUES (?,?,?,?,?,?,?)`,
		name, hash, strings.Join(labels, ","), scope, oid, rid, now())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return "", fmt.Errorf("runner %q already exists", name)
	}
	return tok, err
}

func (s *Store) Runners(ctx context.Context) ([]*Runner, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+runnerCols+` FROM runners ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Runner
	for rows.Next() {
		r, err := scanRunner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunnersByOwner lists organization-scoped runners owned by ownerID.
func (s *Store) RunnersByOwner(ctx context.Context, ownerID int64) ([]*Runner, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+runnerCols+` FROM runners WHERE owner_id=? ORDER BY name`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Runner
	for rows.Next() {
		r, err := scanRunner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunnersByRepo lists project-scoped runners belonging to repoID.
func (s *Store) RunnersByRepo(ctx context.Context, repoID int64) ([]*Runner, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+runnerCols+` FROM runners WHERE repo_id=? ORDER BY name`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Runner
	for rows.Next() {
		r, err := scanRunner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) RunnerByName(ctx context.Context, name string) (*Runner, error) {
	return scanRunner(s.read.QueryRowContext(ctx, `SELECT `+runnerCols+` FROM runners WHERE name=?`, name))
}

func (s *Store) RunnerByID(ctx context.Context, id int64) (*Runner, error) {
	return scanRunner(s.read.QueryRowContext(ctx, `SELECT `+runnerCols+` FROM runners WHERE id=?`, id))
}

func (s *Store) RunnerByToken(ctx context.Context, token string) (*Runner, error) {
	return scanRunner(s.read.QueryRowContext(ctx, `SELECT `+runnerCols+` FROM runners WHERE token_hash=?`, HashToken(token)))
}

func (s *Store) RunnerSeen(ctx context.Context, id int64, version string, labels []string) {
	every := int64(RunnerSeenEvery / time.Second)
	if labels != nil {
		joined := strings.Join(labels, ",")
		// Preserve high-risk reported labels ("shell", "docker-socket") so a
		// compromised runner cannot clear them to bypass runnerNeedsRepos.
		s.db.ExecContext(ctx, `UPDATE runners SET last_seen=?1, version=?2,
			labels=trim(
				CASE WHEN (',' || labels || ',') LIKE '%,shell,%' AND (',' || ?3 || ',') NOT LIKE '%,shell,%' THEN 'shell,' ELSE '' END ||
				CASE WHEN (',' || labels || ',') LIKE '%,docker-socket,%' AND (',' || ?3 || ',') NOT LIKE '%,docker-socket,%' THEN 'docker-socket,' ELSE '' END ||
				?3, ',')
			WHERE id=?4 AND (last_seen<=?1-?5 OR version<>?2 OR labels<>?3)`,
			now(), version, joined, id, every)
		return
	}
	s.db.ExecContext(ctx, `UPDATE runners SET last_seen=?1 WHERE id=?2 AND last_seen<=?1-?3`, now(), id, every)
}

// RunnerSeenMeta updates last_seen and reported runner metadata/capabilities
// when changed or when RunnerSeenEvery has elapsed. High-risk executor/label
// markers ("shell", "docker-socket") are sticky once observed so a compromised
// runner cannot downgrade its reported capabilities to bypass repository
// allowlists.
func (s *Store) RunnerSeenMeta(ctx context.Context, id int64, m RunnerMeta) error {
	every := int64(RunnerSeenEvery / time.Second)
	labels := strings.Join(m.Labels, ",")
	features := strings.Join(m.Features, ",")
	_, err := s.db.ExecContext(ctx, `UPDATE runners
		SET last_seen=?1, version=?2,
			labels=trim(
				CASE WHEN (',' || labels || ',') LIKE '%,shell,%' AND (',' || ?3 || ',') NOT LIKE '%,shell,%' THEN 'shell,' ELSE '' END ||
				CASE WHEN (',' || labels || ',') LIKE '%,docker-socket,%' AND (',' || ?3 || ',') NOT LIKE '%,docker-socket,%' THEN 'docker-socket,' ELSE '' END ||
				?3, ','),
			features=?4, os=?5, arch=?6,
			executor=CASE WHEN lower(executor)='shell' THEN executor ELSE ?7 END,
			concurrency=?8, max_memory=?9, max_cpus=?10
		WHERE id=?11 AND (last_seen<=?1-?12 OR version<>?2 OR labels<>?3 OR features<>?4 OR os<>?5 OR arch<>?6 OR executor<>?7 OR concurrency<>?8 OR max_memory<>?9 OR max_cpus<>?10)`,
		now(), m.Version, labels, features, m.OS, m.Arch, m.Executor, m.Concurrency, m.MaxMemory, m.MaxCPUs, id, every)
	return err
}

// RotateRunnerToken generates a new bearer token for runner id, immediately
// revoking its previous credential.
func (s *Store) RotateRunnerToken(ctx context.Context, id int64) (string, error) {
	tok, hash := RandomToken("fgr_")
	res, err := s.db.ExecContext(ctx, `UPDATE runners SET token_hash=? WHERE id=?`, hash, id)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	return tok, nil
}

// SetRunnerDraining toggles draining mode: a draining runner stops claiming new
// jobs while its running jobs finish normally.
func (s *Store) SetRunnerDraining(ctx context.Context, id int64, draining bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE runners SET draining=? WHERE id=?`, b2i(draining), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RunnerRegToken is a short-lived, single-use token that exchanges for a new
// runner credential via POST /api/v1/runner/register.
type RunnerRegToken struct {
	ID        int64
	Scope     string
	OwnerID   int64
	RepoID    int64
	Labels    []string
	Protected bool
	ExpiresAt time.Time
	UsedAt    time.Time
	CreatedAt time.Time
}

// CreateRunnerRegToken creates a short-lived single-use registration token.
func (s *Store) CreateRunnerRegToken(ctx context.Context, scope string, ownerID, repoID int64, labels []string, protected bool, ttl time.Duration) (string, *RunnerRegToken, error) {
	labels, err := CleanLabels(labels)
	if err != nil {
		return "", nil, err
	}
	if scope == "" {
		scope = RunnerScopeInstance
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	var oid, rid any
	if ownerID > 0 {
		oid = ownerID
	}
	if repoID > 0 {
		rid = repoID
	}
	t := now()
	exp := t + int64(ttl/time.Second)
	tok, hash := RandomToken("fgrreg_")
	res, err := s.db.ExecContext(ctx, `INSERT INTO runner_reg_tokens(token_hash,scope,owner_id,repo_id,labels,protected,expires_at,created_at) VALUES (?,?,?,?,?,?,?,?)`,
		hash, scope, oid, rid, strings.Join(labels, ","), b2i(protected), exp, t)
	if err != nil {
		return "", nil, err
	}
	id, _ := res.LastInsertId()
	return tok, &RunnerRegToken{
		ID: id, Scope: scope, OwnerID: ownerID, RepoID: repoID, Labels: labels, Protected: protected,
		ExpiresAt: time.Unix(exp, 0), CreatedAt: time.Unix(t, 0),
	}, nil
}

// ConsumeRunnerRegToken atomically redeems a valid, unexpired, unused
// registration token and creates a new runner with a fresh fgr_ credential.
func (s *Store) ConsumeRunnerRegToken(ctx context.Context, regToken, name string, extraLabels []string) (*Runner, string, error) {
	if err := ValidName(name); err != nil {
		return nil, "", err
	}
	extraLabels, err := CleanLabels(extraLabels)
	if err != nil {
		return nil, "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()

	var rt RunnerRegToken
	var lbls string
	var exp, used int64
	err = tx.QueryRowContext(ctx, `SELECT id, scope, COALESCE(owner_id,0), COALESCE(repo_id,0), labels, protected, expires_at, used_at
		FROM runner_reg_tokens WHERE token_hash=?`, HashToken(regToken)).
		Scan(&rt.ID, &rt.Scope, &rt.OwnerID, &rt.RepoID, &lbls, &rt.Protected, &exp, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	t := now()
	if used > 0 || exp <= t {
		return nil, "", fmt.Errorf("registration token has expired or was already used")
	}
	res, err := tx.ExecContext(ctx, `UPDATE runner_reg_tokens SET used_at=? WHERE id=? AND used_at=0`, t, rt.ID)
	if err != nil {
		return nil, "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, "", fmt.Errorf("registration token was already used")
	}
	mergedLabels := MergeLabels(splitList(lbls), extraLabels)
	var oid, rid any
	if rt.OwnerID > 0 {
		oid = rt.OwnerID
	}
	if rt.RepoID > 0 {
		rid = rt.RepoID
	}
	runnerTok, runnerHash := RandomToken("fgr_")
	rres, err := tx.ExecContext(ctx, `INSERT INTO runners(name,token_hash,extra_labels,scope,owner_id,repo_id,protected,created_at) VALUES (?,?,?,?,?,?,?,?)`,
		name, runnerHash, strings.Join(mergedLabels, ","), rt.Scope, oid, rid, b2i(rt.Protected), t)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, "", fmt.Errorf("runner %q already exists", name)
		}
		return nil, "", err
	}
	newID, _ := rres.LastInsertId()
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	rn, err := s.RunnerByID(ctx, newID)
	return rn, runnerTok, err
}

// SetRunnerLabels replaces the labels an admin gave a runner (Extra). The
// ones the runner reports itself are kept: change those with its --labels.
func (s *Store) SetRunnerLabels(ctx context.Context, id int64, labels []string) error {
	labels, err := CleanLabels(labels)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE runners SET extra_labels=? WHERE id=?`, strings.Join(labels, ","), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetRunnerEnabled(ctx context.Context, id int64, on bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runners SET enabled=? WHERE id=?`, b2i(on), id)
	return err
}

// SetRunnerRepos sets which repositories a runner serves: all of them, the
// ones with these IDs, or, with neither, whatever applies when nothing is set.
func (s *Store) SetRunnerRepos(ctx context.Context, id int64, all bool, repoIDs []int64) error {
	access := ""
	switch {
	case all:
		access, repoIDs = "all", nil
	case len(repoIDs) > 0:
		access = "listed"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE runners SET repo_access=? WHERE id=?`, access, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM runner_repos WHERE runner_id=?`, id); err != nil {
		return err
	}
	for _, r := range repoIDs {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO runner_repos(runner_id,repo_id) VALUES (?,?)`, id, r); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetRunnerProtected limits a runner to protected branches and tags.
func (s *Store) SetRunnerProtected(ctx context.Context, id int64, on bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE runners SET protected=? WHERE id=?`, on, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteRunner(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM runners WHERE id=?`, id)
	return err
}

// ------------------------------------------------------------------ runs

type Run struct {
	Group        string
	Supersede    bool
	ID           int64
	RepoID       int64
	Number       int64
	Pipeline     string
	File         string
	Trigger      string
	Ref          string
	SHA          string
	HeadSHA      string // merge-result run: PR head SHA
	BaseSHA      string // merge-result run: target base branch SHA
	PRNumber     int64
	ActorID      int64
	Actor        string
	ActorRepos   []string // the only repositories the token that started it is for; none = no such limit
	Status       string
	Error        string
	Warnings     []string  // parts of the pipeline file that have no effect
	Protected    bool      // started on a protected branch or tag; see forge.JobSecrets
	IsFork       bool      // PR from a fork: secrets are withheld, cross-project triggers forbidden
	ChangeID     int64     // for CreateRun: the ref change that starts it, once
	ParentRunID  int64     // parent pipeline run (child or cross-project trigger)
	ParentJobID  int64     // trigger job in parent run that launched this run
	Depth        int       // trigger nesting depth (0 = root run)
	InputsJSON   string    // JSON-encoded map[string]string passed by parent trigger
	TimeoutAt    time.Time // optional pipeline-level timeout deadline
	CancelReason string    // e.g. manual, superseded, pipeline_timeout
	CancelledBy  string    // actor username or "system"
	CreatedAt    time.Time
	StartedAt    time.Time
	FinishedAt   time.Time
}

// ActorCovers reports whether what started the run may act for its user in
// repository t: a token for some repositories may not in others.
func (r *Run) ActorCovers(t *Repo) bool {
	return (&Grant{Repos: r.ActorRepos}).Covers(t.Owner, t.Name)
}

func (r *Run) IsMergeResult() bool { return r.HeadSHA != "" && r.BaseSHA != "" }

func (r *Run) Duration() time.Duration {
	if r.StartedAt.Unix() == 0 {
		return 0
	}
	end := r.FinishedAt
	if end.Unix() == 0 {
		end = time.Now()
	}
	return end.Sub(r.StartedAt).Round(time.Second)
}

// Retry reasons recorded on new job attempts.
const (
	RetryManual   = "retry"
	RetryRerun    = "rerun"
	RetryAuto     = "auto"
	RetryRequeue  = "requeue"
	RetryRollback = "rollback"
)

// MaxAttempts bounds history per matrix cell, including manual retries.
const MaxAttempts = 32

type Job struct {
	ID               int64
	RunID            int64
	Key              string
	Name             string
	Stage            string
	ResourceGroup    string
	ResourceKey      string
	Interruptible    bool
	AllowFailure     bool
	FailureReason    string
	RequiredFeatures []string
	Spec             string // JSON
	Needs            []string
	Labels           []string
	Status           string
	RunnerID         int64
	Runner           string
	ExitCode         int
	CancelReq        bool
	Attempt          int
	Archived         bool
	OriginalID       int64
	AutoCount        int
	RetryReason      string
	ManualBy         string
	ManualUser       int64
	RetryUser        int64
	Environment      string
	EnvironmentURL   string
	EnvironmentID    int64
	EnvRevision      int64
	EnvWaited        bool
	ApprovedBy       string
	ApprovedSHA      string
	ApproverID       int64
	ApprovedAt       time.Time
	RollbackOf       int64
	TriggerJSON      string // JSON-encoded ci.JobTrigger (non-empty for trigger jobs)
	ChildRunID       int64  // primary child/downstream pipeline run created by this trigger job
	DueAt            time.Time
	Heartbeat        time.Time
	StartedAt        time.Time
	FinishedAt       time.Time
}

func (j *Job) Duration() time.Duration {
	if j.StartedAt.Unix() == 0 {
		return 0
	}
	end := j.FinishedAt
	if end.Unix() == 0 {
		end = time.Now()
	}
	return end.Sub(j.StartedAt).Round(time.Second)
}

const runSelect = `SELECT r.id, r.repo_id, r.number, r.pipeline, r.file, r.trigger, r.ref, r.sha, r.head_sha, r.base_sha, r.pr_number, COALESCE(r.actor_id,0), COALESCE(u.name,''),
	r.status, r.error, r.warnings, r.protected, r.is_fork, r.concurrency_group, r.supersede, COALESCE(r.parent_run_id,0), COALESCE(r.parent_job_id,0), r.depth, r.inputs_json, r.timeout_at, r.cancel_reason, r.cancelled_by, r.created_at, r.started_at, r.finished_at, r.actor_repos FROM pipeline_runs r LEFT JOIN users u ON u.id=r.actor_id`

func scanRun(sc interface{ Scan(...any) error }) (*Run, error) {
	var r Run
	var warn, repos string
	var timeoutAt, c, st, f int64
	if err := sc.Scan(&r.ID, &r.RepoID, &r.Number, &r.Pipeline, &r.File, &r.Trigger, &r.Ref, &r.SHA, &r.HeadSHA, &r.BaseSHA, &r.PRNumber, &r.ActorID, &r.Actor,
		&r.Status, &r.Error, &warn, &r.Protected, &r.IsFork, &r.Group, &r.Supersede, &r.ParentRunID, &r.ParentJobID, &r.Depth, &r.InputsJSON, &timeoutAt, &r.CancelReason, &r.CancelledBy, &c, &st, &f, &repos); err != nil {
		return nil, notFound(err)
	}
	r.ActorRepos = strings.Fields(repos)
	if warn != "" {
		r.Warnings = strings.Split(warn, "\n")
	}
	if timeoutAt > 0 {
		r.TimeoutAt = time.Unix(0, timeoutAt)
	}
	r.CreatedAt, r.StartedAt, r.FinishedAt = time.Unix(c, 0), time.Unix(st, 0), time.Unix(f, 0)
	return &r, nil
}

const jobSelect = `SELECT j.id, j.run_id, j.key, j.name, j.stage, j.resource_group, j.resource_key, j.interruptible, j.allow_failure, j.failure_reason, j.req_features, j.spec, j.needs, j.labels, j.status, COALESCE(j.runner_id,0), j.runner_name,
	j.exit_code, j.cancel_req, j.attempt, j.heartbeat, j.started_at, j.finished_at, j.archived, COALESCE(j.original_id,0), j.auto_count, j.retry_reason, j.manual_by, j.due_at,
	j.environment, j.environment_url, COALESCE(j.environment_id,0), j.env_revision, j.env_waited, j.approved_by, j.approved_sha, COALESCE(j.approver_id,0), j.approved_at, COALESCE(j.manual_user,0), COALESCE(j.retry_user,0), j.rollback_of, j.trigger_json, COALESCE(j.child_run_id,0) FROM jobs j`

func scanJob(sc interface{ Scan(...any) error }) (*Job, error) {
	var j Job
	var needs, labels, reqFeats string
	var due, hb, st, f, appAt int64
	if err := sc.Scan(&j.ID, &j.RunID, &j.Key, &j.Name, &j.Stage, &j.ResourceGroup, &j.ResourceKey, &j.Interruptible, &j.AllowFailure, &j.FailureReason, &reqFeats, &j.Spec, &needs, &labels, &j.Status, &j.RunnerID, &j.Runner,
		&j.ExitCode, &j.CancelReq, &j.Attempt, &hb, &st, &f, &j.Archived, &j.OriginalID, &j.AutoCount, &j.RetryReason, &j.ManualBy, &due,
		&j.Environment, &j.EnvironmentURL, &j.EnvironmentID, &j.EnvRevision, &j.EnvWaited, &j.ApprovedBy, &j.ApprovedSHA, &j.ApproverID, &appAt, &j.ManualUser, &j.RetryUser, &j.RollbackOf, &j.TriggerJSON, &j.ChildRunID); err != nil {
		return nil, notFound(err)
	}
	if due > 0 {
		j.DueAt = time.Unix(0, due)
	}
	if appAt > 0 {
		j.ApprovedAt = time.Unix(appAt, 0)
	}
	j.Needs, j.Labels, j.RequiredFeatures = splitList(needs), splitList(labels), splitList(reqFeats)
	j.Heartbeat, j.StartedAt, j.FinishedAt = time.Unix(hb, 0), time.Unix(st, 0), time.Unix(f, 0)
	return &j, nil
}

// NewJob is the input for CreateRun.
type NewJob struct {
	Blocked          bool
	Key, Name, Spec  string
	Stage            string
	ResourceGroup    string
	ResourceKey      string
	Interruptible    *bool // nil defaults to true
	AllowFailure     bool
	RequiredFeatures []string
	Needs, Labels    []string
	Environment      string
	EnvironmentURL   string
	TriggerJSON      string
}

func (s *Store) CreateRun(ctx context.Context, r *Run, actorID int64, jobs []NewJob) (*Run, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var n int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(number),0)+1 FROM pipeline_runs WHERE repo_id=?`, r.RepoID).Scan(&n); err != nil {
		return nil, err
	}
	var actor any
	if actorID != 0 {
		actor = actorID
	}
	status := StatusPending
	if r.Status != "" {
		status = r.Status
	}
	var timeoutAt int64
	if !r.TimeoutAt.IsZero() {
		timeoutAt = r.TimeoutAt.UnixNano()
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO pipeline_runs(repo_id,number,pipeline,file,trigger,ref,sha,head_sha,base_sha,pr_number,actor_id,status,error,warnings,protected,is_fork,created_at,change_id,concurrency_group,supersede,parent_run_id,parent_job_id,depth,inputs_json,timeout_at,actor_repos)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.RepoID, n, r.Pipeline, r.File, r.Trigger, r.Ref, r.SHA, r.HeadSHA, r.BaseSHA, r.PRNumber, actor, status, r.Error, strings.Join(r.Warnings, "\n"), r.Protected, r.IsFork, now(), orNull(r.ChangeID), r.Group, r.Supersede, orNull(r.ParentRunID), orNull(r.ParentJobID), r.Depth, r.InputsJSON, timeoutAt, strings.Join(r.ActorRepos, " "))
	if err != nil {
		return nil, err
	}
	runID, _ := res.LastInsertId()
	for _, j := range jobs {
		st := StatusQueued
		if j.Blocked || len(j.Needs) > 0 || j.Environment != "" || j.TriggerJSON != "" {
			st = StatusBlocked
		}
		if status == StatusApproval {
			st = StatusApproval
		}
		intr := true
		if j.Interruptible != nil {
			intr = *j.Interruptible
		}
		rk := j.ResourceKey
		if rk == "" && j.ResourceGroup != "" {
			rk = fmt.Sprintf("%d:%s", r.RepoID, j.ResourceGroup)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(run_id,key,name,stage,resource_group,resource_key,interruptible,allow_failure,req_features,spec,needs,labels,status,environment,environment_url,trigger_json) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			runID, j.Key, j.Name, j.Stage, j.ResourceGroup, rk, b2i(intr), b2i(j.AllowFailure), strings.Join(j.RequiredFeatures, ","), j.Spec, strings.Join(j.Needs, ","), strings.Join(j.Labels, ","), st, j.Environment, j.EnvironmentURL, j.TriggerJSON); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.RunByID(ctx, runID)
}

// ApproveRun releases a run waiting for approval: its jobs become queued
// (or blocked on their needs). ErrNotFound if it isn't waiting.
func (s *Store) ApproveRun(ctx context.Context, runID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET status=? WHERE id=? AND status=?`, StatusPending, runID, StatusApproval)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = CASE WHEN needs='' AND environment='' AND trigger_json='' AND (NOT json_valid(spec) OR (
			COALESCE(json_extract(spec,'$.condition'),'')='' AND COALESCE(json_extract(spec,'$.when'),'')='' AND COALESCE(json_extract(spec,'$.delay'),0)=0 AND COALESCE(json_extract(spec,'$.skip_by_paths'),0)=0
		)) THEN 'queued' ELSE 'blocked' END
		WHERE run_id=? AND archived=0 AND status=?`, runID, StatusApproval); err != nil {
		return err
	}
	return tx.Commit()
}

// HeldRuns returns ids of a pull request's runs of one pipeline still
// waiting for approval.
func (s *Store) HeldRuns(ctx context.Context, repoID, prNumber int64, pipeline string) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id FROM pipeline_runs WHERE repo_id=? AND pr_number=? AND pipeline=? AND status=?`,
		repoID, prNumber, pipeline, StatusApproval)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// RunByChange is the run of a pipeline file that a ref change started already.
func (s *Store) RunByChange(ctx context.Context, changeID, repoID int64, trigger string, prNumber int64, file string) (*Run, error) {
	return scanRun(s.read.QueryRowContext(ctx, runSelect+` WHERE r.change_id=? AND r.repo_id=? AND r.trigger=? AND r.pr_number=? AND r.file=?`,
		changeID, repoID, trigger, prNumber, file))
}

func (s *Store) RunByID(ctx context.Context, id int64) (*Run, error) {
	return scanRun(s.read.QueryRowContext(ctx, runSelect+` WHERE r.id=?`, id))
}

func (s *Store) RunByNumber(ctx context.Context, repoID, n int64) (*Run, error) {
	return scanRun(s.read.QueryRowContext(ctx, runSelect+` WHERE r.repo_id=? AND r.number=?`, repoID, n))
}

func (s *Store) Runs(ctx context.Context, repoID int64, limit int) ([]*Run, error) {
	rows, err := s.read.QueryContext(ctx, runSelect+` WHERE r.repo_id=? ORDER BY r.id DESC LIMIT ?`, repoID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunsForPR returns the runs of pull request i, newest first: those it started,
// and those of pushes of one of its versions to a branch of the repository.
func (s *Store) RunsForPR(ctx context.Context, i *Issue, limit int) ([]*Run, error) {
	rows, err := s.read.QueryContext(ctx, runSelect+` WHERE r.id IN (
		SELECT id FROM pipeline_runs WHERE repo_id=? AND pr_number=? AND pr_number>0
		UNION SELECT p.id FROM pr_revisions v JOIN pipeline_runs p ON p.repo_id=? AND p.sha=v.head_sha
			WHERE v.issue_id=? AND p.trigger='push' AND p.pr_number=0)
		ORDER BY r.id DESC LIMIT ?`, i.RepoID, i.Number, i.RepoID, i.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ActiveRuns counts the runs of a repository with a running job, and the others
// with one that waits for a runner. Runs that only wait for a person or a time,
// such as for a manual job, have the status running too, but aren't counted.
func (s *Store) ActiveRuns(ctx context.Context, repoID int64) (running, queued int, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT COALESCE(SUM(running),0), COALESCE(SUM(queued AND NOT running),0) FROM (
		SELECT EXISTS(SELECT 1 FROM jobs j WHERE j.run_id=r.id AND j.archived=0 AND j.status='running') running,
			EXISTS(SELECT 1 FROM jobs j WHERE j.run_id=r.id AND j.archived=0 AND j.status='queued') queued
		FROM pipeline_runs r WHERE r.repo_id=? AND r.status IN ('pending','running'))`, repoID).Scan(&running, &queued)
	return running, queued, err
}

// LatestRunForSHA returns the most recent run status for a commit (for PR checks).
func (s *Store) RunsForSHA(ctx context.Context, repoID int64, sha string) ([]*Run, error) {
	rows, err := s.read.QueryContext(ctx, runSelect+` WHERE r.repo_id=? AND r.sha=? ORDER BY r.id DESC`, repoID, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunsForPRMerge returns merge-result runs for a pull request matching the exact
// PR head SHA and target base branch SHA, newest first.
func (s *Store) RunsForPRMerge(ctx context.Context, repoID, prNumber int64, headSHA, baseSHA string) ([]*Run, error) {
	rows, err := s.read.QueryContext(ctx, runSelect+` WHERE r.repo_id=? AND r.pr_number=? AND r.pr_number>0 AND r.head_sha=? AND r.head_sha<>'' AND r.base_sha=? ORDER BY r.id DESC`,
		repoID, prNumber, headSHA, baseSHA)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunsForPRMergeHead returns merge-result runs for a pull request head SHA
// across any base branch SHA, newest first.
func (s *Store) RunsForPRMergeHead(ctx context.Context, repoID, prNumber int64, headSHA string) ([]*Run, error) {
	rows, err := s.read.QueryContext(ctx, runSelect+` WHERE r.repo_id=? AND r.pr_number=? AND r.pr_number>0 AND r.head_sha=? AND r.head_sha<>'' ORDER BY r.id DESC`,
		repoID, prNumber, headSHA)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// StaleMergeRuns returns IDs of active or held merge-result runs for a pull
// request that do not match the current (headSHA, baseSHA) pair.
func (s *Store) StaleMergeRuns(ctx context.Context, repoID, prNumber int64, headSHA, baseSHA string) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id FROM pipeline_runs
		WHERE repo_id=? AND pr_number=? AND pr_number>0 AND head_sha<>''
		AND status IN ('approval','pending','running')
		AND NOT (head_sha=? AND base_sha=?)`,
		repoID, prNumber, headSHA, baseSHA)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Store) Jobs(ctx context.Context, runID int64) ([]*Job, error) {
	return s.jobs(ctx, runID, " AND j.archived=0")
}

// JobHistory lists current attempts first in declaration order, then archived
// attempts newest first. Each attempt keeps its own ID, log and artifacts.
func (s *Store) JobHistory(ctx context.Context, runID int64) ([]*Job, error) {
	return s.jobs(ctx, runID, "")
}

func (s *Store) jobs(ctx context.Context, runID int64, filter string) ([]*Job, error) {
	rows, err := s.read.QueryContext(ctx, jobSelect+` WHERE j.run_id=?`+filter+` ORDER BY j.archived, COALESCE(j.original_id,j.id), j.attempt DESC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// RepoJobIDs lists all jobs of a repository.
func (s *Store) RepoJobIDs(ctx context.Context, repoID int64) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT j.id FROM jobs j JOIN pipeline_runs r ON r.id=j.run_id WHERE r.repo_id=?`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// JobFiles is what decides how long a job's log and artifacts are kept.
type JobFiles struct {
	RunFinished                   time.Time // zero while the run hasn't
	RepoLogDays, RepoArtifactDays int       // see Repo
	Spec                          string    // the job's ci.JobSpec
}

// JobFiles returns ErrNotFound if the job is gone.
func (s *Store) JobFiles(ctx context.Context, jobID int64) (*JobFiles, error) {
	var f JobFiles
	var fin int64
	err := s.read.QueryRowContext(ctx, `SELECT p.finished_at, r.keep_log_days, r.keep_artifact_days, j.spec
		FROM jobs j JOIN pipeline_runs p ON p.id=j.run_id JOIN repos r ON r.id=p.repo_id WHERE j.id=?`, jobID).
		Scan(&fin, &f.RepoLogDays, &f.RepoArtifactDays, &f.Spec)
	if err != nil {
		return nil, notFound(err)
	}
	if fin != 0 {
		f.RunFinished = time.Unix(fin, 0)
	}
	return &f, nil
}

// LatestArtifacts reports whether a job belongs to the latest successful run
// with artifacts of its pipeline, either on the default branch or for a tag.
func (s *Store) LatestArtifacts(ctx context.Context, jobID int64) (bool, error) {
	var ok bool
	err := s.read.QueryRowContext(ctx, `SELECT j.archived=0 AND p.status='success' AND (p.ref='refs/heads/'||r.default_branch OR p.ref GLOB 'refs/tags/*')
		AND NOT EXISTS (SELECT 1 FROM pipeline_runs n WHERE n.repo_id=p.repo_id AND n.id>p.id AND n.file=p.file AND n.status='success'
			AND (n.ref=p.ref OR (n.ref GLOB 'refs/tags/*' AND p.ref GLOB 'refs/tags/*'))
			AND EXISTS (SELECT 1 FROM jobs nj JOIN artifacts a ON a.job_id=nj.id WHERE nj.run_id=n.id AND nj.archived=0))
		FROM jobs j JOIN pipeline_runs p ON p.id=j.run_id JOIN repos r ON r.id=p.repo_id WHERE j.id=?`, jobID).Scan(&ok)
	return ok, notFound(err)
}

// ReserveJobIDs makes sure that new jobs get ids above id.
func (s *Store) ReserveJobIDs(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// SQLite has a row here once the table has had one
	if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence(name, seq) SELECT 'jobs', 0 WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name='jobs')`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sqlite_sequence SET seq=MAX(seq, ?) WHERE name='jobs'`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) JobByID(ctx context.Context, id int64) (*Job, error) {
	return scanJob(s.read.QueryRowContext(ctx, jobSelect+` WHERE j.id=?`, id))
}

// QueuedJob is what decides which runner may take a job.
type QueuedJob struct {
	ID, RunID, RepoID int64
	Repo              string // owner/name
	Labels            []string
	RequiredFeatures  []string
	IsFork            bool
	Protected         bool // the run started on a protected branch or tag
	PRNumber          int64
}

// QueuedJobs lists the queued jobs that match, oldest first, up to limit (0 =
// all). match must not use the database.
func (s *Store) QueuedJobs(ctx context.Context, limit int, match func(*QueuedJob) bool) ([]QueuedJob, error) {
	return s.queuedJobs(ctx, limit, match, "")
}

// QueuedJobsNear lists the queued jobs that runners may take now, of run and
// of runs in its concurrency group, deployment environment, or resource lock
// that may start once run has ended.
func (s *Store) QueuedJobsNear(ctx context.Context, run *Run) ([]QueuedJob, error) {
	return s.queuedJobs(ctx, 0, func(*QueuedJob) bool { return true },
		` AND (p.id=? OR (?<>'' AND p.repo_id=? AND p.ref=? AND p.pr_number=? AND p.protected=? AND p.concurrency_group=?) OR (p.repo_id=? AND (j.environment_id IS NOT NULL OR j.resource_key<>'')))`,
		run.ID, run.Group, run.RepoID, run.Ref, run.PRNumber, run.Protected, run.Group, run.RepoID)
}

func (s *Store) queuedJobs(ctx context.Context, limit int, match func(*QueuedJob) bool, where string, args ...any) ([]QueuedJob, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT j.id, j.run_id, p.repo_id, u.name || '/' || r.name, j.labels, j.req_features, p.protected, p.pr_number, p.is_fork
		FROM jobs j JOIN pipeline_runs p ON p.id=j.run_id JOIN repos r ON r.id=p.repo_id JOIN users u ON u.id=r.owner_id
		WHERE j.status='queued' AND j.trigger_json='' AND `+groupReady+`
		AND (j.environment='' OR (j.environment_id IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM jobs d WHERE d.archived=0 AND d.status='running' AND d.environment_id IS NOT NULL AND d.environment_id=j.environment_id
		)))
		AND (j.resource_key='' OR NOT EXISTS (
			SELECT 1 FROM jobs rl WHERE rl.archived=0 AND rl.status='running' AND rl.resource_key=j.resource_key
		))`+where+`
		ORDER BY j.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueuedJob
	for rows.Next() {
		var q QueuedJob
		var labels, reqFeats string
		if err := rows.Scan(&q.ID, &q.RunID, &q.RepoID, &q.Repo, &labels, &reqFeats, &q.Protected, &q.PRNumber, &q.IsFork); err != nil {
			return nil, err
		}
		q.Labels, q.RequiredFeatures = splitList(labels), splitList(reqFeats)
		if !match(&q) {
			continue
		}
		if out = append(out, q); len(out) == limit {
			break
		}
	}
	return out, rows.Err()
}

// AssignJob gives a queued job to an enabled runner. It returns ErrNotFound if
// the job isn't queued any more or the runner is disabled. Whether the runner
// may have the job is the caller's decision (forge.ClaimJob).
func (s *Store) AssignJob(ctx context.Context, runnerID, jobID int64) (*Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t := now()
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status='running', runner_id=?, runner_name=(SELECT name FROM runners WHERE id=?), started_at=?, heartbeat=?, finished_at=0, exit_code=0, failure_reason='' WHERE id=? AND archived=0 AND status='queued' AND trigger_json=''
 AND (environment='' OR (environment_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM jobs d WHERE d.archived=0 AND d.status='running' AND d.environment_id IS NOT NULL AND d.environment_id=jobs.environment_id
 )))
 AND (resource_key='' OR NOT EXISTS (
  SELECT 1 FROM jobs rl WHERE rl.archived=0 AND rl.status='running' AND rl.resource_key=jobs.resource_key
 ))
 AND EXISTS(SELECT 1 FROM runners WHERE id=? AND enabled=1 AND draining=0) AND EXISTS(SELECT 1 FROM pipeline_runs p WHERE p.id=jobs.run_id AND `+groupReady+`)`, runnerID, runnerID, t, t, jobID, runnerID)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET status='running', started_at=CASE WHEN started_at=0 THEN ? ELSE started_at END
		WHERE id=(SELECT run_id FROM jobs WHERE id=?) AND status IN ('pending','running')`, t, jobID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE deployments SET status='running', started_at=CASE WHEN started_at=0 THEN ? ELSE started_at END WHERE job_id=?`, t, jobID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.JobByID(ctx, jobID)
}

// Heartbeat records liveness and reports whether cancellation was requested.
func (s *Store) Heartbeat(ctx context.Context, j *Job) (bool, error) {
	var cancel bool
	err := s.db.QueryRowContext(ctx, `UPDATE jobs SET heartbeat=? WHERE id=? AND runner_id=? AND attempt=? AND archived=0 AND status='running' RETURNING cancel_req`, now(), j.ID, j.RunnerID, j.Attempt).Scan(&cancel)
	return cancel, notFound(err)
}

// FinishJob only accepts results for the current assignment. Reaping also
// requires that the heartbeat hasn't moved since the stale-job query.
func (s *Store) FinishJob(ctx context.Context, j *Job, status string, exitCode int, stale bool) error {
	_, err := s.FinishAttempt(ctx, j, status, exitCode, stale, "")
	return err
}

// FinishAttempt atomically records the result and, if retryReason is non-empty
// and the job ended in failure or error (not cancelled), creates its successor
// attempt and returns its new job ID.
func (s *Store) FinishAttempt(ctx context.Context, j *Job, status string, exitCode int, stale bool, retryReason string) (int64, error) {
	return s.FinishAttemptWithReason(ctx, j, status, exitCode, "", stale, retryReason, 0)
}

// FinishAttemptWithReason records the terminal result and structured failure
// reason, and optionally creates a successor attempt (immediately queued or
// delayed by retryDelay for backoff).
func (s *Store) FinishAttemptWithReason(ctx context.Context, j *Job, status string, exitCode int, failureReason string, stale bool, retryReason string, retryDelay time.Duration) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	t := now()
	if stale && failureReason == "" {
		failureReason = "runner_lost"
	}
	q := `UPDATE jobs SET status=CASE WHEN cancel_req THEN 'cancelled' ELSE ? END,
		failure_reason=CASE WHEN cancel_req THEN COALESCE(NULLIF(failure_reason,''), 'cancelled') ELSE ? END,
		exit_code=?, finished_at=? WHERE id=? AND coalesce(runner_id,0)=? AND attempt=? AND archived=0 AND status='running'`
	args := []any{status, failureReason, exitCode, t, j.ID, j.RunnerID, j.Attempt}
	if stale {
		q += " AND heartbeat=?"
		args = append(args, j.Heartbeat.Unix())
	}
	var result string
	if err := tx.QueryRowContext(ctx, q+" RETURNING status", args...).Scan(&result); err != nil {
		return 0, notFound(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE deployments SET status=?, finished_at=? WHERE job_id=?`, result, t, j.ID); err != nil {
		return 0, err
	}
	var nextID int64
	if retryReason != "" && (result == StatusFailure || result == StatusError) {
		nextID, err = newAttempt(ctx, tx, j.ID, true, retryReason, 0, 0)
		if err != nil {
			return 0, err
		}
		if retryDelay > 0 && nextID > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status='delayed', due_at=? WHERE id=?`, time.Now().Add(retryDelay).UnixNano(), nextID); err != nil {
				return 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return nextID, nil
}

// UnblockJob never requeues a cancelled, already claimed or retried job.
func (s *Store) UnblockJob(ctx context.Context, j *Job, next string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET status=? WHERE id=? AND attempt=? AND archived=0 AND status='blocked'`, next, j.ID, j.Attempt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) SetJobStatus(ctx context.Context, jobID int64, status string) error {
	q := `UPDATE jobs SET status=? WHERE id=?`
	if IsTerminal(status) {
		q = `UPDATE jobs SET status=?, finished_at=CASE WHEN started_at>0 THEN ` + fmt.Sprint(now()) + ` ELSE 0 END WHERE id=?`
	}
	_, err := s.db.ExecContext(ctx, q, status, jobID)
	return err
}

func (s *Store) SetRunStatus(ctx context.Context, runID int64, status, errMsg string) error {
	fin := int64(0)
	if IsTerminal(status) {
		fin = now()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE pipeline_runs SET status=?, error=CASE WHEN ?<>'' THEN ? ELSE error END, finished_at=? WHERE id=?`,
		status, errMsg, errMsg, fin, runID)
	return err
}

// CancelRun marks waiting jobs cancelled and asks running ones to stop.
func (s *Store) CancelRun(ctx context.Context, runID int64) error {
	return s.CancelRunWithReason(ctx, runID, "", "")
}

// CancelRunWithReason records optional cancel_reason and cancelled_by metadata
// on the run, cancels waiting jobs, and requests running jobs to stop.
func (s *Store) CancelRunWithReason(ctx context.Context, runID int64, reason, actor string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if reason != "" || actor != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET cancel_reason=CASE WHEN ?<>'' THEN ? ELSE cancel_reason END, cancelled_by=CASE WHEN ?<>'' THEN ? ELSE cancelled_by END WHERE id=?`,
			reason, reason, actor, actor, runID); err != nil {
			return err
		}
	}
	jobReason := reason
	if jobReason == "" {
		jobReason = "cancelled"
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status='cancelled', failure_reason=? WHERE run_id=? AND archived=0 AND status IN ('queued','blocked','approval','manual','delayed','review')`, jobReason, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE deployments SET status='cancelled', finished_at=? WHERE run_id=? AND status IN ('waiting','review','queued')`, now(), runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET cancel_req=1, failure_reason=CASE WHEN failure_reason='' THEN ? ELSE failure_reason END WHERE run_id=? AND archived=0 AND status='running'`, jobReason, runID); err != nil {
		return err
	}
	return tx.Commit()
}

// CancelJob cancels a single active job (immediately if waiting, or via
// cancel_req if running). Returns changed=false if the job is already terminal.
func (s *Store) CancelJob(ctx context.Context, runID, jobID int64, reason string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if reason == "" {
		reason = "cancelled"
	}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status='cancelled', failure_reason=? WHERE id=? AND run_id=? AND archived=0 AND status IN ('queued','blocked','approval','manual','delayed','review')`, reason, jobID, runID)
	if err != nil {
		return false, err
	}
	n1, _ := res.RowsAffected()
	if n1 > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE deployments SET status='cancelled', finished_at=? WHERE job_id=? AND status IN ('waiting','review','queued')`, now(), jobID); err != nil {
			return false, err
		}
	}
	res2, err := tx.ExecContext(ctx, `UPDATE jobs SET cancel_req=1, failure_reason=CASE WHEN failure_reason='' THEN ? ELSE failure_reason END WHERE id=? AND run_id=? AND archived=0 AND status='running' AND cancel_req=0`, reason, jobID, runID)
	if err != nil {
		return false, err
	}
	n2, _ := res2.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n1+n2 > 0, nil
}

// NextPipelineTimeout returns the earliest active run with a pipeline timeout.
func (s *Store) NextPipelineTimeout(ctx context.Context) (runID int64, due time.Time, err error) {
	var ns int64
	err = s.read.QueryRowContext(ctx, `SELECT id, timeout_at FROM pipeline_runs WHERE timeout_at > 0 AND status IN ('pending','running','approval') ORDER BY timeout_at LIMIT 1`).Scan(&runID, &ns)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	if err != nil {
		return 0, time.Time{}, err
	}
	return runID, time.Unix(0, ns), nil
}

// RunHasNonInterruptibleRunning reports whether runID currently has a running
// job marked interruptible=false (protecting it from superseded auto-cancel).
func (s *Store) RunHasNonInterruptibleRunning(ctx context.Context, runID int64) (bool, error) {
	var n int
	err := s.read.QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE run_id=? AND archived=0 AND status='running' AND interruptible=0 LIMIT 1`, runID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ResourceGroupBusy reports whether another running job holds the exclusive
// resource_group lock for repoID.
func (s *Store) ResourceGroupBusy(ctx context.Context, repoID int64, group string, excludeJobID int64) (bool, error) {
	if group == "" {
		return false, nil
	}
	rk := fmt.Sprintf("%d:%s", repoID, group)
	var n int
	err := s.read.QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE archived=0 AND status='running' AND resource_key=? AND id<>? LIMIT 1`, rk, excludeJobID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ConcurrencyGroupBusy reports whether an earlier active run in r's
// concurrency group currently prevents r's jobs from starting.
func (s *Store) ConcurrencyGroupBusy(ctx context.Context, r *Run) (bool, error) {
	if r == nil || r.Group == "" {
		return false, nil
	}
	var n int
	err := s.read.QueryRowContext(ctx, `SELECT 1 FROM pipeline_runs prior
		WHERE prior.repo_id=? AND prior.ref=? AND prior.pr_number=? AND prior.protected=? AND prior.concurrency_group=?
		AND prior.status IN ('pending','running')
		AND (prior.started_at>0 AND ?=0 OR (prior.started_at>0)=(?>0) AND prior.id<?) LIMIT 1`,
		r.RepoID, r.Ref, r.PRNumber, r.Protected, r.Group, r.StartedAt.Unix(), r.StartedAt.Unix(), r.ID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ActiveQueueItem is a summary of a currently queued, running, manual, or
// delayed job across repositories (used by global CI queue views).
type ActiveQueueItem struct {
	Repo      string
	RunID     int64
	RunNumber int64
	Pipeline  string
	Ref       string
	Job       *Job
}

// ActiveQueueJobs returns active (queued, running, manual, delayed, review)
// jobs restricted to repos, ordered with running first then oldest queued.
func (s *Store) ActiveQueueJobs(ctx context.Context, repos []*Repo, limit int) ([]ActiveQueueItem, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	ids := make([]string, len(repos))
	for i, r := range repos {
		ids[i] = fmt.Sprint(r.ID)
	}
	rows, err := s.read.QueryContext(ctx, `SELECT u.name || '/' || r.name, p.number, p.pipeline, p.ref,
		j.id, j.run_id, j.key, j.name, j.stage, j.resource_group, j.resource_key, j.interruptible, j.allow_failure, j.failure_reason, j.req_features, j.spec, j.needs, j.labels, j.status, COALESCE(j.runner_id,0), j.runner_name,
		j.exit_code, j.cancel_req, j.attempt, j.heartbeat, j.started_at, j.finished_at, j.archived, COALESCE(j.original_id,0), j.auto_count, j.retry_reason, j.manual_by, j.due_at,
		j.environment, j.environment_url, COALESCE(j.environment_id,0), j.env_revision, j.env_waited, j.approved_by, j.approved_sha, COALESCE(j.approver_id,0), j.approved_at, COALESCE(j.manual_user,0), COALESCE(j.retry_user,0), j.rollback_of, j.trigger_json, COALESCE(j.child_run_id,0)
		FROM jobs j JOIN pipeline_runs p ON p.id=j.run_id JOIN repos r ON r.id=p.repo_id JOIN users u ON u.id=r.owner_id
		WHERE j.archived=0 AND j.status IN ('running','queued','manual','delayed','review') AND p.repo_id IN (`+strings.Join(ids, ",")+`)
		ORDER BY CASE j.status WHEN 'running' THEN 0 WHEN 'queued' THEN 1 WHEN 'review' THEN 2 WHEN 'delayed' THEN 3 ELSE 4 END, j.id
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ActiveQueueItem
	for rows.Next() {
		var item ActiveQueueItem
		var j Job
		var needs, labels, reqFeats string
		var due, hb, st, f, appAt int64
		if err := rows.Scan(&item.Repo, &item.RunNumber, &item.Pipeline, &item.Ref,
			&j.ID, &j.RunID, &j.Key, &j.Name, &j.Stage, &j.ResourceGroup, &j.ResourceKey, &j.Interruptible, &j.AllowFailure, &j.FailureReason, &reqFeats, &j.Spec, &needs, &labels, &j.Status, &j.RunnerID, &j.Runner,
			&j.ExitCode, &j.CancelReq, &j.Attempt, &hb, &st, &f, &j.Archived, &j.OriginalID, &j.AutoCount, &j.RetryReason, &j.ManualBy, &due,
			&j.Environment, &j.EnvironmentURL, &j.EnvironmentID, &j.EnvRevision, &j.EnvWaited, &j.ApprovedBy, &j.ApprovedSHA, &j.ApproverID, &appAt, &j.ManualUser, &j.RetryUser, &j.RollbackOf, &j.TriggerJSON, &j.ChildRunID); err != nil {
			return nil, err
		}
		if due > 0 {
			j.DueAt = time.Unix(0, due)
		}
		if appAt > 0 {
			j.ApprovedAt = time.Unix(appAt, 0)
		}
		j.Needs, j.Labels, j.RequiredFeatures = splitList(needs), splitList(labels), splitList(reqFeats)
		j.Heartbeat, j.StartedAt, j.FinishedAt = time.Unix(hb, 0), time.Unix(st, 0), time.Unix(f, 0)
		item.RunID = j.RunID
		item.Job = &j
		out = append(out, item)
	}
	return out, rows.Err()
}

// newAttempt leaves the finished attempt immutable and inserts its successor.
// The new ID scopes logs, artifacts, approvals and job credentials so old
// attempts are never overwritten or reused.
func newAttempt(ctx context.Context, tx *sql.Tx, id int64, automatic bool, reason string, actorID, rollbackOf int64) (int64, error) {
	var attempt int
	if err := tx.QueryRowContext(ctx, `UPDATE jobs SET archived=1 WHERE id=? AND archived=0
  AND status IN ('failure','cancelled','error','skipped','success') RETURNING attempt`, id).Scan(&attempt); err != nil {
		return 0, notFound(err)
	}
	if attempt >= MaxAttempts {
		return 0, fmt.Errorf("job reached %d attempts, start a new run", MaxAttempts)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO jobs(run_id,key,name,stage,resource_group,resource_key,interruptible,allow_failure,req_features,spec,needs,labels,status,attempt,original_id,auto_count,retry_reason,environment,environment_url,retry_user,rollback_of,trigger_json)
 SELECT run_id,key,name,stage,resource_group,resource_key,interruptible,allow_failure,req_features,spec,needs,labels,
 CASE WHEN needs='' AND environment='' AND trigger_json='' AND (NOT json_valid(spec) OR (
  COALESCE(json_extract(spec,'$.condition'),'')='' AND COALESCE(json_extract(spec,'$.when'),'')='' AND COALESCE(json_extract(spec,'$.delay'),0)=0
 )) THEN 'queued' ELSE 'blocked' END,
 attempt+1, COALESCE(original_id,id), CASE WHEN ? THEN auto_count+1 ELSE 0 END, ?, environment, environment_url, ?, ?, trigger_json FROM jobs WHERE id=?`, automatic, reason, orNull(actorID), rollbackOf, id)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ResetJobsForRetry starts new attempts for failed/cancelled jobs (or all jobs)
// of a run while preserving earlier attempts and their files.
func (s *Store) ResetJobsForRetry(ctx context.Context, runID int64, failedOnly bool) error {
	jobs, err := s.Jobs(ctx, runID)
	if err != nil {
		return err
	}
	var ids []int64
	for _, j := range jobs {
		if !failedOnly || j.Status != StatusSuccess {
			ids = append(ids, j.ID)
		}
	}
	_, err = s.RetryJobs(ctx, runID, ids, RetryRerun)
	return err
}

// RetryJobs starts fresh attempts for exactly these current jobs of runID and
// returns the newly created job IDs in matching order.
func (s *Store) RetryJobs(ctx context.Context, runID int64, ids []int64, reason string) ([]int64, error) {
	return s.RetryJobsAs(ctx, runID, ids, reason, 0, 0)
}

// RetryJobsAs records who requested the new attempts and, for rollbacks, which
// deployment is being rolled back to.
func (s *Store) RetryJobsAs(ctx context.Context, runID int64, ids []int64, reason string, actorID, rollbackOf int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("no jobs to retry")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	newIDs := make([]int64, 0, len(ids))
	for i, id := range ids {
		var run int64
		if err := tx.QueryRowContext(ctx, `SELECT run_id FROM jobs WHERE id=?`, id).Scan(&run); err != nil {
			return nil, notFound(err)
		}
		if run != runID {
			return nil, ErrNotFound
		}
		rb := int64(0)
		if i == 0 {
			rb = rollbackOf
		}
		nid, err := newAttempt(ctx, tx, id, false, reason, actorID, rb)
		if err != nil {
			return nil, err
		}
		newIDs = append(newIDs, nid)
	}
	// If the run was already terminal, clear started_at so concurrency groups
	// don't let an older retried run preempt an already-running newer run.
	if _, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET
		status=CASE WHEN status IN ('pending','running') THEN status ELSE 'pending' END,
		error='',
		started_at=CASE WHEN status IN ('pending','running') THEN started_at ELSE 0 END,
		finished_at=0 WHERE id=?`, runID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return newIDs, nil
}

// StaleJobs returns running runner jobs whose heartbeat is older than d.
// Trigger jobs are server-orchestrated and never claimed by runners.
func (s *Store) StaleJobs(ctx context.Context, d time.Duration) ([]*Job, error) {
	rows, err := s.read.QueryContext(ctx, jobSelect+` WHERE j.status='running' AND j.trigger_json='' AND j.heartbeat<?`, time.Now().Add(-d).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// StartTriggerJob transitions a blocked trigger job to running without a runner.
func (s *Store) StartTriggerJob(ctx context.Context, j *Job) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	t := now()
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status='running', started_at=?, finished_at=0 WHERE id=? AND attempt=? AND archived=0 AND status='blocked' AND trigger_json<>''`, t, j.ID, j.Attempt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET status='running', started_at=CASE WHEN started_at=0 THEN ? ELSE started_at END WHERE id=? AND status IN ('pending','running')`, t, j.RunID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// SetJobChildRun links a trigger job to its primary child/downstream run.
func (s *Store) SetJobChildRun(ctx context.Context, jobID, childRunID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET child_run_id=? WHERE id=?`, orNull(childRunID), jobID)
	return err
}

// FinishTriggerJob records the terminal result of a trigger job.
func (s *Store) FinishTriggerJob(ctx context.Context, j *Job, status string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET status=CASE WHEN cancel_req AND ?<>'success' THEN 'cancelled' ELSE ? END, finished_at=? WHERE id=? AND attempt=? AND archived=0 AND status='running' AND trigger_json<>''`,
		status, status, now(), j.ID, j.Attempt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ChildRunsByParentJob returns all child/downstream runs triggered by parentJobID.
func (s *Store) ChildRunsByParentJob(ctx context.Context, parentJobID int64) ([]*Run, error) {
	rows, err := s.read.QueryContext(ctx, runSelect+` WHERE r.parent_job_id=? ORDER BY r.id`, parentJobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ChildRunsByParentRun returns all child/downstream runs triggered by parentRunID.
func (s *Store) ChildRunsByParentRun(ctx context.Context, parentRunID int64) ([]*Run, error) {
	rows, err := s.read.QueryContext(ctx, runSelect+` WHERE r.parent_run_id=? ORDER BY r.id`, parentRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ActiveDependChildRunIDs returns active child/downstream runs of parentRunID
// started by strategy: depend trigger jobs.
func (s *Store) ActiveDependChildRunIDs(ctx context.Context, parentRunID int64) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT r.id FROM pipeline_runs r JOIN jobs j ON j.id=r.parent_job_id
		WHERE r.parent_run_id=? AND r.status IN ('approval','pending','running')
		AND j.archived=0 AND j.trigger_json<>'' AND json_extract(j.trigger_json,'$.strategy')='depend'`, parentRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// StaleUnlinkedTriggerJobs returns running trigger jobs that never linked a
// child run within d (e.g., server crashed mid-trigger).
func (s *Store) StaleUnlinkedTriggerJobs(ctx context.Context, d time.Duration) ([]*Job, error) {
	rows, err := s.read.QueryContext(ctx, jobSelect+` WHERE j.status='running' AND j.trigger_json<>'' AND j.child_run_id IS NULL AND j.started_at>0 AND j.started_at<?`, time.Now().Add(-d).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ActiveRuns returns runs that are not yet terminal (used by the scheduler).
func (s *Store) ActiveRunIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id FROM pipeline_runs WHERE status IN ('pending','running')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ artifacts

type Artifact struct {
	ID      int64
	JobID   int64
	RepoID  int64
	Attempt int
	Name    string
	Size    int64
	Path    string
	// Archive: a directory or bundle packed as .tar.gz or .tar.zst, which jobs
	// downloading it unpack.
	Archive     bool
	SHA256      string
	ExpiresAt   time.Time
	Kept        bool
	Compression string
	StorageKey  string
	Protected   bool
	MetaJSON    string
	CreatedAt   time.Time
}

const artifactCols = `a.id, a.job_id, COALESCE(a.repo_id, 0), j.attempt, a.name, a.size, a.path, a.created_at, a.archive, a.sha256, a.expires_at, a.kept, a.compression, a.storage_key, a.protected, a.meta_json`

func scanArtifact(sc interface{ Scan(...any) error }) (Artifact, error) {
	var a Artifact
	var ts, exp int64
	err := sc.Scan(&a.ID, &a.JobID, &a.RepoID, &a.Attempt, &a.Name, &a.Size, &a.Path, &ts, &a.Archive, &a.SHA256, &exp, &a.Kept, &a.Compression, &a.StorageKey, &a.Protected, &a.MetaJSON)
	if err != nil {
		return a, err
	}
	a.CreatedAt = time.Unix(ts, 0)
	if exp > 0 {
		a.ExpiresAt = time.Unix(exp, 0)
	}
	return a, nil
}

func (s *Store) AddArtifact(ctx context.Context, a *Artifact) error {
	var exp int64
	if !a.ExpiresAt.IsZero() {
		exp = a.ExpiresAt.Unix()
	}
	meta := a.MetaJSON
	if meta == "" {
		meta = "{}"
	}
	t := now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO artifacts(job_id,repo_id,name,size,path,created_at,archive,sha256,expires_at,kept,compression,storage_key,protected,meta_json)
		VALUES (?1,(SELECT r.repo_id FROM jobs j JOIN pipeline_runs r ON r.id=j.run_id WHERE j.id=?1),?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13)`,
		a.JobID, a.Name, a.Size, a.Path, t, b2i(a.Archive), a.SHA256, exp, b2i(a.Kept), a.Compression, a.StorageKey, b2i(a.Protected), meta)
	if err != nil {
		return err
	}
	a.ID, _ = res.LastInsertId()
	a.CreatedAt = time.Unix(t, 0)
	return nil
}

// ArtifactUse is the number and total size of a repository's artifacts, and of
// those of one of its jobs.
type ArtifactUse struct {
	Count, JobCount int
	Bytes, JobBytes int64
}

func (s *Store) ArtifactUse(ctx context.Context, repoID, jobID int64) (u ArtifactUse, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size),0), COUNT(CASE WHEN job_id=?1 THEN 1 END), COALESCE(SUM(CASE WHEN job_id=?1 THEN size END),0)
		FROM artifacts WHERE repo_id=?2`, jobID, repoID).Scan(&u.Count, &u.Bytes, &u.JobCount, &u.JobBytes)
	return u, err
}

// TotalArtifactBytes returns the server-wide artifact storage total in O(1).
func (s *Store) TotalArtifactBytes(ctx context.Context) (int64, error) {
	var total int64
	err := s.read.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM settings WHERE name='ci_artifact_total_bytes'), 0)`).Scan(&total)
	return total, err
}

// JobArtifactNames are the names of a job's artifacts.
func (s *Store) JobArtifactNames(ctx context.Context, jobID int64) (map[string]bool, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT name FROM artifacts WHERE job_id=?`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names[n] = true
	}
	return names, rows.Err()
}

// JobArtifacts returns all artifacts belonging to a single job.
func (s *Store) JobArtifacts(ctx context.Context, jobID int64) ([]Artifact, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+artifactCols+` FROM artifacts a JOIN jobs j ON j.id=a.job_id WHERE a.job_id=? ORDER BY a.id`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Artifact
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteJobArtifacts forgets a job's artifacts; the caller removes the files.
func (s *Store) DeleteJobArtifacts(ctx context.Context, jobID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM artifacts WHERE job_id=?`, jobID)
	return err
}

// DeleteArtifact removes a single artifact row by ID and returns it.
func (s *Store) DeleteArtifact(ctx context.Context, id int64) (*Artifact, error) {
	a, err := s.ArtifactByID(ctx, id)
	if err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM artifacts WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return a, nil
}

// SetArtifactKept toggles the kept (preserved from expiration) flag on an artifact.
func (s *Store) SetArtifactKept(ctx context.Context, id int64, kept bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE artifacts SET kept=? WHERE id=?`, b2i(kept), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ExpiredArtifacts returns non-kept artifacts whose explicit expires_at is <= before.
func (s *Store) ExpiredArtifacts(ctx context.Context, before time.Time, limit int) ([]Artifact, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.read.QueryContext(ctx, `SELECT `+artifactCols+`
		FROM artifacts a JOIN jobs j ON j.id=a.job_id
		WHERE a.expires_at > 0 AND a.kept = 0 AND a.expires_at <= ?
		ORDER BY a.expires_at ASC LIMIT ?`, before.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Artifact
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// LatestSuccessfulRun finds the most recent completed (status='success') run for
// repoID matching ref (if non-empty) and pipeline name (if non-empty).
func (s *Store) LatestSuccessfulRun(ctx context.Context, repoID int64, ref, pipeline string) (*Run, error) {
	q := runSelect + ` WHERE r.repo_id=? AND r.status='success'`
	args := []any{repoID}
	if ref != "" {
		q += ` AND r.ref=?`
		args = append(args, ref)
	}
	if pipeline != "" {
		q += ` AND r.pipeline=?`
		args = append(args, pipeline)
	}
	q += ` ORDER BY r.id DESC LIMIT 1`
	return scanRun(s.read.QueryRowContext(ctx, q, args...))
}

func (s *Store) RunArtifacts(ctx context.Context, runID int64) ([]Artifact, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+artifactCols+` FROM artifacts a JOIN jobs j ON j.id=a.job_id
		WHERE j.run_id=? ORDER BY a.id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Artifact
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ArtifactByID(ctx context.Context, id int64) (*Artifact, error) {
	a, err := scanArtifact(s.read.QueryRowContext(ctx, `SELECT `+artifactCols+` FROM artifacts a JOIN jobs j ON j.id=a.job_id WHERE a.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &a, err
}
