package store

// migrations are applied in order; each entry is run once and recorded in
// schema_migrations. Never edit an existing entry — append a new one.
var migrations = []string{
	`
CREATE TABLE users (
	id          INTEGER PRIMARY KEY,
	name        TEXT NOT NULL UNIQUE COLLATE NOCASE,
	full_name   TEXT NOT NULL DEFAULT '',
	email       TEXT NOT NULL DEFAULT '',
	is_admin    INTEGER NOT NULL DEFAULT 0,
	is_org      INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL
);

CREATE TABLE ssh_keys (
	id          INTEGER PRIMARY KEY,
	user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	title       TEXT NOT NULL DEFAULT '',
	fingerprint TEXT NOT NULL UNIQUE,
	public_key  TEXT NOT NULL,
	created_at  INTEGER NOT NULL
);

CREATE TABLE access_tokens (
	id          INTEGER PRIMARY KEY,
	user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name        TEXT NOT NULL,
	token_hash  TEXT NOT NULL UNIQUE,
	created_at  INTEGER NOT NULL,
	last_used   INTEGER NOT NULL DEFAULT 0
);

-- org membership: org_id references a users row with is_org=1
CREATE TABLE org_members (
	org_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	role        TEXT NOT NULL DEFAULT 'member', -- owner | member
	PRIMARY KEY (org_id, user_id)
);

CREATE TABLE repos (
	id             INTEGER PRIMARY KEY,
	owner_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name           TEXT NOT NULL COLLATE NOCASE,
	description    TEXT NOT NULL DEFAULT '',
	private        INTEGER NOT NULL DEFAULT 0,
	default_branch TEXT NOT NULL DEFAULT 'main',
	fork_of        INTEGER REFERENCES repos(id) ON DELETE SET NULL,
	created_at     INTEGER NOT NULL,
	updated_at     INTEGER NOT NULL,
	UNIQUE (owner_id, name)
);

CREATE TABLE collaborators (
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	role        TEXT NOT NULL, -- read | write | admin
	PRIMARY KEY (repo_id, user_id)
);

-- issues and pull requests share a per-repo number sequence
CREATE TABLE issues (
	id          INTEGER PRIMARY KEY,
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	number      INTEGER NOT NULL,
	author_id   INTEGER NOT NULL REFERENCES users(id),
	title       TEXT NOT NULL,
	body        TEXT NOT NULL DEFAULT '',
	state       TEXT NOT NULL DEFAULT 'open', -- open | closed | merged
	is_pr       INTEGER NOT NULL DEFAULT 0,
	labels      TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL,
	UNIQUE (repo_id, number)
);

CREATE TABLE pull_requests (
	issue_id     INTEGER PRIMARY KEY REFERENCES issues(id) ON DELETE CASCADE,
	head_repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	head_branch  TEXT NOT NULL,
	base_branch  TEXT NOT NULL,
	head_sha     TEXT NOT NULL DEFAULT '',
	merge_sha    TEXT NOT NULL DEFAULT '',
	merged_by    INTEGER REFERENCES users(id)
);

CREATE TABLE comments (
	id          INTEGER PRIMARY KEY,
	issue_id    INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	author_id   INTEGER NOT NULL REFERENCES users(id),
	body        TEXT NOT NULL,
	-- review comments (PRs only)
	review      TEXT NOT NULL DEFAULT '', -- '' | approve | changes | comment
	path        TEXT NOT NULL DEFAULT '',
	line        INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL
);

CREATE TABLE releases (
	id          INTEGER PRIMARY KEY,
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	tag         TEXT NOT NULL,
	title       TEXT NOT NULL,
	notes       TEXT NOT NULL DEFAULT '',
	author_id   INTEGER NOT NULL REFERENCES users(id),
	created_at  INTEGER NOT NULL,
	UNIQUE (repo_id, tag)
);

CREATE TABLE events (
	id          INTEGER PRIMARY KEY,
	repo_id     INTEGER REFERENCES repos(id) ON DELETE CASCADE,
	actor_id    INTEGER REFERENCES users(id) ON DELETE SET NULL,
	kind        TEXT NOT NULL,
	summary     TEXT NOT NULL,
	created_at  INTEGER NOT NULL
);
CREATE INDEX events_repo ON events(repo_id, id DESC);

CREATE TABLE watches (
	user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	PRIMARY KEY (user_id, repo_id)
);

CREATE TABLE notifications (
	id          INTEGER PRIMARY KEY,
	user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	event_id    INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
	read        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX notifications_user ON notifications(user_id, read, id DESC);

-- ---------------------------------------------------------------- CI/CD

CREATE TABLE secrets (
	id          INTEGER PRIMARY KEY,
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	name        TEXT NOT NULL,
	value       TEXT NOT NULL,
	created_at  INTEGER NOT NULL,
	UNIQUE (repo_id, name)
);

CREATE TABLE runners (
	id          INTEGER PRIMARY KEY,
	name        TEXT NOT NULL UNIQUE,
	token_hash  TEXT NOT NULL UNIQUE,
	labels      TEXT NOT NULL DEFAULT '',
	enabled     INTEGER NOT NULL DEFAULT 1,
	last_seen   INTEGER NOT NULL DEFAULT 0,
	version     TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL
);

CREATE TABLE pipeline_runs (
	id          INTEGER PRIMARY KEY,
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	number      INTEGER NOT NULL,
	pipeline    TEXT NOT NULL,          -- pipeline name
	file        TEXT NOT NULL,          -- path of definition
	trigger     TEXT NOT NULL,          -- push | pull_request | tag | manual
	ref         TEXT NOT NULL,
	sha         TEXT NOT NULL,
	pr_number   INTEGER NOT NULL DEFAULT 0,
	actor_id    INTEGER REFERENCES users(id) ON DELETE SET NULL,
	status      TEXT NOT NULL,          -- pending | running | success | failure | cancelled | error
	error       TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	started_at  INTEGER NOT NULL DEFAULT 0,
	finished_at INTEGER NOT NULL DEFAULT 0,
	UNIQUE (repo_id, number)
);
CREATE INDEX pipeline_runs_repo ON pipeline_runs(repo_id, id DESC);

CREATE TABLE jobs (
	id          INTEGER PRIMARY KEY,
	run_id      INTEGER NOT NULL REFERENCES pipeline_runs(id) ON DELETE CASCADE,
	key         TEXT NOT NULL,          -- job key from yaml
	name        TEXT NOT NULL,          -- display name incl. matrix values
	spec        TEXT NOT NULL,          -- JSON-encoded resolved ci.JobSpec
	needs       TEXT NOT NULL DEFAULT '',-- comma separated job keys
	labels      TEXT NOT NULL DEFAULT '',-- comma separated runner labels required
	status      TEXT NOT NULL,          -- blocked | queued | running | success | failure | cancelled | skipped | error
	runner_id   INTEGER REFERENCES runners(id) ON DELETE SET NULL,
	exit_code   INTEGER NOT NULL DEFAULT 0,
	cancel_req  INTEGER NOT NULL DEFAULT 0,
	attempt     INTEGER NOT NULL DEFAULT 1,
	heartbeat   INTEGER NOT NULL DEFAULT 0,
	started_at  INTEGER NOT NULL DEFAULT 0,
	finished_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX jobs_run ON jobs(run_id);
CREATE INDEX jobs_status ON jobs(status);

CREATE TABLE artifacts (
	id          INTEGER PRIMARY KEY,
	job_id      INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	name        TEXT NOT NULL,
	size        INTEGER NOT NULL,
	path        TEXT NOT NULL,
	created_at  INTEGER NOT NULL
);
`,

	// 2: encrypted secrets, and secrets owned by a user or organization that
	// all of its repositories inherit.
	`
ALTER TABLE secrets ADD COLUMN encrypted INTEGER NOT NULL DEFAULT 0;

CREATE TABLE owner_secrets (
	id          INTEGER PRIMARY KEY,
	owner_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name        TEXT NOT NULL,
	value       TEXT NOT NULL,
	encrypted   INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL,
	UNIQUE (owner_id, name)
);
`,
	// 3: package registry (container images and generic files). Package
	// content lives in a content-addressed blob store on disk.
	`
CREATE TABLE pkg_blobs (
	digest      TEXT PRIMARY KEY,         -- sha256:<hex>
	size        INTEGER NOT NULL,
	created_at  INTEGER NOT NULL
);

CREATE TABLE packages (
	id          INTEGER PRIMARY KEY,
	owner_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	type        TEXT NOT NULL,            -- container | generic
	name        TEXT NOT NULL COLLATE NOCASE,
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL,
	UNIQUE (owner_id, type, name)
);

CREATE TABLE pkg_files (
	id          INTEGER PRIMARY KEY,
	package_id  INTEGER NOT NULL REFERENCES packages(id) ON DELETE CASCADE,
	version     TEXT NOT NULL,
	filename    TEXT NOT NULL,
	digest      TEXT NOT NULL,
	size        INTEGER NOT NULL,
	creator     TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	UNIQUE (package_id, version, filename)
);

CREATE TABLE oci_manifests (
	id          INTEGER PRIMARY KEY,
	package_id  INTEGER NOT NULL REFERENCES packages(id) ON DELETE CASCADE,
	digest      TEXT NOT NULL,
	media_type  TEXT NOT NULL,
	size        INTEGER NOT NULL,
	refs        TEXT NOT NULL DEFAULT '', -- space-separated digests this manifest references
	created_at  INTEGER NOT NULL,
	UNIQUE (package_id, digest)
);

CREATE TABLE oci_tags (
	package_id  INTEGER NOT NULL REFERENCES packages(id) ON DELETE CASCADE,
	tag         TEXT NOT NULL,
	digest      TEXT NOT NULL,
	updated_at  INTEGER NOT NULL,
	PRIMARY KEY (package_id, tag)
);

-- A blob is readable through a package only once it was uploaded (or
-- mounted) into that package, so knowing a digest grants nothing.
CREATE TABLE oci_blob_links (
	package_id  INTEGER NOT NULL REFERENCES packages(id) ON DELETE CASCADE,
	digest      TEXT NOT NULL,
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (package_id, digest)
);

CREATE TABLE oci_uploads (
	id          TEXT PRIMARY KEY,
	package_id  INTEGER NOT NULL REFERENCES packages(id) ON DELETE CASCADE,
	size        INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL
);
`,
	// 4: kanban board. Each repository has ordered board columns; an issue
	// remembers its column and its position inside it. Closed issues always
	// show in the last column, so board_column only matters for open ones.
	`
CREATE TABLE board_columns (
	id          INTEGER PRIMARY KEY,
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	name        TEXT NOT NULL COLLATE NOCASE,
	position    INTEGER NOT NULL,
	UNIQUE (repo_id, name)
);

ALTER TABLE issues ADD COLUMN board_column INTEGER NOT NULL DEFAULT 0;
ALTER TABLE issues ADD COLUMN board_pos INTEGER NOT NULL DEFAULT 0;
`,
	// 5: Git LFS. Objects are stored once on disk by content hash; a repo can
	// serve an object only once it was uploaded to (or inherited by) that
	// repo, so knowing a hash grants nothing.
	`
ALTER TABLE repos ADD COLUMN lfs INTEGER NOT NULL DEFAULT 0;

CREATE TABLE lfs_objects (
	oid         TEXT PRIMARY KEY,         -- sha256 hex
	size        INTEGER NOT NULL,
	created_at  INTEGER NOT NULL
);

CREATE TABLE lfs_repo_objects (
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	oid         TEXT NOT NULL REFERENCES lfs_objects(oid),
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (repo_id, oid)
);
`,
	// 6: branch protection rules (see package protect).
	`
CREATE TABLE branch_protections (
	id             INTEGER PRIMARY KEY,
	repo_id        INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	pattern        TEXT NOT NULL,
	push           TEXT NOT NULL DEFAULT 'write', -- write | admin | none
	allow_force    INTEGER NOT NULL DEFAULT 0,
	allow_delete   INTEGER NOT NULL DEFAULT 0,
	approvals      INTEGER NOT NULL DEFAULT 0,
	checks         TEXT NOT NULL DEFAULT '',      -- comma-separated pipeline names, or *
	block_changes  INTEGER NOT NULL DEFAULT 1,
	admin_bypass   INTEGER NOT NULL DEFAULT 0,
	created_at     INTEGER NOT NULL,
	UNIQUE (repo_id, pattern)
);
`,
	// 7: repository mirrors. A pull mirror (at most one per repository) makes
	// the repository a read-only copy of a remote; push mirrors copy it to
	// remotes. Passwords/tokens and SSH keys are encrypted like CI secrets.
	`
CREATE TABLE mirrors (
	id          INTEGER PRIMARY KEY,
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	direction   TEXT NOT NULL,                -- pull | push
	url         TEXT NOT NULL,                -- without credentials
	username    TEXT NOT NULL DEFAULT '',
	secret      TEXT NOT NULL DEFAULT '',     -- encrypted password / token
	ssh_key     TEXT NOT NULL DEFAULT '',     -- encrypted private key (SSH remotes)
	ssh_pub     TEXT NOT NULL DEFAULT '',
	interval    INTEGER NOT NULL DEFAULT 0,   -- seconds between syncs (push: 0 = only after pushes)
	run_ci      INTEGER NOT NULL DEFAULT 0,   -- pull: run pipelines for synced commits
	last_sync   INTEGER NOT NULL DEFAULT 0,   -- last successful sync
	last_try    INTEGER NOT NULL DEFAULT 0,
	last_error  TEXT NOT NULL DEFAULT '',
	next_sync   INTEGER NOT NULL DEFAULT 0,   -- 0 = nothing scheduled
	created_at  INTEGER NOT NULL
);
CREATE UNIQUE INDEX mirrors_one_pull ON mirrors(repo_id) WHERE direction = 'pull';
CREATE INDEX mirrors_due ON mirrors(next_sync);
`,
	// 8: scoped, expiring access tokens. Existing tokens keep full access
	// ("*") and never expire.
	`
ALTER TABLE access_tokens ADD COLUMN scopes TEXT NOT NULL DEFAULT '*';
ALTER TABLE access_tokens ADD COLUMN repos TEXT NOT NULL DEFAULT '';
ALTER TABLE access_tokens ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0;
`,
	// 9: pull request revisions: every head a PR had (kept reachable as
	// refs/pull/N/rev/K), so rewritten history (jj, rebases, force pushes)
	// can be compared ("interdiff").
	`
CREATE TABLE pr_revisions (
	issue_id    INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	n           INTEGER NOT NULL,
	head_sha    TEXT NOT NULL,
	base_sha    TEXT NOT NULL,   -- merge base with the base branch at the time
	pusher_id   INTEGER REFERENCES users(id) ON DELETE SET NULL,
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (issue_id, n)
);
`,
	// 10: the activity graph counts a user's events per day.
	`
CREATE INDEX events_actor ON events(actor_id, created_at);
`,
	// 11: labels an admin gives a runner on the server (runner create,
	// runner labels), kept apart from the ones the runner reports when it
	// connects so a reconnect no longer wipes them. A runner that never
	// connected still holds its create labels in labels: move them.
	`
ALTER TABLE runners ADD COLUMN extra_labels TEXT NOT NULL DEFAULT '';
UPDATE runners SET extra_labels = labels, labels = '' WHERE last_seen = 0;
`,
	// 12: the TUI colour theme a user picked ('' = the server's default).
	`
ALTER TABLE users ADD COLUMN theme TEXT NOT NULL DEFAULT '';
`,
	// 13: bind PR review approvals to the commit SHA that was reviewed, so
	// pushing new commits invalidates stale approvals.
	`
ALTER TABLE comments ADD COLUMN commit_sha TEXT NOT NULL DEFAULT '';
`,
	// 14: allow deleting users who authored issues, comments, releases, or
	// merged PRs without failing on foreign key constraints.
	`
CREATE TABLE issues_new (
	id           INTEGER PRIMARY KEY,
	repo_id      INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	number       INTEGER NOT NULL,
	author_id    INTEGER REFERENCES users(id) ON DELETE SET NULL,
	title        TEXT NOT NULL,
	body         TEXT NOT NULL DEFAULT '',
	state        TEXT NOT NULL DEFAULT 'open',
	is_pr        INTEGER NOT NULL DEFAULT 0,
	labels       TEXT NOT NULL DEFAULT '',
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL,
	board_column INTEGER NOT NULL DEFAULT 0,
	board_pos    INTEGER NOT NULL DEFAULT 0,
	UNIQUE (repo_id, number)
);
INSERT INTO issues_new(id, repo_id, number, author_id, title, body, state, is_pr, labels, created_at, updated_at, board_column, board_pos)
SELECT id, repo_id, number, author_id, title, body, state, is_pr, labels, created_at, updated_at, board_column, board_pos FROM issues;
DROP TABLE issues;
ALTER TABLE issues_new RENAME TO issues;

CREATE TABLE pull_requests_new (
	issue_id     INTEGER PRIMARY KEY REFERENCES issues(id) ON DELETE CASCADE,
	head_repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	head_branch  TEXT NOT NULL,
	base_branch  TEXT NOT NULL,
	head_sha     TEXT NOT NULL DEFAULT '',
	merge_sha    TEXT NOT NULL DEFAULT '',
	merged_by    INTEGER REFERENCES users(id) ON DELETE SET NULL
);
INSERT INTO pull_requests_new(issue_id, head_repo_id, head_branch, base_branch, head_sha, merge_sha, merged_by)
SELECT issue_id, head_repo_id, head_branch, base_branch, head_sha, merge_sha, merged_by FROM pull_requests;
DROP TABLE pull_requests;
ALTER TABLE pull_requests_new RENAME TO pull_requests;

CREATE TABLE comments_new (
	id          INTEGER PRIMARY KEY,
	issue_id    INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	author_id   INTEGER REFERENCES users(id) ON DELETE SET NULL,
	body        TEXT NOT NULL,
	review      TEXT NOT NULL DEFAULT '',
	path        TEXT NOT NULL DEFAULT '',
	line        INTEGER NOT NULL DEFAULT 0,
	commit_sha  TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL
);
INSERT INTO comments_new(id, issue_id, author_id, body, review, path, line, commit_sha, created_at)
SELECT id, issue_id, author_id, body, review, path, line, commit_sha, created_at FROM comments;
DROP TABLE comments;
ALTER TABLE comments_new RENAME TO comments;

CREATE TABLE releases_new (
	id          INTEGER PRIMARY KEY,
	repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	tag         TEXT NOT NULL,
	title       TEXT NOT NULL,
	notes       TEXT NOT NULL DEFAULT '',
	author_id   INTEGER REFERENCES users(id) ON DELETE SET NULL,
	created_at  INTEGER NOT NULL,
	UNIQUE (repo_id, tag)
);
INSERT INTO releases_new(id, repo_id, tag, title, notes, author_id, created_at)
SELECT id, repo_id, tag, title, notes, author_id, created_at FROM releases;
DROP TABLE releases;
ALTER TABLE releases_new RENAME TO releases;
`,
	// 15: GPG keys for commit signature verification, and branch protection
	// requiring verified signed commits (GPG or SSH).
	`
CREATE TABLE gpg_keys (
	id          INTEGER PRIMARY KEY,
	user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	key_id      TEXT NOT NULL,
	fingerprint TEXT NOT NULL UNIQUE,
	subkey_ids  TEXT NOT NULL DEFAULT '',
	emails      TEXT NOT NULL DEFAULT '',
	primary_uid TEXT NOT NULL DEFAULT '',
	public_key  TEXT NOT NULL,
	expires_at  INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL
);
CREATE INDEX gpg_keys_user ON gpg_keys(user_id);

ALTER TABLE branch_protections ADD COLUMN require_signed INTEGER NOT NULL DEFAULT 0;
`,
	// 16: Linux package repositories (Debian/APT, RPM/YUM/DNF, Alpine/APK)
	// and per-owner signing keys (OpenPGP for Debian/RPM, RSA for Alpine).
	`
CREATE TABLE pkg_signing_keys (
	owner_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	kind        TEXT NOT NULL,            -- pgp | rsa
	public_key  TEXT NOT NULL,
	private_key TEXT NOT NULL,            -- encrypted with secretbox
	fingerprint TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (owner_id, kind)
);

CREATE TABLE pkg_linux_files (
	id           INTEGER PRIMARY KEY,
	package_id   INTEGER NOT NULL REFERENCES packages(id) ON DELETE CASCADE,
	distribution TEXT NOT NULL DEFAULT '',
	component    TEXT NOT NULL DEFAULT '',
	arch         TEXT NOT NULL,
	version      TEXT NOT NULL,
	filename     TEXT NOT NULL,
	digest       TEXT NOT NULL,
	size         INTEGER NOT NULL,
	metadata     TEXT NOT NULL,
	creator      TEXT NOT NULL DEFAULT '',
	created_at   INTEGER NOT NULL,
	UNIQUE (package_id, distribution, component, arch, filename)
);
CREATE INDEX pkg_linux_files_pkg ON pkg_linux_files(package_id);
`,
	// 17: SSH key access modes: full (TUI, CLI, git pull/push), git (git
	// pull/push only, no TUI/CLI), or git-read (pull/clone only, no TUI/CLI).
	`
ALTER TABLE ssh_keys ADD COLUMN access TEXT NOT NULL DEFAULT 'full';
`,

	// 18: job ids are never used twice: job tokens, logs and artifacts are bound
	// to them, and must not pass to a new job when a repository is deleted.
	`
CREATE TABLE jobs_new (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id      INTEGER NOT NULL REFERENCES pipeline_runs(id) ON DELETE CASCADE,
	key         TEXT NOT NULL,
	name        TEXT NOT NULL,
	spec        TEXT NOT NULL,
	needs       TEXT NOT NULL DEFAULT '',
	labels      TEXT NOT NULL DEFAULT '',
	status      TEXT NOT NULL,
	runner_id   INTEGER REFERENCES runners(id) ON DELETE SET NULL,
	exit_code   INTEGER NOT NULL DEFAULT 0,
	cancel_req  INTEGER NOT NULL DEFAULT 0,
	attempt     INTEGER NOT NULL DEFAULT 1,
	heartbeat   INTEGER NOT NULL DEFAULT 0,
	started_at  INTEGER NOT NULL DEFAULT 0,
	finished_at INTEGER NOT NULL DEFAULT 0
);
INSERT INTO jobs_new(id, run_id, key, name, spec, needs, labels, status, runner_id, exit_code, cancel_req, attempt, heartbeat, started_at, finished_at)
	SELECT id, run_id, key, name, spec, needs, labels, status, runner_id, exit_code, cancel_req, attempt, heartbeat, started_at, finished_at FROM jobs;
DROP TABLE jobs;
ALTER TABLE jobs_new RENAME TO jobs;
CREATE INDEX jobs_run ON jobs(run_id);
CREATE INDEX jobs_status ON jobs(status);
`,

	// 19: signing in to the web UI. A one-time code (ssh host web-login) opens a
	// session; both belong to the SSH key that asked and end with it. method
	// says how a session was opened, for further ways to sign in.
	`
CREATE TABLE web_logins (
	code_hash  TEXT PRIMARY KEY,
	ssh_key_id INTEGER NOT NULL REFERENCES ssh_keys(id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL
);

CREATE TABLE web_sessions (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	token_hash TEXT NOT NULL UNIQUE,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	ssh_key_id INTEGER REFERENCES ssh_keys(id) ON DELETE CASCADE,
	method     TEXT NOT NULL,
	user_agent TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	last_seen  INTEGER NOT NULL
);
CREATE INDEX web_sessions_user ON web_sessions(user_id);
`,

	// 20: profile pictures of users and organizations, already cut to size
	`
CREATE TABLE avatars (
	user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	type    TEXT NOT NULL,
	version TEXT NOT NULL,
	data    BLOB NOT NULL
);
`,

	// 21: second factors for the web UI, and passkeys that sign in by themselves
	`
CREATE TABLE web_mfa (
	user_id   INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	handle    BLOB NOT NULL UNIQUE,       -- what passkeys call the user
	totp      TEXT NOT NULL DEFAULT '',   -- encrypted secret of the authenticator app
	totp_step INTEGER NOT NULL DEFAULT 0  -- the last code used: none works twice
);
CREATE TABLE passkeys (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	cred_id    BLOB NOT NULL UNIQUE,
	name       TEXT NOT NULL,
	data       TEXT NOT NULL,             -- JSON: public key, counter and flags
	created_at INTEGER NOT NULL,
	last_used  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX passkeys_user ON passkeys(user_id);
CREATE TABLE recovery_codes (
	user_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	code_hash TEXT NOT NULL,
	PRIMARY KEY (user_id, code_hash)
);
ALTER TABLE web_sessions ADD COLUMN passkey_id INTEGER REFERENCES passkeys(id) ON DELETE CASCADE;
ALTER TABLE web_sessions ADD COLUMN verified_at INTEGER NOT NULL DEFAULT 0; -- when the second factor was last asked for
`,

	// 22: parts of a pipeline file that have no effect, one per line
	`ALTER TABLE pipeline_runs ADD COLUMN warnings TEXT NOT NULL DEFAULT '';`,

	// 23: secrets only for protected branches and tags, and whether a run
	// started on one (runs from before this don't count)
	`
ALTER TABLE secrets ADD COLUMN protected INTEGER NOT NULL DEFAULT 0;
ALTER TABLE owner_secrets ADD COLUMN protected INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pipeline_runs ADD COLUMN protected INTEGER NOT NULL DEFAULT 0;
`,

	// 24: runners only for protected branches and tags, and which
	// repositories a runner serves. A list whose repositories are all
	// deleted stays a list, so it doesn't turn into "every repository".
	`
ALTER TABLE runners ADD COLUMN protected INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runners ADD COLUMN repo_access TEXT NOT NULL DEFAULT ''; -- '' not set, 'all', 'listed'
CREATE TABLE runner_repos (
	runner_id INTEGER NOT NULL REFERENCES runners(id) ON DELETE CASCADE,
	repo_id   INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	PRIMARY KEY (runner_id, repo_id)
);
CREATE INDEX runner_repos_repo ON runner_repos(repo_id);
`,

	// 25: ref changes whose consequences (events, pull requests, pipelines)
	// are still due. A row is written before the ref moves and deleted when
	// all is done. IDs are never used again, and what a change caused is
	// unique, so that doing it again after a crash does nothing twice.
	`
CREATE TABLE ref_changes (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_id    INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	actor_id   INTEGER REFERENCES users(id) ON DELETE SET NULL,
	who        TEXT NOT NULL DEFAULT '',
	no_ci      INTEGER NOT NULL DEFAULT 0,
	wiki       INTEGER NOT NULL DEFAULT 0,
	ref        TEXT NOT NULL,
	old_sha    TEXT NOT NULL,
	new_sha    TEXT NOT NULL,            -- '' = whatever the new tag points at
	merged_pr  INTEGER REFERENCES issues(id) ON DELETE CASCADE,
	push       TEXT NOT NULL DEFAULT '', -- the push it comes from
	moved      INTEGER NOT NULL DEFAULT 0, -- known to have happened
	attempts   INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX ref_changes_push ON ref_changes(push, ref) WHERE push <> '';
ALTER TABLE pipeline_runs ADD COLUMN change_id INTEGER;
CREATE UNIQUE INDEX pipeline_runs_change ON pipeline_runs(change_id, repo_id, trigger, pr_number, file) WHERE change_id IS NOT NULL;
ALTER TABLE events ADD COLUMN change_id INTEGER;
CREATE UNIQUE INDEX events_change ON events(change_id, repo_id, kind, summary) WHERE change_id IS NOT NULL;
`,

	// 26: indexes for lookups that read whole tables, among them the watchers
	// of a repository at every event, and what is deleted along with an event,
	// an issue or a job.
	`
CREATE INDEX watches_repo ON watches(repo_id);
CREATE INDEX notifications_event ON notifications(event_id);
CREATE INDEX comments_issue ON comments(issue_id);
CREATE INDEX pull_requests_head ON pull_requests(head_repo_id, head_branch);
CREATE INDEX pipeline_runs_sha ON pipeline_runs(repo_id, sha);
CREATE INDEX pipeline_runs_active ON pipeline_runs(status) WHERE status IN ('pending','running');
CREATE INDEX artifacts_job ON artifacts(job_id);
CREATE INDEX mirrors_repo ON mirrors(repo_id);
CREATE INDEX org_members_user ON org_members(user_id);
CREATE INDEX ssh_keys_user ON ssh_keys(user_id);
CREATE INDEX access_tokens_user ON access_tokens(user_id);
`,

	// 27: how long a repository keeps logs and artifacts, how much space its
	// artifacts use, and what was the default when this database was created
	// (see installDefaults).
	`
ALTER TABLE repos ADD COLUMN keep_log_days INTEGER NOT NULL DEFAULT 0;      -- 0 = as long as the server does
ALTER TABLE repos ADD COLUMN keep_artifact_days INTEGER NOT NULL DEFAULT 0;
ALTER TABLE artifacts ADD COLUMN repo_id INTEGER REFERENCES repos(id) ON DELETE CASCADE;
UPDATE artifacts SET repo_id=(SELECT r.repo_id FROM jobs j JOIN pipeline_runs r ON r.id=j.run_id WHERE j.id=artifacts.job_id);
CREATE INDEX artifacts_repo ON artifacts(repo_id, job_id, size);
CREATE TABLE settings (
	name  TEXT PRIMARY KEY,
	value INTEGER NOT NULL
);
`,

	// 28: concurrency groups are local to a repository and exact ref.
	`
ALTER TABLE pipeline_runs ADD COLUMN concurrency_group TEXT NOT NULL DEFAULT '';
ALTER TABLE pipeline_runs ADD COLUMN supersede INTEGER NOT NULL DEFAULT 0;
CREATE INDEX runs_group ON pipeline_runs(repo_id,ref,pr_number,protected,concurrency_group,id) WHERE status IN ('pending','running');
`,
	// 29: artifacts that are directories packed by the runner, which jobs
	// downloading them unpack (0 for those uploaded before).
	`
ALTER TABLE artifacts ADD COLUMN archive INTEGER NOT NULL DEFAULT 0;
`,

	// 30: webhooks of a repository or of an owner (user or organization), and
	// their deliveries. A delivery is stored before it is sent and kept until
	// it is pruned from the history; next_at is in milliseconds.
	`
CREATE TABLE webhooks (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_id    INTEGER REFERENCES repos(id) ON DELETE CASCADE,
	owner_id   INTEGER REFERENCES users(id) ON DELETE CASCADE,
	url        TEXT NOT NULL,
	secret     TEXT NOT NULL,             -- encrypted
	events     TEXT NOT NULL,             -- comma separated
	active     INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL,
	CHECK ((repo_id IS NULL) <> (owner_id IS NULL))
);
CREATE INDEX webhooks_repo ON webhooks(repo_id);
CREATE INDEX webhooks_owner ON webhooks(owner_id);
CREATE TABLE webhook_deliveries (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	hook_id       INTEGER NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE,
	repo_id       INTEGER,                -- where the event happened
	event         TEXT NOT NULL,
	event_key     TEXT NOT NULL DEFAULT '', -- the same event is delivered once
	payload       TEXT NOT NULL,
	status        TEXT NOT NULL,          -- pending | ok | failed
	attempts      INTEGER NOT NULL DEFAULT 0,
	next_at       INTEGER NOT NULL DEFAULT 0,
	redelivery_of INTEGER NOT NULL DEFAULT 0,
	created_at    INTEGER NOT NULL,
	last_at       INTEGER NOT NULL DEFAULT 0,
	code          INTEGER NOT NULL DEFAULT 0,
	response      TEXT NOT NULL DEFAULT '',
	error         TEXT NOT NULL DEFAULT '',
	duration_ms   INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX webhook_deliveries_key ON webhook_deliveries(hook_id, event_key) WHERE event_key <> '';
CREATE INDEX webhook_deliveries_hook ON webhook_deliveries(hook_id, id);
CREATE INDEX webhook_deliveries_due ON webhook_deliveries(next_at) WHERE status = 'pending';
`,

	// 31: parsed pipeline schedules for each repository's default branch,
	// updated on default-branch changes so the scheduler sleeps until the next due run.
	`
CREATE TABLE repo_schedules (
	repo_id   INTEGER PRIMARY KEY REFERENCES repos(id) ON DELETE CASCADE,
	sha       TEXT NOT NULL, -- default branch commit they were read at, '' if none
	schedules TEXT NOT NULL  -- JSON: [{"file", "cron", "timezone"}]
);
`,

	// 32: keep earlier attempts as archived terminal jobs. Each attempt owns its
	// files, credentials, runner name and result for its entire lifetime.
	`
ALTER TABLE jobs ADD COLUMN archived INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN original_id INTEGER;
ALTER TABLE jobs ADD COLUMN auto_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN runner_name TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN retry_reason TEXT NOT NULL DEFAULT '';
UPDATE jobs SET runner_name=COALESCE((SELECT name FROM runners WHERE id=jobs.runner_id),'') WHERE runner_id IS NOT NULL;
CREATE INDEX jobs_current ON jobs(run_id) WHERE archived=0;
`,

	// 33: non-reusable repository namespaces for runner-local dependency caches.
	`
CREATE TABLE cache_scopes (
	repo_id INTEGER PRIMARY KEY REFERENCES repos(id) ON DELETE CASCADE,
	scope   TEXT NOT NULL
);
`,

	// 34: bounded test and coverage report summaries per job, parsed on the runner.
	`
CREATE TABLE job_reports (
	job_id     INTEGER PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
	attempt    INTEGER NOT NULL DEFAULT 1,
	has_tests  INTEGER NOT NULL DEFAULT 0,
	tests      INTEGER NOT NULL DEFAULT 0,
	failed     INTEGER NOT NULL DEFAULT 0,
	skipped    INTEGER NOT NULL DEFAULT 0,
	covered    INTEGER NOT NULL DEFAULT 0,
	lines      INTEGER NOT NULL DEFAULT 0,
	details    TEXT    NOT NULL DEFAULT '{}',
	created_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX pipeline_runs_base_cov ON pipeline_runs(repo_id,ref,pr_number,file,id) WHERE trigger='push' AND status='success';
`,

	// 35: merge-result pipelines for pull requests: branch protection opt-in
	// and the PR head and target base SHAs combined in a merge-result run.
	`
ALTER TABLE branch_protections ADD COLUMN merge_result INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pipeline_runs ADD COLUMN head_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE pipeline_runs ADD COLUMN base_sha TEXT NOT NULL DEFAULT '';
CREATE INDEX pipeline_runs_pr_merge ON pipeline_runs(repo_id, pr_number, head_sha, base_sha, id DESC) WHERE pr_number > 0 AND head_sha <> '';
`,

	// 36: manual starters and delayed job deadlines survive a server restart.
	`
ALTER TABLE jobs ADD COLUMN manual_by TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN due_at INTEGER NOT NULL DEFAULT 0;
CREATE INDEX jobs_due ON jobs(due_at) WHERE archived=0 AND status='delayed';
`,

	// 37: deployment environments, scoped secrets, deployment approvals,
	// serialized active deployments and deployment history.
	`
CREATE TABLE environments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	url TEXT NOT NULL DEFAULT '',
	refs TEXT NOT NULL DEFAULT '[]',
	wait_seconds INTEGER NOT NULL DEFAULT 0,
	allow_self_approve INTEGER NOT NULL DEFAULT 0,
	protected_only INTEGER NOT NULL DEFAULT 0,
	revision INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0,
	UNIQUE(repo_id, name)
);
CREATE TABLE environment_approvers (
	environment_id INTEGER NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	PRIMARY KEY(environment_id, user_id)
);
CREATE INDEX environment_approvers_user ON environment_approvers(user_id);
CREATE TABLE environment_secrets (
	environment_id INTEGER NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	value TEXT NOT NULL,
	encrypted INTEGER NOT NULL,
	protected INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	PRIMARY KEY(environment_id, name)
);
CREATE TABLE deployments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	environment_id INTEGER NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
	environment_name TEXT NOT NULL,
	run_id INTEGER NOT NULL REFERENCES pipeline_runs(id) ON DELETE CASCADE,
	run_number INTEGER NOT NULL,
	job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	attempt INTEGER NOT NULL,
	sha TEXT NOT NULL,
	ref TEXT NOT NULL,
	url TEXT NOT NULL DEFAULT '',
	actor TEXT NOT NULL DEFAULT '',
	actor_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
	approver TEXT NOT NULL DEFAULT '',
	approver_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
	rejected_by TEXT NOT NULL DEFAULT '',
	reject_comment TEXT NOT NULL DEFAULT '',
	rollback_of INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	approved_at INTEGER NOT NULL DEFAULT 0,
	started_at INTEGER NOT NULL DEFAULT 0,
	finished_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX deployments_env ON deployments(environment_id, id DESC);
CREATE INDEX deployments_repo ON deployments(repo_id, id DESC);
CREATE INDEX deployments_run ON deployments(run_id);
CREATE UNIQUE INDEX deployments_job ON deployments(job_id);
CREATE INDEX deployments_actor ON deployments(actor_id);
CREATE INDEX deployments_approver ON deployments(approver_id);
ALTER TABLE jobs ADD COLUMN environment TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN environment_url TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN environment_id INTEGER REFERENCES environments(id) ON DELETE SET NULL;
ALTER TABLE jobs ADD COLUMN env_revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN env_waited INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN approved_by TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN approved_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN approver_id INTEGER REFERENCES users(id) ON DELETE SET NULL;
ALTER TABLE jobs ADD COLUMN approved_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN manual_user INTEGER;
ALTER TABLE jobs ADD COLUMN retry_user INTEGER;
ALTER TABLE jobs ADD COLUMN rollback_of INTEGER NOT NULL DEFAULT 0;
CREATE INDEX jobs_env_id ON jobs(environment_id);
CREATE INDEX jobs_approver ON jobs(approver_id);
CREATE UNIQUE INDEX jobs_deploying ON jobs(environment_id) WHERE archived=0 AND status='running' AND environment_id IS NOT NULL;
`,

	// 38: OCI Referrers metadata (OCI Distribution Spec 1.1), per-owner package
	// quota/retention overrides, and O(1) total package blob size tracking.
	`
ALTER TABLE oci_manifests ADD COLUMN subject_digest TEXT NOT NULL DEFAULT '';
ALTER TABLE oci_manifests ADD COLUMN artifact_type TEXT NOT NULL DEFAULT '';
ALTER TABLE oci_manifests ADD COLUMN annotations TEXT NOT NULL DEFAULT '';
CREATE INDEX oci_manifests_subject ON oci_manifests(package_id, subject_digest);

CREATE TABLE owner_package_settings (
	owner_id      INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	max_bytes     INTEGER NOT NULL DEFAULT -1,
	keep_days     INTEGER NOT NULL DEFAULT -1,
	keep_versions INTEGER NOT NULL DEFAULT -1
);

INSERT OR REPLACE INTO settings(name, value)
	VALUES ('pkg_total_bytes', COALESCE((SELECT SUM(size) FROM pkg_blobs), 0));
CREATE TRIGGER pkg_blobs_ai AFTER INSERT ON pkg_blobs BEGIN
	INSERT INTO settings(name, value) VALUES ('pkg_total_bytes', NEW.size)
		ON CONFLICT(name) DO UPDATE SET value = value + NEW.size;
END;
CREATE TRIGGER pkg_blobs_ad AFTER DELETE ON pkg_blobs BEGIN
	INSERT INTO settings(name, value) VALUES ('pkg_total_bytes', 0)
		ON CONFLICT(name) DO UPDATE SET value = MAX(0, value - OLD.size);
END;
`,

	// 39: Git LFS file locks and per-user email notification preference.
	`
CREATE TABLE lfs_locks (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_id   INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	path      TEXT NOT NULL,
	owner_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	locked_at INTEGER NOT NULL,
	UNIQUE (repo_id, path)
);
CREATE INDEX lfs_locks_repo ON lfs_locks(repo_id, id);
CREATE INDEX lfs_locks_owner ON lfs_locks(owner_id);

ALTER TABLE users ADD COLUMN email_notifications INTEGER NOT NULL DEFAULT 0;
`,

	// 40: language package registries (npm, PyPI, Go module proxy): per-file
	// metadata on pkg_files and npm dist-tags.
	`
ALTER TABLE pkg_files ADD COLUMN metadata TEXT NOT NULL DEFAULT '';

CREATE TABLE pkg_dist_tags (
	package_id INTEGER NOT NULL REFERENCES packages(id) ON DELETE CASCADE,
	tag        TEXT NOT NULL,
	version    TEXT NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (package_id, tag)
);
`,

	// 41: optional external authentication identities (OIDC and LDAP), short-lived
	// single-use OIDC PKCE/state records, and linking web sessions to external identities.
	`
CREATE TABLE external_identities (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	provider   TEXT NOT NULL,
	subject    TEXT NOT NULL,
	email      TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	UNIQUE(provider, subject)
);
CREATE INDEX external_identities_user ON external_identities(user_id);

CREATE TABLE oidc_states (
	state_hash    TEXT PRIMARY KEY,
	provider      TEXT NOT NULL,
	nonce         TEXT NOT NULL,
	code_verifier TEXT NOT NULL,
	next_url      TEXT NOT NULL DEFAULT '/',
	link_user_id  INTEGER REFERENCES users(id) ON DELETE CASCADE,
	expires_at    INTEGER NOT NULL
);
CREATE INDEX oidc_states_expires ON oidc_states(expires_at);
CREATE INDEX oidc_states_user ON oidc_states(link_user_id);

ALTER TABLE web_sessions ADD COLUMN external_id INTEGER REFERENCES external_identities(id) ON DELETE CASCADE;
CREATE INDEX web_sessions_external ON web_sessions(external_id);
`,

	// 42: child pipelines and cross-project pipeline triggers.
	`
ALTER TABLE pipeline_runs ADD COLUMN parent_run_id INTEGER REFERENCES pipeline_runs(id) ON DELETE SET NULL;
ALTER TABLE pipeline_runs ADD COLUMN parent_job_id INTEGER REFERENCES jobs(id) ON DELETE SET NULL;
ALTER TABLE pipeline_runs ADD COLUMN depth INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pipeline_runs ADD COLUMN inputs_json TEXT NOT NULL DEFAULT '';
ALTER TABLE pipeline_runs ADD COLUMN is_fork INTEGER NOT NULL DEFAULT 0;
CREATE INDEX runs_parent_run ON pipeline_runs(parent_run_id);
CREATE INDEX runs_parent_job ON pipeline_runs(parent_job_id);
ALTER TABLE jobs ADD COLUMN trigger_json TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN child_run_id INTEGER REFERENCES pipeline_runs(id) ON DELETE SET NULL;
CREATE INDEX jobs_child_run ON jobs(child_run_id);
`,

	// 43: performance indexes for hot email lookups, open issue/PR counts,
	// collaborator visibility checks, pending webhook deliveries, and OCI uploads.
	`
CREATE INDEX users_email ON users(lower(trim(email))) WHERE is_org=0 AND email<>'';
CREATE INDEX issues_repo_open ON issues(repo_id, is_pr) WHERE state='open';
CREATE INDEX collaborators_user ON collaborators(user_id);
CREATE INDEX webhook_deliveries_hook_pending ON webhook_deliveries(hook_id) WHERE status='pending';
CREATE INDEX oci_uploads_pkg ON oci_uploads(package_id);
`,

	// 44: CI/CD engine upgrades — pipeline timeouts & cancellation reasons,
	// job stages, exclusive resource locks, interruptible flags, allow_failure,
	// structured failure reasons, and required runner capabilities.
	`
ALTER TABLE pipeline_runs ADD COLUMN timeout_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pipeline_runs ADD COLUMN cancel_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE pipeline_runs ADD COLUMN cancelled_by TEXT NOT NULL DEFAULT '';
CREATE INDEX runs_timeout ON pipeline_runs(timeout_at) WHERE timeout_at > 0 AND status IN ('pending','running','approval');

ALTER TABLE jobs ADD COLUMN stage TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN resource_group TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN resource_key TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN interruptible INTEGER NOT NULL DEFAULT 1;
ALTER TABLE jobs ADD COLUMN allow_failure INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN failure_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN req_features TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX jobs_resource_lock ON jobs(resource_key) WHERE archived=0 AND status='running' AND resource_key<>'';
`,

	// 45: First-class CI artifacts (digests, explicit expiry, preservation,
	// compression, object storage keys, protection scope, metadata), per-repo
	// artifact/cache quotas, O(1) global byte counters, and shared dependency caches.
	`
ALTER TABLE artifacts ADD COLUMN sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE artifacts ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE artifacts ADD COLUMN kept INTEGER NOT NULL DEFAULT 0;
ALTER TABLE artifacts ADD COLUMN compression TEXT NOT NULL DEFAULT '';
ALTER TABLE artifacts ADD COLUMN storage_key TEXT NOT NULL DEFAULT '';
ALTER TABLE artifacts ADD COLUMN protected INTEGER NOT NULL DEFAULT 0;
ALTER TABLE artifacts ADD COLUMN meta_json TEXT NOT NULL DEFAULT '{}';
CREATE UNIQUE INDEX artifacts_job_name ON artifacts(job_id, name);
CREATE INDEX artifacts_expires ON artifacts(expires_at) WHERE expires_at > 0 AND kept = 0;

INSERT OR REPLACE INTO settings(name, value)
	VALUES ('ci_artifact_total_bytes', COALESCE((SELECT SUM(size) FROM artifacts), 0));
CREATE TRIGGER artifacts_ai AFTER INSERT ON artifacts BEGIN
	INSERT INTO settings(name, value) VALUES ('ci_artifact_total_bytes', NEW.size)
		ON CONFLICT(name) DO UPDATE SET value = value + NEW.size;
END;
CREATE TRIGGER artifacts_ad AFTER DELETE ON artifacts BEGIN
	INSERT INTO settings(name, value) VALUES ('ci_artifact_total_bytes', 0)
		ON CONFLICT(name) DO UPDATE SET value = MAX(0, value - OLD.size);
END;

ALTER TABLE repos ADD COLUMN max_artifact_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE repos ADD COLUMN max_cache_bytes INTEGER NOT NULL DEFAULT 0;

CREATE TABLE ci_caches (
	id           INTEGER PRIMARY KEY,
	repo_id      INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	scope        TEXT NOT NULL,
	os_arch      TEXT NOT NULL DEFAULT '',
	cache_key    TEXT NOT NULL,
	paths_hash   TEXT NOT NULL,
	storage_key  TEXT NOT NULL UNIQUE,
	sha256       TEXT NOT NULL DEFAULT '',
	size         INTEGER NOT NULL,
	compression  TEXT NOT NULL DEFAULT 'zstd',
	created_at   INTEGER NOT NULL,
	last_used_at INTEGER NOT NULL,
	expires_at   INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX ci_caches_unique ON ci_caches(repo_id, scope, os_arch, paths_hash, cache_key);
CREATE INDEX ci_caches_lookup ON ci_caches(repo_id, scope, os_arch, paths_hash, last_used_at DESC);
CREATE INDEX ci_caches_expires ON ci_caches(expires_at) WHERE expires_at > 0;
CREATE INDEX ci_caches_repo_size ON ci_caches(repo_id, size);
CREATE INDEX ci_caches_lru ON ci_caches(last_used_at ASC);

INSERT OR REPLACE INTO settings(name, value) VALUES ('ci_cache_total_bytes', 0);
CREATE TRIGGER ci_caches_ai AFTER INSERT ON ci_caches BEGIN
	INSERT INTO settings(name, value) VALUES ('ci_cache_total_bytes', NEW.size)
		ON CONFLICT(name) DO UPDATE SET value = value + NEW.size;
END;
CREATE TRIGGER ci_caches_ad AFTER DELETE ON ci_caches BEGIN
	INSERT INTO settings(name, value) VALUES ('ci_cache_total_bytes', 0)
		ON CONFLICT(name) DO UPDATE SET value = MAX(0, value - OLD.size);
END;
`,

	// 46: Distributed CI runners — instance/org/project scoping, draining state,
	// persisted runner capabilities/platform metadata, active-job index, and
	// short-lived runner registration tokens.
	`
ALTER TABLE runners ADD COLUMN draining INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runners ADD COLUMN scope TEXT NOT NULL DEFAULT 'instance';
ALTER TABLE runners ADD COLUMN owner_id INTEGER REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE runners ADD COLUMN repo_id INTEGER REFERENCES repos(id) ON DELETE CASCADE;
ALTER TABLE runners ADD COLUMN features TEXT NOT NULL DEFAULT '';
ALTER TABLE runners ADD COLUMN os TEXT NOT NULL DEFAULT '';
ALTER TABLE runners ADD COLUMN arch TEXT NOT NULL DEFAULT '';
ALTER TABLE runners ADD COLUMN executor TEXT NOT NULL DEFAULT '';
ALTER TABLE runners ADD COLUMN concurrency INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runners ADD COLUMN max_memory TEXT NOT NULL DEFAULT '';
ALTER TABLE runners ADD COLUMN max_cpus TEXT NOT NULL DEFAULT '';
CREATE INDEX runners_owner ON runners(owner_id) WHERE owner_id IS NOT NULL;
CREATE INDEX runners_repo ON runners(repo_id) WHERE repo_id IS NOT NULL;
CREATE INDEX jobs_runner_running ON jobs(runner_id) WHERE archived=0 AND status='running';

CREATE TABLE runner_reg_tokens (
	id          INTEGER PRIMARY KEY,
	token_hash  TEXT NOT NULL UNIQUE,
	scope       TEXT NOT NULL DEFAULT 'instance',
	owner_id    INTEGER REFERENCES users(id) ON DELETE CASCADE,
	repo_id     INTEGER REFERENCES repos(id) ON DELETE CASCADE,
	labels      TEXT NOT NULL DEFAULT '',
	protected   INTEGER NOT NULL DEFAULT 0,
	expires_at  INTEGER NOT NULL,
	used_at     INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL
);
CREATE INDEX runner_reg_tokens_expires ON runner_reg_tokens(expires_at);
CREATE INDEX runner_reg_tokens_owner ON runner_reg_tokens(owner_id) WHERE owner_id IS NOT NULL;
CREATE INDEX runner_reg_tokens_repo ON runner_reg_tokens(repo_id) WHERE repo_id IS NOT NULL;
`,

	// 47: Integrated CI reporting — bounded historical report trends and
	// configurable report-based branch protection merge policies.
	`
CREATE TABLE report_trends (
	run_id          INTEGER PRIMARY KEY REFERENCES pipeline_runs(id) ON DELETE CASCADE,
	repo_id         INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	ref             TEXT NOT NULL,
	pipeline        TEXT NOT NULL,
	run_number      INTEGER NOT NULL,
	sha             TEXT NOT NULL DEFAULT '',
	tests           INTEGER NOT NULL DEFAULT 0,
	failed          INTEGER NOT NULL DEFAULT 0,
	skipped         INTEGER NOT NULL DEFAULT 0,
	covered         INTEGER NOT NULL DEFAULT 0,
	lines           INTEGER NOT NULL DEFAULT 0,
	vuln_critical   INTEGER NOT NULL DEFAULT 0,
	vuln_high       INTEGER NOT NULL DEFAULT 0,
	vuln_medium     INTEGER NOT NULL DEFAULT 0,
	vuln_low        INTEGER NOT NULL DEFAULT 0,
	secrets         INTEGER NOT NULL DEFAULT 0,
	sbom_components INTEGER NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL
);
CREATE INDEX report_trends_repo_ref ON report_trends(repo_id, ref, created_at DESC);
CREATE INDEX report_trends_repo_created ON report_trends(repo_id, created_at DESC);

ALTER TABLE branch_protections ADD COLUMN max_critical_vulns INTEGER NOT NULL DEFAULT -1;
ALTER TABLE branch_protections ADD COLUMN max_high_vulns INTEGER NOT NULL DEFAULT -1;
ALTER TABLE branch_protections ADD COLUMN block_on_secrets INTEGER NOT NULL DEFAULT 0;
ALTER TABLE branch_protections ADD COLUMN block_on_test_failures INTEGER NOT NULL DEFAULT 0;
ALTER TABLE branch_protections ADD COLUMN max_coverage_drop REAL NOT NULL DEFAULT -1;
ALTER TABLE branch_protections ADD COLUMN min_coverage REAL NOT NULL DEFAULT -1;
`,

	// 48: Deployment environments — environment-scoped variables, temporary
	// review environments with auto-stop/expiration, multi-approver gates,
	// manual deployment lock, stop/rollback action metadata, and structured
	// auditable deployment records.
	`
CREATE TABLE environment_variables (
	environment_id INTEGER NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
	name           TEXT NOT NULL,
	value          TEXT NOT NULL,
	created_at     INTEGER NOT NULL,
	updated_at     INTEGER NOT NULL,
	PRIMARY KEY (environment_id, name)
);

ALTER TABLE environments ADD COLUMN state TEXT NOT NULL DEFAULT 'available';
ALTER TABLE environments ADD COLUMN ephemeral INTEGER NOT NULL DEFAULT 0;
ALTER TABLE environments ADD COLUMN pr_number INTEGER NOT NULL DEFAULT 0;
ALTER TABLE environments ADD COLUMN source_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE environments ADD COLUMN on_stop_job TEXT NOT NULL DEFAULT '';
ALTER TABLE environments ADD COLUMN on_stop_run_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE environments ADD COLUMN auto_stop_seconds INTEGER NOT NULL DEFAULT 0;
ALTER TABLE environments ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE environments ADD COLUMN stopped_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE environments ADD COLUMN stopped_by TEXT NOT NULL DEFAULT '';
ALTER TABLE environments ADD COLUMN required_approvals INTEGER NOT NULL DEFAULT 1;
ALTER TABLE environments ADD COLUMN locked INTEGER NOT NULL DEFAULT 0;

CREATE INDEX environments_expires ON environments(expires_at) WHERE expires_at > 0 AND state='available';
CREATE INDEX environments_repo_pr ON environments(repo_id, pr_number) WHERE pr_number > 0;
CREATE INDEX environments_repo_ref ON environments(repo_id, source_ref) WHERE source_ref <> '';

CREATE TABLE deployment_approvals (
	job_id      INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	user_name   TEXT NOT NULL,
	approved_at INTEGER NOT NULL,
	PRIMARY KEY (job_id, user_id)
);

CREATE TABLE deployment_audit (
	id               INTEGER PRIMARY KEY,
	repo_id          INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	environment_id   INTEGER REFERENCES environments(id) ON DELETE SET NULL,
	environment_name TEXT NOT NULL,
	deployment_id    INTEGER NOT NULL DEFAULT 0,
	action           TEXT NOT NULL,
	actor            TEXT NOT NULL DEFAULT '',
	actor_id         INTEGER,
	detail           TEXT NOT NULL DEFAULT '',
	created_at       INTEGER NOT NULL
);
CREATE INDEX deployment_audit_repo_env ON deployment_audit(repo_id, environment_name, id DESC);
CREATE INDEX deployment_audit_repo_id ON deployment_audit(repo_id, id DESC);

ALTER TABLE deployments ADD COLUMN action TEXT NOT NULL DEFAULT 'deploy';
ALTER TABLE deployments ADD COLUMN stop_reason TEXT NOT NULL DEFAULT '';
`,
	// 49: Security hardening — account suspension, persistent security audit log,
	// persistent anti-replay tickets, and persistent MFA lockout tracking.
	`
ALTER TABLE users ADD COLUMN suspended INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN suspended_at INTEGER NOT NULL DEFAULT 0;

CREATE TABLE audit_logs (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	actor_id   INTEGER,
	actor      TEXT NOT NULL DEFAULT '',
	action     TEXT NOT NULL,
	target     TEXT NOT NULL DEFAULT '',
	outcome    TEXT NOT NULL DEFAULT 'ok',
	remote_ip  TEXT NOT NULL DEFAULT '',
	detail     TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX audit_logs_created_at ON audit_logs(created_at DESC, id DESC);
CREATE INDEX audit_logs_actor ON audit_logs(actor, id DESC);
CREATE INDEX audit_logs_action ON audit_logs(action, id DESC);

CREATE TABLE used_tickets (
	ticket_id  TEXT PRIMARY KEY,
	expires_at INTEGER NOT NULL
);
CREATE INDEX used_tickets_expires ON used_tickets(expires_at);

CREATE TABLE mfa_attempts (
	user_id    INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	attempts   INTEGER NOT NULL DEFAULT 0,
	window_end INTEGER NOT NULL DEFAULT 0
);
`,
	// 50: Explicit package-to-repository linking (like Gitea): packages store
	// an optional repo_id referencing any repository of the same owner instead
	// of relying solely on matching the package name to a repository name.
	`
ALTER TABLE packages ADD COLUMN repo_id INTEGER REFERENCES repos(id) ON DELETE SET NULL;
CREATE INDEX packages_repo ON packages(repo_id) WHERE repo_id IS NOT NULL;

UPDATE packages
SET repo_id = (
	SELECT r.id FROM repos r
	WHERE r.owner_id = packages.owner_id
	  AND LOWER(r.name) = LOWER(
		CASE
			WHEN instr(packages.name, '/') > 0 THEN substr(packages.name, 1, instr(packages.name, '/') - 1)
			ELSE packages.name
		END
	  )
	LIMIT 1
)
WHERE repo_id IS NULL AND packages.name NOT LIKE '@%';

UPDATE packages
SET repo_id = (
	SELECT r.id FROM repos r
	JOIN users u ON u.id = r.owner_id
	WHERE r.owner_id = packages.owner_id
	  AND LOWER(substr(packages.name, 2, instr(substr(packages.name, 2), '/') - 1)) = LOWER(u.name)
	  AND LOWER(r.name) = LOWER(
		CASE
			WHEN instr(substr(packages.name, instr(packages.name, '/') + 1), '/') > 0
				THEN substr(packages.name, instr(packages.name, '/') + 1, instr(substr(packages.name, instr(packages.name, '/') + 1), '/') - 1)
			ELSE substr(packages.name, instr(packages.name, '/') + 1)
		END
	  )
	LIMIT 1
)
WHERE repo_id IS NULL AND packages.name LIKE '@%/%';
`,
	// 51: The activity of a repository, which every reader sees, had the whole
	// URLs of its webhooks and mirrors. A webhook's path is often a credential,
	// and so may be what follows the ? of either.
	`
UPDATE events
SET summary = substr(summary, 1, instr(summary, '://') + 2 +
	instr(substr(summary, instr(summary, '://') + 3) || '/', '/') - 1)
WHERE kind = 'settings'
  AND (summary LIKE '% added a webhook to http%://%' OR summary LIKE '% removed the webhook to http%://%');

UPDATE events
SET summary = substr(summary, 1, instr(summary, '?') - 1)
WHERE instr(summary, '?') > 0 AND (
	kind = 'settings' AND (summary LIKE '% added a webhook to http%://%' OR summary LIKE '% removed the webhook to http%://%'
		OR summary LIKE '% added a push mirror to %://%')
	OR kind = 'repo' AND summary LIKE '% created % as a mirror of %://%');
`,
	// 52: a token for some repositories only starts pipelines that reach no
	// others: '' = no such limit.
	`
ALTER TABLE ref_changes ADD COLUMN actor_repos TEXT NOT NULL DEFAULT '';
ALTER TABLE pipeline_runs ADD COLUMN actor_repos TEXT NOT NULL DEFAULT '';
`,
	// 53: the runs of a pull request, newest first.
	`
CREATE INDEX pipeline_runs_pr ON pipeline_runs(repo_id, pr_number, id DESC) WHERE pr_number > 0;
`,
	// 54: which branches somebody pushed to lately, to suggest pull requests.
	// Only those of the last day are kept.
	`
CREATE TABLE recent_pushes (
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	repo_id    INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	branch     TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (user_id, repo_id, branch)
) WITHOUT ROWID;
CREATE INDEX recent_pushes_repo ON recent_pushes(repo_id);
CREATE INDEX recent_pushes_age ON recent_pushes(created_at);
`,
	// 55: key downgrades must permanently invalidate browser credentials.
	// Role transitions require a fresh sign-in and newly authorized tokens.
	`
-- Give legacy automation one rotation window. Never extend a finite expiry.
UPDATE access_tokens SET expires_at=unixepoch('now','+90 days') WHERE expires_at=0;
UPDATE access_tokens SET expires_at=unixepoch('now','+1 year') WHERE expires_at>unixepoch('now','+1 year');
DELETE FROM web_sessions WHERE ssh_key_id IN (SELECT id FROM ssh_keys WHERE access NOT IN ('','full'));
DELETE FROM web_logins WHERE ssh_key_id IN (SELECT id FROM ssh_keys WHERE access NOT IN ('','full'));
CREATE TRIGGER revoke_downgraded_key AFTER UPDATE OF access ON ssh_keys
WHEN NEW.access NOT IN ('','full')
BEGIN
	DELETE FROM web_sessions WHERE ssh_key_id=NEW.id;
	DELETE FROM web_logins WHERE ssh_key_id=NEW.id;
END;
CREATE TRIGGER revoke_role_credentials AFTER UPDATE OF is_admin ON users
WHEN NEW.is_admin <> OLD.is_admin
BEGIN
	DELETE FROM web_sessions WHERE user_id=NEW.id;
	DELETE FROM web_logins WHERE ssh_key_id IN (SELECT id FROM ssh_keys WHERE user_id=NEW.id);
	DELETE FROM oidc_states WHERE link_user_id=NEW.id;
	DELETE FROM access_tokens WHERE user_id=NEW.id;
END;
`,
	// 56: the issues that a pull request closes when it is merged, as its
	// description says (see closes.go). done = it did.
	`
CREATE TABLE pr_closes (
	pr_id   INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	number  INTEGER NOT NULL,
	done    INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (pr_id, number)
) WITHOUT ROWID;
CREATE INDEX pr_closes_number ON pr_closes(repo_id, number);
`,
	// 57: the runs of a repository since a moment, for pipeline analytics.
	`
CREATE INDEX pipeline_runs_created ON pipeline_runs(repo_id, created_at);
`,
	// 58: the package versions whose files a release lists.
	`
CREATE TABLE release_packages (
	release_id INTEGER NOT NULL REFERENCES releases(id) ON DELETE CASCADE,
	package_id INTEGER NOT NULL REFERENCES packages(id) ON DELETE CASCADE,
	version    TEXT NOT NULL,
	PRIMARY KEY (release_id, package_id, version)
) WITHOUT ROWID;
CREATE INDEX release_packages_package ON release_packages(package_id);
`,
	// 59: plaintext CI variables of a repository, and of a user or organization
	// that all of its repositories inherit.
	`
CREATE TABLE repo_variables (
	repo_id    INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	name       TEXT NOT NULL,
	value      TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (repo_id, name)
);
CREATE TABLE owner_variables (
	owner_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name       TEXT NOT NULL,
	value      TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (owner_id, name)
);
`,
	// 60: files in issues, pull requests and comments, and which text refers to
	// which (comment_id 0 = the description). unused_since is 0 while one does.
	// Comments can be edited.
	`
CREATE TABLE attachments (
	id           INTEGER PRIMARY KEY,
	uid          TEXT NOT NULL UNIQUE,
	repo_id      INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	author_id    INTEGER REFERENCES users(id) ON DELETE SET NULL,
	name         TEXT NOT NULL,
	type         TEXT NOT NULL,
	size         INTEGER NOT NULL,
	sha256       TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	unused_since INTEGER NOT NULL
);
CREATE INDEX attachments_repo ON attachments(repo_id);
CREATE INDEX attachments_author ON attachments(author_id);
CREATE INDEX attachments_unused ON attachments(unused_since) WHERE unused_since > 0;
CREATE TABLE attachment_uses (
	issue_id      INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	comment_id    INTEGER NOT NULL,
	attachment_id INTEGER NOT NULL REFERENCES attachments(id) ON DELETE CASCADE,
	PRIMARY KEY (issue_id, comment_id, attachment_id)
) WITHOUT ROWID;
CREATE INDEX attachment_uses_attachment ON attachment_uses(attachment_id);
ALTER TABLE comments ADD COLUMN edited_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE comments ADD COLUMN edited_by INTEGER REFERENCES users(id) ON DELETE SET NULL;
`,
	// 61: who was asked to review a pull request: at which version, and after
	// which comment, so that a later review is the answer.
	`
CREATE TABLE review_requests (
	issue_id      INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	user_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	requested_by  INTEGER REFERENCES users(id) ON DELETE SET NULL,
	head_sha      TEXT NOT NULL,
	after_comment INTEGER NOT NULL,
	created_at    INTEGER NOT NULL,
	PRIMARY KEY (issue_id, user_id)
) WITHOUT ROWID;
CREATE INDEX review_requests_user ON review_requests(user_id);
`,
	// 62: who watches a single issue or pull request (1: mentioned there, or
	// asked for it), or doesn't any more (0). Why somebody was notified.
	`
CREATE TABLE issue_watches (
	issue_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	user_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	watching INTEGER NOT NULL,
	PRIMARY KEY (issue_id, user_id)
) WITHOUT ROWID;
CREATE INDEX issue_watches_user ON issue_watches(user_id);
ALTER TABLE notifications ADD COLUMN reason TEXT NOT NULL DEFAULT '';
`,
	// 63: pull requests to merge once their checks pass: who asked for it, with
	// which rights, and for which commit and target branch.
	`
CREATE TABLE auto_merges (
	issue_id      INTEGER PRIMARY KEY REFERENCES issues(id) ON DELETE CASCADE,
	user_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	scopes        TEXT NOT NULL,
	repos         TEXT NOT NULL,
	method        TEXT NOT NULL,
	head_sha      TEXT NOT NULL,
	base_branch   TEXT NOT NULL,
	delete_branch INTEGER NOT NULL,
	created_at    INTEGER NOT NULL
);
CREATE INDEX auto_merges_user ON auto_merges(user_id);
CREATE INDEX auto_merges_head ON auto_merges(head_sha);
`,
	// 64: pull requests that aren't ready to be merged
	`
ALTER TABLE pull_requests ADD COLUMN draft INTEGER NOT NULL DEFAULT 0;
`,
	// 65: threads of review comments: what a comment replies to, and who resolved
	// the thread that it starts. Whether a branch wants them resolved.
	`
ALTER TABLE comments ADD COLUMN reply_to INTEGER REFERENCES comments(id) ON DELETE CASCADE;
ALTER TABLE comments ADD COLUMN resolved_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE comments ADD COLUMN resolved_by INTEGER REFERENCES users(id) ON DELETE SET NULL;
CREATE INDEX comments_reply ON comments(reply_to) WHERE reply_to IS NOT NULL;
ALTER TABLE branch_protections ADD COLUMN block_threads INTEGER NOT NULL DEFAULT 0;
`,
	// 66: who is responsible for an issue or pull request
	`
CREATE TABLE issue_assignees (
	issue_id    INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	assigned_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (issue_id, user_id)
) WITHOUT ROWID;
CREATE INDEX issue_assignees_user ON issue_assignees(user_id);
CREATE INDEX issue_assignees_by ON issue_assignees(assigned_by);
`,
	// 67: archived repositories are read-only
	`
ALTER TABLE repos ADD COLUMN archived INTEGER NOT NULL DEFAULT 0;
`,
}
