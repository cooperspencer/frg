package ci

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	MaxCacheKey         = 256
	MaxCacheRestoreKeys = 8
	MaxCacheFiles       = 16
	MaxCachePaths       = 16
	MaxJobCaches        = 4
)

// Cache selects workspace files or directories to keep across runs under a
// scoped key (locally on the runner and optionally in shared server/S3 storage).
type Cache struct {
	Key string `yaml:"key" json:"key"`
	// Files are workspace-relative file patterns (including **) whose contents
	// are hashed into the effective cache key on the runner.
	Files StringList `yaml:"files" json:"files,omitempty"`
	// RestoreKeys are ordered fallback keys or key prefixes used when the
	// primary key misses.
	RestoreKeys StringList `yaml:"restore_keys" json:"restore_keys,omitempty"`
	// FallbackKeys is an alias for RestoreKeys.
	FallbackKeys StringList `yaml:"fallback_keys" json:"fallback_keys,omitempty"`
	Paths        StringList `yaml:"paths" json:"paths"`
	// Policy controls cache direction: "pull-push" (default), "pull", or "push".
	Policy string `yaml:"policy" json:"policy,omitempty"`
	// When controls when the cache is saved: "on_success" (default), "on_failure", or "always".
	When string `yaml:"when" json:"when,omitempty"`
	// ExpireIn sets an optional cache entry TTL (capped by server ci.cache_ttl_days).
	ExpireIn string `yaml:"expire_in" json:"expire_in,omitempty"`
	// Compression selects archive compression for remote shared caches: "zstd" (default) or "gzip".
	Compression string `yaml:"compression" json:"compression,omitempty"`
}

// CacheList accepts either a single cache mapping or a list of cache mappings in YAML.
type CacheList []*Cache

func (cl *CacheList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.MappingNode:
		var c Cache
		if err := n.Decode(&c); err != nil {
			return err
		}
		*cl = CacheList{&c}
		return nil
	case yaml.SequenceNode:
		var list []*Cache
		if err := n.Decode(&list); err != nil {
			return err
		}
		*cl = list
		return nil
	case yaml.ScalarNode:
		if n.Tag == "!!null" {
			*cl = nil
			return nil
		}
		return fmt.Errorf("cache must be an object or list of objects")
	default:
		return fmt.Errorf("cache must be an object or list of objects")
	}
}

// Clone returns a deep copy of cl.
func (cl CacheList) Clone() CacheList {
	if len(cl) == 0 {
		return nil
	}
	out := make(CacheList, len(cl))
	for i, c := range cl {
		if c == nil {
			continue
		}
		cp := *c
		cp.Files = slices.Clone(c.Files)
		cp.RestoreKeys = slices.Clone(c.RestoreKeys)
		cp.FallbackKeys = slices.Clone(c.FallbackKeys)
		cp.Paths = slices.Clone(c.Paths)
		out[i] = &cp
	}
	return out
}

// CacheScope defines the server-assigned cache namespaces a job may read from
// and write to.
type CacheScope struct {
	Write  string   `json:"write,omitempty"`
	Read   []string `json:"read,omitempty"`
	Remote bool     `json:"remote,omitempty"` // server-backed shared cache is enabled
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
	if !ValidWorkspacePath(p) || hasUnsafePathPart(p) || strings.ContainsAny(p, "*?[]") {
		return "", false
	}
	c := path.Clean(p)
	if !fs.ValidPath(c) || c == "." || c == ".git" || strings.HasPrefix(c, ".git/") || strings.HasPrefix(c, ".frg-cache-") {
		return "", false
	}
	return c, true
}

// CleanCacheFilePattern validates and normalizes a workspace-relative pattern
// for cache.files (supports ** recursive globs).
func CleanCacheFilePattern(p string) (string, bool) {
	if !ValidWorkspacePath(p) || hasUnsafePathPart(p) {
		return "", false
	}
	c := path.Clean(p)
	if !fs.ValidPath(c) || c == "." || c == ".git" || strings.HasPrefix(c, ".git/") || strings.HasPrefix(c, ".frg-cache-") {
		return "", false
	}
	if !strings.Contains(c, "${{") {
		for _, seg := range strings.Split(c, "/") {
			if seg == "**" {
				continue
			}
			if _, err := path.Match(seg, ""); err != nil {
				return "", false
			}
		}
	}
	return c, true
}

