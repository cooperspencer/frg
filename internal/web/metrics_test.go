package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

const testMetricsToken = "metrics-scraper-token-0123456789"

func metricsServer(t *testing.T, enabled bool) (*Server, *forge.Forge) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AnonymousRead = false
	cfg.Metrics.Enabled = enabled
	cfg.Metrics.Token = testMetricsToken
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return New(f), f
}

func scrape(t *testing.T, h http.Handler, token string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest("GET", "/metrics", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Result(), rec.Body.String()
}

func TestMetricsOff(t *testing.T) {
	t.Parallel()

	s, f := metricsServer(t, false)
	if s.metrics != nil || s.srv.ConnState != nil {
		t.Fatal("metrics structures were allocated while disabled")
	}
	if resp, _ := scrape(t, s.Handler(), testMetricsToken); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /metrics while off: %d, want 404", resp.StatusCode)
	}
	if _, err := f.Metrics(context.Background(), testMetricsToken, nil); !errors.Is(err, forge.ErrMetricsOff) {
		t.Fatalf("Forge.Metrics while off: %v", err)
	}
}

func TestMetricsAuthAndOutput(t *testing.T) {
	t.Parallel()

	s, f := metricsServer(t, true)
	ctx := context.Background()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, admin, "admin", "secret-project", "", true); err != nil {
		t.Fatal(err)
	}
	token := func(u *store.User, scopes string) string {
		t.Helper()
		g, err := store.ParseScopes(scopes)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := f.Store.CreateToken(ctx, u.ID, store.NewToken{Name: "t", Grant: g})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	for _, c := range []struct {
		name  string
		token string
		want  int
	}{
		{"unauthenticated", "", http.StatusUnauthorized},
		{"wrong token", "not-the-token", http.StatusUnauthorized},
		{"regular user", token(bob, "code:read"), http.StatusForbidden},
		{"admin without site-admin scope", token(admin, "code:read admin"), http.StatusForbidden},
		{"admin", token(admin, "site-admin"), http.StatusOK},
		{"metrics token", testMetricsToken, http.StatusOK},
	} {
		resp, _ := scrape(t, s.Handler(), c.token)
		if resp.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.name, resp.StatusCode, c.want)
		}
		if c.want == http.StatusUnauthorized && resp.Header.Get("WWW-Authenticate") == "" {
			t.Errorf("%s: missing WWW-Authenticate header", c.name)
		}
	}

	// Dedicated metrics token must not grant access to API endpoints.
	apiReq := httptest.NewRequest("GET", "/api/v1/repos", nil)
	apiReq.Header.Set("Authorization", "Bearer "+testMetricsToken)
	apiRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusUnauthorized {
		t.Fatalf("metrics token on /api/v1/repos: %d, want 401", apiRec.Code)
	}

	resp, body := scrape(t, s.Handler(), testMetricsToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/plain") || !strings.Contains(ct, "0.0.4") {
		t.Errorf("unexpected Content-Type %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("unexpected Cache-Control %q", cc)
	}
	for _, want := range []string{
		"# TYPE frg_build_info gauge\n",
		"# TYPE frg_start_time_seconds gauge\n",
		"# TYPE frg_repositories gauge\nfrg_repositories 1\n",
		"frg_users 2\n",
		"frg_organizations 0\n",
		`frg_ci_jobs{status="queued"} 0`,
		`frg_ci_runs{status="running"} 0`,
		`frg_http_requests_total{code="2xx"} `,
		`frg_http_requests_total{code="4xx"} 5`,
		`frg_runners{state="registered"} 0`,
		`frg_db_connections{pool="read",use="idle"} `,
		`frg_db_wait_total{pool="write"} `,
		`frg_db_wait_seconds_total{pool="write"} `,
		"go_goroutines ",
		"go_memstats_heap_alloc_bytes ",
		"go_memstats_sys_bytes ",
		"go_gc_cycles_total ",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in\n%s", want, body)
		}
	}
	for _, secret := range []string{"secret-project", "bob", "admin"} {
		if strings.Contains(body, secret) {
			t.Errorf("metrics leaked private identifier %q", secret)
		}
	}
	for line := range strings.SplitSeq(strings.TrimSpace(body), "\n") {
		if strings.HasPrefix(line, "# HELP ") || strings.HasPrefix(line, "# TYPE ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Errorf("not a sample: %q", line)
			continue
		}
		if _, err := strconv.ParseFloat(fields[1], 64); err != nil {
			t.Errorf("invalid sample value in %q: %v", line, err)
		}
	}
}

