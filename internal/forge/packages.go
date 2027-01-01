package forge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// Package registry
//
// Packages belong to a user or organization and may be linked to any repository
// of the same owner (via packages.repo_id). Linked packages appear on the
// repository's Packages tab and use its permissions — pull needs read, push
// needs write, and the repository's CI jobs may push to them. Unlinked packages
// are private to the owner (the user, or the org's members; org owners and site
// admins may manage/delete them).
//
// On first creation, a package whose name matches one of the owner's
// repositories ("acme/api", "acme/api/worker") — or a new package pushed by a
// repository's CI job — is linked to that repository automatically. Container
// images pushed with the OCI org.opencontainers.image.source label are also
// auto-linked when unlinked. Any package can be linked, moved to another repo
// of the same owner, or unlinked at any time.
//
// Content (layers, manifests, files) lives in a content-addressed blob store
// shared by all packages: data/packages/blobs/sha256/<aa>/<hex>. Unreferenced
// blobs are removed by GCPackages.

// PkgActor is who is accessing the registry: a user, a running CI job, or
// nobody (anonymous).
type PkgActor struct {
	User    *store.User
	JobRepo *store.Repo // set for CI job tokens
	JobFork bool        // the job runs code from a fork's pull request
}

func (a PkgActor) Name() string {
	switch {
	case a.User != nil:
		return a.User.Name
	case a.JobRepo != nil:
		return "ci:" + a.JobRepo.FullName()
	}
	return "anonymous"
}

func (a PkgActor) UserID() int64 {
	if a.User != nil {
		return a.User.ID
	}
	return 0
}

var digestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// ValidDigest: only sha256 digests are accepted.
func ValidDigest(d string) bool { return digestRe.MatchString(d) }

func (f *Forge) pkgDir(parts ...string) string {
	return f.Cfg.Path(append([]string{"packages"}, parts...)...)
}

// BlobKey returns the ObjectStore key for a validated sha256 digest.
func (f *Forge) BlobKey(digest string) string {
	h := strings.TrimPrefix(digest, "sha256:")
	return "packages/blobs/sha256/" + h[:2] + "/" + h
}

// BlobPath is where the blob with the given (valid) digest is stored locally.
func (f *Forge) BlobPath(digest string) string {
	hex := strings.TrimPrefix(digest, "sha256:")
	return f.pkgDir("blobs", "sha256", hex[:2], hex)
}

// OpenBlob opens a stored package blob stream by validated digest.
func (f *Forge) OpenBlob(ctx context.Context, digest string) (io.ReadCloser, int64, time.Time, error) {
	key := f.BlobKey(digest)
	info, err := f.Objects.Stat(ctx, key)
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	rc, size, err := f.Objects.Open(ctx, key)
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	if size < 0 {
		size = info.Size
	}
	return rc, size, info.ModTime, nil
}

// UploadPath is the temp file of an upload session.
func (f *Forge) UploadPath(id string) string { return f.pkgDir("uploads", id) }

// packageRepoName extracts the repository name a package may link to.
// Standard packages ("api", "api/worker") match the first path segment.
// Scoped npm packages ("@acme/api") match when the scope equals the owner.
// Go module paths ("git.example.com/acme/api[/...]") match when host and owner match.
func (f *Forge) packageRepoName(ownerName, pkgName string) string {
	if strings.HasPrefix(pkgName, "@") {
		if scope, rest, ok := strings.Cut(pkgName[1:], "/"); ok && strings.EqualFold(scope, ownerName) {
			repo, _, _ := strings.Cut(rest, "/")
			return repo
		}
		return ""
	}
	first, rest, hasSlash := strings.Cut(pkgName, "/")
	if hasSlash && strings.Contains(first, ".") {
		if strings.EqualFold(first, f.LinuxHost()) || strings.EqualFold(first, f.Cfg.RegistryHost()) {
			if modOwner, after, ok := strings.Cut(rest, "/"); ok && strings.EqualFold(modOwner, ownerName) {
				repo, _, _ := strings.Cut(after, "/")
				return repo
			}
		}
	}
	return first
}

// defaultRepoForName returns the owner's repository matching pkgName's default
// naming convention, if any. Used when creating a brand-new package.
func (f *Forge) defaultRepoForName(ctx context.Context, owner *store.User, name string) *store.Repo {
	repoName := f.packageRepoName(owner.Name, name)
	if repoName == "" {
		return nil
	}
	r, err := f.Store.RepoByName(ctx, owner.Name, repoName)
	if err != nil {
		return nil
	}
	return r
}

// PackageRepo returns the repository package p is explicitly linked to, if any.
func (f *Forge) PackageRepo(ctx context.Context, p *store.Package) *store.Repo {
	if p == nil || p.RepoID <= 0 {
		return nil
	}
	r, err := f.Store.RepoByID(ctx, p.RepoID)
	if err != nil || r.OwnerID != p.OwnerID {
		return nil
	}
	return r
}

// ciCanCreatePackage reports whether a running non-fork CI job may create a
// brand-new package (when no package or repository of that name exists yet).
// Container images prefixed with "<repo>-" (e.g. frg-runner for repo frg) are
// permitted so a repo's pipeline can publish companion images on its first run
// without allowing arbitrary namespace squatting; other names can be pushed
// once linked to the repository.
func ciCanCreatePackage(a PkgActor, owner *store.User, typ, name string) bool {
	if a.JobRepo == nil || a.JobFork || a.JobRepo.OwnerID != owner.ID {
		return false
	}
	return typ == store.PkgContainer && strings.HasPrefix(strings.ToLower(name), strings.ToLower(a.JobRepo.Name)+"-")
}

// EnsurePackage returns the package (owner, typ, name), creating it on first
// use. A newly created package is linked to the matching repository by name if
// one exists, or to the pushing CI job's repository when ciCanCreatePackage
// allows it; otherwise it starts unlinked (private to owner).
func (f *Forge) EnsurePackage(ctx context.Context, a PkgActor, owner *store.User, typ, name string) (*store.Package, error) {
	var repoID int64
	if r := f.defaultRepoForName(ctx, owner, name); r != nil {
		repoID = r.ID
	} else if ciCanCreatePackage(a, owner, typ, name) {
		repoID = a.JobRepo.ID
	}
	return f.Store.EnsurePackageWithRepo(ctx, owner.ID, typ, name, repoID)
}

// LinkPackageRepo links package p to owner/repoName, or unlinks it when
// repoName is empty. The caller must have admin access on the package and (when
// linking) admin access on the target repository, which must belong to owner.
func (f *Forge) LinkPackageRepo(ctx context.Context, actor, owner *store.User, p *store.Package, repoName string) (*store.Repo, error) {
	if actor == nil || actor.Suspended || owner == nil || p == nil || p.OwnerID != owner.ID {
		return nil, ErrForbidden
	}
	if actor.Grant != nil && !actor.Grant.Allows(store.ScopePackages, store.AccessWrite) {
		return nil, ErrForbidden
	}
	if f.PackageAccessFor(ctx, PkgActor{User: actor}, owner, p) < store.AccessAdmin {
		return nil, ErrForbidden
	}
	repoName = strings.TrimSpace(repoName)
	if repoName == "" {
		if err := f.Store.SetPackageRepo(ctx, p.ID, 0); err != nil {
			return nil, err
		}
		p.RepoID = 0
		f.AuditEvent(ctx, actor, "package.unlink", p.FullName(), "ok", "", "type="+p.Type)
		return nil, nil
	}
	if o, n, ok := strings.Cut(strings.Trim(repoName, "/"), "/"); ok {
		if !strings.EqualFold(o, owner.Name) {
			return nil, fmt.Errorf("package can only be linked to a repository owned by %s", owner.Name)
		}
		repoName = n
	}
	r, err := f.Store.RepoByName(ctx, owner.Name, repoName)
	if err != nil {
		return nil, err
	}
	lvl := f.AccessLevel(ctx, actor, r)
	if r.OwnerID != owner.ID || lvl < store.AccessRead {
		return nil, store.ErrNotFound
	}
	if lvl < store.AccessAdmin {
		return nil, ErrForbidden
	}
	if err := f.Store.SetPackageRepo(ctx, p.ID, r.ID); err != nil {
		return nil, err
	}
	p.RepoID = r.ID
	f.AuditEvent(ctx, actor, "package.link", p.FullName(), "ok", "", "type="+p.Type+" repo="+r.FullName())
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "package", actor.Name+" linked package "+p.FullName())
	return r, nil
}