// EffectivePolicy returns "pull-push", "pull", or "push".
func (c *Cache) EffectivePolicy() string {
	switch strings.ToLower(strings.TrimSpace(c.Policy)) {
	case "", "pull-push":
		return "pull-push"
	case "pull":
		return "pull"
	case "push":
		return "push"
	default:
		return c.Policy
	}
}

// AllowsPull reports whether this cache should restore before job steps.
func (c *Cache) AllowsPull() bool {
	p := c.EffectivePolicy()
	return p == "pull-push" || p == "pull"
}

// AllowsPush reports whether this cache should publish after job steps.
func (c *Cache) AllowsPush() bool {
	p := c.EffectivePolicy()
	return p == "pull-push" || p == "push"
}

// EffectiveWhen returns "on_success", "on_failure", or "always".
func (c *Cache) EffectiveWhen() string {
	switch strings.ToLower(strings.TrimSpace(c.When)) {
	case "", "on_success", "success":
		return "on_success"
	case "on_failure", "failure":
		return "on_failure"
	case "always":
		return "always"
	default:
		return c.When
	}
}

// ShouldSave reports whether this cache should be saved for the given job status.
func (c *Cache) ShouldSave(status string) bool {
	if !c.AllowsPush() {
		return false
	}
	switch c.EffectiveWhen() {
	case "always":
		return true
	case "on_failure":
		return status == "failure" || status == "error"
	default:
		return status == "success"
	}
}

// EffectiveCompression returns "zstd" (default) or "gzip".
func (c *Cache) EffectiveCompression() string {
	switch strings.ToLower(strings.TrimSpace(c.Compression)) {
	case "gzip", "gz":
		return "gzip"
	default:
		return "zstd"
	}
}

// EffectiveRestoreKeys returns RestoreKeys combined with FallbackKeys.
func (c *Cache) EffectiveRestoreKeys() []string {
	if len(c.FallbackKeys) == 0 {
		return c.RestoreKeys
	}
	out := make([]string, 0, len(c.RestoreKeys)+len(c.FallbackKeys))
	out = append(out, c.RestoreKeys...)
	out = append(out, c.FallbackKeys...)
	return out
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
	rks := c.EffectiveRestoreKeys()
	if len(rks) > MaxCacheRestoreKeys {
		return fmt.Errorf("cache allows at most %d restore_keys", MaxCacheRestoreKeys)
	}
	for _, rk := range rks {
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
	switch strings.ToLower(strings.TrimSpace(c.Policy)) {
	case "", "pull-push", "pull", "push":
	default:
		return fmt.Errorf("invalid cache policy %q: want pull, push, or pull-push", clip(c.Policy))
	}
	switch strings.ToLower(strings.TrimSpace(c.When)) {
	case "", "on_success", "success", "on_failure", "failure", "always":
	default:
		return fmt.Errorf("invalid cache when %q: want on_success, on_failure, or always", clip(c.When))
	}
	switch strings.ToLower(strings.TrimSpace(c.Compression)) {
	case "", "zstd", "zst", "gzip", "gz":
	default:
		return fmt.Errorf("invalid cache compression %q: want zstd or gzip", clip(c.Compression))
	}
	if c.ExpireIn != "" {
		if _, _, err := ParseExpireIn(c.ExpireIn); err != nil {
			return err
		}
	}
	return nil
}

func (c *Cache) expand(cell map[string]string) Cache {
	cp := *c
	cp.Key = interpolate(c.Key, cell)
	cp.Files = slices.Clone(c.Files)
	for i, f := range cp.Files {
		cp.Files[i] = interpolate(f, cell)
	}
	rks := c.EffectiveRestoreKeys()
	cp.RestoreKeys = make(StringList, len(rks))
	for i, k := range rks {
		cp.RestoreKeys[i] = interpolate(k, cell)
	}
	cp.FallbackKeys = nil
	cp.Paths = slices.Clone(c.Paths)
	for i, p := range cp.Paths {
		cp.Paths[i] = interpolate(p, cell)
	}
	cp.Policy = cp.EffectivePolicy()
	cp.When = cp.EffectiveWhen()
	cp.Compression = cp.EffectiveCompression()
	return cp
}

func (j *Job) caches(cell map[string]string) (*Cache, []Cache) {
	if len(j.Cache) == 0 {
		return nil, nil
	}
	out := make([]Cache, 0, len(j.Cache))
	for _, c := range j.Cache {
		if c == nil {
			continue
		}
		out = append(out, c.expand(cell))
	}
	if len(out) == 0 {
		return nil, nil
	}
	first := out[0]
	if len(out) == 1 {
		return &first, nil
	}
	return &first, out
}
