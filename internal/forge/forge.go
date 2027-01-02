// Package forge is the application service layer. Every frontend (SSH TUI,
// SSH CLI, HTTP API) goes through these methods so permission checks and side
// effects (events, CI triggers) live in exactly one place.
package forge

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/logging"
	"github.com/cooperspencer/frg/internal/secretbox"
	"github.com/cooperspencer/frg/internal/sigverify"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
	gossh "golang.org/x/crypto/ssh"
)

var (
	ErrForbidden = errors.New("permission denied")

	// ErrHeadMoved: somebody pushed to the pull request after the version that
	// was to be approved or merged.
	ErrHeadMoved = errors.New("the pull request changed in the meantime: check the new commits first")
	ErrNotFound  = store.ErrNotFound
)

type Forge struct {
	Cfg     *config.Config
	Store   *store.Store
	Objects storage.ObjectStore
	CI      *ci.Orchestrator
	Logs    *ci.LogStore
	Broker  *ci.Broker
	Log     zerolog.Logger

	secret       []byte                 // HMAC key for job-scoped clone tokens
	box          *secretbox.Box         // encrypts CI secrets at rest
	ticketBox    *secretbox.Box         // isolated AES-GCM subkey for ephemeral auth tickets
	auditLog     zerolog.Logger         // always-on structured security audit logger
	secMetrics   securityMetrics        // low-cardinality security counters for /metrics
	auditLimit   rateLimiter            // repeated rate-limit denials only
	rateLimit    rateLimiter            // bounded-memory auth & endpoint rate limiter
	mfaTries     tries                  // in-memory fallback for MFA tries
	usedTickets  usedTickets            // in-memory fallback for consumed tickets
	oidc         oidcManager            // lazy OIDC discovery & JWKS cache
	pkgMu        sync.RWMutex           // package GC/expiry (exclusive) vs. content being added (shared)
	pkgCommitMu  sync.Mutex             // serializes package quota checks and blob/row commits; acquired after pkgMu.RLock
	signingKeyMu sync.Mutex             // serializes per-owner signing key creation/rotation
	uploadMu     sync.Mutex             // guards uploadLocks
	uploadLocks  map[string]*uploadLock // per-upload UUID serialization
	sched        scheduleCache          // scheduled pipelines
	forking      map[int64]int          // active fork clones by source repo ID, guarded by renameMu
	renameMu     sync.Mutex             // serialize repository path creation, deletion and renames
	lfsMu        sync.Mutex             // LFS uploads vs. LFS garbage collection
	mirrors      mirrorRunner           // mirror sync scheduling
	webhooks     webhookSender          // webhook deliveries
	email        *emailNotifier         // nil unless cfg.SMTP.Enabled
	hookScript   string                 // expected pre-receive script installed on startup
	hooksOK      bool                   // git can run the hooks in <data>/hooks
	prSyncMu     [64]sync.Mutex         // pushes update pull request heads in order per repo
	autoMerges   autoMergeWork          // pull requests that may be ready to merge automatically
	mergeMu      [64]sync.Mutex         // serializes MergePR per repo against concurrent merge races
	expireMu     sync.Mutex             // uploads vs. deleting old logs and artifacts
	searchOnce   sync.Once
	searchSem    chan struct{} // global concurrency cap for git grep
	readiness    readiness
	debug        debugHub  // interactive job debug rendezvous (zero goroutines when idle)
	langs        langCache // bounded (repoID, commitSHA) -> language stats cache
	prDiffs      prDiffCache
	keyringMu    sync.RWMutex
	keyring      *sigverify.Keyring
	keyringGen   uint64
	gitSlotOnce  sync.Once
	gitSlots     *gitSlots // concurrency cap for heavy git pack transport
	claiming     sync.Map  // jobID -> struct{}; avoids duplicate Assign tx contention across runners

	// Optional session revocation callbacks (wired by sshd.Server) so account
	// suspension, user deletion, or SSH key deletion/downgrade terminates live
	// SSH sessions immediately.
	OnRevokeUser func(userID int64)
	OnRevokeKey  func(keyID int64)

	// Optional overrides for tests (0 uses configured defaults).
	DebugMaxDuration       time.Duration
	DebugRendezvousTimeout time.Duration
	DisableRateLimit       bool
}

func New(cfg *config.Config, log zerolog.Logger) (*Forge, error) {
	if p := cfg.Path(restoring); fileExists(p) {
		return nil, fmt.Errorf("a restore into %s didn't finish: empty the directory and restore again, or delete %s to use what is there", cfg.DataDir, p)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	for _, d := range []string{"repos", "logs", "artifacts", "lfs"} {
		if err := os.MkdirAll(cfg.Path(d), 0o755); err != nil {
			return nil, err
		}
	}
	if fi, err := os.Stat(cfg.DataDir); err == nil && fi.Mode().Perm()&0o077 != 0 {
		log.Warn().Str("path", cfg.DataDir).Str("mode", fi.Mode().Perm().String()).
			Msg("data directory is accessible to other local users (private repositories, database); run chmod 700 on it")
	}
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			st.Close()
		}
	}()
	for name, v := range cfg.ByInstallation() {
		if *v == config.ByInstallation {
			if *v, err = st.InstallDefault(context.Background(), name); err != nil {
				return nil, fmt.Errorf("default of %s: %w", name, err)
			}
		}
	}
	logs, err := ci.NewLogStore(cfg.Path("logs"))
	if err != nil {
		return nil, err
	}
	logs.MaxBytes = int64(cfg.CI.MaxLogMB) << 20
	secret, err := loadSecret(cfg.Path("secret.key"), log)
	if err != nil {
		return nil, err
	}
	box, err := loadSecretBox(cfg, secret, log)
	if err != nil {
		return nil, err
	}
	ticketBox, err := secretbox.New(append([]byte("frg-tickets-v1:"), secret...))
	if err != nil {
		return nil, err
	}
	objs, err := newObjectStore(cfg)
	if err != nil {
		return nil, fmt.Errorf("object storage: %w", err)
	}
	f := &Forge{Cfg: cfg, Store: st, Objects: objs, Logs: logs, Broker: ci.NewBroker(), Log: log, auditLog: logging.AuditLogger(log), secret: secret, box: box, ticketBox: ticketBox}
	f.autoMerges.ids, f.autoMerges.wake = map[int64]bool{}, make(chan struct{}, 1)
	f.CI = &ci.Orchestrator{Store: st, Logs: logs, Broker: f.Broker, RepoPath: f.RepoPath, Template: f.template, PrepareDeployment: f.prepareDeployment, Variables: f.RunVariables, ExecuteTrigger: f.executeTrigger, ArtifactDir: f.ArtifactDir, Log: log,
		StaleAfter: time.Duration(cfg.CI.StaleSeconds) * time.Second, Finished: f.runFinished, JobEnded: f.CloseJobDebugSessions}
	if err := f.reserveJobIDs(context.Background()); err != nil {
		return nil, fmt.Errorf("reserving job ids: %w", err)
	}
	if err := f.bootstrap(context.Background()); err != nil {
		return nil, err
	}
	if err := f.migrateSecrets(context.Background()); err != nil {
		return nil, fmt.Errorf("migrating secrets: %w", err)
	}
	if err := f.installHooks(); err != nil {
		log.Error().Err(err).Str("dir", cfg.Path("hooks")).Msg("git hooks don't work: all pushes are disabled. Is the data directory mounted noexec?")
	} else {
		f.hooksOK = true
	}
	if cfg.SMTP.Enabled {
		f.email = newEmailNotifier(cfg, log)
		st.OnNotify = f.enqueueNotificationEmails
	}
	ready = true
	return f, nil
}

func newObjectStore(cfg *config.Config) (storage.ObjectStore, error) {
	if strings.EqualFold(cfg.Storage.Backend, "s3") {
		s3 := cfg.Storage.S3
		return storage.NewS3(storage.S3Config{
			Endpoint:           s3.Endpoint,
			Region:             s3.Region,
			Bucket:             s3.Bucket,
			Prefix:             s3.Prefix,
			AccessKey:          s3.AccessKey,
			SecretKey:          s3.SecretKey,
			PathStyle:          cfg.StorageS3PathStyle(),
			InsecureSkipVerify: s3.InsecureSkipVerify,
			PartSizeBytes:      int64(s3.PartSizeMB) << 20,
		})
	}
	return storage.NewLocal(cfg.DataDir)
}

func (f *Forge) Close() error {
	if f.email != nil {
		f.email.Close()
	}
	f.debug.Close()
	return f.Store.Close()
}

// loadSecret reads the server's key, creating it atomically on the first start
// only: a new key in place of an unreadable one would make all CI secrets,
// mirror credentials and signing keys encrypted with it unusable.
func loadSecret(path string, log zerolog.Logger) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		if len(b) < 32 {
			return nil, fmt.Errorf("%s is damaged: it has %d bytes instead of at least 32. Restore it from a backup; deleting it creates a new key, but values encrypted with the old one are lost", path, len(b))
		}
		if fi, serr := os.Stat(path); serr == nil && fi.Mode().Perm()&0o077 != 0 {
			log.Warn().Str("path", path).Str("mode", fi.Mode().Perm().String()).Msg("secret.key is accessible to other local users; run chmod 600 on it")
		}
		return b, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	b = make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("generating secret key: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".secret.key-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return nil, err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return nil, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return nil, err
	}
	return b, nil
}