// LinkableRepos lists repositories owned by owner that actor can link packages to.
func (f *Forge) LinkableRepos(ctx context.Context, actor, owner *store.User) ([]*store.Repo, error) {
	if actor == nil || owner == nil {
		return nil, nil
	}
	rs, err := f.VisibleRepos(ctx, actor)
	if err != nil {
		return nil, err
	}
	var out []*store.Repo
	for _, r := range rs {
		if r.OwnerID == owner.ID && f.AccessLevel(ctx, actor, r) >= store.AccessAdmin {
			out = append(out, r)
		}
	}
	return out, nil
}

func hostOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil {
			return strings.ToLower(u.Hostname())
		}
		return ""
	}
	if h, _, err := net.SplitHostPort(raw); err == nil {
		return strings.ToLower(h)
	}
	return strings.ToLower(raw)
}

func parseSourceRepoURL(raw string) (host, owner, repo string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", "", false
	}
	var path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", "", false
		}
		host = strings.ToLower(u.Hostname())
		path = u.Path
	} else if at := strings.IndexByte(raw, '@'); at >= 0 {
		rest := raw[at+1:]
		h, p, has := strings.Cut(rest, ":")
		if !has {
			return "", "", "", false
		}
		host = strings.ToLower(h)
		path = p
	} else {
		return "", "", "", false
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	o, r, has := strings.Cut(path, "/")
	if !has || o == "" || r == "" || strings.Contains(r, "/") {
		return "", "", "", false
	}
	return host, o, r, true
}

// AutoLinkOCIContainer links a newly created, unlinked container package to
// the repository referenced by its OCI org.opencontainers.image.source
// label/annotation when the URL points to a repository on this server owned by
// owner and actor has admin access to both the package and target repository
// (or is a non-fork CI job for that exact repository).
func (f *Forge) AutoLinkOCIContainer(ctx context.Context, a PkgActor, owner *store.User, p *store.Package, sourceURL string, extraHosts ...string) *store.Repo {
	if p == nil || p.RepoID > 0 || owner == nil || sourceURL == "" {
		return nil
	}
	srcHost, srcOwner, srcRepo, ok := parseSourceRepoURL(sourceURL)
	if !ok || !strings.EqualFold(srcOwner, owner.Name) {
		return nil
	}
	cands := []string{f.Cfg.HTTP.PublicURL, f.Cfg.RegistryHost()}
	hasConfiguredHost := hostOf(cands[0]) != "" || hostOf(cands[1]) != ""
	if !hasConfiguredHost {
		cands = append(cands, extraHosts...)
	}
	matchedHost := false
	for _, cand := range cands {
		if h := hostOf(cand); h != "" && h == srcHost {
			matchedHost = true
			break
		}
	}
	if !matchedHost {
		return nil
	}
	r, err := f.Store.RepoByName(ctx, owner.Name, srcRepo)
	if err != nil || r.OwnerID != owner.ID {
		return nil
	}
	var allowed bool
	switch {
	case a.JobRepo != nil:
		allowed = !a.JobFork && a.JobRepo.ID == r.ID
	case a.User != nil:
		if !a.User.Suspended &&
			f.AccessLevel(ctx, a.User, r) >= store.AccessAdmin &&
			f.PackageAccessFor(ctx, a, owner, p) >= store.AccessAdmin {
			allowed = true
		}
	}
	if !allowed {
		return nil
	}
	if err := f.Store.SetPackageRepo(ctx, p.ID, r.ID); err != nil {
		return nil
	}
	p.RepoID = r.ID
	f.AuditEvent(ctx, a.User, "package.autolink", p.FullName(), "ok", "", "repo="+r.FullName())
	return r
}

// CanStagePackageUpload performs an inexpensive pre-staging authorization
// check before the server streams large package uploads to disk or parses
// untrusted archive headers. It verifies that a has write capability in owner's
// namespace (or a non-fork CI job for a repo owned by owner). Per-package
// authorization is still enforced again on commit once the package name is known.
func (f *Forge) CanStagePackageUpload(ctx context.Context, a PkgActor, owner *store.User) bool {
	if a.JobRepo != nil {
		return !a.JobFork && a.JobRepo.OwnerID == owner.ID
	}
	u := a.User
	if u == nil || u.Suspended {
		return false
	}
	if u.Grant != nil && !u.Grant.Allows(store.ScopePackages, store.AccessWrite) {
		return false
	}
	if u.SiteAdmin() && (u.Grant == nil || len(u.Grant.Repos) == 0 || u.Grant.CoversOwner(owner.Name)) {
		return true
	}
	if u.ID == owner.ID && (u.Grant == nil || u.Grant.CoversOwner(owner.Name)) {
		return true
	}
	if owner.IsOrg {
		if role, err := f.Store.OrgRole(ctx, owner.ID, u.ID); err == nil && (role == "owner" || role == "member") {
			if u.Grant == nil || u.Grant.CoversOwner(owner.Name) {
				return true
			}
		}
	}
	// Collaborators with write access to any repository owned by owner may upload
	// linked packages for that repository.
	repos, err := f.Store.VisibleRepos(ctx, u)
	if err != nil {
		return false
	}
	for _, r := range repos {
		if r.OwnerID == owner.ID && f.AccessLevel(ctx, u, r) >= store.AccessWrite {
			return true
		}
	}
	return false
}

// PackageAccessFor is a's permission on an existing package p owned by owner.
func (f *Forge) PackageAccessFor(ctx context.Context, a PkgActor, owner *store.User, p *store.Package) store.Access {
	return f.packageAccessWithGrant(ctx, a, owner, f.PackageRepo(ctx, p))
}

// PackageAccess is a's permission on package (owner, typ, name). If the
// package already exists, its explicit repository link (repo_id) governs
// access; otherwise default name matching (or the pushing CI job's repository
// under the same owner when no other repository has that name) applies.
func (f *Forge) PackageAccess(ctx context.Context, a PkgActor, owner *store.User, typ, name string) store.Access {
	if typ != "" {
		if p, err := f.Store.PackageByName(ctx, owner.ID, typ, name); err == nil {
			return f.PackageAccessFor(ctx, a, owner, p)
		}
	}
	repo := f.defaultRepoForName(ctx, owner, name)
	if repo == nil && ciCanCreatePackage(a, owner, typ, name) {
		repo = a.JobRepo
	}
	return f.packageAccessWithGrant(ctx, a, owner, repo)
}

