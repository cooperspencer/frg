package runner

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	stdpath "path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/filelock"
)

const (
	defaultMaxCacheBytes    int64 = 1 << 30   // 1 GiB total cache directory limit
	defaultMaxCacheEntry    int64 = 256 << 20 // 256 MiB max compressed archive
	defaultMaxCacheUnpacked int64 = 1 << 30   // 1 GiB max unpacked archive
	defaultMaxCacheEntries        = 65536     // max tar entries per archive
	defaultMaxCacheCount          = 256       // max archives in cache directory
	maxCacheHashFiles             = 64        // max files hashed by cache.files
	maxCacheHashBytes       int64 = 16 << 20  // 16 MiB total bytes hashed by cache.files
	maxCacheMetaBytes       int64 = 4096      // max metadata sidecar size
)

var (
	errCachePathExists = errors.New("cache path already exists")
	errNoCacheFiles    = errors.New("no matching paths to cache")
)

type cacheMeta struct {
	Key string `json:"key"`
}

func (r *Runner) cacheEnabled() bool { return r.cfg.CacheMaxBytes >= 0 }

func (r *Runner) cacheDir() string {
	if r.cfg.CacheDir != "" {
		return r.cfg.CacheDir
	}
	return filepath.Join(r.cfg.WorkDir, "cache")
}

func (r *Runner) cacheMaxBytes() int64 {
	if r.cfg.CacheMaxBytes > 0 {
		return r.cfg.CacheMaxBytes
	}
	return defaultMaxCacheBytes
}

func (r *Runner) cacheMaxCount() int {
	if r.cfg.CacheMaxCount > 0 {
		return r.cfg.CacheMaxCount
	}
	return defaultMaxCacheCount
}

func (r *Runner) cacheMaxEntry() int64 {
	return min(defaultMaxCacheEntry, r.cacheMaxBytes())
}

// cacheNamespace hashes the server URL, server-assigned scope, fork bit, and
// canonical path list into a fixed-length hex prefix so no user-controlled
// string ever becomes a filesystem path component.
func cacheNamespace(server, scope string, fork bool, paths []string) string {
	sorted := slices.Clone(paths)
	sort.Strings(sorted)
	b, _ := json.Marshal([]any{server, scope, fork, sorted})
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum[:16])
}

func cacheKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%x", sum[:16])
}

func cacheEntryBase(ns, key string) string {
	return ns + "-" + cacheKeyHash(key) + ".tgz"
}

func cacheMetaPath(tgzPath string) string {
	return strings.TrimSuffix(tgzPath, ".tgz") + ".meta"
}

func removeCacheEntry(tgzPath string) {
	_ = os.Remove(tgzPath)
	_ = os.Remove(cacheMetaPath(tgzPath))
}

// resolveCacheKey computes the effective primary cache key, appending a
// deterministic content hash of matched regular files when cache.files is set.
func resolveCacheKey(ws string, c *ci.Cache) (string, error) {
	if c == nil || len(c.Files) == 0 {
		return c.Key, nil
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		return "", err
	}
	defer root.Close()
	fsys := root.FS()

	seen := map[string]bool{}
	var matched []string
	for _, raw := range c.Files {
		pat, ok := ci.CleanCacheFilePattern(raw)
		if !ok {
			return "", fmt.Errorf("invalid cache files pattern %q", raw)
		}
		ms, err := fs.Glob(fsys, pat)
		if err != nil {
			return "", fmt.Errorf("cache files pattern %q: %w", raw, err)
		}
		for _, m := range ms {
			if !seen[m] {
				seen[m] = true
				matched = append(matched, m)
			}
		}
	}
	sort.Strings(matched)

	h := sha256.New()
	count := 0
	var totalBytes int64
	for _, rel := range matched {
		sym, err := hasSymlinkComponent(root, rel)
		if err != nil || sym {
			continue
		}
		fi, err := root.Lstat(rel)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		count++
		if count > maxCacheHashFiles {
			return "", fmt.Errorf("cache.files matched more than %d files", maxCacheHashFiles)
		}
		if fi.Size() > maxCacheHashBytes-totalBytes {
			return "", fmt.Errorf("cache.files exceeds %d MiB total size", maxCacheHashBytes>>20)
		}
		f, err := root.Open(rel)
		if err != nil {
			return "", err
		}
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			f.Close()
			continue
		}
		if st.Size() > maxCacheHashBytes-totalBytes {
			f.Close()
			return "", fmt.Errorf("cache.files exceeds %d MiB total size", maxCacheHashBytes>>20)
		}
		fmt.Fprintf(h, "%d:%s:%d:", len(rel), rel, st.Size())
		n, err := io.CopyN(h, f, st.Size())
		f.Close()
		if err != nil {
			return "", err
		}
		totalBytes += n
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("%s-%x", c.Key, sum[:8]), nil
}