// bootstrap creates the initial admin from configured keys on an empty install.
func (f *Forge) bootstrap(ctx context.Context) error {
	if len(f.Cfg.InitialAdminKeys) == 0 {
		return nil
	}
	if n, err := f.Store.CountUsers(ctx); err != nil || n > 0 {
		return err
	}
	name := f.Cfg.InitialAdminName
	if name == "" {
		name = "admin"
	}
	var keys []store.SSHKey
	for _, line := range f.Cfg.InitialAdminKeys {
		pk, comment, err := ParseKey(line)
		if err != nil {
			return fmt.Errorf("initial admin key: %w", err)
		}
		keys = append(keys, store.SSHKey{Title: comment, Fingerprint: Fingerprint(pk), PublicKey: strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pk)))})
	}
	u, err := f.Store.RegisterUser(ctx, name, keys, false, true)
	if err != nil {
		return fmt.Errorf("initial admin: %w", err)
	}
	f.Log.Info().Str("name", u.Name).Msg("created initial admin user")
	return nil
}

func (f *Forge) RepoPath(r *store.Repo) string {
	return f.Cfg.Path("repos", strings.ToLower(r.Owner), strings.ToLower(r.Name)+".git")
}

func (f *Forge) Git(r *store.Repo) *gitx.Repo { return gitx.Open(f.RepoPath(r)) }

// RenameUser changes the name of a user (by themselves or a site admin) or an
// organization (by its owners or a site admin). Repositories move with it;
// old clone URLs, remotes and image references stop working.
func (f *Forge) RenameUser(ctx context.Context, actor, u *store.User, name string) error {
	if !f.CanManageOwnerSecrets(ctx, actor, u) {
		return ErrForbidden
	}
	name = strings.TrimSpace(name)
	if name == u.Name {
		return nil
	}
	if err := store.ValidUserName(name); err != nil {
		return err
	}
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	if err := f.checkForks(ctx, u.ID); err != nil {
		return err
	}
	oldDir := f.Cfg.Path("repos", strings.ToLower(u.Name))
	newDir := f.Cfg.Path("repos", strings.ToLower(name))
	moveDir := oldDir != newDir // a change of case only keeps the directory
	if moveDir {
		// An empty directory can be left behind by a deleted user of that name.
		os.Remove(newDir)
		if _, err := os.Stat(newDir); err == nil {
			return fmt.Errorf("cannot rename: %s already exists on disk", newDir)
		}
	}
	if err := f.Store.RenameUser(ctx, u.ID, name); err != nil {
		return err
	}
	if moveDir {
		if err := os.Rename(oldDir, newDir); err != nil && !os.IsNotExist(err) {
			if rerr := f.Store.RenameUser(ctx, u.ID, u.Name); rerr != nil {
				f.Log.Error().Err(rerr).Str("user", u.Name).Str("new", name).Msg("rename: could not restore name after failed move")
			}
			return fmt.Errorf("moving repositories: %w", err)
		}
	}
	f.audited(ctx, actor, "user.rename", name, "old=%s", u.Name)
	u.Name = name
	return nil
}

// ------------------------------------------------------------------ users & keys

func ParseKey(line string) (gossh.PublicKey, string, error) {
	pk, comment, _, _, err := gossh.ParseAuthorizedKey([]byte(strings.TrimSpace(line)))
	if err != nil {
		return nil, "", fmt.Errorf("invalid public key: %w", err)
	}
	return pk, comment, nil
}

func Fingerprint(pk gossh.PublicKey) string { return gossh.FingerprintSHA256(pk) }

// AddKey adds an SSH key with full access to u's own account.
func (f *Forge) AddKey(ctx context.Context, u *store.User, line string) error {
	return f.AddKeyWithAccess(ctx, u, u, line, store.KeyAccessFull)
}

// AddKeyWithAccess adds an SSH key to u's account, as u or a site admin.
func (f *Forge) AddKeyWithAccess(ctx context.Context, actor, u *store.User, line, access string) error {
	if err := canAddKeys(actor, u); err != nil {
		return err
	}
	access, err := store.NormalizeKeyAccess(access)
	if err != nil {
		return err
	}
	pk, comment, err := ParseKey(line)
	if err != nil {
		return err
	}
	if err := f.Store.AddSSHKeyWithAccess(ctx, u.ID, comment, Fingerprint(pk), strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pk))), access); err != nil {
		return err
	}
	f.audited(ctx, actor, "ssh_key.add", u.Name, "fingerprint=%s access=%s", Fingerprint(pk), access)
	return nil
}

func (f *Forge) UserForKey(ctx context.Context, pk gossh.PublicKey) (*store.User, error) {
	return f.Store.UserByFingerprint(ctx, Fingerprint(pk))
}

func (f *Forge) AuthKey(ctx context.Context, pk gossh.PublicKey) (*store.User, *store.SSHKey, error) {
	return f.Store.UserAndKeyByFingerprint(ctx, Fingerprint(pk))
}

// CanRegister controls the signup prompt. RegisterUser checks again in its transaction.
func (f *Forge) CanRegister(users int) bool {
	if users == 0 {
		return f.Cfg.AllowFirstAdmin
	}
	return f.Cfg.AllowRegistration
}

// Register creates an account bound to pk (self-service signup).
func (f *Forge) Register(ctx context.Context, name string, pk gossh.PublicKey) (*store.User, error) {
	if pk == nil {
		return nil, fmt.Errorf("SSH public key is required")
	}
	line := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pk)))
	parsed, comment, err := ParseKey(line)
	if err != nil {
		return nil, err
	}
	key := store.SSHKey{Title: comment, Fingerprint: Fingerprint(parsed), PublicKey: line}
	u, err := f.Store.RegisterUser(ctx, name, []store.SSHKey{key}, f.Cfg.AllowRegistration, f.Cfg.AllowFirstAdmin)
	if err == nil {
		f.AuditEvent(ctx, u, "user.register", u.Name, "ok", "", "ssh self-registration")
	}
	return u, err
}

func requireAdmin(u *store.User) error {
	if u == nil || !u.SiteAdmin() || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return ErrForbidden
	}
	return nil
}

func (f *Forge) AdminCreateUser(ctx context.Context, actor *store.User, name, key string, admin bool) (*store.User, error) {
	return f.AdminCreateUserWithAccess(ctx, actor, name, key, store.KeyAccessFull, admin)
}

func (f *Forge) AdminCreateUserWithAccess(ctx context.Context, actor *store.User, name, key, keyAccess string, admin bool) (*store.User, error) {
	if err := requireAdmin(actor); err != nil {
		return nil, err
	}
	if key != "" {
		if _, err := store.NormalizeKeyAccess(keyAccess); err != nil {
			return nil, err
		}
	}
	u, err := f.Store.CreateUser(ctx, name, admin, false)
	if err != nil {
		return nil, err
	}
	if key != "" {
		if err := f.AddKeyWithAccess(ctx, actor, u, key, keyAccess); err != nil {
			f.Store.DeleteUser(ctx, u.ID)
			return nil, err
		}
	}
	f.audited(ctx, actor, "user.create", u.Name, "admin=%v", admin)
	return u, nil
}

// DeleteUser removes target and all of their repositories (site admin only).
// The database deletion (which cascades to repos and nullifies issue/comment/
// release/PR references) runs before removing git directories from disk so a
// DB error never destroys repositories while leaving the user behind.
func (f *Forge) DeleteUser(ctx context.Context, actor, target *store.User) error {
	if err := requireAdmin(actor); err != nil {
		return err
	}
	if target.ID == actor.ID {
		return fmt.Errorf("you cannot delete yourself")
	}
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	if err := f.checkForks(ctx, target.ID); err != nil {
		return err
	}
	repos, err := f.Store.VisibleRepos(ctx, actor)
	if err != nil {
		return err
	}
	var paths []string
	var jobs []int64
	var repoIDs []int64
	var files []*store.Attachment
	for _, r := range repos {
		if r.OwnerID == target.ID {
			as, err := f.Store.RepoAttachments(ctx, r.ID)
			if err != nil {
				return err
			}
			files = append(files, as...)
			repoIDs = append(repoIDs, r.ID)
			paths = append(paths, f.RepoPath(r), f.WikiPath(r))
			ids, err := f.Store.RepoJobIDs(ctx, r.ID)
			if err != nil {
				return err
			}
			jobs = append(jobs, ids...)
		}
	}
	if err := f.Store.DeleteUser(ctx, target.ID); err != nil {
		return err
	}
	f.CloseUserDebugSessions(target.ID)
	f.revokeUserSessions(target.ID)
	f.removeSchedules(repoIDs...)
	f.AuditEvent(ctx, actor, "user.delete", target.Name, "ok", "", fmt.Sprintf("org=%v", target.IsOrg))
	for _, id := range jobs {
		f.CI.RemoveJobFiles(id)
	}
	f.gcLFS(ctx)
	f.deleteAttachmentFiles(ctx, files)
	var cleanup error
	for _, p := range paths {
		cleanup = errors.Join(cleanup, os.RemoveAll(p))
	}
	return cleanup
}

func (f *Forge) CreateOrg(ctx context.Context, actor *store.User, name string) (*store.User, error) {
	if !actor.CanWriteScope(store.ScopeAdmin) || (actor.Grant != nil && len(actor.Grant.Repos) > 0) {
		return nil, ErrForbidden // tokens limited to some repositories can't create owners
	}
	org, err := f.Store.CreateUser(ctx, name, false, true)
	if err != nil {
		return nil, err
	}
	if err := f.Store.SetOrgMember(ctx, org.ID, actor.ID, "owner"); err != nil {
		return org, err
	}
	f.audited(ctx, actor, "org.create", org.Name, "")
	return org, nil
}

// CanManageOrg: site admins and org owners.
func (f *Forge) CanManageOrg(ctx context.Context, actor, org *store.User) bool {
	if !actor.CanWriteScope(store.ScopeAdmin) || org == nil || !org.IsOrg || !actor.Grant.CoversOwner(org.Name) {
		return false
	}
	if actor.SiteAdmin() {
		return true
	}
	role, _ := f.Store.OrgRole(ctx, org.ID, actor.ID)
	return role == "owner"
}