func (f *Forge) packageAccessWithGrant(ctx context.Context, a PkgActor, owner *store.User, repo *store.Repo) store.Access {
	if a.User != nil && (a.User.Suspended || a.User.IsOrg) {
		return store.AccessNone
	}
	if a.User != nil && a.User.Grant != nil {
		g := a.User.Grant
		// tokens: limited by the packages scope and their repositories, but
		// never worse than an anonymous client
		lvl := store.AccessNone
		if g.Allows(store.ScopePackages, store.AccessRead) && (repo != nil || g.CoversOwner(owner.Name)) {
			lvl = f.packageAccess(ctx, a, owner, repo)
			if !g.Allows(store.ScopePackages, store.AccessWrite) {
				lvl = min(lvl, store.AccessRead)
			} else if !g.Allows(store.ScopeAdmin, store.AccessAdmin) && !a.User.SiteAdmin() {
				// packages:write alone must never grant AccessAdmin (e.g. DeletePackage) on unlinked packages.
				lvl = min(lvl, store.AccessWrite)
			}
		}
		return max(lvl, f.packageAccess(ctx, PkgActor{}, owner, repo))
	}
	return f.packageAccess(ctx, a, owner, repo)
}

func (f *Forge) packageAccess(ctx context.Context, a PkgActor, owner *store.User, repo *store.Repo) store.Access {
	if a.JobRepo != nil {
		if repo != nil && repo.ID == a.JobRepo.ID {
			if a.JobFork {
				return store.AccessRead
			}
			return store.AccessWrite
		}
		a = PkgActor{} // other packages: like an anonymous client
	}
	if repo != nil {
		return f.AccessLevel(ctx, a.User, repo)
	}
	u := a.User
	switch {
	case u == nil:
		return store.AccessNone
	case u.SiteAdmin(), u.ID == owner.ID:
		return store.AccessAdmin
	case owner.IsOrg:
		switch role, _ := f.Store.OrgRole(ctx, owner.ID, u.ID); role {
		case "owner":
			return store.AccessAdmin
		case "member":
			return store.AccessWrite
		}
	}
	return store.AccessNone
}

// VisiblePackages lists the packages a can read, optionally of one owner.
func (f *Forge) VisiblePackages(ctx context.Context, a PkgActor, owner *store.User) ([]*store.Package, error) {
	var ownerID int64
	if owner != nil {
		ownerID = owner.ID
	}
	all, err := f.Store.Packages(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	owners := map[int64]*store.User{}
	var out []*store.Package
	for _, p := range all {
		o := owners[p.OwnerID]
		if o == nil {
			if o, err = f.Store.UserByID(ctx, p.OwnerID); err != nil {
				continue
			}
			owners[p.OwnerID] = o
		}
		if f.PackageAccessFor(ctx, a, o, p) >= store.AccessRead {
			out = append(out, p)
		}
	}
	return out, nil
}

// RepoPackages lists the packages linked to repository r.
func (f *Forge) RepoPackages(ctx context.Context, r *store.Repo) ([]*store.Package, error) {
	return f.Store.PackagesByRepo(ctx, r.ID)
}

// PackageEvent records activity on the linked repository, if there is one.
func (f *Forge) PackageEvent(ctx context.Context, p *store.Package, a PkgActor, msg string) {
	if r := f.PackageRepo(ctx, p); r != nil {
		f.Store.RecordEvent(ctx, r.ID, a.UserID(), "package", a.Name()+" "+msg)
	}
}

// ------------------------------------------------------------------ blobs

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// HashFile computes the sha256 digest and byte size of tmp, verifying expect
// if set. Unlike StoreBlob, it does not remove tmp.
func (f *Forge) HashFile(tmp, expect string) (digest string, size int64, err error) {
	fh, err := os.Open(tmp)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	size, err = io.Copy(h, fh)
	fh.Close()
	if err != nil {
		return "", 0, err
	}
	digest = "sha256:" + hex.EncodeToString(h.Sum(nil))
	if expect != "" && expect != digest {
		return "", 0, fmt.Errorf("%w: content is %s, expected %s", ErrDigestMismatch, digest, expect)
	}
	return digest, size, nil
}

// StoreBlob moves the finished file at tmp into the blob store, verifying its
// digest if expect is set. tmp is consumed either way.
func (f *Forge) StoreBlob(ctx context.Context, tmp, expect string) (digest string, size int64, err error) {
	defer os.Remove(tmp)
	digest, size, err = f.HashFile(tmp, expect)
	if err != nil {
		return "", 0, err
	}
	return digest, size, f.moveBlob(ctx, tmp, digest, size)
}

func (f *Forge) moveBlob(ctx context.Context, tmp, digest string, size int64) error {
	key := f.BlobKey(digest)
	if _, err := f.Objects.Stat(ctx, key); err != nil {
		if f.Objects.Backend() == "local" {
			dst := f.BlobPath(digest)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if err := os.Rename(tmp, dst); err != nil {
				return err
			}
		} else {
			fh, err := os.Open(tmp)
			if err != nil {
				return err
			}
			_, perr := f.Objects.Put(ctx, key, fh, size)
			fh.Close()
			if perr != nil {
				return perr
			}
		}
	}
	return f.Store.PutBlob(ctx, digest, size)
}

var (
	ErrDigestMismatch       = errors.New("digest mismatch")
	ErrPackageTooLarge      = errors.New("package blob exceeds server size limit")
	ErrPackageQuotaExceeded = errors.New("package storage quota exceeded")
)

// LockPackageCommit acquires the shared GC lock and the commit mutex so quota
// checks, blob placement, and metadata writes are atomic with respect to
// concurrent uploads and garbage collection.
func (f *Forge) LockPackageCommit() func() {
	f.pkgMu.RLock()
	f.pkgCommitMu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			f.pkgCommitMu.Unlock()
			f.pkgMu.RUnlock()
		})
	}
}

// PackageUsage reports an owner's package storage usage, effective quota and
// retention policy, and per-owner overrides.
type PackageUsage struct {
	Owner                string `json:"owner"`
	UsedBytes            int64  `json:"used_bytes"`
	LimitBytes           int64  `json:"limit_bytes"`
	KeepDays             int    `json:"keep_days"`
	KeepVersions         int    `json:"keep_versions"`
	OverrideMaxBytes     int64  `json:"override_max_bytes"`
	OverrideKeepDays     int    `json:"override_keep_days"`
	OverrideKeepVersions int    `json:"override_keep_versions"`
	ServerUsedBytes      int64  `json:"server_used_bytes,omitempty"`
	ServerLimitBytes     int64  `json:"server_limit_bytes,omitempty"`
}

// CanViewOwnerPackages reports whether actor may view owner's package storage
// usage and retention settings.
func (f *Forge) CanViewOwnerPackages(ctx context.Context, actor, owner *store.User) bool {
	if actor == nil || owner == nil || !actor.Grant.CoversOwner(owner.Name) {
		return false
	}
	if actor.SiteAdmin() || actor.ID == owner.ID {
		return true
	}
	return owner.IsOrg && f.CanViewOrg(ctx, actor, owner)
}

func (f *Forge) resolveOwnerPackagePolicy(raw store.OwnerPackageSettings) (maxBytes int64, keepDays, keepVersions int) {
	maxBytes = f.Cfg.Packages.MaxOwnerBytes
	if raw.MaxBytes >= 0 {
		maxBytes = raw.MaxBytes
	}
	keepDays = f.Cfg.Packages.KeepDays
	if raw.KeepDays >= 0 {
		keepDays = raw.KeepDays
	}
	keepVersions = f.Cfg.Packages.KeepVersions
	if raw.KeepVersions >= 0 {
		keepVersions = raw.KeepVersions
	}
	return maxBytes, keepDays, keepVersions
}

