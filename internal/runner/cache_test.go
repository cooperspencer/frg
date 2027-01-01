package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/rs/zerolog"
)

func cacheTestRunner(t *testing.T, cacheDir string, maxBytes int64, maxCount int) *Runner {
	t.Helper()
	r, err := New(Config{
		Server:        "http://127.0.0.1:1",
		Token:         "fgr_test",
		Executor:      "shell",
		WorkDir:       t.TempDir(),
		CacheDir:      cacheDir,
		CacheMaxBytes: maxBytes,
		CacheMaxCount: maxCount,
	}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func writeWorkspaceFiles(t *testing.T, ws string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(ws, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func makeRawTarGz(t *testing.T, path string, entries []struct {
	name     string
	typeflag byte
	body     string
	linkname string
	mode     int64
}) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
			if e.typeflag == tar.TypeDir {
				mode = 0o755
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Size:     int64(len(e.body)),
			Mode:     mode,
			Linkname: e.linkname,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCacheHitFallbackAndCorruptEviction(t *testing.T) {
	t.Parallel()

	cacheDir := filepath.Join(t.TempDir(), "cache")
	r := cacheTestRunner(t, cacheDir, 0, 0)

	baseSpec := ci.JobSpec{
		Cache: &ci.Cache{
			Key:   "go-v1",
			Paths: ci.StringList{"build/deps", "sum"},
		},
	}
	p := &ci.JobPayload{
		Cache: &ci.CacheScope{Write: "repo1:protected", Read: []string{"repo1:protected"}},
		Spec:  baseSpec,
	}

	ws := t.TempDir()
	writeWorkspaceFiles(t, ws, map[string]string{
		"build/deps/a": "v1-data",
		"sum":          "v1-sum",
	})
	if err := r.saveCache(t.Context(), p, "go-v1", ws); err != nil {
		t.Fatalf("saveCache v1: %v", err)
	}

	// Different scope must miss.
	otherScope := *p
	otherScope.Cache = &ci.CacheScope{Write: "repo1:unprotected", Read: []string{"repo1:unprotected"}}
	{
		dir := t.TempDir()
		var log strings.Builder
		r.restoreCache(t.Context(), &otherScope, "go-v1", dir, &log)
		if !strings.Contains(log.String(), "cache miss") {
			t.Fatalf("other scope should miss: %s", log.String())
		}
	}

	// Fork defense-in-depth: even with identical scope string, Fork=true misses non-fork cache.
	forkPayload := *p
	forkPayload.Spec.Fork = true
	{
		dir := t.TempDir()
		var log strings.Builder
		r.restoreCache(t.Context(), &forkPayload, "go-v1", dir, &log)
		if !strings.Contains(log.String(), "cache miss") {
			t.Fatalf("fork payload should miss non-fork cache: %s", log.String())
		}
	}

	// Exact hit on same scope restores all files.
	{
		dir := t.TempDir()
		var log strings.Builder
		r.restoreCache(t.Context(), p, "go-v1", dir, &log)
		if !strings.Contains(log.String(), `cache hit "go-v1"`) {
			t.Fatalf("expected exact hit: %s", log.String())
		}
		if b, err := os.ReadFile(filepath.Join(dir, "build/deps/a")); err != nil || string(b) != "v1-data" {
			t.Fatalf("restored build/deps/a = %q, %v", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "sum")); err != nil || string(b) != "v1-sum" {
			t.Fatalf("restored sum = %q, %v", b, err)
		}
	}

	// Save a newer key go-v2, then corrupt its gzip trailer byte.
	ws2 := t.TempDir()
	writeWorkspaceFiles(t, ws2, map[string]string{
		"build/deps/a": "v2-data",
		"sum":          "v2-sum",
	})
	if err := r.saveCache(t.Context(), p, "go-v2", ws2); err != nil {
		t.Fatalf("saveCache v2: %v", err)
	}
	ns := cacheNamespace(r.cfg.Server, p.Cache.Write, false, p.Spec.Cache.CleanPaths())
	v2Path := filepath.Join(cacheDir, cacheEntryBase(ns, "go-v2"))
	data, err := os.ReadFile(v2Path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 0xff // corrupt gzip trailer
	if err := os.WriteFile(v2Path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	// Restore go-v2 without fallback: treated as clean miss AND corrupt archive is evicted.
	{
		dir := t.TempDir()
		var log strings.Builder
		r.restoreCache(t.Context(), p, "go-v2", dir, &log)
		if !strings.Contains(log.String(), "ignoring corrupt cache") || !strings.Contains(log.String(), "cache miss") {
			t.Fatalf("expected corrupt miss log: %s", log.String())
		}
		if _, err := os.Stat(v2Path); !os.IsNotExist(err) {
			t.Errorf("corrupt archive %s was not evicted", v2Path)
		}
		if _, err := os.Stat(cacheMetaPath(v2Path)); !os.IsNotExist(err) {
			t.Errorf("corrupt archive meta was not evicted")
		}
		// Workspace must remain completely clean (no partial files).
		if got := names(t, dir); got != "" {
			t.Errorf("corrupt restore left files in workspace: %q", got)
		}
	}

	// Re-create corrupt go-v2 and restore with prefix restore_keys ["go-"]:
	// skips & evicts corrupt go-v2, falls back to valid go-v1!
	if err := os.WriteFile(v2Path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	pFallback := *p
	pFallback.Spec.Cache = &ci.Cache{
		Key:         "go-v2",
		RestoreKeys: ci.StringList{"go-"},
		Paths:       ci.StringList{"build/deps", "sum"},
	}
	{
		dir := t.TempDir()
		var log strings.Builder
		r.restoreCache(t.Context(), &pFallback, "go-v2", dir, &log)
		if !strings.Contains(log.String(), `cache hit "go-v1"`) {
			t.Fatalf("expected prefix fallback hit go-v1: %s", log.String())
		}
		if b, err := os.ReadFile(filepath.Join(dir, "build/deps/a")); err != nil || string(b) != "v1-data" {
			t.Fatalf("fallback restored build/deps/a = %q, %v", b, err)
		}
	}
}

func TestCachePrefixFallbackPicksNewestAndRespectsOrder(t *testing.T) {
	t.Parallel()

	cacheDir := filepath.Join(t.TempDir(), "cache")
	r := cacheTestRunner(t, cacheDir, 0, 0)
	c := &ci.Cache{
		Key:         "deps-new",
		RestoreKeys: ci.StringList{"deps-linux-", "deps-"},
		Paths:       ci.StringList{"deps"},
	}
	p := &ci.JobPayload{
		Cache: &ci.CacheScope{Write: "r:protected", Read: []string{"r:protected"}},
		Spec:  ci.JobSpec{Cache: c},
	}

	saveKey := func(key, content string, mtime time.Time) {
		t.Helper()
		ws := t.TempDir()
		writeWorkspaceFiles(t, ws, map[string]string{"deps/val": content})
		if err := r.saveCache(t.Context(), p, key, ws); err != nil {
			t.Fatal(err)
		}
		ns := cacheNamespace(r.cfg.Server, p.Cache.Write, false, c.CleanPaths())
		tgz := filepath.Join(cacheDir, cacheEntryBase(ns, key))
		if err := os.Chtimes(tgz, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	t0 := time.Now().Add(-3 * time.Hour)
	t1 := time.Now().Add(-2 * time.Hour)
	t2 := time.Now().Add(-1 * time.Hour)
	saveKey("deps-linux-old", "linux-old", t0)
	saveKey("deps-linux-mid", "linux-mid", t1)
	saveKey("deps-macos-newest", "macos-newest", t2)

	// restore_keys[0] = "deps-linux-" wins over "deps-" even though macos is newer,
	// and within "deps-linux-", "deps-linux-mid" wins over "deps-linux-old".
	dir := t.TempDir()
	var log strings.Builder
	r.restoreCache(t.Context(), p, "deps-linux-brandnew", dir, &log)
	if !strings.Contains(log.String(), `cache hit "deps-linux-mid"`) {
		t.Fatalf("expected deps-linux-mid hit, got: %s", log.String())
	}
	if b, err := os.ReadFile(filepath.Join(dir, "deps/val")); err != nil || string(b) != "linux-mid" {
		t.Fatalf("got %q, %v", b, err)
	}
}

func TestCacheResolveFilesKey(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	writeWorkspaceFiles(t, ws, map[string]string{
		"go.sum": "mod a v1.0.0\n",
	})
	c := &ci.Cache{Key: "go", Files: ci.StringList{"go.sum"}, Paths: ci.StringList{"deps"}}
	k1, err := resolveCacheKey(ws, c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(k1, "go-") || len(k1) != len("go-")+16 {
		t.Fatalf("unexpected resolved key %q", k1)
	}
	// Changing go.sum changes resolved key.
	writeWorkspaceFiles(t, ws, map[string]string{
		"go.sum": "mod a v2.0.0\n",
	})
	k2, err := resolveCacheKey(ws, c)
	if err != nil {
		t.Fatal(err)
	}
	if k1 == k2 {
		t.Fatalf("resolved key did not change when go.sum changed: %q", k1)
	}
}

func TestCacheEvictionBySizeAndCountLRU(t *testing.T) {
	t.Parallel()

	t.Run("evict by byte limit respects LRU touch", func(t *testing.T) {
		cacheDir := filepath.Join(t.TempDir(), "cache")
		// Small limit so at most 2 archives fit (~150 bytes each).
		r := cacheTestRunner(t, cacheDir, 420, 10)
		p := &ci.JobPayload{
			Cache: &ci.CacheScope{Write: "r:protected", Read: []string{"r:protected"}},
			Spec:  ci.JobSpec{Cache: &ci.Cache{Key: "k", Paths: ci.StringList{"deps"}}},
		}
		ns := cacheNamespace(r.cfg.Server, p.Cache.Write, false, p.Spec.Cache.CleanPaths())

		saveAt := func(key string, mtime time.Time) string {
			t.Helper()
			ws := t.TempDir()
			// ~150 bytes compressed with distinct incompressible-ish text
			writeWorkspaceFiles(t, ws, map[string]string{"deps/f": key + "-" + strings.Repeat("abcdefghij0123456789", 5)})
			if err := r.saveCache(t.Context(), p, key, ws); err != nil {
				t.Fatalf("save %s: %v", key, err)
			}
			tgz := filepath.Join(cacheDir, cacheEntryBase(ns, key))
			if err := os.Chtimes(tgz, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			return tgz
		}

		t1 := time.Now().Add(-2 * time.Hour)
		t2 := time.Now().Add(-1 * time.Hour)
		k1Path := saveAt("k1", t1)
		k2Path := saveAt("k2", t2)

		// Touch k1 via cache restore so k2 becomes the least-recently-used entry!
		var log strings.Builder
		r.restoreCache(t.Context(), p, "k1", t.TempDir(), &log)
		if !strings.Contains(log.String(), `cache hit "k1"`) {
			t.Fatalf("expected k1 hit: %s", log.String())
		}

		// Save k3: total exceeds 420 bytes -> k2 (oldest LRU) must be evicted, k1 and k3 remain!
		k3Path := saveAt("k3", time.Now())

		if _, err := os.Stat(k2Path); !os.IsNotExist(err) {
			t.Errorf("least-recently-used k2 was not evicted")
		}
		if _, err := os.Stat(cacheMetaPath(k2Path)); !os.IsNotExist(err) {
			t.Errorf("evicted k2 meta was not removed")
		}
		for _, keep := range []string{k1Path, k3Path} {
			if _, err := os.Stat(keep); err != nil {
				t.Errorf("expected %s to remain: %v", keep, err)
			}
		}
	})

	t.Run("evict by count limit", func(t *testing.T) {
		dir := t.TempDir()
		for i, name := range []string{"a.tgz", "b.tgz"} {
			f := filepath.Join(dir, name)
			if err := os.WriteFile(f, []byte("abc"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cacheMetaPath(f), []byte(`{"key":"x"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			tm := time.Unix(int64(i)+10, 0)
			if err := os.Chtimes(f, tm, tm); err != nil {
				t.Fatal(err)
			}
		}
		if err := makeCacheRoom(dir, "new.tgz", 3, 1000, 2); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "a.tgz")); !os.IsNotExist(err) {
			t.Errorf("a.tgz should be evicted")
		}
		if _, err := os.Stat(filepath.Join(dir, "a.meta")); !os.IsNotExist(err) {
			t.Errorf("a.meta should be evicted")
		}
		if _, err := os.Stat(filepath.Join(dir, "b.tgz")); err != nil {
			t.Errorf("b.tgz should remain: %v", err)
		}
	})
}

func TestCachePathTraversalAndSymlinkSafety(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symlink/fifo test requires unix")
	}

	t.Run("save skips symlinks and fifos and never leaks outside files", func(t *testing.T) {
		base := t.TempDir()
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		secretFile := filepath.Join(outside, "secret.txt")
		if err := os.WriteFile(secretFile, []byte("HOST_SECRET"), 0o600); err != nil {
			t.Fatal(err)
		}

		ws := filepath.Join(base, "ws")
		writeWorkspaceFiles(t, ws, map[string]string{
			"deps/good.txt": "safe-value",
		})
		if err := os.Symlink(secretFile, filepath.Join(ws, "deps/escape-abs")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../outside/secret.txt", filepath.Join(ws, "deps/escape-rel")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(ws, "symlink-root")); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(ws, "deps/hang.fifo"), 0o600); err != nil {
			t.Fatal(err)
		}

		cacheDir := filepath.Join(base, "cache")
		r := cacheTestRunner(t, cacheDir, 0, 0)
		p := &ci.JobPayload{
			Cache: &ci.CacheScope{Write: "r:protected", Read: []string{"r:protected"}},
			Spec:  ci.JobSpec{Cache: &ci.Cache{Key: "safe", Paths: ci.StringList{"deps", "symlink-root"}}},
		}
		if err := r.saveCache(t.Context(), p, "safe", ws); err != nil {
			t.Fatalf("saveCache: %v", err)
		}

		// Restore into fresh workspace: only deps/good.txt may exist; no symlinks, no FIFOs, no secret.
		dst := t.TempDir()
		var log strings.Builder
		r.restoreCache(t.Context(), p, "safe", dst, &log)
		if !strings.Contains(log.String(), `cache hit "safe"`) {
			t.Fatalf("expected hit: %s", log.String())
		}
		if b, err := os.ReadFile(filepath.Join(dst, "deps/good.txt")); err != nil || string(b) != "safe-value" {
			t.Fatalf("deps/good.txt = %q, %v", b, err)
		}
		for _, forbidden := range []string{"deps/escape-abs", "deps/escape-rel", "deps/hang.fifo", "symlink-root"} {
			if _, err := os.Lstat(filepath.Join(dst, forbidden)); !os.IsNotExist(err) {
				t.Errorf("forbidden entry %q was restored", forbidden)
			}
		}
	})

	t.Run("restore rejects malicious tar entries and evicts archive", func(t *testing.T) {
		maliciousCases := map[string][]struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{
			"parent traversal": {
				{name: "../pwned", typeflag: tar.TypeReg, body: "evil"},
			},
			"nested traversal": {
				{name: "deps/../../pwned", typeflag: tar.TypeReg, body: "evil"},
			},
			"absolute path": {
				{name: "/tmp/pwned", typeflag: tar.TypeReg, body: "evil"},
			},
			"git hooks": {
				{name: ".git/hooks/post-checkout", typeflag: tar.TypeReg, body: "evil"},
			},
			"outside declared paths": {
				{name: "Makefile", typeflag: tar.TypeReg, body: "evil"},
			},
			"symlink entry": {
				{name: "deps/link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
			},
			"hardlink entry": {
				{name: "deps/hlink", typeflag: tar.TypeLink, linkname: "/etc/passwd"},
			},
		}

		for name, entries := range maliciousCases {
			t.Run(name, func(t *testing.T) {
				base := t.TempDir()
				cacheDir := filepath.Join(base, "cache")
				r := cacheTestRunner(t, cacheDir, 0, 0)
				p := &ci.JobPayload{
					Cache: &ci.CacheScope{Write: "r:protected", Read: []string{"r:protected"}},
					Spec:  ci.JobSpec{Cache: &ci.Cache{Key: "bad", Paths: ci.StringList{"deps"}}},
				}
				ns := cacheNamespace(r.cfg.Server, p.Cache.Write, false, p.Spec.Cache.CleanPaths())
				tgz := filepath.Join(cacheDir, cacheEntryBase(ns, "bad"))
				makeRawTarGz(t, tgz, entries)

				ws := filepath.Join(base, "ws")
				if err := os.MkdirAll(ws, 0o755); err != nil {
					t.Fatal(err)
				}
				var log strings.Builder
				r.restoreCache(t.Context(), p, "bad", ws, &log)
				if !strings.Contains(log.String(), "ignoring corrupt cache") || !strings.Contains(log.String(), "cache miss") {
					t.Fatalf("expected corrupt rejection, got: %s", log.String())
				}
				if _, err := os.Stat(tgz); !os.IsNotExist(err) {
					t.Errorf("malicious archive was not evicted")
				}
				if _, err := os.Lstat(filepath.Join(base, "pwned")); !os.IsNotExist(err) {
					t.Errorf("path traversal escaped workspace!")
				}
				if got := names(t, ws); got != "" {
					t.Errorf("malicious restore left files in workspace: %q", got)
				}
			})
		}
	})

	t.Run("restore refuses symlink parent in workspace and does not overwrite existing checkout files", func(t *testing.T) {
		base := t.TempDir()
		cacheDir := filepath.Join(base, "cache")
		r := cacheTestRunner(t, cacheDir, 0, 0)
		p := &ci.JobPayload{
			Cache: &ci.CacheScope{Write: "r:protected", Read: []string{"r:protected"}},
			Spec:  ci.JobSpec{Cache: &ci.Cache{Key: "nested", Paths: ci.StringList{"build/deps"}}},
		}
		src := filepath.Join(base, "src")
		writeWorkspaceFiles(t, src, map[string]string{"build/deps/a": "cached"})
		if err := r.saveCache(t.Context(), p, "nested", src); err != nil {
			t.Fatal(err)
		}

		// Case 1: parent directory "build" in workspace is a symlink outside workspace.
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		wsSym := filepath.Join(base, "ws-sym")
		if err := os.MkdirAll(wsSym, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(wsSym, "build")); err != nil {
			t.Fatal(err)
		}
		var log strings.Builder
		r.restoreCache(t.Context(), p, "nested", wsSym, &log)
		if !strings.Contains(log.String(), "cache miss") {
			t.Fatalf("expected skip on symlink parent: %s", log.String())
		}
		if _, err := os.Stat(filepath.Join(outside, "deps")); !os.IsNotExist(err) {
			t.Errorf("cache wrote through symlink parent into outside dir!")
		}

		// Case 2: existing file in checkout is never overwritten and valid archive stays intact.
		wsExisting := filepath.Join(base, "ws-existing")
		writeWorkspaceFiles(t, wsExisting, map[string]string{"build/deps/a": "checked-out"})
		log.Reset()
		r.restoreCache(t.Context(), p, "nested", wsExisting, &log)
		if !strings.Contains(log.String(), "skipping cache") || !strings.Contains(log.String(), "cache miss") {
			t.Fatalf("expected skip on existing path: %s", log.String())
		}
		if b, err := os.ReadFile(filepath.Join(wsExisting, "build/deps/a")); err != nil || string(b) != "checked-out" {
			t.Fatalf("existing checkout file was modified: %q, %v", b, err)
		}
		// Valid archive must NOT have been deleted!
		wsClean := filepath.Join(base, "ws-clean")
		if err := os.MkdirAll(wsClean, 0o755); err != nil {
			t.Fatal(err)
		}
		log.Reset()
		r.restoreCache(t.Context(), p, "nested", wsClean, &log)
		if !strings.Contains(log.String(), `cache hit "nested"`) {
			t.Fatalf("valid archive should still hit after skip: %s", log.String())
		}
	})
}

func TestCacheDisabledOnRunner(t *testing.T) {
	t.Parallel()

	cacheDir := filepath.Join(t.TempDir(), "cache")
	r := cacheTestRunner(t, cacheDir, -1, 0)
	p := &ci.JobPayload{
		Cache: &ci.CacheScope{Write: "r:protected", Read: []string{"r:protected"}},
		Spec:  ci.JobSpec{Cache: &ci.Cache{Key: "k", Paths: ci.StringList{"deps"}}},
	}
	ws := t.TempDir()
	writeWorkspaceFiles(t, ws, map[string]string{"deps/a": "1"})
	if err := r.saveCache(t.Context(), p, "k", ws); err != nil {
		t.Fatalf("saveCache when disabled: %v", err)
	}
	if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
		t.Errorf("disabled cache should not create cache dir")
	}
	var log strings.Builder
	r.restoreCache(t.Context(), p, "k", t.TempDir(), &log)
	if !strings.Contains(log.String(), "disabled on this runner") {
		t.Errorf("unexpected log: %s", log.String())
	}
}

func TestCacheEntryLimit(t *testing.T) {
	t.Parallel()

	const mib = int64(1) << 20
	for _, tt := range []struct {
		total, entry            int64 // configured
		wantEntry, wantUnpacked int64
		wantTimeout             time.Duration
	}{
		{0, 0, 256 * mib, 1024 * mib, 2 * time.Minute},
		{1024 * mib, 512 * mib, 512 * mib, 2048 * mib, 4 * time.Minute},
		{1024 * mib, 2048 * mib, 1024 * mib, 4096 * mib, 8 * time.Minute}, // must fit into the cache
		{64 * mib, 0, 64 * mib, 1024 * mib, 2 * time.Minute},
		{-1, 2048 * mib, 2048 * mib, 8192 * mib, 16 * time.Minute}, // shared cache only
	} {
		r := cacheTestRunner(t, t.TempDir(), tt.total, 0)
		r.cfg.CacheMaxEntryBytes = tt.entry
		if e, u, d := r.cacheMaxEntry(), r.cacheMaxUnpacked(), r.cacheTimeout(); e != tt.wantEntry || u != tt.wantUnpacked || d != tt.wantTimeout {
			t.Errorf("total %d, entry %d: got %d, %d, %s", tt.total, tt.entry, e, u, d)
		}
	}

	// Random data doesn't compress: the limit applies to what is stored.
	body := make([]byte, 256<<10)
	_, _ = rand.Read(body)
	ws := t.TempDir()
	writeWorkspaceFiles(t, ws, map[string]string{"deps/a": string(body)})
	p := &ci.JobPayload{
		Cache: &ci.CacheScope{Write: "r:protected", Read: []string{"r:protected"}},
		Spec:  ci.JobSpec{Cache: &ci.Cache{Key: "k", Paths: ci.StringList{"deps"}}},
	}
	r := cacheTestRunner(t, t.TempDir(), 0, 0)
	r.cfg.CacheMaxEntryBytes = 128 << 10
	if err := r.saveCache(t.Context(), p, "k", ws); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Errorf("archive over the limit: %v", err)
	}
	r.cfg.CacheMaxEntryBytes = 512 << 10
	if err := r.saveCache(t.Context(), p, "k", ws); err != nil {
		t.Fatalf("archive within the raised limit: %v", err)
	}
	dst := t.TempDir()
	var log strings.Builder
	r.restoreCache(t.Context(), p, "k", dst, &log)
	if got, err := os.ReadFile(filepath.Join(dst, "deps/a")); err != nil || !bytes.Equal(got, body) {
		t.Errorf("not restored: %v, %s", err, log.String())
	}
}