// CanViewOrg: site admins and org members (including owners).
func (f *Forge) CanViewOrg(ctx context.Context, actor, org *store.User) bool {
	if actor == nil || actor.Suspended || actor.IsOrg || org == nil || !org.IsOrg || !actor.Grant.CoversOwner(org.Name) {
		return false
	}
	if actor.SiteAdmin() {
		return true
	}
	role, _ := f.Store.OrgRole(ctx, org.ID, actor.ID)
	return role != ""
}

// ------------------------------------------------------------------ repos

// AccessLevel resolves actor's effective permission on r, enforcing
// AnonymousRead whenever access falls back to anonymous (nil actor, or a
// token whose repository list does not cover r).
func (f *Forge) AccessLevel(ctx context.Context, actor *store.User, r *store.Repo) store.Access {
	if actor != nil && (actor.Suspended || actor.IsOrg) {
		return store.AccessNone
	}
	if actor == nil || !actor.Grant.Covers(r.Owner, r.Name) {
		if !f.Cfg.AnonymousRead {
			return store.AccessNone
		}
		return f.Store.AccessLevel(ctx, nil, r)
	}
	return f.Store.AccessLevel(ctx, actor, r)
}

// VisibleRepos lists repositories actor can read, respecting AnonymousRead
// for anonymous callers and for repositories outside a token's repository list.
func (f *Forge) VisibleRepos(ctx context.Context, actor *store.User) ([]*store.Repo, error) {
	if actor == nil && !f.Cfg.AnonymousRead {
		return nil, nil
	}
	rs, err := f.Store.VisibleRepos(ctx, actor)
	if err != nil {
		return nil, err
	}
	if actor == nil || actor.Grant == nil || f.Cfg.AnonymousRead {
		return rs, nil
	}
	var out []*store.Repo
	for _, r := range rs {
		if actor.Grant.Covers(r.Owner, r.Name) {
			out = append(out, r)
		}
	}
	return out, nil
}

// Feed returns recent events from repositories visible to viewer.
func (f *Forge) Feed(ctx context.Context, viewer *store.User, limit int) ([]store.Event, error) {
	repos, err := f.VisibleRepos(ctx, viewer)
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	return f.Store.FeedIn(ctx, repos, limit)
}

// FeedIn returns recent events within repos already authorized via VisibleRepos.
func (f *Forge) FeedIn(ctx context.Context, repos []*store.Repo, limit int) ([]store.Event, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	return f.Store.FeedIn(ctx, repos, limit)
}

func (f *Forge) notificationRepos(ctx context.Context, actor *store.User) ([]*store.Repo, error) {
	if actor == nil {
		return nil, nil
	}
	rs, err := f.VisibleRepos(ctx, actor)
	if err != nil || len(rs) == 0 {
		return nil, err
	}
	if actor.Grant == nil || len(actor.Grant.Repos) == 0 {
		return rs, nil
	}
	var out []*store.Repo
	for _, r := range rs {
		if actor.Grant.Covers(r.Owner, r.Name) {
			out = append(out, r)
		}
	}
	return out, nil
}

// Notifications returns actor's inbox restricted to repositories they currently
// have read access to (and within any token repository scope).
func (f *Forge) Notifications(ctx context.Context, actor *store.User, limit int) ([]store.Event, error) {
	repos, err := f.notificationRepos(ctx, actor)
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	return f.Store.NotificationsIn(ctx, actor.ID, repos, limit)
}

// UnreadCount returns actor's unread notification count for currently readable
// repositories.
func (f *Forge) UnreadCount(ctx context.Context, actor *store.User) int {
	if actor == nil {
		return 0
	}
	if actor.Grant == nil || len(actor.Grant.Repos) == 0 {
		return f.Store.UnreadCount(ctx, actor.ID)
	}
	repos, err := f.notificationRepos(ctx, actor)
	if err != nil || len(repos) == 0 {
		return 0
	}
	return f.Store.UnreadCountIn(ctx, actor.ID, repos)
}

// Contributions returns actorID's contributions in repositories visible to viewer.
func (f *Forge) Contributions(ctx context.Context, viewer *store.User, actorID int64, since time.Time) ([]store.Contribution, error) {
	repos, err := f.VisibleRepos(ctx, viewer)
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	return f.Store.ContributionsIn(ctx, repos, actorID, since)
}

// ContributionsIn returns actorID's contributions within repos already
// authorized via VisibleRepos.
func (f *Forge) ContributionsIn(ctx context.Context, repos []*store.Repo, actorID int64, since time.Time) ([]store.Contribution, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	return f.Store.ContributionsIn(ctx, repos, actorID, since)
}

// GitClient names who a git transport runs for: a user, the repository of a CI
// job, or an address.
func GitClient(u *store.User, jobRepo int64, ip string) string {
	switch {
	case u != nil:
		return fmt.Sprintf("user:%d", u.ID)
	case jobRepo != 0:
		return fmt.Sprintf("jobs:%d", jobRepo)
	}
	return "ip:" + rateLimitIPKey(ip)
}

// gitSlots limits the git transports running at a time: all of them, so
// concurrent pack-objects processes cannot exhaust memory on small hosts, and
// those of one client to half of that, so stalled clones by one don't keep
// everybody else out.
type gitSlots struct {
	mu      sync.Mutex
	all     chan struct{}
	clients map[string]*gitClientSlots
}

type gitClientSlots struct {
	sem  chan struct{}
	refs int // running and waiting; the entry goes with the last one
}

func newGitSlots(n int) *gitSlots {
	return &gitSlots{all: make(chan struct{}, n), clients: map[string]*gitClientSlots{}}
}

func (g *gitSlots) acquire(ctx context.Context, client string) (func(), error) {
	g.mu.Lock()
	c := g.clients[client]
	if c == nil {
		c = &gitClientSlots{sem: make(chan struct{}, max(1, cap(g.all)/2))}
		g.clients[client] = c
	}
	c.refs++
	g.mu.Unlock()
	leave := func() {
		g.mu.Lock()
		if c.refs--; c.refs == 0 {
			delete(g.clients, client)
		}
		g.mu.Unlock()
	}
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
	select {
	case g.all <- struct{}{}:
	case <-ctx.Done():
		<-c.sem
		leave()
		return nil, ctx.Err()
	}
	return sync.OnceFunc(func() {
		<-g.all
		<-c.sem
		leave()
	}), nil
}

// AcquireGitSlot waits until client (see GitClient) may run a git transport:
// max(4, NumCPU*2) run at a time, at most half of them for one client. Call
// the returned release function when done.
func (f *Forge) AcquireGitSlot(ctx context.Context, client string) (func(), error) {
	f.gitSlotOnce.Do(func() { f.gitSlots = newGitSlots(max(4, runtime.NumCPU()*2)) })
	return f.gitSlots.acquire(ctx, client)
}

// heavySlot is AcquireGitSlot for other work that costs much and that anybody
// who can read may ask for: unpacking archives, building package indexes.
func (f *Forge) heavySlot(ctx context.Context, actor *store.User, jobRepo *store.Repo) (func(), error) {
	var job int64
	if jobRepo != nil {
		job = jobRepo.ID
	}
	ip := ""
	if remote, ok := ctx.Value(remoteKey{}).(func() string); ok {
		ip = remote()
	}
	return f.AcquireGitSlot(ctx, GitClient(actor, job, ip))
}

// ResolveRepo finds owner/name and checks that actor has at least `need`.
// Private repos the actor can't see report ErrNotFound to avoid leaking existence.
func (f *Forge) ResolveRepo(ctx context.Context, actor *store.User, full string, need store.Access) (*store.Repo, store.Access, error) {
	full = strings.Trim(strings.TrimSuffix(strings.Trim(full, "/"), ".git"), "/")
	owner, name, ok := strings.Cut(full, "/")
	if !ok || strings.Contains(name, "/") {
		return nil, 0, fmt.Errorf("repository must be owner/name")
	}
	r, err := f.Store.RepoByName(ctx, owner, name)
	if err != nil {
		return nil, 0, err
	}
	acc := f.AccessLevel(ctx, actor, r)
	if acc == store.AccessNone {
		return nil, 0, ErrNotFound
	}
	if acc < need {
		return r, acc, ErrForbidden
	}
	return r, acc, nil
}

func (f *Forge) CreateRepo(ctx context.Context, actor *store.User, ownerName, name, desc string, private bool) (*store.Repo, error) {
	return f.CreateRepoWith(ctx, actor, ownerName, name, desc, RepoOptions{Private: private})
}

// RepoOptions are the settings chosen when creating a repository.
type RepoOptions struct {
	Private bool
	LFS     bool // accept Git LFS uploads
}

// Never let a new repository inherit a previous repository or wiki left
// behind by failed cleanup. Check before making the database row visible.
func (f *Forge) unusedRepoPaths(owner, name string) error {
	if err := store.ValidName(name); err != nil {
		return err
	}
	dst := &store.Repo{Owner: owner, Name: name}
	for _, path := range []string{f.RepoPath(dst), f.WikiPath(dst)} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("repository %q already exists on disk", name)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (f *Forge) CreateRepoWith(ctx context.Context, actor *store.User, ownerName, name, desc string, opt RepoOptions) (*store.Repo, error) {
	private := opt.Private
	if actor == nil {
		return nil, ErrForbidden
	}
	if err := checkSize("the description", desc, maxTitleBytes); err != nil {
		return nil, err
	}
	if ownerName == "" {
		ownerName = actor.Name
	}
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	owner, err := f.Store.UserByName(ctx, ownerName)
	if err != nil {
		return nil, fmt.Errorf("owner %q: %w", ownerName, err)
	}
	if !f.Store.CanCreateIn(ctx, actor, owner) {
		return nil, ErrForbidden
	}
	if err := f.unusedRepoPaths(owner.Name, name); err != nil {
		return nil, err
	}
	r, err := f.Store.CreateRepo(ctx, owner.ID, name, desc, private, 0, "main")
	if err != nil {
		return nil, err
	}
	if err := f.protectNew(ctx, r); err != nil {
		f.Store.DeleteRepo(ctx, r.ID)
		return nil, err
	}
	if _, err := gitx.Init(ctx, f.RepoPath(r), r.DefaultBranch); err != nil {
		f.Store.DeleteRepo(ctx, r.ID)
		return nil, err
	}
	// Empty repository has no schedules; indexed when the default branch changes.
	if err := f.Store.SetRepoSchedules(ctx, store.RepoSchedules{RepoID: r.ID}); err != nil {
		f.Log.Error().Err(err).Str("repo", r.FullName()).Msg("pipeline schedules")
	}
	if opt.LFS {
		r.LFS = true
		if err := f.Store.SetRepoLFS(ctx, r.ID, true); err != nil {
			return nil, err
		}
	}
	f.Store.Watch(ctx, actor.ID, r.ID, true)
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "repo", fmt.Sprintf("%s created %s", actor.Name, r.FullName()))
	f.audited(ctx, actor, "repo.create", r.FullName(), "private=%v", r.Private)
	return r, nil
}

