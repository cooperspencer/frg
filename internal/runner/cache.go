package runner

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/filelock"
	"github.com/klauspost/compress/zstd"
)

const (
	defaultMaxCacheBytes    int64 = 1 << 30   // 1 GiB total cache directory limit
	defaultMaxCacheEntry    int64 = 256 << 20 // 256 MiB max compressed archive
	defaultMaxCacheUnpacked int64 = 1 << 30   // 1 GiB max unpacked archive, more with a higher entry limit
	defaultMaxCacheEntries        = 65536     // max tar entries per archive
	defaultMaxCacheCount          = 256       // max archives in cache directory
	maxCacheHashFiles             = 64        // max files hashed by cache.files
	maxCacheHashBytes       int64 = 16 << 20  // 16 MiB total bytes hashed by cache.files
	maxCacheMetaBytes       int64 = 4096      // max metadata sidecar size

	// Time to send or fetch a shared archive of up to defaultMaxCacheEntry.
	cacheTransferTimeout = 2 * time.Minute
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

// cacheMaxEntry is the most bytes one compressed archive may have. An archive
// must also fit into the local cache directory, if this runner has one.
func (r *Runner) cacheMaxEntry() int64 {
	limit := defaultMaxCacheEntry
	if r.cfg.CacheMaxEntryBytes > 0 {
		limit = r.cfg.CacheMaxEntryBytes
	}
	if r.cacheEnabled() {
		limit = min(limit, r.cacheMaxBytes())
	}
	return limit
}

// cacheMaxUnpacked grows with the limit for compressed archives, so that
// raising that one is enough.
func (r *Runner) cacheMaxUnpacked() int64 {
	return max(defaultMaxCacheUnpacked, 4*r.cacheMaxEntry())
}

// cacheTimeout gives larger archives proportionally more time.
func (r *Runner) cacheTimeout() time.Duration {
	return max(cacheTransferTimeout, time.Duration(float64(cacheTransferTimeout)*float64(r.cacheMaxEntry())/float64(defaultMaxCacheEntry)))
}

// runnerOSArch identifies this runner's platform for architecture-specific
// cache isolation (e.g. "linux/amd64", "linux/arm64").
func runnerOSArch() string { return runtime.GOOS + "/" + runtime.GOARCH }

func expandRunnerCacheExpr(s string) string {
	s = strings.ReplaceAll(s, "${{ runner.os }}", runtime.GOOS)
	s = strings.ReplaceAll(s, "${{ runner.arch }}", runtime.GOARCH)
	return s
}

// cachePathsHash hashes the canonical sorted path list into a 32-hex identifier
// used by both local and shared server caches.
func cachePathsHash(paths []string) string {
	sorted := slices.Clone(paths)
	sort.Strings(sorted)
	b, _ := json.Marshal(sorted)
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum[:16])
}

