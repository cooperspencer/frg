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
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
)

var (
	osArchRe    = regexp.MustCompile(`^[a-z0-9_-]{1,32}/[a-z0-9_-]{1,32}$`)
	pathsHashRe = regexp.MustCompile(`^[a-f0-9]{16,64}$`)
)

// CacheUsage reports a repository's shared dependency cache usage and quota.
type CacheUsage struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
	Limit int64 `json:"limit"`
}

func (f *Forge) effectiveRepoCacheLimit(r *store.Repo) int64 {
	server := int64(f.Cfg.CI.MaxRepoCacheMB) << 20
	if r != nil && r.MaxCacheBytes > 0 {
		if server == 0 || r.MaxCacheBytes < server {
			return r.MaxCacheBytes
		}
	}
	return server
}

// JobCacheScope determines the isolated cache namespaces a job may read from
// and write to.
//
// Each repository has a non-reusable opaque scope token so deleting and
// recreating a repository (or purging caches) never reuses an older cache.
//
// Scope isolation:
//   - Protected branches and tags (by the rules of protected secrets) read and
//     write only "<repo>:protected".
//   - Unprotected branches, tags and same-repository pull requests read and
//     write only "<repo>:unprotected".
//   - Pull requests from forks read and write only "<repo>:fork-<pr>" so they
//     can neither read nor poison caches belonging to the target repository.
//   - A rerun of a run that started under protection after that protection was
//     removed skips caching so protection scopes are never mixed.
func (f *Forge) JobCacheScope(ctx context.Context, r *store.Repo, run *store.Run, spec *ci.JobSpec) (*ci.CacheScope, error) {
	if !spec.HasCaches() {
		return nil, nil
	}
	repoScope, err := f.Store.CacheScope(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	remote := f.Cfg.CICacheEnabled()
	if run.IsFork || spec.Fork {
		own := fmt.Sprintf("%s:fork-%d", repoScope, run.PRNumber)
		return &ci.CacheScope{Write: own, Read: []string{own}, Remote: remote}, nil
	}
	why, err := f.notProtected(ctx, r, run)
	if err != nil {
		return nil, err
	}
	if why == "" {
		prot := repoScope + ":protected"
		return &ci.CacheScope{Write: prot, Read: []string{prot}, Remote: remote}, nil
	}
	if run.Protected {
		return nil, nil
	}
	unprot := repoScope + ":unprotected"
	return &ci.CacheScope{Write: unprot, Read: []string{unprot}, Remote: remote}, nil
}

// PutSharedCacheOptions describes a runner's shared cache upload.
type PutSharedCacheOptions struct {
	OSArch         string
	PathsHash      string
	Key            string
	Compression    string // "zstd" (default) | "gzip"
	ExpireIn       string
	ExpectedSHA256 string
	Size           int64 // -1 if unknown
}

// GetSharedCache resolves and opens the best matching non-expired shared cache
// archive for a running job, enforcing the job's server-computed trust scope
// and architecture separation.
func (f *Forge) GetSharedCache(ctx context.Context, job *store.Job, osArch, pathsHash, primaryKey string, restoreKeys []string) (*store.CacheEntry, io.ReadCloser, error) {
	if !f.Cfg.CICacheEnabled() {
		return nil, nil, store.ErrNotFound
	}
	if !osArchRe.MatchString(osArch) || !pathsHashRe.MatchString(pathsHash) || !ci.ValidCacheKey(primaryKey) {
		return nil, nil, errors.New("invalid cache lookup parameters")
	}
	if len(restoreKeys) > ci.MaxCacheRestoreKeys {
		restoreKeys = restoreKeys[:ci.MaxCacheRestoreKeys]
	}
	for _, rk := range restoreKeys {
		if !ci.ValidCacheKey(rk) {
			return nil, nil, errors.New("invalid cache restore key")
		}
	}
	run, err := f.Store.RunByID(ctx, job.RunID)
	if err != nil {
		return nil, nil, err
	}
	repo, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return nil, nil, err
	}
	var spec ci.JobSpec
	if err := json.Unmarshal([]byte(job.Spec), &spec); err != nil {
		return nil, nil, err
	}
	scope, err := f.JobCacheScope(ctx, repo, run, &spec)
	if err != nil || scope == nil || len(scope.Read) == 0 {
		return nil, nil, store.ErrNotFound
	}
	entry, err := f.Store.LookupCache(ctx, repo.ID, scope.Read, osArch, pathsHash, primaryKey, restoreKeys, time.Now())
	if err != nil {
		return nil, nil, err
	}
	rc, _, err := f.Objects.Open(ctx, entry.StorageKey)
	if storage.IsNotFound(err) {
		// Stale DB entry whose object disappeared: remove row and treat as miss.
		_, _ = f.Store.DeleteCache(ctx, entry.ID)
		return nil, nil, store.ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	_ = f.Store.TouchCache(ctx, entry.ID)
	return entry, rc, nil
}

// PutSharedCache streams and atomically publishes a shared dependency cache
// archive for a running job, enforcing trust-boundary scope, size caps,
// SHA-256 verification, concurrency-safe replacement, and LRU quota eviction.
func (f *Forge) PutSharedCache(ctx context.Context, job *store.Job, opts PutSharedCacheOptions, body io.Reader) (*store.CacheEntry, error) {
	if !f.Cfg.CICacheEnabled() {
		return nil, errors.New("shared dependency cache is disabled on this server")
	}
	if !osArchRe.MatchString(opts.OSArch) || !pathsHashRe.MatchString(opts.PathsHash) || !ci.ValidCacheKey(opts.Key) {
		return nil, errors.New("invalid cache publish parameters")
	}
	comp := strings.ToLower(strings.TrimSpace(opts.Compression))
	if comp == "" {
		comp = "zstd"
	}
	if comp != "zstd" && comp != "gzip" {
		return nil, fmt.Errorf("unsupported cache compression %q", opts.Compression)
	}
	expectedSHA := strings.ToLower(strings.TrimSpace(opts.ExpectedSHA256))
	if expectedSHA != "" && (len(expectedSHA) != 64 || !isLowerHex(expectedSHA)) {
		return nil, errors.New("invalid X-FRG-SHA256 digest")
	}

	run, err := f.Store.RunByID(ctx, job.RunID)
	if err != nil {
		return nil, err
	}
	repo, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return nil, err
	}
	var spec ci.JobSpec
	if err := json.Unmarshal([]byte(job.Spec), &spec); err != nil {
		return nil, err
	}
	scope, err := f.JobCacheScope(ctx, repo, run, &spec)
	if err != nil {
		return nil, err
	}
	if scope == nil || scope.Write == "" {
		return nil, ErrForbidden
	}
	// Verify at least one declared cache on the job allows pushing.
	canPush := false
	for _, c := range spec.AllCaches() {
		if c.AllowsPush() {
			canPush = true
			break
		}
	}
	if !canPush {
		return nil, ErrForbidden
	}

	maxEntry := int64(f.Cfg.CI.MaxCacheEntryMB) << 20
	if maxEntry <= 0 {
		maxEntry = 256 << 20
	}
	repoLimit := f.effectiveRepoCacheLimit(repo)
	if repoLimit > 0 && repoLimit < maxEntry {
		maxEntry = repoLimit
	}
	if opts.Size > maxEntry {
		return nil, fmt.Errorf("cache archive exceeds %d MB limit", maxEntry>>20)
	}

	// Compute expiry capped by server ci.cache_ttl_days.
	var expiresAt time.Time
	var ttl time.Duration
	if f.Cfg.CI.CacheTTLDays > 0 {
		ttl = time.Duration(f.Cfg.CI.CacheTTLDays) * 24 * time.Hour
	}
	if opts.ExpireIn != "" {
		d, never, perr := ci.ParseExpireIn(opts.ExpireIn)
		if perr != nil {
			return nil, perr
		}
		if !never && d > 0 && (ttl == 0 || d < ttl) {
			ttl = d
		}
	}
	if ttl > 0 {
		expiresAt = time.Now().Add(ttl)
	}

	tmpDir := f.Cfg.Path("caches", ".tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(tmpDir, "upload-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(body, maxEntry+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if n > maxEntry {
		return nil, fmt.Errorf("cache archive exceeds %d MB limit", maxEntry>>20)
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if expectedSHA != "" && gotSHA != expectedSHA {
		return nil, fmt.Errorf("cache checksum mismatch: expected %s, got %s", expectedSHA, gotSHA)
	}

	// Upload under a fresh unique object key so concurrent publishers never
	// overwrite each other's in-flight object.
	var randBytes [16]byte
	_, _ = rand.Read(randBytes[:])
	ext := "tar.zst"
	if comp == "gzip" {
		ext = "tar.gz"
	}
	storageKey := fmt.Sprintf("caches/%d/%s.%s", repo.ID, hex.EncodeToString(randBytes[:]), ext)
	fh, err := os.Open(tmpPath)
	if err != nil {
		return nil, err
	}
	_, putErr := f.Objects.Put(ctx, storageKey, fh, n)
	fh.Close()
	if putErr != nil {
		return nil, putErr
	}

	entry := &store.CacheEntry{
		RepoID:      repo.ID,
		Scope:       scope.Write,
		OSArch:      opts.OSArch,
		CacheKey:    opts.Key,
		PathsHash:   opts.PathsHash,
		StorageKey:  storageKey,
		SHA256:      gotSHA,
		Size:        n,
		Compression: comp,
		ExpiresAt:   expiresAt,
	}
	replacedKey, err := f.Store.UpsertCache(ctx, entry)
	if err != nil {
		_ = f.Objects.Delete(ctx, storageKey)
		return nil, err
	}
	if replacedKey != "" && replacedKey != storageKey {
		_ = f.Objects.Delete(ctx, replacedKey)
	}

	// Enforce per-repository and server-wide cache size quotas via LRU eviction.
	if repoLimit > 0 {
		if victims, err := f.Store.EvictRepoCaches(ctx, repo.ID, entry.ID, repoLimit); err == nil {
			for _, vk := range victims {
				_ = f.Objects.Delete(ctx, vk)
			}
		}
	}
	if f.Cfg.CI.MaxTotalCacheMB > 0 {
		if victims, err := f.Store.EvictGlobalCaches(ctx, entry.ID, int64(f.Cfg.CI.MaxTotalCacheMB)<<20); err == nil {
			for _, vk := range victims {
				_ = f.Objects.Delete(ctx, vk)
			}
		}
	}
	return entry, nil
}

// CacheUsage returns shared cache usage and limit for repository r.
func (f *Forge) CacheUsage(ctx context.Context, r *store.Repo) (CacheUsage, error) {
	cnt, bytes, err := f.Store.CacheUsage(ctx, r.ID)
	return CacheUsage{Count: cnt, Bytes: bytes, Limit: f.effectiveRepoCacheLimit(r)}, err
}

// ListCaches lists shared dependency caches of repository r. Requires read access.
func (f *Forge) ListCaches(ctx context.Context, actor *store.User, r *store.Repo) ([]store.CacheEntry, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, f.refused(ctx, actor, r)
	}
	return f.Store.RepoCaches(ctx, r.ID)
}

// DeleteCache deletes a single shared cache entry of repository r. Requires write access.
func (f *Forge) DeleteCache(ctx context.Context, actor *store.User, r *store.Repo, id int64) error {
	if f.RoleIn(ctx, actor, r) < store.AccessWrite {
		return f.refused(ctx, actor, r)
	}
	c, err := f.Store.CacheByID(ctx, id)
	if err != nil {
		return err
	}
	if c.RepoID != r.ID {
		return store.ErrNotFound
	}
	if _, err := f.Store.DeleteCache(ctx, id); err != nil {
		return err
	}
	return f.Objects.Delete(ctx, c.StorageKey)
}

// PurgeRepoCaches invalidates and deletes all shared caches of repository r
// AND rotates its cache scope token so runner-local caches are invalidated too.
func (f *Forge) PurgeRepoCaches(ctx context.Context, actor *store.User, r *store.Repo) (int, error) {
	if f.RoleIn(ctx, actor, r) < store.AccessWrite {
		return 0, ErrForbidden
	}
	keys, err := f.Store.DeleteRepoCaches(ctx, r.ID)
	if err != nil {
		return 0, err
	}
	for _, k := range keys {
		_ = f.Objects.Delete(ctx, k)
	}
	if _, err := f.Store.RotateCacheScope(ctx, r.ID); err != nil {
		return len(keys), err
	}
	return len(keys), nil
}

// ExpireCaches removes expired shared cache entries from DB and object storage.
func (f *Forge) ExpireCaches(ctx context.Context) (int, error) {
	total := 0
	for {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		keys, err := f.Store.ExpireCaches(ctx, time.Now(), 200)
		if err != nil {
			return total, err
		}
		if len(keys) == 0 {
			return total, nil
		}
		for _, k := range keys {
			_ = f.Objects.Delete(ctx, k)
		}
		total += len(keys)
		if len(keys) < 200 {
			return total, nil
		}
	}
}