var errForkInProgress = errors.New("a repository is being forked, try again when the clone finishes")

// checkForks prevents moving or removing an owner's directory while one of
// their repositories is being cloned for a fork. Caller holds renameMu.
func (f *Forge) checkForks(ctx context.Context, ownerID int64) error {
	for id := range f.forking {
		r, err := f.Store.RepoByID(ctx, id)
		if err != nil {
			return err
		}
		if r.OwnerID == ownerID {
			return errForkInProgress
		}
	}
	return nil
}

// unmarkForking releases a fork clone hold on srcID. Caller holds renameMu.
func (f *Forge) unmarkForking(srcID int64) {
	if f.forking[srcID]--; f.forking[srcID] <= 0 {
		delete(f.forking, srcID)
	}
}

func (f *Forge) Fork(ctx context.Context, actor *store.User, src *store.Repo, ownerName string) (*store.Repo, error) {
	if !actor.CanWriteScope(store.ScopeAdmin) || !actor.Grant.Allows(store.ScopeCode, store.AccessRead) {
		return nil, ErrForbidden
	}
	if ownerName == "" {
		ownerName = actor.Name
	}

	// Authorize before cloning and again before publishing. Hold only a per-source
	// counter while cloning outside renameMu so unrelated repos aren't blocked.
	check := func() (*store.Repo, *store.User, error) {
		current, err := f.Store.RepoByID(ctx, src.ID)
		if err != nil {
			return nil, nil, err
		}
		if f.AccessLevel(ctx, actor, current) < store.AccessRead {
			return nil, nil, ErrForbidden
		}
		owner, err := f.Store.UserByName(ctx, ownerName)
		if err != nil {
			return nil, nil, err
		}
		if !f.Store.CanCreateIn(ctx, actor, owner) {
			return nil, nil, ErrForbidden
		}
		if err := f.unusedRepoPaths(owner.Name, current.Name); err != nil {
			return nil, nil, err
		}
		return current, owner, nil
	}

	f.renameMu.Lock()
	current, owner, err := check()
	if err != nil {
		f.renameMu.Unlock()
		return nil, err
	}
	if f.forking == nil {
		f.forking = map[int64]int{}
	}
	srcID := current.ID
	srcPath := f.RepoPath(current)
	f.forking[srcID]++
	f.renameMu.Unlock()

	released := false
	defer func() {
		if !released {
			f.renameMu.Lock()
			f.unmarkForking(srcID)
			f.renameMu.Unlock()
		}
	}()

	dir, cloneErr := f.cloneForFork(ctx, srcPath)
	if dir != "" {
		defer os.RemoveAll(dir) // empty once the fork is moved into place
	}

	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	f.unmarkForking(srcID)
	released = true
	if cloneErr != nil {
		return nil, cloneErr
	}
	current, currentOwner, err := check()
	if err != nil {
		return nil, err
	}
	if currentOwner.ID != owner.ID {
		return nil, ErrForbidden
	}
	dst := f.RepoPath(&store.Repo{Owner: currentOwner.Name, Name: current.Name})
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return nil, err
	}
	r, err := f.Store.CreateRepo(ctx, currentOwner.ID, current.Name, current.Description, current.Private, current.ID, current.DefaultBranch)
	if err != nil {
		return nil, err
	}
	if err := f.protectNew(ctx, r); err != nil {
		f.Store.DeleteRepo(context.WithoutCancel(ctx), r.ID)
		return nil, err
	}
	if err := os.Rename(filepath.Join(dir, "repo.git"), dst); err != nil {
		f.Store.DeleteRepo(context.WithoutCancel(ctx), r.ID)
		return nil, err
	}
	// Forks do not run schedules (they would duplicate their parent's).
	if err := f.Store.SetRepoSchedules(ctx, store.RepoSchedules{RepoID: r.ID}); err != nil {
		f.Log.Error().Err(err).Str("repo", r.FullName()).Msg("pipeline schedules")
	}
	// The fork serves the parent's LFS objects (its history points at them).
	if _, err := f.Store.CopyLFSLinks(ctx, current.ID, r.ID, nil); err != nil {
		f.Log.Warn().Err(err).Str("repo", r.FullName()).Msg("fork: copying LFS objects")
	}
	if current.LFS {
		r.LFS = true
		f.Store.SetRepoLFS(ctx, r.ID, true)
	}
	f.Store.Watch(ctx, actor.ID, r.ID, true)
	f.Store.RecordEvent(ctx, current.ID, actor.ID, "fork", fmt.Sprintf("%s forked %s to %s", actor.Name, current.FullName(), r.FullName()))
	f.audited(ctx, actor, "repo.create", r.FullName(), "private=%v fork_of=%s", r.Private, current.FullName())
	return r, nil
}

// forkDir stages fork clones on the same filesystem as repositories so moving
// a completed clone into place is an atomic rename.
func (f *Forge) forkDir() string { return f.Cfg.Path("repos", ".forks") }