// cacheNamespace hashes the server URL, server-assigned scope, fork bit,
// OS/arch, and canonical path list into a fixed-length hex prefix so no
// user-controlled string ever becomes a filesystem path component.
func cacheNamespace(server, scope string, fork bool, paths []string) string {
	sorted := slices.Clone(paths)
	sort.Strings(sorted)
	b, _ := json.Marshal([]any{server, scope, fork, runnerOSArch(), sorted})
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

// resolveCacheKey computes the effective primary cache key, expanding
// ${{ runner.os }}/${{ runner.arch }} and appending a deterministic content
// hash of matched regular files (supporting ** globs) when cache.files is set.
func resolveCacheKey(ws string, c *ci.Cache) (string, error) {
	baseKey := expandRunnerCacheExpr(c.Key)
	if c == nil || len(c.Files) == 0 {
		return baseKey, nil
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		return "", err
	}
	defer root.Close()
	fsys := root.FS()

	seen := map[string]bool{}
	var matched []string
	var recursivePats []string
	for _, raw := range c.Files {
		pat, ok := ci.CleanCacheFilePattern(raw)
		if !ok {
			return "", fmt.Errorf("invalid cache files pattern %q", raw)
		}
		if strings.Contains(pat, "**") {
			recursivePats = append(recursivePats, pat)
			continue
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
	if len(recursivePats) > 0 {
		_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || p == "." {
				return nil
			}
			if p == ".git" || strings.HasPrefix(p, ".frg-") {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			if ci.MatchAnyGlob(recursivePats, p) && !seen[p] {
				seen[p] = true
				matched = append(matched, p)
			}
			return nil
		})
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
		f, st, err := openRegular(root, rel)
		if err != nil {
			return "", err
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
	return fmt.Sprintf("%s-%x", baseKey, sum[:8]), nil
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

type resolvedCacheEntry struct {
	spec ci.Cache
	key  string
}

func (r *Runner) restoreAllCaches(ctx context.Context, p *ci.JobPayload, ws string, out io.Writer) []resolvedCacheEntry {
	caches := p.Spec.AllCaches()
	if len(caches) == 0 {
		return nil
	}
	outList := make([]resolvedCacheEntry, 0, len(caches))
	for i := range caches {
		c := caches[i]
		key, err := resolveCacheKey(ws, &c)
		if err != nil {
			fmt.Fprintf(out, "%s[frg] cache key unavailable: %v%s\n", cYellow, err, cReset)
			continue
		}
		outList = append(outList, resolvedCacheEntry{spec: c, key: key})
		if !c.AllowsPull() {
			fmt.Fprintf(out, "[frg] cache %q policy is %s: skipping restore\n", key, c.EffectivePolicy())
			continue
		}
		r.restoreOneCache(ctx, p, &c, key, ws, out)
	}
	return outList
}

func (r *Runner) saveAllCaches(ctx context.Context, p *ci.JobPayload, status string, entries []resolvedCacheEntry, ws string, out io.Writer) {
	if p.Cache == nil || p.Cache.Write == "" {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		c := entry.spec
		if !c.ShouldSave(status) {
			continue
		}
		if err := r.saveOneCache(ctx, p, &c, entry.key, ws); err != nil {
			fmt.Fprintf(out, "[frg] cache %q not saved: %v\n", entry.key, err)
		} else {
			fmt.Fprintf(out, "[frg] cache saved %q\n", entry.key)
		}
	}
}

func (r *Runner) restoreCache(ctx context.Context, p *ci.JobPayload, effectiveKey, ws string, out io.Writer) {
	if p.Spec.Cache == nil {
		return
	}
	r.restoreOneCache(ctx, p, p.Spec.Cache, effectiveKey, ws, out)
}

func (r *Runner) restoreOneCache(ctx context.Context, p *ci.JobPayload, c *ci.Cache, effectiveKey, ws string, out io.Writer) {
	if c == nil {
		return
	}
	if p.Cache == nil || len(p.Cache.Read) == 0 {
		fmt.Fprintln(out, "[frg] caching disabled for this run")
		return
	}
	if !r.cacheEnabled() && !p.Cache.Remote {
		fmt.Fprintln(out, "[frg] dependency cache disabled on this runner")
		return
	}
	paths := c.CleanPaths()
	if len(paths) == 0 {
		return
	}
	restoreKeys := make([]string, 0, len(c.EffectiveRestoreKeys()))
	for _, rk := range c.EffectiveRestoreKeys() {
		restoreKeys = append(restoreKeys, expandRunnerCacheExpr(rk))
	}

	dir := r.cacheDir()
	// 1. Try local exact primary key match first (zero network RTT).
	if r.cacheEnabled() {
		for _, scope := range p.Cache.Read {
			if ctx.Err() != nil || !ci.ValidCacheScope(scope) {
				continue
			}
			ns := cacheNamespace(r.cfg.Server, scope, p.Spec.Fork, paths)
			tgzPath := filepath.Join(dir, cacheEntryBase(ns, effectiveKey))
			err := loadEntry(ctx, tgzPath, ws, paths, r.cacheMaxEntry(), r.cacheMaxUnpacked(), defaultMaxCacheEntries)
			if err == nil {
				now := time.Now()
				_ = os.Chtimes(tgzPath, now, now)
				_ = os.Chtimes(cacheMetaPath(tgzPath), now, now)
				fmt.Fprintf(out, "[frg] cache hit %q\n", effectiveKey)
				return
			}
			if errors.Is(err, errCachePathExists) {
				fmt.Fprintf(out, "[frg] skipping cache %q: %v\n", effectiveKey, err)
				continue
			}
			if !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(out, "[frg] ignoring corrupt cache %q: %v\n", effectiveKey, err)
				removeCacheEntry(tgzPath)
			}
		}
	}

	// 2. Try server-backed shared dependency cache (supports exact + restore_keys).
	if p.Cache.Remote && r.cfg.Server != "" {
		if hit, matchedKey, err := r.pullSharedCache(ctx, p, paths, effectiveKey, restoreKeys, ws); err == nil && hit {
			fmt.Fprintf(out, "[frg] shared cache hit %q\n", matchedKey)
			return
		} else if err != nil {
			if errors.Is(err, errCachePathExists) {
				fmt.Fprintf(out, "[frg] skipping shared cache: %v\n", err)
			} else {
				fmt.Fprintf(out, "[frg] shared cache unavailable (continuing): %v\n", err)
			}
		}
	}

	// 3. Fall back to local runner restore_keys.
	if r.cacheEnabled() && len(restoreKeys) > 0 {
		for _, scope := range p.Cache.Read {
			if ctx.Err() != nil || !ci.ValidCacheScope(scope) {
				continue
			}
			ns := cacheNamespace(r.cfg.Server, scope, p.Spec.Fork, paths)
			tried := map[string]bool{cacheEntryBase(ns, effectiveKey): true}
			tryFile := func(base, matchedKey string) bool {
				if tried[base] {
					return false
				}
				tried[base] = true
				tgzPath := filepath.Join(dir, base)
				err := loadEntry(ctx, tgzPath, ws, paths, r.cacheMaxEntry(), r.cacheMaxUnpacked(), defaultMaxCacheEntries)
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
			var candidates []cacheCandidate
			loaded := false
			for _, rk := range restoreKeys {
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

func (r *Runner) pullSharedCache(ctx context.Context, p *ci.JobPayload, paths []string, primaryKey string, restoreKeys []string, ws string) (bool, string, error) {
	q := url.Values{
		"attempt":    {fmt.Sprintf("%d", p.Attempt)},
		"os_arch":    {runnerOSArch()},
		"paths_hash": {cachePathsHash(paths)},
		"key":        {primaryKey},
	}
	for _, rk := range restoreKeys {
		q.Add("restore_key", rk)
	}
	reqCtx, cancel := context.WithTimeout(ctx, r.cacheTimeout())
	defer cancel()
	endpoint := fmt.Sprintf("%s/api/v1/runner/jobs/%d/cache?%s", r.cfg.Server, p.JobID, q.Encode())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, "", err
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
	resp, err := (&http.Client{Transport: r.http.Transport}).Do(req)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return false, "", nil
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return false, "", fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	matchedKey := resp.Header.Get("X-FRG-Cache-Key")
	if matchedKey == "" {
		matchedKey = primaryKey
	}
	wantSHA := strings.ToLower(strings.TrimSpace(resp.Header.Get("X-FRG-SHA256")))
	comp := strings.ToLower(strings.TrimSpace(resp.Header.Get("X-FRG-Compression")))
	if comp == "" {
		comp = "zstd"
	}
	h := sha256.New()
	tr := io.TeeReader(resp.Body, h)
	verify := func() error {
		if wantSHA == "" {
			return nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(tr, 64<<10))
		if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
			return fmt.Errorf("shared cache checksum mismatch")
		}
		return nil
	}
	if err := loadEntryReaderVerified(reqCtx, tr, comp, ws, paths, r.cacheMaxEntry(), r.cacheMaxUnpacked(), defaultMaxCacheEntries, verify); err != nil {
		return false, "", err
	}
	return true, matchedKey, nil
}

func (r *Runner) pushSharedCache(ctx context.Context, p *ci.JobPayload, c *ci.Cache, paths []string, effectiveKey, ws string) error {
	comp := c.EffectiveCompression()
	q := url.Values{
		"attempt":     {fmt.Sprintf("%d", p.Attempt)},
		"os_arch":     {runnerOSArch()},
		"paths_hash":  {cachePathsHash(paths)},
		"key":         {effectiveKey},
		"compression": {comp},
	}
	if c.ExpireIn != "" {
		q.Set("expire_in", c.ExpireIn)
	}
	pr, pw := io.Pipe()
	var packErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		packErr = packCacheWithCompression(ctx, pw, ws, paths, comp, r.cacheMaxEntry(), r.cacheMaxUnpacked(), defaultMaxCacheEntries)
		pw.CloseWithError(packErr)
	}()
	reqCtx, cancel := context.WithTimeout(ctx, r.cacheTimeout())
	defer cancel()
	endpoint := fmt.Sprintf("%s/api/v1/runner/jobs/%d/cache?%s", r.cfg.Server, p.JobID, q.Encode())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, endpoint, pr)
	if err != nil {
		pr.Close()
		<-done
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := (&http.Client{Transport: r.http.Transport}).Do(req)
	pr.Close()
	<-done
	if errors.Is(packErr, errNoCacheFiles) {
		if resp != nil {
			resp.Body.Close()
		}
		return errNoCacheFiles
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return packErr
}

// loadEntry unpacks a local gzip cache archive into a private staging directory
// inside ws and moves declared paths into place only after full verification.
func loadEntry(ctx context.Context, file, ws string, paths []string, maxCompressed, maxUnpacked int64, maxEntries int) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	return loadEntryReader(ctx, f, "gzip", ws, paths, maxCompressed, maxUnpacked, maxEntries)
}

func loadEntryReader(ctx context.Context, r io.Reader, compression, ws string, paths []string, maxCompressed, maxUnpacked int64, maxEntries int) error {
	return loadEntryReaderVerified(ctx, r, compression, ws, paths, maxCompressed, maxUnpacked, maxEntries, nil)
}

func loadEntryReaderVerified(ctx context.Context, r io.Reader, compression, ws string, paths []string, maxCompressed, maxUnpacked int64, maxEntries int, verify func() error) error {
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

	lr := &io.LimitedReader{R: r, N: maxCompressed + 1}
	var dec io.Reader
	var closeDec func() error
	switch strings.ToLower(strings.TrimSpace(compression)) {
	case "zstd", "zst":
		zr, err := zstd.NewReader(lr, zstd.WithDecoderMaxMemory(64<<20), zstd.WithDecoderMaxWindow(16<<20))
		if err != nil {
			return fmt.Errorf("zstd header: %w", err)
		}
		dec = zr
		closeDec = func() error {
			err := drainArchive(zr)
			zr.Close()
			if err != nil {
				return fmt.Errorf("zstd trailer: %w", err)
			}
			return nil
		}
	default:
		gz, err := gzip.NewReader(lr)
		if err != nil {
			return fmt.Errorf("gzip header: %w", err)
		}
		dec = gz
		closeDec = func() error {
			err := drainArchive(gz)
			if cerr := gz.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("gzip trailer: %w", err)
			}
			return nil
		}
	}
	var stream *io.LimitedReader
	if maxUnpacked > 0 {
		// Allow tar framing overhead (512B/entry + 64 MiB cap) on top of maxUnpacked.
		streamCap := maxUnpacked + int64(maxEntries)*1024 + (64 << 20)
		stream = &io.LimitedReader{R: dec, N: streamCap + 1}
		dec = stream
	}
	tr := tar.NewReader(dec)

	entries := 0
	var unpacked int64
	for {
		if err := ctx.Err(); err != nil {
			_ = closeDec()
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = closeDec()
			return fmt.Errorf("tar read: %w", err)
		}
		entries++
		if entries > maxEntries {
			_ = closeDec()
			return fmt.Errorf("cache archive exceeds %d entries", maxEntries)
		}
		rawName := strings.TrimSuffix(hdr.Name, "/")
		name, ok := ci.CleanCachePath(rawName)
		if !ok || !pathWithinAny(name, paths) {
			_ = closeDec()
			return fmt.Errorf("disallowed tar entry %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := createSafeDirs(stageRoot, name); err != nil {
				_ = closeDec()
				return err
			}
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > maxUnpacked-unpacked {
				_ = closeDec()
				return errors.New("cache unpacked size limit exceeded")
			}
			if err := createSafeDirs(stageRoot, stdpath.Dir(name)); err != nil {
				_ = closeDec()
				return err
			}
			mode := (fs.FileMode(hdr.Mode) & 0o777) | 0o600
			dst, err := stageRoot.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
			if err != nil {
				_ = closeDec()
				return err
			}
			n, copyErr := io.CopyN(dst, tr, hdr.Size)
			closeErr := dst.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				_ = closeDec()
				return err
			}
			if n != hdr.Size {
				_ = closeDec()
				return io.ErrUnexpectedEOF
			}
			unpacked += n
		default:
			_ = closeDec()
			return fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}
	if stream != nil && stream.N == 0 {
		_ = closeDec()
		return errors.New("cache decompression limit exceeded")
	}
	if err := closeDec(); err != nil {
		return err
	}
	if lr.N == 0 {
		return errors.New("cache archive exceeds compressed size limit")
	}
	// Verify integrity BEFORE renaming staged files into the workspace so a
	// checksum mismatch never leaves unverified files behind in ws.
	if verify != nil {
		if err := verify(); err != nil {
			return err
		}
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

// saveCache archives p.Spec.Cache into CacheDir (and shared remote cache if enabled).
func (r *Runner) saveCache(ctx context.Context, p *ci.JobPayload, effectiveKey, ws string) error {
	if p.Spec.Cache == nil {
		return nil
	}
	return r.saveOneCache(ctx, p, p.Spec.Cache, effectiveKey, ws)
}

func (r *Runner) saveOneCache(ctx context.Context, p *ci.JobPayload, c *ci.Cache, effectiveKey, ws string) error {
	if c == nil || p.Cache == nil || !ci.ValidCacheScope(p.Cache.Write) {
		return nil
	}
	paths := c.CleanPaths()
	if len(paths) == 0 {
		return errNoCacheFiles
	}
	var errs []error
	if r.cacheEnabled() {
		if err := r.saveLocalCache(ctx, p, paths, effectiveKey, ws); err != nil {
			errs = append(errs, err)
		}
	}
	if p.Cache.Remote && r.cfg.Server != "" {
		if err := r.pushSharedCache(ctx, p, c, paths, effectiveKey, ws); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) saveLocalCache(ctx context.Context, p *ci.JobPayload, paths []string, effectiveKey, ws string) error {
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

	packErr := packCache(ctx, f, ws, paths, r.cacheMaxEntry(), r.cacheMaxUnpacked(), defaultMaxCacheEntries)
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
	return packCacheWithCompression(ctx, w, ws, paths, "gzip", maxCompressed, maxUnpacked, maxEntries)
}

func packCacheWithCompression(ctx context.Context, w io.Writer, ws string, paths []string, compression string, maxCompressed, maxUnpacked int64, maxEntries int) error {
	root, err := os.OpenRoot(ws)
	if err != nil {
		return err
	}
	defer root.Close()

	limW := &cacheLimitWriter{ctx: ctx, w: w, left: maxCompressed}
	var cw io.WriteCloser
	switch strings.ToLower(strings.TrimSpace(compression)) {
	case "zstd", "zst":
		zw, err := zstd.NewWriter(limW, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if err != nil {
			return err
		}
		cw = zw
	default:
		cw = gzip.NewWriter(limW)
	}
	tw := tar.NewWriter(&cacheLimitWriter{ctx: ctx, w: cw, left: maxUnpacked})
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
			f, st, err := openRegular(root, p)
			if err != nil {
				return err
			}
			defer f.Close()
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
		_ = cw.Close()
		return err
	}
	return cw.Close()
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
