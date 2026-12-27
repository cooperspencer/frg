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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/secretbox"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
	gossh "golang.org/x/crypto/ssh"
)

var (
	ErrForbidden = errors.New("permission denied")
	ErrNotFound  = store.ErrNotFound
)

type Forge struct {
	Cfg    *config.Config
	Store  *store.Store
	CI     *ci.Orchestrator
	Logs   *ci.LogStore
	Broker *ci.Broker
	Log    zerolog.Logger

	secret       []byte                 // HMAC key for job-scoped clone tokens
	box          *secretbox.Box         // encrypts CI secrets at rest
	mfaTries     tries                  // wrong codes per user
	usedTickets  usedTickets            // sign-in steps that are done
	pkgMu        sync.RWMutex           // package GC (exclusive) vs. content being added (shared)
	signingKeyMu sync.Mutex             // serializes per-owner signing key creation/rotation
	uploadMu     sync.Mutex             // guards uploadLocks
	uploadLocks  map[string]*uploadLock // per-upload UUID serialization
	sched        scheduleCache          // scheduled pipelines
	renameMu     sync.Mutex             // serialize repository path creation, deletion and renames
	lfsMu        sync.Mutex             // LFS uploads vs. LFS garbage collection
	mirrors      mirrorRunner           // mirror sync scheduling
	hooksOK      bool                   // git can run the hooks in <data>/hooks
	prSyncMu     sync.Mutex             // pushes update pull request heads in order
	expireMu     sync.Mutex             // reruns vs. deleting old logs and artifacts
	searchOnce   sync.Once
	searchSem    chan struct{} // global concurrency cap for git grep
}

func New(cfg *config.Config, log zerolog.Logger) (*Forge, error) {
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
	logs, err := ci.NewLogStore(cfg.Path("logs"))
	if err != nil {
		return nil, err
	}
	logs.MaxBytes = int64(cfg.CI.MaxLogMB) << 20
	secret, err := loadSecret(cfg.Path("secret.key"))
	if err != nil {
		return nil, err
	}
	box, err := loadSecretBox(cfg, secret, log)
	if err != nil {
		return nil, err
	}
	f := &Forge{Cfg: cfg, Store: st, Logs: logs, Broker: ci.NewBroker(), Log: log, secret: secret, box: box}
	f.CI = &ci.Orchestrator{Store: st, Logs: logs, Broker: f.Broker, RepoPath: f.RepoPath, ArtifactDir: f.ArtifactDir, Log: log,
		StaleAfter: time.Duration(cfg.CI.StaleSeconds) * time.Second}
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
		log.Error().Err(err).Str("dir", cfg.Path("hooks")).Msg("git hooks don't work: pushes to protected repositories are disabled. Simultaneous pushes can start pipelines twice. Is the data directory mounted noexec?")
	} else {
		f.hooksOK = true
	}
	ready = true
	return f, nil
}

func (f *Forge) Close() error { return f.Store.Close() }

// loadSecret reads the server's key, creating it on the first start only: a
// new key in place of an unreadable one would make all CI secrets, mirror
// credentials and signing keys encrypted with it unusable.
func loadSecret(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err == nil && len(b) < 32 {
		return nil, fmt.Errorf("%s is damaged: it has %d bytes instead of at least 32. Restore it from a backup; deleting it creates a new key, but values encrypted with the old one are lost", path, len(b))
	}
	if !errors.Is(err, os.ErrNotExist) {
		return b, err
	}
	b = make([]byte, 32)
	rand.Read(b)
	return b, os.WriteFile(path, b, 0o600)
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
	f.Log.Info().Str("old", u.Name).Str("new", name).Str("by", actor.Name).Msg("renamed user")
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
	f.audit(actor).Str("user", u.Name).Str("key", Fingerprint(pk)).Str("access", access).Msg("SSH key added")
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
	return f.Store.RegisterUser(ctx, name, []store.SSHKey{key}, f.Cfg.AllowRegistration, f.Cfg.AllowFirstAdmin)
}