// cloneForFork clones srcPath into a fresh staging directory under forkDir.
func (f *Forge) cloneForFork(ctx context.Context, srcPath string) (dir string, err error) {
	if err := os.MkdirAll(f.forkDir(), 0o700); err != nil {
		return "", err
	}
	if dir, err = os.MkdirTemp(f.forkDir(), "fork-"); err != nil {
		return "", err
	}
	if _, err := gitx.Clone(ctx, srcPath, filepath.Join(dir, "repo.git")); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// forkCloneAge is how old a staging directory in forkDir must be before
// ExpireLoop treats it as abandoned by a stopped server.
const forkCloneAge = 24 * time.Hour

// removeForkClones deletes staging directories left behind by interrupted forks.
func (f *Forge) removeForkClones() error {
	es, err := os.ReadDir(f.forkDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var errs []error
	for _, e := range es {
		if fi, err := e.Info(); err != nil || time.Since(fi.ModTime()) < forkCloneAge {
			continue // may still be cloning
		}
		errs = append(errs, os.RemoveAll(filepath.Join(f.forkDir(), e.Name())))
	}
	return errors.Join(append(errs, err)...)
}

func (f *Forge) DeleteRepo(ctx context.Context, actor *store.User, r *store.Repo) error {
	if !actor.CanWriteScope(store.ScopeAdmin) || f.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	if f.forking[r.ID] != 0 {
		return errForkInProgress
	}
	current, err := f.Store.RepoByID(ctx, r.ID)
	if err != nil {
		return err
	}
	if current.FullName() != r.FullName() || current.OwnerID != r.OwnerID {
		return store.ErrNotFound
	}
	path, wiki := f.RepoPath(current), f.WikiPath(current)
	jobs, err := f.Store.RepoJobIDs(ctx, r.ID)
	if err != nil {
		return err
	}
	files, err := f.Store.RepoAttachments(ctx, r.ID)
	if err != nil {
		return err
	}
	if err := f.Store.DeleteRepo(ctx, r.ID); err != nil {
		return err
	}
	f.audited(ctx, actor, "repo.delete", current.FullName(), "id=%d", r.ID)
	f.removeSchedules(r.ID)
	for _, id := range jobs {
		f.CI.RemoveJobFiles(id)
	}
	f.gcLFS(ctx)
	f.deleteAttachmentFiles(ctx, files)
	return errors.Join(os.RemoveAll(wiki), os.RemoveAll(path))
}

func (f *Forge) RenameRepo(ctx context.Context, actor *store.User, r *store.Repo, name string) error {
	if !actor.CanWriteScope(store.ScopeAdmin) || f.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	name = strings.TrimSpace(name)
	if name == r.Name {
		return nil
	}
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	if f.forking[r.ID] != 0 {
		return errForkInProgress
	}
	oldName := r.Name
	old, oldWiki := f.RepoPath(r), f.WikiPath(r)
	dst := *r
	dst.Name = name
	newPath, newWiki := f.RepoPath(&dst), f.WikiPath(&dst)
	moveDir := old != newPath // case-only rename keeps the same lowercase directory
	if moveDir {
		if err := f.unusedRepoPaths(dst.Owner, name); err != nil {
			return err
		}
	}
	if err := f.Store.RenameRepo(ctx, r.ID, name); err != nil {
		return err
	}
	if moveDir {
		if err := os.Rename(old, newPath); err != nil {
			f.Store.RenameRepo(ctx, r.ID, oldName)
			return err
		}
		if _, err := os.Stat(oldWiki); err == nil {
			if err := os.Rename(oldWiki, newWiki); err != nil {
				os.Rename(newPath, old)
				f.Store.RenameRepo(ctx, r.ID, oldName)
				return err
			}
		}
	}
	r.Name = name
	f.audited(ctx, actor, "repo.rename", r.FullName(), "old=%s/%s", r.Owner, oldName)
	return nil
}

func (f *Forge) UpdateRepo(ctx context.Context, actor *store.User, r *store.Repo) error {
	if !actor.CanWriteScope(store.ScopeAdmin) || f.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	old, err := f.Store.RepoByID(ctx, r.ID)
	if err != nil {
		return err
	}
	if err := f.checkKeepDays(r, old); err != nil {
		return err
	}
	if r.Description != old.Description {
		if err := checkSize("the description", r.Description, maxTitleBytes); err != nil {
			return err
		}
	}
	if err := f.Git(r).SetHead(ctx, r.DefaultBranch); err != nil {
		return err
	}
	if err := f.Store.UpdateRepo(ctx, r); err != nil {
		return err
	}
	if old.Private != r.Private {
		f.audited(ctx, actor, "repo.visibility", r.FullName(), "private=%v", r.Private)
	}
	if old.DefaultBranch != r.DefaultBranch {
		f.audited(ctx, actor, "repo.default_branch", r.FullName(), "old=%s new=%s", old.DefaultBranch, r.DefaultBranch)
	}
	return f.indexSchedules(ctx, r) // default branch may have changed
}

// ------------------------------------------------------------------ push handling

type RefUpdate struct {
	Ref, Old, New string
}

func DiffRefs(before, after map[string]string) []RefUpdate {
	var ups []RefUpdate
	for ref, n := range after {
		if o := before[ref]; o != n {
			if o == "" {
				o = gitx.ZeroSHA
			}
			ups = append(ups, RefUpdate{ref, o, n})
		}
	}
	for ref, o := range before {
		if _, ok := after[ref]; !ok {
			ups = append(ups, RefUpdate{ref, o, gitx.ZeroSHA})
		}
	}
	sortUpdates(ups)
	return ups
}

func sortUpdates(ups []RefUpdate) {
	sort.Slice(ups, func(i, j int) bool { return ups[i].Ref < ups[j].Ref })
}

// ------------------------------------------------------------------ issues & PRs

func (f *Forge) CreateIssue(ctx context.Context, actor *store.User, r *store.Repo, title, body string) (*store.Issue, error) {
	return f.OpenIssue(ctx, actor, r, NewIssue{Title: title, Body: body})
}

// OpenIssue creates an issue. It returns it together with an error if it is
// there, but nobody could be assigned.
func (f *Forge) OpenIssue(ctx context.Context, actor *store.User, r *store.Repo, n NewIssue) (*store.Issue, error) {
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) || f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	var t IssueTemplate
	if n.Template != "" {
		p, err := f.IssueTemplate(ctx, actor, r, n.Template)
		if err != nil {
			return nil, err
		}
		if t = *p; n.Body == "" && n.TemplateBody {
			n.Body = t.Body
		}
	}
	if err := checkIssueText(n.Title, n.Body); err != nil {
		return nil, err
	}
	if len(n.Assignees) > 0 && !f.MayAssign(ctx, actor, r) {
		return nil, fmt.Errorf("%w: assigning somebody takes write access", ErrForbidden)
	}
	assignees, err := f.assignable(ctx, actor, r, nil, n.Assignees)
	if err != nil {
		return nil, err
	}
	if n.Template != "" && len(n.Assignees) == 0 && (n.Assignees == nil || !f.MayAssign(ctx, actor, r)) {
		assignees = f.templateAssignees(ctx, actor, r, &t)
	}
	i, err := f.Store.CreateIssue(ctx, r.ID, actor.ID, n.Title, n.Body, t.Labels...)
	if err != nil {
		return nil, err
	}
	f.issueEvent(ctx, actor, i, "issue", fmt.Sprintf("%s opened issue #%d: %s", actor.Name, i.Number, i.Title), i.Body)
	f.issueWebhook(ctx, r, i, "opened", actor.Name)
	f.Broker.Publish(fmt.Sprintf("issues:%d", r.ID))
	if len(assignees) > 0 {
		if _, err := f.assign(ctx, actor, r, i, assignees, nil); err != nil {
			return i, fmt.Errorf("issue #%d is open, but nobody is assigned: %w", i.Number, err)
		}
	}
	return i, nil
}

// OpenPR creates a pull request from headRepo:headBranch into base:baseBranch.
func (f *Forge) OpenPR(ctx context.Context, actor *store.User, base *store.Repo, baseBranch string, head *store.Repo, headBranch, title, body string) (*store.Issue, error) {
	return f.CreatePR(ctx, actor, base, baseBranch, head, headBranch, title, body, false)
}

// CreatePR is OpenPR, where the pull request can be a draft.
func (f *Forge) CreatePR(ctx context.Context, actor *store.User, base *store.Repo, baseBranch string, head *store.Repo, headBranch, title, body string, draft bool) (*store.Issue, error) {
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(base.Owner, base.Name) || f.AccessLevel(ctx, actor, base) < store.AccessRead || f.AccessLevel(ctx, actor, head) < store.AccessRead {
		return nil, ErrForbidden
	}
	// Same-repository PRs run unheld with repository secrets, so they require
	// write access on base (preventing read-only users from triggering CI with
	// non-protected secrets against existing WIP branches).
	if head.ID == base.ID && f.AccessLevel(ctx, actor, base) < store.AccessWrite {
		return nil, ErrForbidden
	}
	if head.ID != base.ID && head.ForkOf != base.ID {
		return nil, fmt.Errorf("%s is not a fork of %s", head.FullName(), base.FullName())
	}
	if baseBranch == "" {
		baseBranch = base.DefaultBranch
	}
	if head.ID == base.ID && headBranch == baseBranch {
		return nil, fmt.Errorf("head and base branch are the same")
	}
	sha, err := f.Git(head).ResolveRef(ctx, "refs/heads/"+headBranch)
	if err != nil {
		return nil, fmt.Errorf("branch %q not found in %s", headBranch, head.FullName())
	}
	if _, err := f.Git(base).ResolveRef(ctx, "refs/heads/"+baseBranch); err != nil {
		return nil, fmt.Errorf("base branch %q not found", baseBranch)
	}
	if title == "" {
		if c, err := f.Git(head).Commit(ctx, sha); err == nil {
			title = cutText(c.Subject, maxTitleBytes)
		}
	}
	if err := checkIssueText(title, body); err != nil {
		return nil, err
	}
	i, err := f.Store.CreatePullRequest(ctx, base.ID, actor.ID, title, body, store.PullRequest{
		HeadRepoID: head.ID, HeadBranch: headBranch, BaseBranch: baseBranch, Draft: draft})
	if err != nil {
		return nil, err
	}
	what := "PR"
	if draft {
		what = "draft PR"
	}
	f.issueEvent(ctx, actor, i, "pr", fmt.Sprintf("%s opened %s #%d: %s", actor.Name, what, i.Number, i.Title), i.Body)
	if err := f.syncPR(ctx, base, i, head, sha, store.RefChange{ActorID: actor.ID}); err != nil {
		f.Log.Error().Err(err).Str("repo", base.FullName()).Int64("pr", i.Number).Msg("new pull request")
	}
	f.Broker.Publish(fmt.Sprintf("issues:%d", base.ID))
	i, err = f.Store.IssueByNumber(ctx, base.ID, i.Number)
	if err == nil {
		f.issueWebhook(ctx, base, i, "opened", actor.Name)
	}
	return i, err
}

// Comment adds a comment or a review to an issue or pull request.
//
// c.CommitSHA is the head commit that is approved. Interfaces set it to the one
// they showed; if the pull request has another one by now, approving fails with
// ErrHeadMoved. Empty means whatever is there now. For a comment on a line, it is
// the version of the pull request that has this line.
func (f *Forge) Comment(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, c *store.Comment) error {
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) {
		return ErrForbidden
	}
	acc := f.AccessLevel(ctx, actor, r)
	if acc < store.AccessRead {
		return ErrForbidden
	}
	if i == nil || i.RepoID != r.ID {
		return store.ErrNotFound
	}
	if err := checkSize("the comment", c.Body, maxTextBytes); err != nil {
		return err
	}
	if err := checkSize("the path", c.Path, maxTextBytes); err != nil {
		return err
	}
	if err := f.checkThread(ctx, acc, i); err != nil {
		return err
	}
	if c.ReplyTo != 0 {
		if c.Review == "approve" || c.Review == "changes" {
			return errors.New("a reply can't approve or request changes")
		}
		root, err := f.thread(ctx, i, c.ReplyTo)
		if err != nil {
			return err
		}
		c.ReplyTo, c.Review, c.Path, c.Line = root.ID, "", "", 0
	}
	if c.Review == "approve" || c.Review == "changes" {
		if !i.IsPR {
			return fmt.Errorf("reviews apply to pull requests only")
		}
		if actor.ID == i.AuthorID {
			return fmt.Errorf("you cannot review your own pull request")
		}
		if f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
			return ErrForbidden
		}
		if i.PR != nil {
			sha := i.PR.HeadSHA
			if sha == "" || c.CommitSHA != "" {
				var err error
				if sha, err = f.Git(r).ResolveRef(ctx, fmt.Sprintf("refs/pull/%d/head", i.Number)); err != nil {
					return err
				}
			}
			// A push from here on is no problem: the approval is for this commit.
			if c.Review == "approve" && c.CommitSHA != "" && c.CommitSHA != sha {
				return ErrHeadMoved
			}
			c.CommitSHA = sha
		}
	} else if c.Path != "" && i.PR != nil {
		if c.CommitSHA == "" {
			c.CommitSHA = i.PR.HeadSHA
		} else if c.CommitSHA != i.PR.HeadSHA {
			revs, err := f.Store.PRRevisions(ctx, i.ID)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(revs, func(v store.PRRevision) bool { return v.HeadSHA == c.CommitSHA }) {
				return fmt.Errorf("%s isn't a version of this pull request", c.CommitSHA)
			}
		}
	} else {
		c.CommitSHA = ""
	}
	c.IssueID, c.AuthorID = i.ID, actor.ID
	if err := f.Store.AddComment(ctx, c); err != nil {
		return err
	}
	kind := "commented on"
	switch c.Review {
	case "approve":
		kind = "approved"
		f.audited(ctx, actor, "pr.approve", r.FullName(), "pr=%d head=%s", i.Number, c.CommitSHA)
		f.wakeAutoMerge(ctx, c.CommitSHA)
	case "changes":
		kind = "requested changes on"
	}
	what := "issue"
	if i.IsPR {
		what = "PR"
	}
	f.issueEvent(ctx, actor, i, "comment", fmt.Sprintf("%s %s %s #%d", actor.Name, kind, what, i.Number), c.Body)
	f.commentWebhook(ctx, r, i, c, actor.Name)
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return nil
}