type cacheCandidate struct {
	base    string
	key     string
	modTime time.Time
}

// loadNamespaceCandidates returns metadata entries belonging to namespace ns,
// sorted most-recently-used first.
func loadNamespaceCandidates(dir, ns string) []cacheCandidate {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	prefix := ns + "-"
	var out []cacheCandidate
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".meta") {
			continue
		}
		tgzBase := strings.TrimSuffix(name, ".meta") + ".tgz"
		tgzInfo, err := os.Stat(filepath.Join(dir, tgzBase))
		if err != nil || !tgzInfo.Mode().IsRegular() {
			continue
		}
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var meta cacheMeta
		err = json.NewDecoder(io.LimitReader(f, maxCacheMetaBytes)).Decode(&meta)
		f.Close()
		if err != nil || meta.Key == "" {
			continue
		}
		out = append(out, cacheCandidate{
			base:    tgzBase,
			key:     meta.Key,
			modTime: tgzInfo.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].modTime.Equal(out[j].modTime) {
			return out[i].modTime.After(out[j].modTime)
		}
		return out[i].base < out[j].base
	})
	return out
}

func (r *Runner) restoreCache(ctx context.Context, p *ci.JobPayload, effectiveKey, ws string, out io.Writer) {
	c := p.Spec.Cache
	if c == nil {
		return
	}
	if !r.cacheEnabled() {
		fmt.Fprintln(out, "[frg] dependency cache disabled on this runner")
		return
	}
	if p.Cache == nil || len(p.Cache.Read) == 0 {
		fmt.Fprintln(out, "[frg] caching disabled for this run")
		return
	}
	paths := c.CleanPaths()
	if len(paths) == 0 {
		return
	}
	dir := r.cacheDir()

	for _, scope := range p.Cache.Read {
		if ctx.Err() != nil {
			return
		}
		if !ci.ValidCacheScope(scope) {
			continue
		}
		ns := cacheNamespace(r.cfg.Server, scope, p.Spec.Fork, paths)
		tried := map[string]bool{}

		tryFile := func(base, matchedKey string) bool {
			if tried[base] {
				return false
			}
			tried[base] = true
			tgzPath := filepath.Join(dir, base)
			err := loadEntry(ctx, tgzPath, ws, paths, r.cacheMaxEntry(), defaultMaxCacheUnpacked, defaultMaxCacheEntries)
			if err == nil {
				now := time.Now()
				_ = os.Chtimes(tgzPath, now, now)
				_ = os.Chtimes(cacheMetaPath(tgzPath), now, now)
				fmt.Fprintf(out, "[frg] cache hit %q\n", matchedKey)
				return true
			}
			if errors.Is(err, os.ErrNotExist) {
				return false
			}
			if errors.Is(err, errCachePathExists) {
				fmt.Fprintf(out, "[frg] skipping cache %q: %v\n", matchedKey, err)
				return false
			}
			fmt.Fprintf(out, "[frg] ignoring corrupt cache %q: %v\n", matchedKey, err)
			removeCacheEntry(tgzPath)
			return false
		}

		// 1. Exact primary key match.
		if tryFile(cacheEntryBase(ns, effectiveKey), effectiveKey) {
			return
		}

		// 2. Fallback restore_keys: exact match first, then newest matching prefix.
		if len(c.RestoreKeys) > 0 {
			var candidates []cacheCandidate
			loaded := false
			for _, rk := range c.RestoreKeys {
				if ctx.Err() != nil {
					return
				}
				if tryFile(cacheEntryBase(ns, rk), rk) {
					return
				}
				if !loaded {
					candidates = loadNamespaceCandidates(dir, ns)
					loaded = true
				}
				for _, cand := range candidates {
					if ctx.Err() != nil {
						return
					}
					if strings.HasPrefix(cand.key, rk) && tryFile(cand.base, cand.key) {
						return
					}
				}
			}
		}
	}
	fmt.Fprintln(out, "[frg] cache miss")
}