func (f *Forge) effectiveOwnerPackagePolicy(ctx context.Context, ownerID int64) (maxBytes int64, keepDays, keepVersions int, raw store.OwnerPackageSettings, err error) {
	raw, err = f.Store.OwnerPackageSettings(ctx, ownerID)
	if err != nil {
		return 0, 0, 0, store.DefaultOwnerPackageSettings(), err
	}
	maxBytes, keepDays, keepVersions = f.resolveOwnerPackagePolicy(raw)
	return maxBytes, keepDays, keepVersions, raw, nil
}

// PackageUsage returns package storage consumption, effective quota/retention
// settings, and overrides for owner.
func (f *Forge) PackageUsage(ctx context.Context, actor, owner *store.User) (*PackageUsage, error) {
	if !f.CanViewOwnerPackages(ctx, actor, owner) {
		return nil, ErrForbidden
	}
	used, err := f.Store.OwnerPackageBytes(ctx, owner.ID)
	if err != nil {
		return nil, err
	}
	limit, keepDays, keepVersions, raw, err := f.effectiveOwnerPackagePolicy(ctx, owner.ID)
	if err != nil {
		return nil, err
	}
	out := &PackageUsage{
		Owner:                owner.Name,
		UsedBytes:            used,
		LimitBytes:           limit,
		KeepDays:             keepDays,
		KeepVersions:         keepVersions,
		OverrideMaxBytes:     raw.MaxBytes,
		OverrideKeepDays:     raw.KeepDays,
		OverrideKeepVersions: raw.KeepVersions,
	}
	if actor.SiteAdmin() {
		if srvUsed, err := f.Store.TotalPackageBytes(ctx); err == nil {
			out.ServerUsedBytes = srvUsed
		}
		out.ServerLimitBytes = f.Cfg.Packages.MaxTotalBytes
	}
	return out, nil
}

// ServerPackageUsage returns server-wide package storage consumption and limit
// (site admin only).
func (f *Forge) ServerPackageUsage(ctx context.Context, actor *store.User) (used, limit int64, err error) {
	if err := requireAdmin(actor); err != nil {
		return 0, 0, err
	}
	if actor.Grant != nil && len(actor.Grant.Repos) > 0 {
		return 0, 0, ErrForbidden
	}
	used, err = f.Store.TotalPackageBytes(ctx)
	return used, f.Cfg.Packages.MaxTotalBytes, err
}

// SetOwnerPackageSettings configures per-owner package quota and retention
// overrides (site admin only). Values of -1 inherit the server default;
// 0 means unlimited / keep forever.
func (f *Forge) SetOwnerPackageSettings(ctx context.Context, actor, owner *store.User, st store.OwnerPackageSettings) error {
	if err := requireAdmin(actor); err != nil {
		return err
	}
	if actor.Grant != nil && len(actor.Grant.Repos) > 0 {
		return ErrForbidden
	}
	if st.MaxBytes < -1 || st.KeepDays < -1 || st.KeepVersions < -1 {
		return fmt.Errorf("quota and retention values must be -1 (server default), 0 (unlimited), or positive")
	}
	if err := f.Store.SetOwnerPackageSettings(ctx, owner.ID, st); err != nil {
		return err
	}
	f.audited(ctx, actor, "package.settings", owner.Name, "max_bytes=%d keep_days=%d keep_versions=%d", st.MaxBytes, st.KeepDays, st.KeepVersions)
	return nil
}

func formatByteLimit(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// checkPackageQuotaLocked enforces server-wide and per-owner storage quotas.
// Caller must hold LockPackageCommit.
func (f *Forge) checkPackageQuotaLocked(ctx context.Context, ownerID int64, digest string, size int64, replacedDigest string, replacedSize int64) error {
	ownerLimit, _, _, _, err := f.effectiveOwnerPackagePolicy(ctx, ownerID)
	if err != nil {
		return err
	}
	totalLimit := f.Cfg.Packages.MaxTotalBytes
	if ownerLimit <= 0 && totalLimit <= 0 {
		return nil
	}
	if totalLimit > 0 {
		if _, err := f.Store.BlobSize(ctx, digest); errors.Is(err, store.ErrNotFound) {
			totalUsed, err := f.Store.TotalPackageBytes(ctx)
			if err != nil {
				return err
			}
			if totalUsed+size > totalLimit {
				return fmt.Errorf("%w: server package storage limit (%s) exceeded", ErrPackageQuotaExceeded, formatByteLimit(totalLimit))
			}
		} else if err != nil {
			return err
		}
	}
	if ownerLimit > 0 {
		owned, err := f.Store.OwnerHasBlob(ctx, ownerID, digest)
		if err != nil {
			return err
		}
		if !owned {
			ownerUsed, err := f.Store.OwnerPackageBytes(ctx, ownerID)
			if err != nil {
				return err
			}
			if replacedDigest != "" && replacedDigest != digest && replacedSize > 0 {
				if refs, err := f.Store.OwnerBlobRefCount(ctx, ownerID, replacedDigest); err == nil && refs <= 1 {
					ownerUsed = max(0, ownerUsed-replacedSize)
				}
			}
			if ownerUsed+size > ownerLimit {
				return fmt.Errorf("%w: owner package storage limit (%s) exceeded", ErrPackageQuotaExceeded, formatByteLimit(ownerLimit))
			}
		}
	}
	return nil
}

// CommitBlobLocked enforces quotas and moves tmp into the blob store.
// Caller must hold LockPackageCommit. tmp is consumed either way.
func (f *Forge) CommitBlobLocked(ctx context.Context, ownerID int64, tmp, digest string, size int64, replacedDigest string, replacedSize int64) error {
	defer os.Remove(tmp)
	if err := f.checkPackageQuotaLocked(ctx, ownerID, digest, size, replacedDigest, replacedSize); err != nil {
		return err
	}
	return f.moveBlob(ctx, tmp, digest, size)
}

// CommitOCIBlob hashes tmp, enforces quotas, stores the blob, and links it to pkgID.
// tmp is consumed either way.
func (f *Forge) CommitOCIBlob(ctx context.Context, ownerID, pkgID int64, tmp, expect string) (digest string, size int64, err error) {
	digest, size, err = f.HashFile(tmp, expect)
	if err != nil {
		os.Remove(tmp)
		return "", 0, err
	}
	unlock := f.LockPackageCommit()
	defer unlock()
	if err := f.CommitBlobLocked(ctx, ownerID, tmp, digest, size, "", 0); err != nil {
		return "", 0, err
	}
	if err := f.Store.LinkBlob(ctx, pkgID, digest); err != nil {
		return "", 0, err
	}
	return digest, size, nil
}

// MountOCIBlob links an existing blob into pkgID after checking owner quota.
func (f *Forge) MountOCIBlob(ctx context.Context, ownerID, pkgID int64, digest string) error {
	unlock := f.LockPackageCommit()
	defer unlock()
	size, ok := f.BlobAvailable(ctx, digest)
	if !ok {
		return ErrNotFound
	}
	if err := f.checkPackageQuotaLocked(ctx, ownerID, digest, size, "", 0); err != nil {
		return err
	}
	return f.Store.LinkBlob(ctx, pkgID, digest)
}

// CommitOCIManifestLocked stores a validated OCI manifest blob and records its
// manifest metadata and blob link. Caller must hold LockPackageCommit.
func (f *Forge) CommitOCIManifestLocked(ctx context.Context, ownerID int64, body []byte, m *store.Manifest) error {
	if err := f.checkPackageQuotaLocked(ctx, ownerID, m.Digest, m.Size, "", 0); err != nil {
		return err
	}
	if _, err := f.Objects.Stat(ctx, f.BlobKey(m.Digest)); err != nil {
		tmp := f.UploadPath("manifest-" + newID())
		if err := os.MkdirAll(filepath.Dir(tmp), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(tmp, body, 0o644); err != nil {
			return err
		}
		if err := f.moveBlob(ctx, tmp, m.Digest, m.Size); err != nil {
			os.Remove(tmp)
			return err
		}
		os.Remove(tmp)
	} else if err := f.Store.PutBlob(ctx, m.Digest, m.Size); err != nil {
		return err
	}
	if err := f.Store.PutManifest(ctx, m); err != nil {
		return err
	}
	return f.Store.LinkBlob(ctx, m.PackageID, m.Digest)
}

// UploadGeneric ingests a generic package file with quota enforcement.
func (f *Forge) UploadGeneric(ctx context.Context, actor PkgActor, owner *store.User, name, ver, filename string, body io.Reader, replace bool) (*store.PkgFile, *store.Package, error) {
	if f.PackageAccess(ctx, actor, owner, store.PkgGeneric, name) < store.AccessWrite {
		return nil, nil, ErrForbidden
	}
	if !replace {
		if existingPkg, err := f.Store.PackageByName(ctx, owner.ID, store.PkgGeneric, name); err == nil {
			if _, err := f.Store.File(ctx, existingPkg.ID, ver, filename); err == nil {
				return nil, nil, fmt.Errorf("%w: %s %s/%s; delete it first", store.ErrExists, existingPkg.FullName(), ver, filename)
			}
		}
	}
	tmp, _, err := f.StageBlob(body)
	if err != nil {
		return nil, nil, err
	}
	digest, size, err := f.HashFile(tmp, "")
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}

	unlock := f.LockPackageCommit()
	defer unlock()
	p, err := f.EnsurePackage(ctx, actor, owner, store.PkgGeneric, name)
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}
	var replacedDigest string
	var replacedSize int64
	if old, err := f.Store.File(ctx, p.ID, ver, filename); err == nil {
		if !replace {
			os.Remove(tmp)
			return nil, nil, fmt.Errorf("%w: %s %s/%s; delete it first", store.ErrExists, p.FullName(), ver, filename)
		}
		replacedDigest, replacedSize = old.Digest, old.Size
	}
	if err := f.CommitBlobLocked(ctx, owner.ID, tmp, digest, size, replacedDigest, replacedSize); err != nil {
		return nil, nil, err
	}
	pf := &store.PkgFile{PackageID: p.ID, Version: ver, Filename: filename, Digest: digest, Size: size, Creator: actor.Name()}
	addFn := f.Store.AddFile
	if replace {
		addFn = f.Store.UpsertFile
	}
	if err := addFn(ctx, pf); err != nil {
		if errors.Is(err, store.ErrExists) {
			return nil, nil, fmt.Errorf("%w: %s %s/%s; delete it first", store.ErrExists, p.FullName(), ver, filename)
		}
		return nil, nil, err
	}
	f.PackageEvent(ctx, p, actor, fmt.Sprintf("published %s %s/%s", p.FullName(), ver, filename))
	return pf, p, nil
}