// SetIssueState closes/reopens. Authors may close their own issues (while they
// still have at least read access to the repository); others need write.
func (f *Forge) SetIssueState(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, state string) error {
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) {
		return ErrForbidden
	}
	if i == nil || i.RepoID != r.ID {
		return store.ErrNotFound
	}
	acc := f.AccessLevel(ctx, actor, r)
	if acc < store.AccessRead || (actor.ID != i.AuthorID && acc < store.AccessWrite) {
		return ErrForbidden
	}
	if state != "open" && state != "closed" {
		return fmt.Errorf("invalid state %q (open or closed)", state)
	}
	// i may be older than a merge: the database decides.
	mu := &f.mergeMu[uint64(r.ID)%uint64(len(f.mergeMu))]
	mu.Lock()
	ok, err := f.Store.SetIssueState(ctx, i.ID, state)
	if err == nil && ok && i.IsPR {
		_, err = f.Store.DeleteAutoMerge(ctx, i.ID)
	}
	mu.Unlock()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("pull request is already merged")
	}
	i.State = state
	if i.Partial { // the webhook has the description too
		if i, err = f.Store.IssueByID(ctx, i.ID); err != nil {
			return err
		}
	}
	verb := "closed"
	if state == "open" {
		verb = "reopened"
	}
	f.issueEvent(ctx, actor, i, "issue", fmt.Sprintf("%s %s #%d", actor.Name, verb, i.Number), "")
	f.issueWebhook(ctx, r, i, verb, actor.Name)
	if i.IsPR && state == "open" {
		f.refreshPRMergeResult(ctx, r, i, actor.ID)
	}
	if i.IsPR && state == "closed" {
		f.stopReviewEnvironmentsForPR(ctx, r, i.Number, "pull request closed")
	}
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return nil
}

// EditIssue saves the title, body and labels of i, never its state (see
// SetIssueState).
func (f *Forge) EditIssue(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue) error {
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) {
		return ErrForbidden
	}
	if i == nil || i.RepoID != r.ID {
		return store.ErrNotFound
	}
	acc := f.AccessLevel(ctx, actor, r)
	if acc < store.AccessRead || (actor.ID != i.AuthorID && acc < store.AccessWrite) {
		return ErrForbidden
	}
	cur, err := f.Store.IssueByID(ctx, i.ID)
	if err != nil || cur.RepoID != r.ID {
		return store.ErrNotFound
	}
	// Issue/PR authors without write access may edit title/body only, never labels.
	if acc < store.AccessWrite {
		i.Labels = cur.Labels
	}
	if err := checkIssueEdit(cur, i); err != nil {
		return err
	}
	if err := f.Store.UpdateIssue(ctx, i, actor.ID); err != nil {
		return err
	}
	f.editedMentions(ctx, actor, i, cur.Body, i.Body)
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return nil
}

// PRStatus summarises mergeability for display.
type PRStatus struct {
	HeadSHA          string          // the commit everything below is about
	BaseSHA          string          // target base branch HEAD when status was computed
	MergeSHA         string          // synthetic merge-result commit SHA, when enabled and clean
	MergeResult      bool            // merge-result pipelines are enabled on the base branch
	MergeResultStale bool            // older merge-result checks exist for this head, but none for BaseSHA
	Pusher           string          // who pushed it ("" if frg doesn't know, as for old pull requests)
	AllPushers       map[string]bool // every user who pushed any revision to this PR
	// PusherLost: the pull request's pushes are recorded, but not this one.
	PusherLost bool
	Commits    []gitx.Commit
	Files      []gitx.FileDiff
	Conflicts  []string
	Mergeable  bool
	Approvals  []string
	Changes    []string              // users whose latest review requests changes
	Requests   []store.ReviewRequest // who was asked for a review, of those who may give one
	Waiting    []string              // those of them who still have to, if the pull request is open
	Unresolved int                   // threads of review comments that are open
	Checks     []*store.Run
	ChecksOK   bool
	ChecksDone bool
	Reports    []*JobReport
}

func (f *Forge) PRStatus(ctx context.Context, r *store.Repo, i *store.Issue) (*PRStatus, error) {
	g := f.Git(r)
	st := &PRStatus{}
	head := fmt.Sprintf("refs/pull/%d/head", i.Number)
	if i.State == "merged" && i.PR.MergeSHA != "" {
		head = i.PR.HeadSHA
	}
	// Resolve the head once: a push meanwhile must not mix the commits of one
	// version with the checks of another, and i may be older than the last push.
	headSHA, err := g.ResolveRef(ctx, head)
	if err != nil {
		return st, err
	}
	st.HeadSHA = headSHA
	baseRef := "refs/heads/" + i.PR.BaseBranch
	baseSHA, err := g.ResolveRef(ctx, baseRef)
	if err != nil && i.State == "open" {
		return st, err
	}
	st.BaseSHA = baseSHA
	rule, hasRule, err := f.BranchRule(ctx, r, i.PR.BaseBranch)
	if err != nil {
		return st, err
	}
	st.MergeResult = hasRule && rule.MergeResult
	cacheKey := prDiffKey{repoID: r.ID, baseSHA: baseSHA, headSHA: headSHA, open: i.State == "open"}
	if baseSHA != "" {
		if cached, ok := f.prDiffs.get(cacheKey); ok {
			st.Commits = slices.Clone(cached.commits)
			st.Files = cached.files
			st.Conflicts = cached.conflicts
			st.Mergeable = cached.mergeable
			f.VerifyCommits(ctx, st.Commits)
			goto afterGit
		}
	}
	{
		mb, err := g.MergeBase(ctx, baseSHA, headSHA)
		if err != nil {
			return st, err
		}
		// errors here must not look like "all signed" or "no changes requested"
		rawCommits, err := g.CommitsBetween(ctx, mb, headSHA)
		if err != nil {
			return st, err
		}
		files, err := g.Diff(ctx, mb, headSHA)
		if err != nil {
			return st, err
		}
		var conflicts []string
		var mergeable bool
		if i.State == "open" {
			conflicts, err = g.MergeCheck(ctx, baseSHA, headSHA)
			mergeable = err == nil
		}
		if baseSHA != "" {
			f.prDiffs.put(cacheKey, prDiffEntry{
				commits:   rawCommits,
				files:     files,
				conflicts: conflicts,
				mergeable: mergeable,
			})
		}
		st.Commits = slices.Clone(rawCommits)
		st.Files = files
		st.Conflicts = conflicts
		st.Mergeable = mergeable
		f.VerifyCommits(ctx, st.Commits)
	}
afterGit:
	revs, err := f.Store.PRRevisions(ctx, i.ID)
	if err != nil {
		return st, err
	}
	if n := len(revs); n > 0 {
		st.AllPushers = make(map[string]bool, n)
		for _, rev := range revs {
			if rev.Pusher != "" {
				st.AllPushers[rev.Pusher] = true
			}
		}
		if revs[n-1].HeadSHA == headSHA {
			st.Pusher = revs[n-1].Pusher
		} else {
			st.PusherLost = true
		}
	}
	comments, err := f.Store.Comments(ctx, i.ID)
	if err != nil {
		return st, err
	}
	st.Unresolved = unresolved(comments)
	latest := map[string]string{}
	seenAuthor := map[string]bool{}
	var order []string
	known := map[int64]bool{}
	canReview := func(id int64) bool {
		ok, checked := known[id]
		if !checked {
			if u, err := f.Store.UserByID(ctx, id); err == nil {
				ok = f.Store.AccessLevel(ctx, u, r) >= store.AccessWrite
			}
			known[id] = ok
		}
		return ok
	}
	for _, c := range comments {
		if c.Review != "approve" && c.Review != "changes" {
			continue
		}
		if !canReview(c.AuthorID) {
			continue
		}
		if !seenAuthor[c.Author] {
			seenAuthor[c.Author] = true
			order = append(order, c.Author)
		}
		if c.Review == "approve" && c.CommitSHA != headSHA {
			// Approval was for an earlier commit; pushing new commits invalidates it.
			delete(latest, c.Author)
			continue
		}
		latest[c.Author] = c.Review
	}
	for _, u := range order {
		switch latest[u] {
		case "approve":
			st.Approvals = append(st.Approvals, u)
		case "changes":
			st.Changes = append(st.Changes, u)
		}
	}
	asked, err := f.Store.ReviewRequests(ctx, i.ID)
	if err != nil {
		return st, err
	}
	for _, a := range asked {
		if canReview(a.UserID) {
			st.Requests = append(st.Requests, a)
			if a.Answer == "" && i.State == "open" {
				st.Waiting = append(st.Waiting, a.User)
			}
		}
	}
	var runs []*store.Run
	if st.MergeResult {
		if i.State == "open" && baseSHA != "" {
			runs, err = f.Store.RunsForPRMerge(ctx, r.ID, i.Number, headSHA, baseSHA)
			if err != nil {
				return st, err
			}
			if len(runs) == 0 {
				if prev, _ := f.Store.RunsForPRMergeHead(ctx, r.ID, i.Number, headSHA); len(prev) > 0 {
					st.MergeResultStale = true
				}
			}
			if st.Mergeable {
				if msha, err := g.ResolveRef(ctx, mergeRef(i.Number)); err == nil {
					if cm, err := g.Commit(ctx, msha); err == nil && len(cm.Parents) == 2 && cm.Parents[0] == baseSHA && cm.Parents[1] == headSHA {
						st.MergeSHA = msha
					}
				}
			}
		} else {
			if mruns, _ := f.Store.RunsForPRMergeHead(ctx, r.ID, i.Number, headSHA); len(mruns) > 0 {
				latestBase := mruns[0].BaseSHA
				for _, run := range mruns {
					if run.BaseSHA == latestBase {
						runs = append(runs, run)
					}
				}
			} else {
				runs, err = f.Store.RunsForSHA(ctx, r.ID, headSHA)
				if err != nil {
					return st, err
				}
			}
		}
	} else {
		runs, err = f.Store.RunsForSHA(ctx, r.ID, headSHA)
		if err != nil {
			return st, err
		}
	}
	// keep only the latest eligible run per pipeline. Never let manual,
	// scheduled, or cross-project pipeline runs (which can skip pull_request
	// jobs or carry custom env overrides) satisfy or supersede PR required checks.
	seen := map[string]bool{}
	var latestRuns []*store.Run
	for _, run := range runs {
		switch run.Trigger {
		case "pull_request":
			if run.PRNumber != 0 && run.PRNumber != i.Number {
				continue
			}
		case "push":
		default:
			continue
		}
		if !seen[run.Pipeline] {
			seen[run.Pipeline] = true
			latestRuns = append(latestRuns, run)
		}
	}
	st.Checks = latestRuns
	if st.Reports, err = f.prReports(ctx, r, i.PR.BaseBranch, st.Checks); err != nil {
		return st, err
	}
	st.ChecksOK, st.ChecksDone = true, true
	for _, run := range st.Checks {
		if !store.IsTerminal(run.Status) {
			st.ChecksDone = false
		}
		if run.Status != store.StatusSuccess {
			st.ChecksOK = false
		}
	}
	return st, nil
}

