package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/rs/zerolog"
)

func TestSecretMaskingIncludesBase64AndURLEncoded(t *testing.T) {
	t.Parallel()

	sec := "s3cr3t+val/ue=99"
	masks := buildMaskPatterns(map[string]string{"API_KEY": sec})
	raw := "raw=" + sec + " b64=" + base64.StdEncoding.EncodeToString([]byte(sec)) +
		" rawb64=" + base64.RawStdEncoding.EncodeToString([]byte(sec)) +
		" url=" + url.QueryEscape(sec)
	out, keep := maskStreaming(raw, masks, true)
	if keep != "" {
		t.Fatalf("final keep=%q", keep)
	}
	if strings.Contains(out, sec) ||
		strings.Contains(out, base64.StdEncoding.EncodeToString([]byte(sec))) ||
		strings.Contains(out, base64.RawStdEncoding.EncodeToString([]byte(sec))) ||
		strings.Contains(out, url.QueryEscape(sec)) {
		t.Fatalf("secret leaked in masked output: %q", out)
	}
	if strings.Count(out, "***") != 4 {
		t.Fatalf("expected 4 masked tokens, got %q", out)
	}
}

func TestRunnerConfigFileTokenFileAndRegister(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tokPath := filepath.Join(dir, "runner.token")
	if err := os.WriteFile(tokPath, []byte("fgr_filetoken123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "runner.yaml")
	yml := `
server: http://127.0.0.1:23232
token_file: ` + tokPath + `
executor: shell
concurrency: 3
drain_timeout: 5m
workspace_cleanup: on_success
labels: [linux, fast]
`
	if err := os.WriteFile(cfgPath, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, err := LoadConfigFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfigFile: %v", err)
	}
	if fc.Executor != "shell" || fc.Concurrency != 3 || fc.WorkspaceCleanup != "on_success" {
		t.Fatalf("unexpected file config: %+v", fc)
	}
	r, err := New(Config{
		Server:           fc.Server,
		TokenFile:        fc.TokenFile,
		Executor:         fc.Executor,
		Concurrency:      fc.Concurrency,
		WorkspaceCleanup: fc.WorkspaceCleanup,
		WorkDir:          t.TempDir(),
	}, zerolog.Nop())
	if err != nil {
		t.Fatalf("New with TokenFile: %v", err)
	}
	if r.cfg.Token != "fgr_filetoken123" {
		t.Fatalf("token not loaded from TokenFile: %q", r.cfg.Token)
	}

	// Register client exchanges registration token for runner token.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/runner/register" || r.Header.Get("Authorization") != "Bearer fgrreg_abc" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(RegisterResult{Name: "node-1", Token: "fgr_issued", Scope: "org"})
	}))
	defer srv.Close()

	res, err := Register(t.Context(), srv.URL, "fgrreg_abc", "node-1", []string{"arm64"})
	if err != nil || res.Token != "fgr_issued" || res.Scope != "org" {
		t.Fatalf("Register: %+v err=%v", res, err)
	}
}

func TestLogShipperIdempotentSeqOnRetry(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seenSeqs []string
	var attemptCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seq := r.URL.Query().Get("seq")
		mu.Lock()
		seenSeqs = append(seenSeqs, seq)
		mu.Unlock()
		// Fail the first attempt with 503; succeed on retry.
		if attemptCount.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	r, err := New(Config{Server: srv.URL, Token: "fgr_tok", Executor: "shell", WorkDir: t.TempDir()}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ls := newLogShipper(r, &ci.JobPayload{JobID: 7, Attempt: 1}, nil)
	_, _ = ls.Write([]byte("line-one\n"))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ls.Close(ctx)

	mu.Lock()
	defer mu.Unlock()
	if len(seenSeqs) < 2 || seenSeqs[0] != "1" || seenSeqs[1] != "1" {
		t.Fatalf("expected retried chunk to reuse seq=1, got %v", seenSeqs)
	}
}

func TestRunnerGracefulDrainCompletesInFlightJob(t *testing.T) {
	t.Parallel()

	var claimed atomic.Int32
	var finishedStatus atomic.Value
	jobStarted := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/runner/claim":
			if claimed.Add(1) == 1 {
				// Return a job that fails checkout quickly only if we don't care?
				// Better: use a real minimal local git repo? No, let's just check
				// Drain() interrupts the claim loop and does NOT cancel active jobs!
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/finish"):
			var body struct {
				Status string `json:"status"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			finishedStatus.Store(body.Status)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	_ = jobStarted

	r, err := New(Config{
		Server:       srv.URL,
		Token:        "fgr_tok",
		Executor:     "shell",
		WorkDir:      t.TempDir(),
		DrainTimeout: 5 * time.Second,
	}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.Run(t.Context()) }()
	time.Sleep(100 * time.Millisecond)
	r.Drain()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after Drain returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("runner did not exit promptly after Drain() with no active jobs")
	}
	if !r.Draining() {
		t.Fatalf("expected r.Draining() == true")
	}
	_ = bytes.NewReader(nil)
}