// Referrers lists OCI referrer manifests attached to subjectDigest in pkgID,
// optionally filtered by artifactType.
func (f *Forge) Referrers(ctx context.Context, pkgID int64, subjectDigest, artifactType string) ([]*store.Manifest, error) {
	return f.Store.Referrers(ctx, pkgID, subjectDigest, artifactType)
}

// PackageReferrers lists all OCI referrer manifests in pkgID.
func (f *Forge) PackageReferrers(ctx context.Context, pkgID int64) ([]*store.Manifest, error) {
	return f.Store.PackageReferrers(ctx, pkgID)
}

// PackageMaxBytes returns the configured per-blob upload limit (0 = unlimited).
func (f *Forge) PackageMaxBytes() int64 {
	if f.Cfg.Packages.MaxBlobMB <= 0 {
		return 0
	}
	return int64(f.Cfg.Packages.MaxBlobMB) << 20
}

// StageBlob streams r into a temporary upload file without holding pkgMu,
// enforcing the configured per-blob size limit.
func (f *Forge) StageBlob(r io.Reader) (string, int64, error) {
	return f.stage(r, f.PackageMaxBytes())
}

// stage is StageBlob for at most limit bytes, 0 = no limit.
func (f *Forge) stage(r io.Reader, limit int64) (string, int64, error) {
	tmp := f.UploadPath("put-" + newID())
	if err := os.MkdirAll(filepath.Dir(tmp), 0o755); err != nil {
		return "", 0, err
	}
	fh, err := os.Create(tmp)
	if err != nil {
		return "", 0, err
	}
	src := r
	if limit > 0 {
		src = io.LimitReader(r, limit+1)
	}
	n, err := io.Copy(fh, src)
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return "", 0, err
	}
	if limit > 0 && n > limit {
		os.Remove(tmp)
		return "", 0, fmt.Errorf("%w (%d MB)", ErrPackageTooLarge, limit>>20)
	}
	return tmp, n, nil
}

// IngestBlob streams r into the blob store.
func (f *Forge) IngestBlob(ctx context.Context, r io.Reader, expect string) (string, int64, error) {
	tmp, _, err := f.StageBlob(r)
	if err != nil {
		return "", 0, err
	}
	return f.StoreBlob(ctx, tmp, expect)
}

// BlobAvailable: the blob row exists and its object is in storage.
func (f *Forge) BlobAvailable(ctx context.Context, digest string) (int64, bool) {
	size, err := f.Store.BlobSize(ctx, digest)
	if err != nil {
		return 0, false
	}
	if _, err := f.Objects.Stat(ctx, f.BlobKey(digest)); err != nil {
		return 0, false
	}
	return size, true
}

const maxOwnerPendingUploads = 32

// StartUpload opens a chunked upload session for package p, enforcing per-owner
// concurrent upload session limits to prevent quota bypass and disk exhaustion.
func (f *Forge) StartUpload(ctx context.Context, p *store.Package) (string, error) {
	if count, _, err := f.Store.OwnerPendingUploadStats(ctx, p.OwnerID); err == nil && count >= maxOwnerPendingUploads {
		return "", fmt.Errorf("%w: too many active upload sessions (%d)", ErrPackageQuotaExceeded, maxOwnerPendingUploads)
	}
	id := newID()
	if err := os.MkdirAll(f.pkgDir("uploads"), 0o750); err != nil {
		return "", err
	}
	if err := os.WriteFile(f.UploadPath(id), nil, 0o600); err != nil {
		return "", err
	}
	return id, f.Store.CreateUpload(ctx, id, p.ID)
}

type uploadLock struct {
	mu   sync.Mutex
	refs int
}

// LockUpload serializes operations on a single OCI upload session ID so
// concurrent PATCH/PUT/DELETE requests cannot corrupt the file or u.Size.
func (f *Forge) LockUpload(id string) func() {
	f.uploadMu.Lock()
	if f.uploadLocks == nil {
		f.uploadLocks = map[string]*uploadLock{}
	}
	ul := f.uploadLocks[id]
	if ul == nil {
		ul = &uploadLock{}
		f.uploadLocks[id] = ul
	}
	ul.refs++
	f.uploadMu.Unlock()

	ul.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			ul.mu.Unlock()
			f.uploadMu.Lock()
			ul.refs--
			if ul.refs == 0 {
				delete(f.uploadLocks, id)
			}
			f.uploadMu.Unlock()
		})
	}
}