// loadEntry unpacks a cache archive into a private staging directory inside ws
// and moves declared paths into place only after the full archive and gzip
// trailer verify cleanly.
func loadEntry(ctx context.Context, file, ws string, paths []string, maxCompressed, maxUnpacked int64, maxEntries int) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()

	stageDir, err := os.MkdirTemp(ws, ".frg-cache-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)

	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		return err
	}
	defer stageRoot.Close()

	lr := &io.LimitedReader{R: f, N: maxCompressed + 1}
	gz, err := gzip.NewReader(lr)
	if err != nil {
		return fmt.Errorf("gzip header: %w", err)
	}
	tr := tar.NewReader(gz)

	entries := 0
	var unpacked int64
	for {
		if err := ctx.Err(); err != nil {
			gz.Close()
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			gz.Close()
			return fmt.Errorf("tar read: %w", err)
		}
		entries++
		if entries > maxEntries {
			gz.Close()
			return fmt.Errorf("cache archive exceeds %d entries", maxEntries)
		}
		rawName := strings.TrimSuffix(hdr.Name, "/")
		name, ok := ci.CleanCachePath(rawName)
		if !ok || !pathWithinAny(name, paths) {
			gz.Close()
			return fmt.Errorf("disallowed tar entry %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := createSafeDirs(stageRoot, name); err != nil {
				gz.Close()
				return err
			}
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > maxUnpacked-unpacked {
				gz.Close()
				return errors.New("cache unpacked size limit exceeded")
			}
			if err := createSafeDirs(stageRoot, stdpath.Dir(name)); err != nil {
				gz.Close()
				return err
			}
			mode := (fs.FileMode(hdr.Mode) & 0o777) | 0o600
			dst, err := stageRoot.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
			if err != nil {
				gz.Close()
				return err
			}
			n, copyErr := io.CopyN(dst, tr, hdr.Size)
			closeErr := dst.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				gz.Close()
				return err
			}
			if n != hdr.Size {
				gz.Close()
				return io.ErrUnexpectedEOF
			}
			unpacked += n
		default:
			gz.Close()
			return fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}
	// Drain any remaining gzip padding/trailer bytes so gzip verifies CRC32/ISIZE.
	n, err := io.Copy(io.Discard, io.LimitReader(gz, maxUnpacked-unpacked+1))
	if err != nil {
		gz.Close()
		return fmt.Errorf("gzip trailer: %w", err)
	}
	if n > maxUnpacked-unpacked {
		gz.Close()
		return errors.New("cache unpacked size limit exceeded")
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("gzip trailer: %w", err)
	}
	if lr.N == 0 {
		return errors.New("cache archive exceeds compressed size limit")
	}

	wsRoot, err := os.OpenRoot(ws)
	if err != nil {
		return err
	}
	defer wsRoot.Close()

	var present []string
	for _, name := range paths {
		if _, err := stageRoot.Lstat(name); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if parent := stdpath.Dir(name); parent != "." {
			if sym, err := hasSymlinkComponent(wsRoot, parent); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			} else if sym {
				return fmt.Errorf("%w: parent of %q is a symlink", errCachePathExists, name)
			}
		}
		if _, err := wsRoot.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %q", errCachePathExists, name)
		}
		present = append(present, name)
	}
	if len(present) == 0 {
		return errors.New("empty cache archive")
	}
	for _, name := range present {
		if err := createSafeDirs(wsRoot, stdpath.Dir(name)); err != nil {
			return err
		}
	}
	stageBase := filepath.Base(stageDir)
	for i, name := range present {
		if err := wsRoot.Rename(stdpath.Join(stageBase, name), name); err != nil {
			for _, moved := range present[:i] {
				_ = wsRoot.RemoveAll(moved)
			}
			return err
		}
	}
	return nil
}