func (f *Forge) MergePR(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, method string) (string, error) {
	return f.MergePRHead(ctx, actor, r, i, method, "")
}

// MergePRHead is MergePR for the version of the pull request with this head
// commit, the one that the caller has seen: if somebody pushed since then, it
// fails with ErrHeadMoved. An empty head merges whatever is there now.
func (f *Forge) MergePRHead(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, method, head string) (string, error) {
	return f.mergePR(ctx, actor, r, i, method, head, nil)
}

// mergePR merges i for actor. With auto, a request to merge it once nothing is
// in the way, it does so only then (see waitingError), and returns "" if the
// request isn't there any more.
func (f *Forge) mergePR(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, method, head string, auto *store.AutoMerge) (string, error) {
	if !f.mayMerge(ctx, actor, r) {
		return "", ErrForbidden
	}
	if i == nil || i.RepoID != r.ID {
		return "", store.ErrNotFound
	}
	if r.Mirror {
		return "", f.ReadOnlyError(ctx, r)
	}
	if method == "" {
		method = "merge"
	}

	// Serialize merges per repository so concurrent MergePR calls cannot both
	// pass state/protection checks and land duplicate merge/squash commits.
	mu := &f.mergeMu[uint64(r.ID)%uint64(len(f.mergeMu))]
	mu.Lock()
	defer mu.Unlock()

	current, err := f.Store.RepoByID(ctx, r.ID)
	if err != nil {
		return "", err
	}
	r = current
	if r.Mirror || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return "", ErrForbidden
	}
	freshIssue, ferr := f.Store.IssueByID(ctx, i.ID)
	if ferr != nil {
		return "", fmt.Errorf("cannot verify branch protection for pull request: %w", ferr)
	}
	if freshIssue.RepoID != r.ID {
		return "", store.ErrNotFound
	}
	i = freshIssue
	if auto != nil {
		if now, err := f.Store.AutoMerge(ctx, i.ID); err != nil {
			return "", err
		} else if now == nil || !reflect.DeepEqual(now, auto) {
			return "", nil // cancelled, or merged
		} else if auto.BaseBranch != i.PR.BaseBranch {
			return "", ErrHeadMoved
		}
	}
	if !i.IsPR || i.State != "open" {
		return "", fmt.Errorf("pull request is not open")
	}
	if i.PR.Draft {
		return "", ErrDraft
	}
	rule, protected, rerr := f.BranchRule(ctx, r, i.PR.BaseBranch)
	if rerr != nil {
		return "", fmt.Errorf("cannot verify branch protection for %s: %w", i.PR.BaseBranch, rerr)
	}

	// Without the lock, a push could have moved the head but not started its
	// pipelines yet, which looks as if there were none to wait for.
	pushes := &f.prSyncMu[uint64(r.ID)%uint64(len(f.prSyncMu))]
	if auto != nil {
		pushes.Lock()
	}
	st, err := f.PRStatus(ctx, r, i)
	if auto != nil {
		pushes.Unlock()
	}
	if err != nil {
		return "", fmt.Errorf("cannot verify branch protection for %s: %w", i.PR.BaseBranch, err)
	} else if auto != nil {
		if auto.HeadSHA != st.HeadSHA {
			return "", ErrHeadMoved
		}
		if len(st.Conflicts) > 0 {
			return "", errMergeConflict
		}
		if w := f.autoMergeWaits(ctx, actor, r, i, st); len(w) > 0 {
			return "", waitingError(w)
		}
	} else if b := f.MergeBlockers(ctx, actor, r, i, st); len(b) > 0 {
		return "", fmt.Errorf("%s is protected: %s", i.PR.BaseBranch, strings.Join(b, "; "))
	}
	// Server-created merge/squash commits are unsigned; refuse them on branches
	// requiring signed commits (fast-forward preserves existing signed commits).
	if protected && rule.RequireSigned && method != "ff" {
		adminBypass := rule.AdminBypass && f.Store.AccessLevel(ctx, actor, r) >= store.AccessAdmin
		if !adminBypass {
			return "", fmt.Errorf("%s requires signed commits; only fast-forward merges are allowed on the server (or merge and sign locally)", i.PR.BaseBranch)
		}
	}
	g := f.Git(r)
	headSHA := st.HeadSHA // merge exactly what was checked above
	if headSHA == "" {
		return "", err
	}
	if head != "" && head != headSHA {
		return "", ErrHeadMoved
	}
	msg := fmt.Sprintf("Merge pull request #%d from %s:%s\n\n%s", i.Number, i.PR.HeadRepo, i.PR.HeadBranch, i.Title)
	if method == "squash" {
		msg = fmt.Sprintf("%s (#%d)\n\n%s", i.Title, i.Number, i.Body)
	}
	sha, oldBase, err := g.Merge(ctx, i.PR.BaseBranch, headSHA, method, msg, f.signature(actor))
	if err != nil {
		if errors.Is(err, gitx.ErrConflict) {
			return "", errMergeConflict
		}
		return "", err
	}
	if st != nil && st.BaseSHA != "" && oldBase != st.BaseSHA {
		return "", fmt.Errorf("%s moved while checking merge requirements; retry the merge", i.PR.BaseBranch)
	}
	ref := "refs/heads/" + i.PR.BaseBranch
	apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: ref, Old: oldBase, New: sha, MergedPR: i.ID, Auto: auto != nil},
		func(ctx context.Context) error { return g.UpdateRef(ctx, ref, sha, oldBase) })
	if err != nil {
		return "", err
	}
	apply()
	f.stopReviewEnvironmentsForPR(ctx, r, i.Number, "pull request merged")
	if now, err := f.Store.IssueByID(context.WithoutCancel(ctx), i.ID); err != nil || now.State != "merged" {
		return "", fmt.Errorf("%s has the merge commit %s, but the pull request couldn't be marked as merged; that is tried again when the server starts", i.PR.BaseBranch, sha)
	}
	f.audited(ctx, actor, "pr.merge", r.FullName(), "pr=%d head=%s base=%s commit=%s", i.Number, headSHA, oldBase, sha)
	return sha, nil
}

// ------------------------------------------------------------------ releases

func (f *Forge) CreateRelease(ctx context.Context, actor *store.User, r *store.Repo, tag, target, title, notes string) (*store.Release, error) {
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
	}
	if err := checkSize("the title", title, maxTitleBytes); err != nil {
		return nil, err
	}
	if err := checkSize("the release notes", notes, maxNotesBytes); err != nil {
		return nil, err
	}
	g := f.Git(r)
	if _, err := g.ResolveRef(ctx, "refs/tags/"+tag); err != nil {
		if r.Mirror {
			return nil, f.ReadOnlyError(ctx, r) // releases of mirrored tags are fine, new tags aren't
		}
		if target == "" {
			target = "refs/heads/" + r.DefaultBranch
		}
		sha, err := g.ResolveRef(ctx, target)
		if err != nil {
			return nil, err
		}
		if err := f.checkTag(ctx, actor, r, tag, gitx.ZeroSHA, sha); err != nil {
			return nil, err
		}
		msg := title
		if msg == "" {
			msg = tag
		}
		apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: "refs/tags/" + tag, Old: gitx.ZeroSHA},
			func(ctx context.Context) error { return g.CreateTag(ctx, tag, sha, msg, actor.Name) })
		if err != nil {
			return nil, err
		}
		defer apply()
	}
	rel, err := f.Store.CreateRelease(ctx, r.ID, actor.ID, tag, title, notes)
	if err != nil {
		return nil, err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "release", fmt.Sprintf("%s published release %s", actor.Name, rel.Title))
	return rel, nil
}

// ------------------------------------------------------------------ CI

func (f *Forge) TriggerManual(ctx context.Context, actor *store.User, r *store.Repo, ref, pipeline string) ([]*store.Run, error) {
	return f.TriggerManualWithOptions(ctx, actor, r, ref, pipeline, nil, nil)
}