// AppendUpload appends r to the session and returns the new total size,
// enforcing per-blob limits as well as owner and server-wide storage quotas
// (counting pending chunked uploads so unfinalized sessions cannot bypass quotas).
func (f *Forge) AppendUpload(ctx context.Context, u *store.Upload, r io.Reader) (int64, error) {
	fh, err := os.OpenFile(f.UploadPath(u.ID), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return 0, err
	}
	cur := u.Size
	if st, serr := fh.Stat(); serr == nil {
		cur = st.Size()
	}
	limit := f.PackageMaxBytes()
	// Compute remaining quota budget across owner and server-wide limits.
	var quotaRem int64 = -1 // -1 means unbounded
	if pkg, perr := f.Store.PackageByID(ctx, u.PackageID); perr == nil {
		if ownerLimit, _, _, _, qerr := f.effectiveOwnerPackagePolicy(ctx, pkg.OwnerID); qerr == nil && ownerLimit > 0 {
			used, _ := f.Store.OwnerPackageBytes(ctx, pkg.OwnerID)
			_, pending, _ := f.Store.OwnerPendingUploadStats(ctx, pkg.OwnerID)
			remOwner := ownerLimit - (used + pending)
			if remOwner < 0 {
				remOwner = 0
			}
			quotaRem = remOwner
		}
	}
	if totalLimit := f.Cfg.Packages.MaxTotalBytes; totalLimit > 0 {
		used, _ := f.Store.TotalPackageBytes(ctx)
		pending, _ := f.Store.TotalPendingUploadBytes(ctx)
		remTotal := totalLimit - (used + pending)
		if remTotal < 0 {
			remTotal = 0
		}
		if quotaRem < 0 || remTotal < quotaRem {
			quotaRem = remTotal
		}
	}

	// Effective max bytes allowed in this PATCH call.
	var maxWrite int64 = -1
	quotaHit := false
	if limit > 0 {
		maxWrite = limit - cur
		if maxWrite < 0 {
			maxWrite = 0
		}
	}
	if quotaRem >= 0 && (maxWrite < 0 || quotaRem < maxWrite) {
		maxWrite = quotaRem
		quotaHit = true
	}

	if maxWrite == 0 {
		var buf [1]byte
		if n, _ := r.Read(buf[:]); n > 0 {
			fh.Close()
			if quotaHit {
				return cur, fmt.Errorf("%w: pending upload exceeds storage quota", ErrPackageQuotaExceeded)
			}
			return cur, fmt.Errorf("%w (%d MB)", ErrPackageTooLarge, f.Cfg.Packages.MaxBlobMB)
		}
		fh.Close()
		u.Size = cur
		return cur, nil
	}
	src := r
	if maxWrite > 0 {
		src = io.LimitReader(r, maxWrite+1)
	}
	n, err := io.Copy(fh, src)
	if maxWrite > 0 && n > maxWrite {
		fh.Truncate(cur)
		fh.Close()
		u.Size = cur
		if quotaHit {
			return cur, fmt.Errorf("%w: pending upload exceeds storage quota", ErrPackageQuotaExceeded)
		}
		return cur, fmt.Errorf("%w (%d MB)", ErrPackageTooLarge, f.Cfg.Packages.MaxBlobMB)
	}
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	u.Size = cur + n
	f.Store.SetUploadSize(ctx, u.ID, u.Size)
	return u.Size, err
}

// FinishUpload verifies, checks quotas, stores the upload, and links it to its package.
func (f *Forge) FinishUpload(ctx context.Context, ownerID int64, u *store.Upload, digest string) error {
	path := f.UploadPath(u.ID)
	got, size, err := f.HashFile(path, digest)
	if err != nil {
		os.Remove(path)
		f.Store.DeleteUpload(ctx, u.ID)
		return err
	}
	unlock := f.LockPackageCommit()
	defer unlock()
	err = f.CommitBlobLocked(ctx, ownerID, path, got, size, "", 0)
	f.Store.DeleteUpload(ctx, u.ID)
	if err != nil {
		return err
	}
	return f.Store.LinkBlob(ctx, u.PackageID, got)
}

func (f *Forge) CancelUpload(ctx context.Context, u *store.Upload) {
	os.Remove(f.UploadPath(u.ID))
	f.Store.DeleteUpload(ctx, u.ID)
}

// LockPackages is held (shared) while content is being added, so garbage
// collection never deletes a blob between its upload and its reference.
func (f *Forge) LockPackages() func() {
	f.pkgMu.RLock()
	return f.pkgMu.RUnlock
}

// ------------------------------------------------------------------ deletes

func (f *Forge) DeletePackage(ctx context.Context, a PkgActor, owner *store.User, p *store.Package) error {
	if f.PackageAccessFor(ctx, a, owner, p) < store.AccessAdmin {
		return ErrForbidden
	}
	if err := f.Store.DeletePackage(ctx, p.ID); err != nil {
		return err
	}
	f.PackageEvent(ctx, p, a, "deleted package "+p.FullName())
	return nil
}

// DeletePackageVersion removes a container tag, or a generic version (or one
// of its files if file is set).
func (f *Forge) DeletePackageVersion(ctx context.Context, a PkgActor, owner *store.User, p *store.Package, version, file string) error {
	if f.PackageAccessFor(ctx, a, owner, p) < store.AccessWrite {
		return ErrForbidden
	}
	var err error
	what := p.FullName() + ":" + version
	switch p.Type {
	case store.PkgContainer:
		if ValidDigest(version) {
			err = f.Store.DeleteManifest(ctx, p.ID, version)
			what = p.FullName() + "@" + version
		} else {
			err = f.Store.DeleteTag(ctx, p.ID, version)
		}
	case store.PkgDebian, store.PkgRPM, store.PkgAlpine:
		err = f.Store.DeleteLinuxFiles(ctx, p.ID, version, file)
		if file != "" {
			what += "/" + file
		}
	default:
		err = f.Store.DeleteFiles(ctx, p.ID, version, file)
		if file != "" {
			what += "/" + file
		}
		if err == nil && p.Type == store.PkgNPM {
			if rem, rerr := f.Store.FilesByVersion(ctx, p.ID, version); rerr == nil && len(rem) == 0 {
				_ = f.Store.DeleteDistTagsForVersion(ctx, p.ID, version)
			}
		}
	}
	if err != nil {
		return err
	}
	f.PackageEvent(ctx, p, a, "deleted "+what)
	return nil
}

// ------------------------------------------------------------------ GC

type GCStats struct {
	Blobs, Bytes, Links, Uploads, Packages, Referrers int64
}

// PackageGCGrace protects content that is still being pushed: blobs and links
// younger than this are never collected.
var PackageGCGrace = time.Hour

// AdminGCPackages runs package garbage collection (site admin only).
func (f *Forge) AdminGCPackages(ctx context.Context, actor *store.User) (GCStats, error) {
	if err := requireAdmin(actor); err != nil {
		return GCStats{}, err
	}
	if actor.Grant != nil && len(actor.Grant.Repos) > 0 {
		return GCStats{}, ErrForbidden
	}
	return f.GCPackages(ctx)
}