func TestMetricsRunnerClaims(t *testing.T) {
	t.Parallel()

	s, f := metricsServer(t, true)
	ctx := context.Background()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	rtok, err := f.Store.CreateRunner(ctx, "builder", []string{"linux"})
	if err != nil {
		t.Fatal(err)
	}

	claim := func() int {
		body, _ := json.Marshal(map[string]any{
			"protocol": ci.RunnerProtocol,
			"labels":   []string{"linux"},
			"version":  "test",
			"wait":     false,
		})
		req := httptest.NewRequest("POST", "/api/v1/runner/claim", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rtok)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code
	}

	if code := claim(); code != http.StatusNoContent {
		t.Fatalf("empty claim: %d, want 204", code)
	}
	run := &store.Run{RepoID: repo.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main", SHA: "0123456789012345678901234567890123456789"}
	if _, err := f.Store.CreateRun(ctx, run, admin.ID, []store.NewJob{{Key: "j", Name: "j", Spec: "{}", Labels: []string{"linux"}}}); err != nil {
		t.Fatal(err)
	}
	if code := claim(); code != http.StatusOK {
		t.Fatalf("job claim: %d, want 200", code)
	}

	_, body := scrape(t, s.Handler(), testMetricsToken)
	for _, want := range []string{
		`frg_runner_claims_total{result="empty"} 1`,
		`frg_runner_claims_total{result="job"} 1`,
		`frg_runners{state="registered"} 1`,
		`frg_runners{state="enabled"} 1`,
		`frg_runners{state="seen"} 1`,
		`frg_ci_jobs{status="running"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in\n%s", want, body)
		}
	}
}

func TestMetricsConnections(t *testing.T) {
	t.Parallel()

	s, _ := metricsServer(t, true)
	srv := httptest.NewUnstartedServer(s.Handler())
	srv.Config.ConnState = s.srv.ConnState
	srv.Start()
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/healthz", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	// the keep-alive connection waits for the next request
	_, body := scrape(t, s.Handler(), testMetricsToken)
	if !strings.Contains(body, `frg_http_connections{state="idle"} 1`) && !strings.Contains(body, `frg_http_connections{state="active"} 1`) {
		t.Errorf("the open connection isn't counted:\n%s", body)
	}
}

// TestIdleConnectionsClose verifies that kept-alive connections that send no
// further request are closed once IdleTimeout elapses and removed from metrics.
func TestIdleConnectionsClose(t *testing.T) {
	t.Parallel()

	s, _ := metricsServer(t, true)
	if s.srv.IdleTimeout <= 0 || s.srv.IdleTimeout > 5*time.Minute {
		t.Fatalf("idle timeout %v", s.srv.IdleTimeout)
	}
	srv := httptest.NewUnstartedServer(s.Handler())
	srv.Config.ConnState = s.srv.ConnState
	srv.Config.ReadHeaderTimeout = s.srv.ReadHeaderTimeout
	srv.Config.IdleTimeout = 100 * time.Millisecond // same mechanism as s.srv, shorter for the test
	srv.Start()
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("the idle connection wasn't closed: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		_, body := scrape(t, s.Handler(), testMetricsToken)
		if strings.Contains(body, `frg_http_connections{state="idle"} 0`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a closed connection is still counted:\n%s", body)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLabelEscaping(t *testing.T) {
	t.Parallel()

	if got := labelEscaper.Replace("a\"b\\c\nd"); got != `a\"b\\c\nd` {
		t.Error(got)
	}
}