func requireAdmin(u *store.User) error {
	if u == nil || !u.SiteAdmin() {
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
	f.audit(actor).Str("user", u.Name).Bool("admin", admin).Msg("user created")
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
	repos, err := f.Store.VisibleRepos(ctx, actor)
	if err != nil {
		return err
	}
	var paths []string
	var jobs []int64
	for _, r := range repos {
		if r.OwnerID == target.ID {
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
	f.audit(actor).Str("user", target.Name).Bool("org", target.IsOrg).Msg("user deleted")
	for _, id := range jobs {
		f.CI.RemoveJobFiles(id)
	}
	f.gcLFS(ctx)
	var cleanup error
	for _, p := range paths {
		cleanup = errors.Join(cleanup, os.RemoveAll(p))
	}
	return cleanup
}

func (f *Forge) CreateOrg(ctx context.Context, actor *store.User, name string) (*store.User, error) {
	if actor == nil || actor.IsOrg || (actor.Grant != nil && len(actor.Grant.Repos) > 0) {
		return nil, ErrForbidden // tokens limited to some repositories can't create owners
	}
	org, err := f.Store.CreateUser(ctx, name, false, true)
	if err != nil {
		return nil, err
	}
	return org, f.Store.SetOrgMember(ctx, org.ID, actor.ID, "owner")
}

// CanManageOrg: site admins and org owners.
func (f *Forge) CanManageOrg(ctx context.Context, actor, org *store.User) bool {
	if actor == nil || !actor.Grant.CoversOwner(org.Name) {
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
	if actor == nil || !actor.Grant.CoversOwner(org.Name) {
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
	if opt.LFS {
		r.LFS = true
		if err := f.Store.UpdateRepo(ctx, r); err != nil {
			return nil, err
		}
	}
	f.Store.Watch(ctx, actor.ID, r.ID, true)
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "repo", fmt.Sprintf("%s created %s", actor.Name, r.FullName()))
	return r, nil
}

func (f *Forge) Fork(ctx context.Context, actor *store.User, src *store.Repo, ownerName string) (*store.Repo, error) {
	if actor == nil || f.AccessLevel(ctx, actor, src) < store.AccessRead {
		return nil, ErrForbidden
	}
	if ownerName == "" {
		ownerName = actor.Name
	}
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	owner, err := f.Store.UserByName(ctx, ownerName)
	if err != nil {
		return nil, err
	}
	if !f.Store.CanCreateIn(ctx, actor, owner) {
		return nil, ErrForbidden
	}
	if err := f.unusedRepoPaths(owner.Name, src.Name); err != nil {
		return nil, err
	}
	r, err := f.Store.CreateRepo(ctx, owner.ID, src.Name, src.Description, src.Private, src.ID, src.DefaultBranch)
	if err != nil {
		return nil, err
	}
	if err := f.protectNew(ctx, r); err != nil {
		f.Store.DeleteRepo(ctx, r.ID)
		return nil, err
	}
	if _, err := gitx.Clone(ctx, f.RepoPath(src), f.RepoPath(r)); err != nil {
		f.Store.DeleteRepo(ctx, r.ID)
		return nil, err
	}
	// the fork serves the parent's LFS objects (its history points at them)
	if _, err := f.Store.CopyLFSLinks(ctx, src.ID, r.ID, nil); err != nil {
		f.Log.Warn().Err(err).Str("repo", r.FullName()).Msg("fork: copying LFS objects")
	}
	if src.LFS {
		r.LFS = true
		f.Store.UpdateRepo(ctx, r)
	}
	f.Store.Watch(ctx, actor.ID, r.ID, true)
	f.Store.RecordEvent(ctx, src.ID, actor.ID, "fork", fmt.Sprintf("%s forked %s to %s", actor.Name, src.FullName(), r.FullName()))
	return r, nil
}

func (f *Forge) DeleteRepo(ctx context.Context, actor *store.User, r *store.Repo) error {
	if f.Store.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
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
	if err := f.Store.DeleteRepo(ctx, r.ID); err != nil {
		return err
	}
	for _, id := range jobs {
		f.CI.RemoveJobFiles(id)
	}
	f.gcLFS(ctx)
	return errors.Join(os.RemoveAll(wiki), os.RemoveAll(path))
}

func (f *Forge) RenameRepo(ctx context.Context, actor *store.User, r *store.Repo, name string) error {
	if f.Store.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	name = strings.TrimSpace(name)
	if name == r.Name {
		return nil
	}
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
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
	return nil
}

func (f *Forge) UpdateRepo(ctx context.Context, actor *store.User, r *store.Repo) error {
	if f.Store.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	if err := f.Git(r).SetHead(ctx, r.DefaultBranch); err != nil {
		return err
	}
	return f.Store.UpdateRepo(ctx, r)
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

// PostReceive records events, updates PRs and triggers pipelines after a push.
func (f *Forge) PostReceive(ctx context.Context, actor *store.User, r *store.Repo, ups []RefUpdate) {
	f.postReceive(ctx, actor, r, ups, postOpts{})
}

// postOpts: noCI skips pipelines (mirror syncs); who names the actor in events.
type postOpts struct {
	noCI bool
	who  string
}

func (f *Forge) postReceive(ctx context.Context, actor *store.User, r *store.Repo, ups []RefUpdate, opt postOpts) {
	if len(ups) == 0 {
		return
	}
	g := f.Git(r)
	var actorID int64
	if actor != nil {
		actorID = actor.ID
	}
	f.Store.TouchRepo(ctx, r.ID)
	// First push: point HEAD at what was pushed if the default branch doesn't exist.
	if _, err := g.ResolveRef(ctx, "refs/heads/"+r.DefaultBranch); err != nil {
		for _, u := range ups {
			if strings.HasPrefix(u.Ref, "refs/heads/") && u.New != gitx.ZeroSHA {
				r.DefaultBranch = strings.TrimPrefix(u.Ref, "refs/heads/")
				g.SetHead(ctx, r.DefaultBranch)
				f.Store.UpdateRepo(ctx, r)
				break
			}
		}
	}
	for _, u := range ups {
		name := strings.TrimPrefix(strings.TrimPrefix(u.Ref, "refs/heads/"), "refs/tags/")
		isTag := strings.HasPrefix(u.Ref, "refs/tags/")
		who := "someone"
		if actor != nil {
			who = actor.Name
		} else if opt.who != "" {
			who = opt.who
		}
		switch {
		case u.New == gitx.ZeroSHA:
			f.Store.RecordEvent(ctx, r.ID, actorID, "push", fmt.Sprintf("%s deleted %s", who, name))
			continue
		case isTag:
			f.Store.RecordEvent(ctx, r.ID, actorID, "tag", fmt.Sprintf("%s pushed tag %s", who, name))
		default:
			n := 0
			if u.Old != gitx.ZeroSHA {
				cs, _ := g.CommitsBetween(ctx, u.Old, u.New)
				n = len(cs)
			} else {
				n = -1
			}
			msg := fmt.Sprintf("%s pushed %d commit(s) to %s", who, n, name)
			if n < 0 {
				msg = fmt.Sprintf("%s created branch %s", who, name)
			}
			f.Store.RecordEvent(ctx, r.ID, actorID, "push", msg)
		}

		var changed []string
		if u.Old != gitx.ZeroSHA {
			changed, _ = g.ChangedFiles(ctx, u.Old, u.New)
		}
		kind := "push"
		if isTag {
			kind = "tag"
		}
		if opt.noCI {
			// mirrored commits don't run pipelines unless the mirror says so
		} else if _, err := f.CI.Dispatch(ctx, r, ci.Trigger{Kind: kind, Ref: u.Ref, SHA: u.New, ActorID: actorID, ChangedFiles: changed, Protected: f.onProtected(ctx, r, u.Ref, u.New)}); err != nil {
			f.Log.Error().Err(err).Str("repo", r.FullName()).Msg("dispatch")
		}

		// Update open PRs whose head is this branch.
		if !isTag {
			f.syncPRs(ctx, r, u, actorID)
		}
	}
	f.queuePushMirrors(ctx, r)
	f.Broker.Publish(fmt.Sprintf("repo:%d", r.ID))
}

// syncPRs updates the open pull requests whose head is the branch u changed.
// If a later push has moved the branch on, that push updates them instead, so
// that one finishing late can't set a pull request back to an older commit.
func (f *Forge) syncPRs(ctx context.Context, r *store.Repo, u RefUpdate, actorID int64) {
	f.prSyncMu.Lock()
	defer f.prSyncMu.Unlock()
	if tip, err := f.Git(r).ResolveRef(ctx, u.Ref); err != nil || tip != u.New {
		return
	}
	prs, _ := f.Store.OpenPRsForHead(ctx, r.ID, strings.TrimPrefix(u.Ref, "refs/heads/"))
	for _, pr := range prs {
		base, err := f.Store.RepoByID(ctx, pr.RepoID)
		if err != nil {
			continue
		}
		f.syncPR(ctx, base, pr, r, u.New, actorID)
	}
}

// syncPR mirrors the head commit into the base repo and runs PR pipelines.
func (f *Forge) syncPR(ctx context.Context, base *store.Repo, pr *store.Issue, head *store.Repo, sha string, actorID int64) {
	ref := fmt.Sprintf("refs/pull/%d/head", pr.Number)
	bg := f.Git(base)
	if base.ID != head.ID {
		if err := bg.FetchRef(ctx, f.RepoPath(head), "refs/heads/"+pr.PR.HeadBranch, ref); err != nil {
			f.Log.Error().Err(err).Msg("fetch pr head")
			return
		}
	} else if err := bg.UpdateRef(ctx, ref, sha, ""); err != nil {
		f.Log.Error().Err(err).Msg("update pr ref")
		return
	}
	f.Store.SetPRHead(ctx, pr.ID, sha)
	f.recordRevision(ctx, base, pr, sha, actorID)
	if pr.PR.HeadSHA != "" && pr.PR.HeadSHA != sha {
		f.Store.RecordEvent(ctx, base.ID, actorID, "pr", fmt.Sprintf("PR #%d updated to %s", pr.Number, sha[:8]))
	}
	// for `paths` filters: everything the pull request changes, not just this push
	var changed []string
	if mb, err := bg.MergeBase(ctx, "refs/heads/"+pr.PR.BaseBranch, sha); err == nil {
		changed, _ = bg.ChangedFiles(ctx, mb, sha)
	}
	fromFork := base.ID != head.ID
	f.CI.Dispatch(ctx, base, ci.Trigger{Kind: "pull_request", Ref: ref, SHA: sha, PRNumber: pr.Number, BaseBranch: pr.PR.BaseBranch,
		ChangedFiles: changed, FromFork: fromFork, Hold: fromFork && !f.trusted(ctx, actorID, base), ActorID: actorID})
}

// ------------------------------------------------------------------ issues & PRs

func (f *Forge) CreateIssue(ctx context.Context, actor *store.User, r *store.Repo, title, body string) (*store.Issue, error) {
	if actor == nil || !actor.Grant.Covers(r.Owner, r.Name) || f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	i, err := f.Store.CreateIssue(ctx, r.ID, actor.ID, title, body)
	if err != nil {
		return nil, err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "issue", fmt.Sprintf("%s opened issue #%d: %s", actor.Name, i.Number, i.Title))
	f.Broker.Publish(fmt.Sprintf("issues:%d", r.ID))
	return i, nil
}

// OpenPR creates a pull request from headRepo:headBranch into base:baseBranch.
func (f *Forge) OpenPR(ctx context.Context, actor *store.User, base *store.Repo, baseBranch string, head *store.Repo, headBranch, title, body string) (*store.Issue, error) {
	if actor == nil || !actor.Grant.Covers(base.Owner, base.Name) || f.AccessLevel(ctx, actor, base) < store.AccessRead || f.AccessLevel(ctx, actor, head) < store.AccessRead {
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
			title = c.Subject
		}
	}
	i, err := f.Store.CreatePullRequest(ctx, base.ID, actor.ID, title, body, store.PullRequest{
		HeadRepoID: head.ID, HeadBranch: headBranch, BaseBranch: baseBranch})
	if err != nil {
		return nil, err
	}
	f.Store.RecordEvent(ctx, base.ID, actor.ID, "pr", fmt.Sprintf("%s opened PR #%d: %s", actor.Name, i.Number, i.Title))
	f.syncPR(ctx, base, i, head, sha, actor.ID)
	f.Broker.Publish(fmt.Sprintf("issues:%d", base.ID))
	return f.Store.IssueByNumber(ctx, base.ID, i.Number)
}

func (f *Forge) Comment(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, c *store.Comment) error {
	if actor == nil || !actor.Grant.Covers(r.Owner, r.Name) || f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return ErrForbidden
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
			if sha == "" {
				sha, _ = f.Git(r).ResolveRef(ctx, fmt.Sprintf("refs/pull/%d/head", i.Number))
			}
			c.CommitSHA = sha
		}
	}
	c.IssueID, c.AuthorID = i.ID, actor.ID
	if err := f.Store.AddComment(ctx, c); err != nil {
		return err
	}
	kind := "commented on"
	switch c.Review {
	case "approve":
		kind = "approved"
	case "changes":
		kind = "requested changes on"
	}
	what := "issue"
	if i.IsPR {
		what = "PR"
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "comment", fmt.Sprintf("%s %s %s #%d", actor.Name, kind, what, i.Number))
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return nil
}

// SetIssueState closes/reopens. Authors may close their own issues; others need write.
func (f *Forge) SetIssueState(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, state string) error {
	if actor == nil || !actor.Grant.Covers(r.Owner, r.Name) {
		return ErrForbidden
	}
	if actor.ID != i.AuthorID && f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	if i.State == "merged" {
		return fmt.Errorf("pull request is already merged")
	}
	i.State = state
	if err := f.Store.UpdateIssue(ctx, i); err != nil {
		return err
	}
	verb := "closed"
	if state == "open" {
		verb = "reopened"
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "issue", fmt.Sprintf("%s %s #%d", actor.Name, verb, i.Number))
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return nil
}

func (f *Forge) EditIssue(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue) error {
	if actor == nil || !actor.Grant.Covers(r.Owner, r.Name) || (actor.ID != i.AuthorID && f.AccessLevel(ctx, actor, r) < store.AccessWrite) {
		return ErrForbidden
	}
	return f.Store.UpdateIssue(ctx, i)
}

// PRStatus summarises mergeability for display.
type PRStatus struct {
	HeadSHA string // the commit everything below is about
	Pusher  string // who pushed it ("" if frg doesn't know, as for old pull requests)
	// PusherLost: the pull request's pushes are recorded, but not this one.
	PusherLost bool
	Commits    []gitx.Commit
	Files      []gitx.FileDiff
	Conflicts  []string
	Mergeable  bool
	Approvals  []string
	Changes    []string // users whose latest review requests changes
	Checks     []*store.Run
	ChecksOK   bool
	ChecksDone bool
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
	mb, err := g.MergeBase(ctx, baseRef, headSHA)
	if err != nil {
		return st, err
	}
	// errors here must not look like "all signed" or "no changes requested"
	if st.Commits, err = g.CommitsBetween(ctx, mb, headSHA); err != nil {
		return st, err
	}
	f.VerifyCommits(ctx, st.Commits)
	st.Files, _ = g.Diff(ctx, mb, headSHA)
	if i.State == "open" {
		baseSHA, _ := g.ResolveRef(ctx, baseRef)
		st.Conflicts, err = g.MergeCheck(ctx, baseSHA, headSHA)
		st.Mergeable = err == nil
	}
	revs, err := f.Store.PRRevisions(ctx, i.ID)
	if err != nil {
		return st, err
	}
	if n := len(revs); n > 0 {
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
	latest := map[string]string{}
	seenAuthor := map[string]bool{}
	var order []string
	canReview := map[int64]bool{}
	for _, c := range comments {
		if c.Review != "approve" && c.Review != "changes" {
			continue
		}
		ok, checked := canReview[c.AuthorID]
		if !checked {
			if u, err := f.Store.UserByID(ctx, c.AuthorID); err == nil {
				ok = f.Store.AccessLevel(ctx, u, r) >= store.AccessWrite
			}
			canReview[c.AuthorID] = ok
		}
		if !ok {
			continue
		}
		if !seenAuthor[c.Author] {
			seenAuthor[c.Author] = true
			order = append(order, c.Author)
		}
		if c.Review == "approve" && c.CommitSHA != "" && c.CommitSHA != headSHA {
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
	st.Checks, _ = f.Store.RunsForSHA(ctx, r.ID, headSHA)
	// keep only the latest run per pipeline
	seen := map[string]bool{}
	var latestRuns []*store.Run
	for _, run := range st.Checks {
		if !seen[run.Pipeline] {
			seen[run.Pipeline] = true
			latestRuns = append(latestRuns, run)
		}
	}
	st.Checks = latestRuns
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
	if actor == nil || f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return "", ErrForbidden
	}
	if !i.IsPR || i.State != "open" {
		return "", fmt.Errorf("pull request is not open")
	}
	if r.Mirror {
		return "", f.ReadOnlyError(ctx, r)
	}
	st, err := f.PRStatus(ctx, r, i)
	if err != nil {
		if _, protected, rerr := f.BranchRule(ctx, r, i.PR.BaseBranch); protected || rerr != nil {
			return "", fmt.Errorf("cannot verify branch protection for %s: %w", i.PR.BaseBranch, err)
		}
	} else if b := f.MergeBlockers(ctx, actor, r, i, st); len(b) > 0 {
		return "", fmt.Errorf("%s is protected: %s", i.PR.BaseBranch, strings.Join(b, "; "))
	}
	if method == "" {
		method = "merge"
	}
	g := f.Git(r)
	headSHA := st.HeadSHA // merge exactly what was checked above
	if headSHA == "" {
		return "", err
	}
	msg := fmt.Sprintf("Merge pull request #%d from %s:%s\n\n%s", i.Number, i.PR.HeadRepo, i.PR.HeadBranch, i.Title)
	if method == "squash" {
		msg = fmt.Sprintf("%s (#%d)\n\n%s", i.Title, i.Number, i.Body)
	}
	sha, oldBase, err := g.Merge(ctx, i.PR.BaseBranch, headSHA, method, msg, f.signature(actor))
	if err != nil {
		if errors.Is(err, gitx.ErrConflict) {
			return "", fmt.Errorf("merge conflict — resolve locally and push")
		}
		return "", err
	}
	if err := f.Store.MarkMerged(ctx, i.ID, actor.ID, sha); err != nil {
		return "", err
	}
	f.linkMergedLFS(ctx, r, i.PR.HeadRepoID, sha, oldBase)
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "pr", fmt.Sprintf("%s merged PR #%d into %s", actor.Name, i.Number, i.PR.BaseBranch))
	f.retargetStack(ctx, actor, r, i)
	f.RefChanged(ctx, actor, r, "refs/heads/"+i.PR.BaseBranch, oldBase, sha)
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return sha, nil
}

// ------------------------------------------------------------------ releases

func (f *Forge) CreateRelease(ctx context.Context, actor *store.User, r *store.Repo, tag, target, title, notes string) (*store.Release, error) {
	if actor == nil || f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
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
		if err := g.CreateTag(ctx, tag, target, msg, actor.Name); err != nil {
			return nil, err
		}
		defer f.tagCreated(ctx, actor, r, tag)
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
	if actor == nil || f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
	}
	if ref == "" {
		ref = r.DefaultBranch
	}
	full := ref
	if !strings.HasPrefix(ref, "refs/") {
		full = "refs/heads/" + ref
	}
	sha, err := f.Git(r).ResolveRef(ctx, full)
	if err != nil {
		if sha, err = f.Git(r).ResolveRef(ctx, ref); err != nil {
			return nil, fmt.Errorf("unknown ref %q", ref)
		}
		full = ref
	}
	runs, err := f.CI.Dispatch(ctx, r, ci.Trigger{Kind: "manual", Ref: full, SHA: sha, ActorID: actor.ID, Only: pipeline, Protected: f.onProtected(ctx, r, full, sha)})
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
	return err == nil && f.Store.AccessLevel(ctx, u, r) >= store.AccessWrite
}

// ApproveRun lets a run that waits for approval proceed. It needs write
// access: the approver vouches for running the code on the repository's
// runners. Approved fork runs still get no secrets.
func (f *Forge) ApproveRun(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run) error {
	if actor == nil || f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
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
	if f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	return f.CI.Cancel(ctx, run.ID)
}

func (f *Forge) RerunRun(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, failedOnly bool) error {
	if f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	f.expireMu.Lock() // or old files could be expired while the new attempt writes its own
	defer f.expireMu.Unlock()
	return f.CI.Rerun(ctx, run.ID, failedOnly)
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