// GCPackages deletes orphaned referrers, blobs no package references,
// abandoned uploads and empty packages. Untagged non-referrer manifests are
// kept (pullable by digest) until deleted explicitly or expired by retention.
func (f *Forge) GCPackages(ctx context.Context) (GCStats, error) {
	f.pkgMu.Lock()
	defer f.pkgMu.Unlock()
	var st GCStats
	cutoff := time.Now().Add(-PackageGCGrace)

	// orphaned OCI referrers whose subject manifest is gone
	orphans, err := f.Store.DeleteOrphanReferrers(ctx, cutoff)
	if err != nil {
		return st, err
	}
	st.Referrers = orphans

	// abandoned upload sessions
	stale, err := f.Store.StaleUploads(ctx, time.Now().Add(-24*time.Hour))
	if err != nil {
		return st, err
	}
	for _, id := range stale {
		os.Remove(f.UploadPath(id))
		f.Store.DeleteUpload(ctx, id)
		st.Uploads++
	}
	if ents, err := os.ReadDir(f.pkgDir("uploads")); err == nil {
		for _, e := range ents {
			info, err := e.Info()
			if err != nil || info.ModTime().After(cutoff) || f.Store.UploadExists(ctx, e.Name()) {
				continue
			}
			os.Remove(f.UploadPath(e.Name()))
		}
	}

	gs, err := f.Store.LoadGCState(ctx)
	if err != nil {
		return st, err
	}
	live := map[string]bool{}
	for d := range gs.Referenced {
		live[d] = true
	}
	for _, l := range gs.Links {
		if !gs.Referenced[l.Digest] && l.CreatedAt.Before(cutoff) {
			f.Store.UnlinkBlob(ctx, l.PackageID, l.Digest)
			st.Links++
			continue
		}
		live[l.Digest] = true
	}
	known := map[string]bool{}
	for _, b := range gs.Blobs {
		known[b.Digest] = true
		if live[b.Digest] || b.CreatedAt.After(cutoff) {
			continue
		}
		if info, err := f.Objects.Stat(ctx, f.BlobKey(b.Digest)); err == nil {
			st.Bytes += info.Size
		}
		_ = f.Objects.Delete(ctx, f.BlobKey(b.Digest))
		f.Store.DeleteBlobRow(ctx, b.Digest)
		st.Blobs++
	}
	// objects without a row (crash between write and insert)
	if f.Objects.Backend() == "local" {
		root := f.pkgDir("blobs", "sha256")
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			digest := "sha256:" + d.Name()
			if known[digest] || live[digest] {
				return nil
			}
			if info, err := d.Info(); err == nil && info.ModTime().Before(cutoff) {
				st.Bytes += info.Size()
				os.Remove(path)
				st.Blobs++
			}
			return nil
		})
	} else if objs, err := f.Objects.List(ctx, "packages/blobs/sha256/"); err == nil {
		for _, o := range objs {
			parts := strings.Split(o.Key, "/")
			digest := "sha256:" + parts[len(parts)-1]
			if known[digest] || live[digest] {
				continue
			}
			if !o.ModTime.IsZero() && o.ModTime.Before(cutoff) {
				st.Bytes += o.Size
				_ = f.Objects.Delete(ctx, o.Key)
				st.Blobs++
			}
		}
	}
	st.Packages, _ = f.Store.DeleteEmptyPackages(ctx, cutoff)
	return st, nil
}

// AdminExpirePackages runs package retention immediately (site admin only).
func (f *Forge) AdminExpirePackages(ctx context.Context, actor *store.User) (int64, error) {
	if err := requireAdmin(actor); err != nil {
		return 0, err
	}
	if actor.Grant != nil && len(actor.Grant.Repos) > 0 {
		return 0, ErrForbidden
	}
	return f.ExpirePackages(ctx)
}

// ExpirePackages deletes package versions older than the effective KeepDays
// policy while preserving at least KeepVersions newest versions per package.
// Live OCI tags, child manifests of live indexes, and referrers of live
// manifests are never deleted. Unreferenced blobs are reclaimed by GCPackages.
func (f *Forge) ExpirePackages(ctx context.Context) (int64, error) {
	f.pkgMu.Lock()
	defer f.pkgMu.Unlock()

	overrides, err := f.Store.AllOwnerPackageSettings(ctx)
	if err != nil {
		return 0, err
	}
	pkgs, err := f.Store.Packages(ctx, 0)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, p := range pkgs {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		raw, ok := overrides[p.OwnerID]
		if !ok {
			raw = store.DefaultOwnerPackageSettings()
		}
		_, keepDays, keepVersions := f.resolveOwnerPackagePolicy(raw)
		if keepDays <= 0 {
			continue
		}
		cutoff := time.Now().AddDate(0, 0, -keepDays)
		var n int64
		switch p.Type {
		case store.PkgContainer:
			n, err = f.expireContainerPackage(ctx, p.ID, cutoff, keepVersions)
		case store.PkgDebian, store.PkgRPM, store.PkgAlpine:
			n, err = f.expireLinuxPackage(ctx, p.ID, cutoff, keepVersions)
		default:
			n, err = f.expireGenericPackage(ctx, p, cutoff, keepVersions)
		}
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

type versionStamp struct {
	version string
	newest  time.Time
}

func sortVersionStamps(byVer map[string]time.Time) []versionStamp {
	list := make([]versionStamp, 0, len(byVer))
	for v, t := range byVer {
		list = append(list, versionStamp{version: v, newest: t})
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].newest.Equal(list[j].newest) {
			return list[i].newest.After(list[j].newest)
		}
		return list[i].version > list[j].version
	})
	return list
}

func (f *Forge) expireGenericPackage(ctx context.Context, p *store.Package, cutoff time.Time, keepVersions int) (int64, error) {
	files, err := f.Store.Files(ctx, p.ID)
	if err != nil {
		return 0, err
	}
	byVer := map[string]time.Time{}
	for _, fl := range files {
		if fl.CreatedAt.After(byVer[fl.Version]) {
			byVer[fl.Version] = fl.CreatedAt
		}
	}
	versions := sortVersionStamps(byVer)
	var deleted int64
	for i, vs := range versions {
		if i < keepVersions || !vs.newest.Before(cutoff) {
			continue
		}
		if err := f.Store.DeleteFiles(ctx, p.ID, vs.version, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
			return deleted, err
		}
		if p.Type == store.PkgNPM {
			_ = f.Store.DeleteDistTagsForVersion(ctx, p.ID, vs.version)
		}
		deleted++
	}
	return deleted, nil
}