func pathWithinAny(name string, roots []string) bool {
	for _, r := range roots {
		if name == r || strings.HasPrefix(name, r+"/") {
			return true
		}
	}
	return false
}

func hasSymlinkComponent(root *os.Root, rel string) (bool, error) {
	if rel == "" || rel == "." {
		return false, nil
	}
	parts := strings.Split(rel, "/")
	cur := ""
	for _, p := range parts {
		if cur == "" {
			cur = p
		} else {
			cur += "/" + p
		}
		fi, err := root.Lstat(cur)
		if err != nil {
			return false, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}

func createSafeDirs(root *os.Root, rel string) error {
	if rel == "" || rel == "." {
		return nil
	}
	parts := strings.Split(rel, "/")
	cur := ""
	for _, p := range parts {
		if cur == "" {
			cur = p
		} else {
			cur += "/" + p
		}
		fi, err := root.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if err := root.Mkdir(cur, 0o755); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("path component %q is a symlink", cur)
		}
		if !fi.IsDir() {
			return fmt.Errorf("path component %q is not a directory", cur)
		}
	}
	return nil
}

func (r *Runner) lockCache(ctx context.Context, dir string) (*os.File, error) {
	lockPath := filepath.Join(dir, "write.lock")
	if fd, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
		fd.Close()
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	deadline := time.Now().Add(5 * time.Second)
	wait := 20 * time.Millisecond
	for {
		f, err := filelock.Lock(lockPath)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, filelock.ErrLocked) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, 250*time.Millisecond)
	}
}

// saveCache archives the job's declared cache paths into CacheDir under an
// exclusive lock and evicts least-recently-used entries to stay within limits.
func (r *Runner) saveCache(ctx context.Context, p *ci.JobPayload, effectiveKey, ws string) error {
	if p.Spec.Cache == nil || p.Cache == nil || !ci.ValidCacheScope(p.Cache.Write) || !r.cacheEnabled() {
		return nil
	}
	paths := p.Spec.Cache.CleanPaths()
	if len(paths) == 0 {
		return errNoCacheFiles
	}
	dir := r.cacheDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	locked, err := r.lockCache(ctx, dir)
	if err != nil {
		return err
	}
	defer locked.Close()

	tmpTgz := filepath.Join(dir, "pending.tgz")
	tmpMeta := filepath.Join(dir, "pending.meta")
	if err := os.Remove(tmpTgz); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(tmpMeta); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	f, err := os.OpenFile(tmpTgz, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmpTgz)

	packErr := packCache(ctx, f, ws, paths, r.cacheMaxEntry(), defaultMaxCacheUnpacked, defaultMaxCacheEntries)
	closeErr := f.Close()
	if err := errors.Join(packErr, closeErr); err != nil {
		return err
	}

	fi, err := os.Stat(tmpTgz)
	if err != nil {
		return err
	}

	ns := cacheNamespace(r.cfg.Server, p.Cache.Write, p.Spec.Fork, paths)
	destBase := cacheEntryBase(ns, effectiveKey)
	destTgz := filepath.Join(dir, destBase)

	if err := makeCacheRoom(dir, destBase, fi.Size(), r.cacheMaxBytes(), r.cacheMaxCount()); err != nil {
		return err
	}

	metaBytes, err := json.Marshal(cacheMeta{Key: effectiveKey})
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmpMeta, metaBytes, 0o600); err != nil {
		return err
	}
	defer os.Remove(tmpMeta)

	if err := os.Rename(tmpTgz, destTgz); err != nil {
		return err
	}
	if err := os.Rename(tmpMeta, cacheMetaPath(destTgz)); err != nil {
		return err
	}
	return nil
}

