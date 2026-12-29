package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// CacheEntry describes a server-managed shared CI dependency cache archive.
type CacheEntry struct {
	ID          int64
	RepoID      int64
	Scope       string
	OSArch      string
	CacheKey    string
	PathsHash   string
	StorageKey  string
	SHA256      string
	Size        int64
	Compression string
	CreatedAt   time.Time
	LastUsedAt  time.Time
	ExpiresAt   time.Time
}

const cacheCols = `id, repo_id, scope, os_arch, cache_key, paths_hash, storage_key, sha256, size, compression, created_at, last_used_at, expires_at`

func scanCache(sc interface{ Scan(...any) error }) (CacheEntry, error) {
	var c CacheEntry
	var cr, lu, ex int64
	err := sc.Scan(&c.ID, &c.RepoID, &c.Scope, &c.OSArch, &c.CacheKey, &c.PathsHash, &c.StorageKey, &c.SHA256, &c.Size, &c.Compression, &cr, &lu, &ex)
	if err != nil {
		return c, err
	}
	c.CreatedAt = time.Unix(cr, 0)
	c.LastUsedAt = time.Unix(lu, 0)
	if ex > 0 {
		c.ExpiresAt = time.Unix(ex, 0)
	}
	return c, nil
}

// CacheScope returns a stable opaque namespace token for a repository's
// dependency caches. It survives repository renames but not deletion and
// recreation, even if SQLite reuses the rowid.
func (s *Store) CacheScope(ctx context.Context, repoID int64) (string, error) {
	var scope string
	read := func() error {
		return s.read.QueryRowContext(ctx, `SELECT scope FROM cache_scopes WHERE repo_id=?`, repoID).Scan(&scope)
	}
	err := read()
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO cache_scopes(repo_id,scope) VALUES (?,lower(hex(randomblob(16))))`, repoID); err != nil {
			return "", err
		}
		err = read()
	}
	return scope, err
}

// RotateCacheScope replaces a repository's opaque cache scope token so all
// runner-local caches from previous runs are invalidated immediately.
func (s *Store) RotateCacheScope(ctx context.Context, repoID int64) (string, error) {
	_, err := s.db.ExecContext(ctx, `INSERT INTO cache_scopes(repo_id,scope) VALUES (?,lower(hex(randomblob(16))))
		ON CONFLICT(repo_id) DO UPDATE SET scope=lower(hex(randomblob(16)))`, repoID)
	if err != nil {
		return "", err
	}
	return s.CacheScope(ctx, repoID)
}

// LookupCache finds the best non-expired shared cache entry in scopes matching
// osArch and pathsHash: exact primaryKey first, then each restoreKey (exact
// match or prefix match, newest last_used_at first).
func (s *Store) LookupCache(ctx context.Context, repoID int64, scopes []string, osArch, pathsHash, primaryKey string, restoreKeys []string, nowAt time.Time) (*CacheEntry, error) {
	nowUnix := nowAt.Unix()
	for _, scope := range scopes {
		// 1. Exact primary key match (uses ci_caches_unique index).
		c, err := scanCache(s.read.QueryRowContext(ctx, `SELECT `+cacheCols+` FROM ci_caches
			WHERE repo_id=? AND scope=? AND os_arch=? AND paths_hash=? AND cache_key=?
			AND (expires_at=0 OR expires_at>?)`, repoID, scope, osArch, pathsHash, primaryKey, nowUnix))
		if err == nil {
			return &c, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if len(restoreKeys) == 0 {
			continue
		}
		// 2. Restore keys: exact match first, then newest prefix match within this namespace.
		rows, err := s.read.QueryContext(ctx, `SELECT `+cacheCols+` FROM ci_caches
			WHERE repo_id=? AND scope=? AND os_arch=? AND paths_hash=?
			AND (expires_at=0 OR expires_at>?)
			ORDER BY last_used_at DESC LIMIT 128`, repoID, scope, osArch, pathsHash, nowUnix)
		if err != nil {
			return nil, err
		}
		var cands []CacheEntry
		for rows.Next() {
			cand, serr := scanCache(rows)
			if serr != nil {
				rows.Close()
				return nil, serr
			}
			cands = append(cands, cand)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		for _, rk := range restoreKeys {
			for i := range cands {
				if cands[i].CacheKey == rk {
					cp := cands[i]
					return &cp, nil
				}
			}
			for i := range cands {
				if strings.HasPrefix(cands[i].CacheKey, rk) {
					cp := cands[i]
					return &cp, nil
				}
			}
		}
	}
	return nil, ErrNotFound
}

// TouchCache updates last_used_at for LRU tracking.
func (s *Store) TouchCache(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE ci_caches SET last_used_at=? WHERE id=?`, now(), id)
	return err
}

// UpsertCache atomically publishes a cache entry, returning the superseded
// storage_key (if an entry with the same key existed) so the caller can remove
// the old object from storage.
func (s *Store) UpsertCache(ctx context.Context, e *CacheEntry) (replacedKey string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var oldID int64
	err = tx.QueryRowContext(ctx, `SELECT id, storage_key FROM ci_caches
		WHERE repo_id=? AND scope=? AND os_arch=? AND paths_hash=? AND cache_key=?`,
		e.RepoID, e.Scope, e.OSArch, e.PathsHash, e.CacheKey).Scan(&oldID, &replacedKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if oldID > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ci_caches WHERE id=?`, oldID); err != nil {
			return "", err
		}
	}
	t := now()
	var exp int64
	if !e.ExpiresAt.IsZero() {
		exp = e.ExpiresAt.Unix()
	}
	comp := e.Compression
	if comp == "" {
		comp = "zstd"
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO ci_caches(repo_id, scope, os_arch, cache_key, paths_hash, storage_key, sha256, size, compression, created_at, last_used_at, expires_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.RepoID, e.Scope, e.OSArch, e.CacheKey, e.PathsHash, e.StorageKey, e.SHA256, e.Size, comp, t, t, exp)
	if err != nil {
		return "", err
	}
	e.ID, _ = res.LastInsertId()
	e.CreatedAt = time.Unix(t, 0)
	e.LastUsedAt = e.CreatedAt
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return replacedKey, nil
}

// RepoCaches lists a repository's shared cache entries, most recently used first.
func (s *Store) RepoCaches(ctx context.Context, repoID int64) ([]CacheEntry, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+cacheCols+` FROM ci_caches WHERE repo_id=? ORDER BY last_used_at DESC, id DESC`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CacheEntry
	for rows.Next() {
		c, err := scanCache(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CacheByID returns a single shared cache entry by ID.
func (s *Store) CacheByID(ctx context.Context, id int64) (*CacheEntry, error) {
	c, err := scanCache(s.read.QueryRowContext(ctx, `SELECT `+cacheCols+` FROM ci_caches WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &c, err
}

// DeleteCache deletes a single shared cache row by ID and returns it.
func (s *Store) DeleteCache(ctx context.Context, id int64) (*CacheEntry, error) {
	c, err := s.CacheByID(ctx, id)
	if err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM ci_caches WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return c, nil
}

// DeleteRepoCaches deletes all shared cache rows for repoID and returns their
// storage keys so the caller can remove them from object storage.
func (s *Store) DeleteRepoCaches(ctx context.Context, repoID int64) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT storage_key FROM ci_caches WHERE repo_id=?`, repoID)
	if err != nil {
		return nil, err
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM ci_caches WHERE repo_id=?`, repoID); err != nil {
		return nil, err
	}
	return keys, tx.Commit()
}

// CacheUsage returns the entry count and total bytes of a repository's shared caches.
func (s *Store) CacheUsage(ctx context.Context, repoID int64) (count int, bytes int64, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size),0) FROM ci_caches WHERE repo_id=?`, repoID).Scan(&count, &bytes)
	return count, bytes, err
}

// TotalCacheBytes returns server-wide shared cache storage bytes in O(1).
func (s *Store) TotalCacheBytes(ctx context.Context) (int64, error) {
	var total int64
	err := s.read.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM settings WHERE name='ci_cache_total_bytes'), 0)`).Scan(&total)
	return total, err
}

// EvictRepoCaches deletes least-recently-used cache entries for repoID (excluding
// keepID) until total bytes for repoID <= maxBytes. Returns deleted storage keys.
func (s *Store) EvictRepoCaches(ctx context.Context, repoID, keepID, maxBytes int64) ([]string, error) {
	if maxBytes <= 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size),0) FROM ci_caches WHERE repo_id=?`, repoID).Scan(&total); err != nil {
		return nil, err
	}
	if total <= maxBytes {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, storage_key, size FROM ci_caches WHERE repo_id=? AND id<>? ORDER BY last_used_at ASC, id ASC`, repoID, keepID)
	if err != nil {
		return nil, err
	}
	type victim struct {
		id   int64
		key  string
		size int64
	}
	var victims []victim
	for rows.Next() && total > maxBytes {
		var v victim
		if err := rows.Scan(&v.id, &v.key, &v.size); err != nil {
			rows.Close()
			return nil, err
		}
		victims = append(victims, v)
		total -= v.size
	}
	rows.Close()
	var keys []string
	for _, v := range victims {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ci_caches WHERE id=?`, v.id); err != nil {
			return nil, err
		}
		keys = append(keys, v.key)
	}
	return keys, tx.Commit()
}

// EvictGlobalCaches deletes least-recently-used cache entries across the instance
// (excluding keepID) until server-wide cache bytes <= maxBytes.
func (s *Store) EvictGlobalCaches(ctx context.Context, keepID, maxBytes int64) ([]string, error) {
	if maxBytes <= 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM settings WHERE name='ci_cache_total_bytes'), 0)`).Scan(&total); err != nil {
		return nil, err
	}
	if total <= maxBytes {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, storage_key, size FROM ci_caches WHERE id<>? ORDER BY last_used_at ASC, id ASC LIMIT 256`, keepID)
	if err != nil {
		return nil, err
	}
	type victim struct {
		id   int64
		key  string
		size int64
	}
	var victims []victim
	for rows.Next() && total > maxBytes {
		var v victim
		if err := rows.Scan(&v.id, &v.key, &v.size); err != nil {
			rows.Close()
			return nil, err
		}
		victims = append(victims, v)
		total -= v.size
	}
	rows.Close()
	var keys []string
	for _, v := range victims {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ci_caches WHERE id=?`, v.id); err != nil {
			return nil, err
		}
		keys = append(keys, v.key)
	}
	return keys, tx.Commit()
}

// ExpireCaches removes up to limit expired shared cache rows and returns their
// storage keys for deletion from object storage.
func (s *Store) ExpireCaches(ctx context.Context, before time.Time, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 200
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id, storage_key FROM ci_caches WHERE expires_at > 0 AND expires_at <= ? ORDER BY expires_at ASC LIMIT ?`, before.Unix(), limit)
	if err != nil {
		return nil, err
	}
	type row struct {
		id  int64
		key string
	}
	var expired []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.key); err != nil {
			rows.Close()
			return nil, err
		}
		expired = append(expired, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var keys []string
	for _, r := range expired {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ci_caches WHERE id=?`, r.id); err != nil {
			return nil, err
		}
		keys = append(keys, r.key)
	}
	return keys, tx.Commit()
}