func (f *Forge) expireLinuxPackage(ctx context.Context, pkgID int64, cutoff time.Time, keepVersions int) (int64, error) {
	files, err := f.Store.LinuxFiles(ctx, pkgID)
	if err != nil {
		return 0, err
	}
	byVer := map[string]time.Time{}
	for _, fl := range files {
		if fl.CreatedAt.After(byVer[fl.Version]) {
			byVer[fl.Version] = fl.CreatedAt
		}
	}
	versions := sortVersionStamps(byVer)
	var deleted int64
	for i, vs := range versions {
		if i < keepVersions || !vs.newest.Before(cutoff) {
			continue
		}
		if err := f.Store.DeleteLinuxFiles(ctx, pkgID, vs.version, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

func (f *Forge) expireContainerPackage(ctx context.Context, pkgID int64, cutoff time.Time, keepVersions int) (int64, error) {
	tags, err := f.Store.Tags(ctx, pkgID)
	if err != nil {
		return 0, err
	}
	manifests, err := f.Store.Manifests(ctx, pkgID)
	if err != nil {
		return 0, err
	}
	byDigest := make(map[string]*store.Manifest, len(manifests))
	for _, m := range manifests {
		byDigest[m.Digest] = m
	}

	var deleted int64
	live := map[string]bool{}
	liveTagCount := 0
	for i, t := range tags {
		if i >= keepVersions && t.UpdatedAt.Before(cutoff) {
			if err := f.Store.DeleteTag(ctx, pkgID, t.Name); err != nil && !errors.Is(err, store.ErrNotFound) {
				return deleted, err
			}
			deleted++
			continue
		}
		live[t.Digest] = true
		liveTagCount++
	}

	// Preserve newest untagged root (non-referrer, non-child) manifests up to
	// remaining KeepVersions budget or if younger than cutoff.
	childOf := map[string]bool{}
	for _, m := range manifests {
		for _, r := range m.Refs {
			if byDigest[r] != nil {
				childOf[r] = true
			}
		}
	}
	remKeep := max(0, keepVersions-liveTagCount)
	untaggedRoots := 0
	for _, m := range manifests {
		if m.SubjectDigest != "" || live[m.Digest] || childOf[m.Digest] {
			continue
		}
		if untaggedRoots < remKeep || !m.CreatedAt.Before(cutoff) {
			live[m.Digest] = true
		}
		untaggedRoots++
	}

	// Transitively protect children of live manifests/indexes and referrers
	// attached to any live manifest.
	for changed := true; changed; {
		changed = false
		for d := range live {
			if m := byDigest[d]; m != nil {
				for _, r := range m.Refs {
					if byDigest[r] != nil && !live[r] {
						live[r] = true
						changed = true
					}
				}
			}
		}
		for _, m := range manifests {
			if m.SubjectDigest != "" && live[m.SubjectDigest] && !live[m.Digest] {
				live[m.Digest] = true
				changed = true
			}
		}
	}

	// Delete expired manifests that are no longer live.
	for _, m := range manifests {
		if live[m.Digest] {
			continue
		}
		if m.SubjectDigest != "" {
			// Delete referrer if it is older than cutoff OR its subject is
			// being expired in this pass.
			subjectExpiredHere := byDigest[m.SubjectDigest] != nil && !live[m.SubjectDigest]
			if !m.CreatedAt.Before(cutoff) && !subjectExpiredHere {
				continue
			}
		} else if !m.CreatedAt.Before(cutoff) {
			continue
		}
		if err := f.Store.DeleteManifest(ctx, pkgID, m.Digest); err != nil && !errors.Is(err, store.ErrNotFound) {
			return deleted, err
		}
		// Count untagged non-child root manifests (tagged ones were counted when the tag expired).
		if m.SubjectDigest == "" && !childOf[m.Digest] {
			deleted++
		}
	}
	return deleted, nil
}

// PackageGCLoop collects garbage hourly until ctx is done.
func (f *Forge) PackageGCLoop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			st, err := f.GCPackages(ctx)
			if err != nil {
				f.Log.Warn().Err(err).Msg("package gc failed")
			} else if st.Blobs+st.Uploads+st.Packages > 0 {
				f.Log.Info().Int64("blobs", st.Blobs).Int64("bytes", st.Bytes).Int64("uploads", st.Uploads).Int64("packages", st.Packages).Msg("package gc")
			}
		}
	}
}

// ImageSize is the total size of the content of manifest digest: the
// manifest, its config and layers, and for an index those of each platform
// (shared layers counted once).
func (f *Forge) ImageSize(ctx context.Context, p *store.Package, digest string) int64 {
	seen := map[string]bool{}
	var total int64
	var walk func(d string, depth int)
	walk = func(d string, depth int) {
		if seen[d] || depth > 3 {
			return
		}
		seen[d] = true
		m, err := f.Store.ManifestByDigest(ctx, p.ID, d)
		if err != nil {
			if n, err := f.Store.BlobSize(ctx, d); err == nil {
				total += n
			}
			return
		}
		total += m.Size
		for _, r := range m.Refs {
			walk(r, depth+1)
		}
	}
	walk(digest, 0)
	return total
}

// ImageKind describes a manifest: "image", or the platforms of a
// multi-platform index ("linux/amd64, linux/arm64"). Attestation manifests
// (platform unknown/unknown) are not platforms and are left out.
func (f *Forge) ImageKind(ctx context.Context, p *store.Package, digest string) string {
	m, err := f.Store.ManifestByDigest(ctx, p.ID, digest)
	if err != nil {
		return ""
	}
	if !strings.Contains(m.MediaType, "index") && !strings.Contains(m.MediaType, "list") {
		return "image"
	}
	rc, _, _, err := f.OpenBlob(ctx, digest)
	if err != nil {
		return "multi-platform"
	}
	b, err := io.ReadAll(io.LimitReader(rc, 4<<20))
	rc.Close()
	if err != nil {
		return "multi-platform"
	}
	var idx struct {
		Manifests []struct {
			Platform *struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
				Variant      string `json:"variant"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if json.Unmarshal(b, &idx) != nil {
		return "multi-platform"
	}
	var plats []string
	for _, c := range idx.Manifests {
		if c.Platform == nil || c.Platform.OS == "unknown" {
			continue
		}
		pl := c.Platform.OS + "/" + c.Platform.Architecture
		if c.Platform.Variant != "" {
			pl += "/" + c.Platform.Variant
		}
		plats = append(plats, pl)
	}
	if len(plats) == 0 {
		return "index"
	}
	return strings.Join(plats, ", ")
}

// ImageRef is how clients address a container package.
func (f *Forge) ImageRef(p *store.Package) string {
	return f.Cfg.RegistryHost() + "/" + strings.ToLower(p.FullName())
}

// GenericURL is the download URL of a generic package file.
func (f *Forge) GenericURL(p *store.Package, version, file string) string {
	return fmt.Sprintf("%s/api/packages/%s/generic/%s/%s/%s", f.Cfg.HTTP.PublicURL, p.Owner, p.Name, version, file)
}

// ResolvePackage finds owner/name for a, of type typ ("" = whichever exists;
// ambiguous if both do). Packages a can't read report ErrNotFound.
func (f *Forge) ResolvePackage(ctx context.Context, a PkgActor, full, typ string) (*store.Package, *store.User, store.Access, error) {
	ownerName, name, ok := strings.Cut(strings.Trim(full, "/"), "/")
	if !ok || name == "" {
		return nil, nil, 0, fmt.Errorf("package must be owner/name")
	}
	owner, err := f.Store.UserByName(ctx, ownerName)
	if err != nil {
		return nil, nil, 0, ErrNotFound
	}
	types := []string{
		store.PkgContainer, store.PkgGeneric,
		store.PkgDebian, store.PkgRPM, store.PkgAlpine,
		store.PkgNPM, store.PkgPyPI, store.PkgGo,
	}
	if typ != "" {
		types = []string{typ}
	}
	type match struct {
		pkg *store.Package
		acc store.Access
	}
	var found []match
	for _, t := range types {
		if p, err := f.Store.PackageByName(ctx, owner.ID, t, name); err == nil {
			if acc := f.PackageAccessFor(ctx, a, owner, p); acc >= store.AccessRead {
				found = append(found, match{pkg: p, acc: acc})
			}
		}
	}
	switch len(found) {
	case 0:
		return nil, nil, 0, ErrNotFound
	case 1:
		return found[0].pkg, owner, found[0].acc, nil
	}
	var names []string
	for _, m := range found {
		names = append(names, m.pkg.Type)
	}
	return nil, nil, 0, fmt.Errorf("multiple package types (%s) are named %s; pass --type", strings.Join(names, ", "), full)
}