type cacheLimitWriter struct {
	ctx  context.Context
	w    io.Writer
	left int64
}

func (w *cacheLimitWriter) Write(b []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(b)) > w.left {
		return 0, errors.New("cache size limit exceeded")
	}
	w.left -= int64(len(b))
	return w.w.Write(b)
}

func packCache(ctx context.Context, w io.Writer, ws string, paths []string, maxCompressed, maxUnpacked int64, maxEntries int) error {
	root, err := os.OpenRoot(ws)
	if err != nil {
		return err
	}
	defer root.Close()

	gz := gzip.NewWriter(&cacheLimitWriter{ctx: ctx, w: w, left: maxCompressed})
	tw := tar.NewWriter(&cacheLimitWriter{ctx: ctx, w: gz, left: maxUnpacked})
	entries := 0

	for _, name := range paths {
		sym, err := hasSymlinkComponent(root, name)
		if errors.Is(err, os.ErrNotExist) || sym {
			continue
		}
		if err != nil {
			return err
		}
		fi, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 || (!fi.IsDir() && !fi.Mode().IsRegular()) {
			continue
		}
		err = fs.WalkDir(root.FS(), name, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, ok := ci.CleanCachePath(p); !ok {
				return fmt.Errorf("invalid cache entry %q", p)
			}
			typ := d.Type()
			if typ&fs.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				entries++
				if entries > maxEntries {
					return fmt.Errorf("cache exceeds %d entries", maxEntries)
				}
				di, err := d.Info()
				if err != nil {
					return err
				}
				hdr, err := tar.FileInfoHeader(di, "")
				if err != nil {
					return err
				}
				hdr.Name = p
				hdr.Mode = int64(di.Mode().Perm())
				hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
				return tw.WriteHeader(hdr)
			}
			if !typ.IsRegular() {
				return nil
			}
			f, err := root.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				return err
			}
			if !st.Mode().IsRegular() {
				return nil
			}
			entries++
			if entries > maxEntries {
				return fmt.Errorf("cache exceeds %d entries", maxEntries)
			}
			hdr, err := tar.FileInfoHeader(st, "")
			if err != nil {
				return err
			}
			hdr.Name = p
			hdr.Mode = int64(st.Mode().Perm())
			hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			_, err = io.CopyN(tw, f, st.Size())
			return err
		})
		if err != nil {
			return err
		}
	}
	if entries == 0 {
		return errNoCacheFiles
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// makeCacheRoom evicts least-recently-used archives (oldest ModTime first)
// until adding newSize bytes as destBase fits within limit and maxCount.
// It also removes orphan metadata files whose archives are gone.
func makeCacheRoom(dir, destBase string, newSize, limit int64, maxCount int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	haveTgz := map[string]bool{}
	var files []os.FileInfo
	total := newSize
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".tgz") {
			continue
		}
		haveTgz[name] = true
		if name == destBase || name == "pending.tgz" {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		files = append(files, fi)
		total += fi.Size()
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".meta") || name == "pending.meta" {
			continue
		}
		tgz := strings.TrimSuffix(name, ".meta") + ".tgz"
		if !haveTgz[tgz] {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].ModTime().Equal(files[j].ModTime()) {
			return files[i].ModTime().Before(files[j].ModTime())
		}
		return files[i].Name() < files[j].Name()
	})
	for i, fi := range files {
		if total <= limit && len(files)-i < maxCount {
			break
		}
		removeCacheEntry(filepath.Join(dir, fi.Name()))
		total -= fi.Size()
	}
	return nil
}
