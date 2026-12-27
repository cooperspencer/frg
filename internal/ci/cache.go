package ci

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

const (
	MaxCacheKey         = 256
	MaxCacheRestoreKeys = 8
	MaxCacheFiles       = 16
	MaxCachePaths       = 16
)

// Cache selects workspace files or directories to keep on the runner across
// runs under a scoped key.
type Cache struct {
	Key string `yaml:"key" json:"key"`
	// Files are workspace-relative file patterns whose contents are hashed into
	// the effective cache key on the runner.
	Files StringList `yaml:"files" json:"files,omitempty"`
	// RestoreKeys are ordered fallback keys or key prefixes used when the
	// primary key misses.
	RestoreKeys StringList `yaml:"restore_keys" json:"restore_keys,omitempty"`
	Paths       StringList `yaml:"paths" json:"paths"`
}

// CacheScope defines the server-assigned cache namespaces a job may read from
// and write to on the runner.
type CacheScope struct {
	Write string   `json:"write,omitempty"`
	Read  []string `json:"read,omitempty"`
}

var cacheScopeRe = regexp.MustCompile(`^[a-zA-Z0-9:_-]{1,128}$`)

// ValidCacheScope reports whether s is a safe, server-assigned cache scope ID.
func ValidCacheScope(s string) bool { return cacheScopeRe.MatchString(s) }

// ValidCacheKey reports whether k is a valid single-line cache key or prefix.
func ValidCacheKey(k string) bool {
	if len(k) == 0 || len(k) > MaxCacheKey || strings.TrimSpace(k) == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x20 || k[i] == 0x7f {
			return false
		}
	}
	return true
}

func hasUnsafePathPart(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return true
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return true
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// CleanCachePath validates and normalizes a workspace-relative cache path.
// It rejects absolute paths, parent traversal, globs, the workspace root,
// Git metadata, and internal runner staging directories.
func CleanCachePath(p string) (string, bool) {
	if hasUnsafePathPart(p) || strings.ContainsAny(p, "*?[]") {
		return "", false
	}
	c := path.Clean(p)
	if !fs.ValidPath(c) || c == "." || c == ".git" || strings.HasPrefix(c, ".git/") || strings.HasPrefix(c, ".frg-cache-") {
		return "", false
	}
	return c, true
}

// CleanCacheFilePattern validates and normalizes a workspace-relative pattern
// for cache.files.
func CleanCacheFilePattern(p string) (string, bool) {
	if hasUnsafePathPart(p) {
		return "", false
	}
	c := path.Clean(p)
	if !fs.ValidPath(c) || c == "." || c == ".git" || strings.HasPrefix(c, ".git/") || strings.HasPrefix(c, ".frg-cache-") {
		return "", false
	}
	if !strings.Contains(c, "${{") {
		if _, err := path.Match(c, ""); err != nil {
			return "", false
		}
	}
	return c, true
}

// CleanPaths returns normalized cache paths.
func (c *Cache) CleanPaths() []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(c.Paths))
	for _, p := range c.Paths {
		if clean, ok := CleanCachePath(p); ok {
			out = append(out, clean)
		}
	}
	return out
}

// Validate checks cache syntax, bounds, path safety and non-overlapping paths.
func (c *Cache) Validate() error {
	if c == nil {
		return nil
	}
	if !ValidCacheKey(c.Key) {
		return fmt.Errorf("cache key must be 1 to %d bytes on a single line", MaxCacheKey)
	}
	if len(c.RestoreKeys) > MaxCacheRestoreKeys {
		return fmt.Errorf("cache allows at most %d restore_keys", MaxCacheRestoreKeys)
	}
	for _, rk := range c.RestoreKeys {
		if !ValidCacheKey(rk) {
			return fmt.Errorf("cache restore_key %q must be 1 to %d bytes on a single line", clip(rk), MaxCacheKey)
		}
	}
	if len(c.Files) > MaxCacheFiles {
		return fmt.Errorf("cache allows at most %d files patterns", MaxCacheFiles)
	}
	for _, f := range c.Files {
		if _, ok := CleanCacheFilePattern(f); !ok {
			return fmt.Errorf("invalid cache files pattern %q", clip(f))
		}
	}
	if len(c.Paths) == 0 || len(c.Paths) > MaxCachePaths {
		return fmt.Errorf("cache needs 1 to %d paths", MaxCachePaths)
	}
	cleaned := make([]string, len(c.Paths))
	for i, p := range c.Paths {
		cp, ok := CleanCachePath(p)
		if !ok {
			return fmt.Errorf("invalid cache path %q", clip(p))
		}
		for _, q := range cleaned[:i] {
			if cp == q || strings.HasPrefix(q, cp+"/") || strings.HasPrefix(cp, q+"/") {
				return fmt.Errorf("overlapping cache paths %q and %q", clip(p), clip(q))
			}
		}
		cleaned[i] = cp
	}
	return nil
}

func (j *Job) cache(cell map[string]string) *Cache {
	if j.Cache == nil {
		return nil
	}
	c := *j.Cache
	c.Key = interpolate(c.Key, cell)
	c.Files = slices.Clone(c.Files)
	for i, f := range c.Files {
		c.Files[i] = interpolate(f, cell)
	}
	c.RestoreKeys = slices.Clone(c.RestoreKeys)
	for i, k := range c.RestoreKeys {
		c.RestoreKeys[i] = interpolate(k, cell)
	}
	c.Paths = slices.Clone(c.Paths)
	for i, p := range c.Paths {
		c.Paths[i] = interpolate(p, cell)
	}
	return &c
}