// isRestrictedManualEnv reports whether k is a reserved FRG/runtime/loader
// environment variable that callers must not inject into manual pipeline runs.
func isRestrictedManualEnv(k string) bool {
	uk := strings.ToUpper(k)
	for _, p := range []string{"FRG_", "FORGE_", "LD_", "DYLD_", "GIT_CONFIG_", "GIT_SSH"} {
		if strings.HasPrefix(uk, p) {
			return true
		}
	}
	switch uk {
	case "CI", "FRG", "FORGE", "PATH", "HOME", "SHELL", "IFS",
		"BASH_ENV", "ENV", "CDPATH", "GLOBIGNORE", "PS4",
		"GIT_EXEC_PATH", "GIT_TEMPLATE_DIR", "GIT_EXTERNAL_DIFF", "GIT_ASKPASS", "SSH_ASKPASS",
		"NODE_OPTIONS", "PYTHONPATH", "PYTHONSTARTUP", "PERL5OPT", "RUBYOPT", "GOFLAGS", "MAKEFLAGS",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_HOME", "NETRC":
		return true
	}
	return false
}

// TriggerManualWithOptions starts one or more pipelines manually with optional
// typed inputs and pipeline variable overrides.
func (f *Forge) TriggerManualWithOptions(ctx context.Context, actor *store.User, r *store.Repo, ref, pipeline string, inputs, env map[string]string) ([]*store.Run, error) {
	if !actor.CanWriteScope(store.ScopeCI) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
	}
	for k, v := range env {
		if err := ci.ValidEnvName(k); err != nil {
			return nil, fmt.Errorf("invalid variable %q: %w", k, err)
		}
		if isRestrictedManualEnv(k) {
			return nil, fmt.Errorf("variable %q is reserved and cannot be overridden on manual runs", k)
		}
		if strings.IndexByte(v, 0) >= 0 || len(v) > ci.MaxTriggerInputBytes {
			return nil, fmt.Errorf("invalid variable value for %q", k)
		}
	}
	full, sha, err := f.FindRef(ctx, r, ref)
	if err != nil {
		return nil, err
	}
	protected := f.onProtected(ctx, r, full, sha)
	// Do not allow non-admin writers to inject arbitrary environment variables
	// into protected runs that can access protected secrets or protected runners.
	if protected && len(env) > 0 && f.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return nil, fmt.Errorf("%w: overriding environment variables on protected runs requires repository admin access", ErrForbidden)
	}
	runs, err := f.CI.Dispatch(ctx, r, ci.Trigger{
		Kind: "manual", Ref: full, SHA: sha, ActorID: actor.ID, ActorRepos: actor.OnlyRepos(), Only: pipeline,
		Protected: protected, Inputs: inputs, Env: env,
	})
	if err == nil && len(runs) == 0 {
		return nil, fmt.Errorf("no pipeline accepts manual triggers (add `on: {manual: true}` or name one explicitly)")
	}
	return runs, err
}

// trusted: the user may run code in r's CI without approval, i.e. has write
// access to it (and so could push a pipeline to it anyway).
func (f *Forge) trusted(ctx context.Context, userID int64, r *store.Repo) bool {
	if userID == 0 {
		return false
	}
	u, err := f.Store.UserByID(ctx, userID)
	return err == nil && !u.Suspended && f.Store.AccessLevel(ctx, u, r) >= store.AccessWrite
}

// ApproveRun lets a run that waits for approval proceed. It needs write
// access: the approver vouches for running the code on the repository's
// runners. Approved fork runs still get no secrets.
func (f *Forge) ApproveRun(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run) error {
	if !actor.CanWriteScope(store.ScopeCI) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	if run == nil || run.RepoID != r.ID {
		return store.ErrNotFound
	}
	if run.IsMergeResult() {
		if cur, err := f.Git(r).ResolveRef(ctx, run.Ref); err != nil || cur != run.SHA {
			return fmt.Errorf("run #%d is outdated (the pull request or base branch has moved)", run.Number)
		}
	}
	if err := f.CI.Approve(ctx, run.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("run #%d is not waiting for approval", run.Number)
		}
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "pipeline", fmt.Sprintf("%s approved pipeline %s #%d (%s)", actor.Name, run.Pipeline, run.Number, shortSHA(run.SHA)))
	return nil
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func (f *Forge) CancelRun(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run) error {
	if !actor.CanWriteScope(store.ScopeCI) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	if run == nil || run.RepoID != r.ID {
		return store.ErrNotFound
	}
	return f.CI.CancelWithReason(ctx, run.ID, "manual", actor.Name)
}

// CancelJob cancels a single active job within run.
func (f *Forge) CancelJob(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, jobID int64) error {
	if !actor.CanWriteScope(store.ScopeCI) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	if run == nil || run.RepoID != r.ID {
		return store.ErrNotFound
	}
	if err := f.CI.CancelJob(ctx, run.ID, jobID, "manual"); err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "pipeline", fmt.Sprintf("%s cancelled job #%d of pipeline %s #%d", actor.Name, jobID, run.Pipeline, run.Number))
	return nil
}

// ActiveQueue returns currently running, queued, manual, delayed, or review
// jobs across repositories readable by actor.
func (f *Forge) ActiveQueue(ctx context.Context, actor *store.User, limit int) ([]store.ActiveQueueItem, error) {
	repos, err := f.VisibleRepos(ctx, actor)
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	return f.Store.ActiveQueueJobs(ctx, repos, limit)
}

func (f *Forge) RerunRun(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, failedOnly bool) error {
	if !actor.CanWriteScope(store.ScopeCI) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	if run == nil || run.RepoID != r.ID {
		return store.ErrNotFound
	}
	if err := f.checkRetryProtection(ctx, r, run); err != nil {
		return err
	}
	if run.IsMergeResult() {
		if cur, err := f.Git(r).ResolveRef(ctx, run.Ref); err != nil || cur != run.SHA {
			return fmt.Errorf("run #%d is outdated (the pull request or base branch has moved)", run.Number)
		}
	}
	return f.CI.RerunAs(ctx, run.ID, failedOnly, actor.ID)
}

// Do not downgrade an old protected run into the general pool, where
// previous attempts' artifacts could still be available.
func (f *Forge) checkRetryProtection(ctx context.Context, r *store.Repo, run *store.Run) error {
	if run.Protected {
		why, err := f.notProtected(ctx, r, run)
		if err != nil {
			return err
		}
		if why != "" {
			return fmt.Errorf("cannot retry protected run: %s", why)
		}
	}
	return nil
}

// RetryJob starts a new attempt of a current finished job in run, plus any
// downstream jobs skipped because it failed. Earlier attempts keep their logs
// and artifacts.
func (f *Forge) RetryJob(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, id int64) (*store.Job, error) {
	if !actor.CanWriteScope(store.ScopeCI) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
	}
	if run == nil || run.RepoID != r.ID {
		return nil, store.ErrNotFound
	}
	if err := f.checkRetryProtection(ctx, r, run); err != nil {
		return nil, err
	}
	nj, err := f.CI.RetryJobAs(ctx, run.ID, id, actor.ID, store.RetryManual, 0)
	if err != nil {
		return nil, err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "pipeline", fmt.Sprintf("%s retried job %s (#%d) of pipeline %s #%d", actor.Name, nj.Name, id, run.Pipeline, run.Number))
	return nj, nil
}

// StartJob releases a waiting manual or delayed job of run, recording actor as
// the starter. Only repository writers may start jobs, and runs waiting for
// fork approval cannot be bypassed.
func (f *Forge) StartJob(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, id int64) (*store.Job, error) {
	if !actor.CanWriteScope(store.ScopeCI) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
	}
	if run == nil || run.RepoID != r.ID {
		return nil, store.ErrNotFound
	}
	if run.Status == store.StatusApproval {
		return nil, fmt.Errorf("run #%d is waiting for approval", run.Number)
	}
	j, err := f.CI.StartManual(ctx, run.ID, id, actor.Name)
	if err != nil {
		return nil, err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "pipeline", fmt.Sprintf("%s started job %s (#%d) of pipeline %s #%d", actor.Name, j.Name, j.ID, run.Pipeline, run.Number))
	return j, nil
}

// JobToken returns a credential bound to a specific job execution attempt
// that lets a runner clone the job's repository over HTTP while that attempt
// is running.
func (f *Forge) JobToken(jobID int64, attempt int) string {
	m := hmac.New(sha256.New, f.secret)
	fmt.Fprintf(m, "job:%d:%d", jobID, attempt)
	return fmt.Sprintf("%d.%d.%s", jobID, attempt, hex.EncodeToString(m.Sum(nil)))
}

// VerifyJobToken returns the job id and attempt if tok is valid.
func (f *Forge) VerifyJobToken(tok string) (int64, int, bool) {
	idStr, rest, ok := strings.Cut(tok, ".")
	if !ok {
		return 0, 0, false
	}
	attStr, _, ok := strings.Cut(rest, ".")
	if !ok {
		return 0, 0, false
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		return 0, 0, false
	}
	att, err := strconv.Atoi(attStr)
	if err != nil || att <= 0 {
		return 0, 0, false
	}
	return id, att, hmac.Equal([]byte(f.JobToken(id, att)), []byte(tok))
}

// ArtifactPath is where a is. The path in the database is the one from when it
// was uploaded: the data directory may have moved since.
func (f *Forge) ArtifactPath(a *store.Artifact) string {
	return filepath.Join(f.ArtifactDir(a.JobID), filepath.Base(a.Path))
}

func (f *Forge) ArtifactDir(jobID int64) string {
	return filepath.Join(f.Cfg.Path("artifacts"), strconv.FormatInt(jobID, 10))
}

// dbPath is <data_dir>/frg.db, or forge.db in data directories created before
// the rename to frg.
func dbPath(cfg *config.Config) string {
	p := cfg.Path("frg.db")
	if _, err := os.Stat(p); os.IsNotExist(err) {
		if old := cfg.Path("forge.db"); fileExists(old) {
			return old
		}
	}
	return p
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }
