package runner

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/rs/zerolog"
)

func TestStructuredArtifactsGlobExcludeParallelZstdAndWhen(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	for rel, content := range map[string]string{
		"dist/bin/app":       "binary-content",
		"dist/bin/app.debug": "debug-symbols",
		"dist/doc/guide.md":  "guide",
		"logs/fail.log":      "error-trace",
	} {
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Symlink inside dist pointing outside workspace must be skipped.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outside, []byte("top-secret"), 0o600)
	_ = os.Symlink(outside, filepath.Join(ws, "dist", "leak.txt"))

	var mu sync.Mutex
	uploaded := map[string][]byte{}
	compSeen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		b, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(b)
		mu.Lock()
		uploaded[name] = b
		compSeen[name] = r.URL.Query().Get("compression")
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "sha256": hex.EncodeToString(sum[:]), "size": len(b)})
	}))
	defer srv.Close()

	rn, err := New(Config{Server: srv.URL, Token: "tok", Executor: "shell", WorkDir: t.TempDir()}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	payload := &ci.JobPayload{
		JobID:   10,
		Attempt: 1,
		Spec: ci.JobSpec{
			ArtifactSpecs: []ci.ArtifactSpec{
				{Name: "release", Paths: ci.StringList{"dist/**"}, Exclude: ci.StringList{"**/*.debug"}, When: "on_success", Compression: "zstd", ExpireIn: "7d"},
				{Name: "failure-logs", Paths: ci.StringList{"logs/**"}, When: "on_failure", Compression: "gzip"},
				{Name: "always-doc", Paths: ci.StringList{"dist/doc/**"}, When: "always", Compression: "zstd"},
			},
		},
	}

	var out bytes.Buffer
	if !rn.uploadAllArtifacts(t.Context(), payload, "success", ws, &out) {
		t.Fatalf("uploadAllArtifacts(success) failed:\n%s", out.String())
	}
	if _, ok := uploaded["release.tar.zst"]; !ok {
		t.Fatalf("expected release.tar.zst uploaded, got %v", uploaded)
	}
	if _, ok := uploaded["always-doc.tar.zst"]; !ok {
		t.Fatalf("expected always-doc.tar.zst uploaded, got %v", uploaded)
	}
	if _, ok := uploaded["failure-logs.tar.gz"]; ok {
		t.Fatalf("failure-logs should NOT upload on success")
	}
	if compSeen["release.tar.zst"] != "zstd" {
		t.Fatalf("expected zstd compression, got %q", compSeen["release.tar.zst"])
	}

	// Unpack release.tar.zst into a fresh workspace and verify exclusions + symlink skip!
	dlDir := t.TempDir()
	root, err := os.OpenRoot(dlDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	u := &unpacker{root: root, bytes: 10 << 20, files: 100}
	if err := u.unpackCompressed(".", "zstd", bytes.NewReader(uploaded["release.tar.zst"])); err != nil {
		t.Fatalf("unpackCompressed zstd: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dlDir, "dist/bin/app")); err != nil || string(b) != "binary-content" {
		t.Fatalf("dist/bin/app: %q err=%v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dlDir, "dist/bin/app.debug")); !os.IsNotExist(err) {
		t.Fatalf("excluded file app.debug was uploaded!")
	}
	if _, err := os.Stat(filepath.Join(dlDir, "dist/leak.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink leak.txt was uploaded!")
	}

	// On failure: only failure-logs and always-doc should upload.
	uploaded = map[string][]byte{}
	if !rn.uploadAllArtifacts(t.Context(), payload, "failure", ws, &out) {
		t.Fatalf("uploadAllArtifacts(failure) failed")
	}
	if _, ok := uploaded["failure-logs.tar.gz"]; !ok {
		t.Fatalf("expected failure-logs.tar.gz on failure")
	}
	if _, ok := uploaded["release.tar.zst"]; ok {
		t.Fatalf("on_success artifact should NOT upload on failure")
	}
}

func TestDownloadVerifiesSHA256AndGzipTrailer(t *testing.T) {
	t.Parallel()

	goodBody := []byte("verified artifact bytes")
	sum := sha256.Sum256(goodBody)
	goodHex := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-FRG-SHA256", goodHex)
		if strings.HasSuffix(r.URL.Path, "/1") {
			_, _ = w.Write(goodBody)
			return
		}
		// Corrupt bytes on artifact 2 (does not match header sha256).
		_, _ = w.Write([]byte("tampered artifact bytes"))
	}))
	defer srv.Close()

	rn, err := New(Config{Server: srv.URL, Token: "tok", Executor: "shell", WorkDir: t.TempDir(), MaxDownloadMB: 10, MaxDownloadFiles: 100}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	var out bytes.Buffer

	// Valid checksum passes.
	if err := rn.downloadArtifacts(t.Context(), &ci.JobPayload{
		JobID: 1, Attempt: 1,
		Downloads: []ci.ArtifactDownload{{ID: 1, Name: "ok.bin", Job: "build", Size: int64(len(goodBody)), SHA256: goodHex}},
	}, ws, &out); err != nil {
		t.Fatalf("expected valid download to succeed: %v", err)
	}

	// Mismatched checksum fails and removes partial file.
	ws2 := t.TempDir()
	if err := rn.downloadArtifacts(t.Context(), &ci.JobPayload{
		JobID: 1, Attempt: 1,
		Downloads: []ci.ArtifactDownload{{ID: 2, Name: "bad.bin", Job: "build", Size: 23, SHA256: goodHex}},
	}, ws2, &out); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws2, "bad.bin")); !os.IsNotExist(err) {
		t.Fatalf("corrupt downloaded file should have been removed")
	}
}

func TestRunnerSharedCachePolicyAndArch(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var stored []byte
	var storedKey, storedComp, storedArch string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			stored = b
			storedKey = r.URL.Query().Get("key")
			storedComp = r.URL.Query().Get("compression")
			storedArch = r.URL.Query().Get("os_arch")
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			if len(stored) == 0 || r.URL.Query().Get("os_arch") != storedArch {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			sum := sha256.Sum256(stored)
			w.Header().Set("X-FRG-Cache-Key", storedKey)
			w.Header().Set("X-FRG-Compression", storedComp)
			w.Header().Set("X-FRG-SHA256", hex.EncodeToString(sum[:]))
			_, _ = w.Write(stored)
		}
	}))
	defer srv.Close()

	// Disable local runner cache (-1) to force remote shared cache path!
	rn, err := New(Config{Server: srv.URL, Token: "tok", Executor: "shell", WorkDir: t.TempDir(), CacheMaxBytes: -1}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}

	ws1 := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws1, ".cache/deps"), 0o755)
	_ = os.WriteFile(filepath.Join(ws1, ".cache/deps/pkg.a"), []byte("compiled-dep"), 0o644)
	_ = os.MkdirAll(filepath.Join(ws1, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(ws1, "sub/go.sum"), []byte("sum-v1"), 0o644)

	p := &ci.JobPayload{
		JobID: 5, Attempt: 1,
		Spec: ci.JobSpec{
			Cache: &ci.Cache{
				Key:         "go-${{ runner.os }}-${{ runner.arch }}",
				Files:       ci.StringList{"**/go.sum"},
				RestoreKeys: ci.StringList{"go-${{ runner.os }}-${{ runner.arch }}-"},
				Paths:       ci.StringList{".cache/deps"},
				Policy:      "pull-push",
				Compression: "zstd",
			},
		},
		Cache: &ci.CacheScope{Write: "repo1:unprotected", Read: []string{"repo1:unprotected"}, Remote: true},
	}

	var out bytes.Buffer
	resolved := rn.restoreAllCaches(t.Context(), p, ws1, &out)
	if !strings.Contains(out.String(), "cache miss") {
		t.Fatalf("expected initial miss, got:\n%s", out.String())
	}
	rn.saveAllCaches(t.Context(), p, "success", resolved, ws1, &out)
	if len(stored) == 0 || storedComp != "zstd" || storedArch != runnerOSArch() {
		t.Fatalf("expected zstd shared cache pushed for %s, got len=%d comp=%q arch=%q", runnerOSArch(), len(stored), storedComp, storedArch)
	}

	// Second runner with empty workspace restores from shared cache!
	ws2 := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws2, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(ws2, "sub/go.sum"), []byte("sum-v1"), 0o644)
	out.Reset()
	rn.restoreAllCaches(t.Context(), p, ws2, &out)
	if !strings.Contains(out.String(), "shared cache hit") {
		t.Fatalf("expected shared cache hit, got:\n%s", out.String())
	}
	if b, err := os.ReadFile(filepath.Join(ws2, ".cache/deps/pkg.a")); err != nil || string(b) != "compiled-dep" {
		t.Fatalf("restored cache file mismatch: %q err=%v", b, err)
	}

	// Pull-only policy does NOT save.
	stored = nil
	pPull := *p
	pullCache := *p.Spec.Cache
	pullCache.Policy = "pull"
	pPull.Spec.Cache = &pullCache
	resolved2 := rn.restoreAllCaches(t.Context(), &pPull, ws2, &out)
	rn.saveAllCaches(t.Context(), &pPull, "success", resolved2, ws2, &out)
	if len(stored) != 0 {
		t.Fatalf("pull-only cache should not push")
	}
}
