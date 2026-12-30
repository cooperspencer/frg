package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestPprofDisabledByDefault(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	admin, err := f.Store.CreateUser(context.Background(), "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := f.Store.CreateAccessToken(context.Background(), admin.ID, "all")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(f)
	for _, p := range []string{"/debug/pprof/", "/debug/pprof/heap", "/debug/pprof/goroutine", "/debug/pprof/profile?seconds=1", "/debug/pprof/trace?seconds=1"} {
		req := httptest.NewRequest("GET", p, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s with pprof disabled = %d, want 404", p, rec.Code)
		}
	}
}

func TestPprofAuthAndEndpoints(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Pprof.Enabled = true
	cfg.Metrics.Token = "pprof-secret-token-0123456789"
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()

	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	adminFullTok, err := f.Store.CreateAccessToken(ctx, admin.ID, "full")
	if err != nil {
		t.Fatal(err)
	}
	adminCodeOnlyTok, err := f.Store.CreateToken(ctx, admin.ID, store.NewToken{
		Name:  "code",
		Grant: &store.Grant{Scopes: map[string]store.Access{store.ScopeCode: store.AccessRead}},
	})
	if err != nil {
		t.Fatal(err)
	}
	bobTok, err := f.Store.CreateAccessToken(ctx, bob.ID, "bob")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(f)

	do := func(path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Unauthorized / forbidden checks
	if rec := do("/debug/pprof/", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous = %d, want 401", rec.Code)
	}
	if rec := do("/debug/pprof/heap", "wrong-token"); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token = %d, want 401", rec.Code)
	}
	if rec := do("/debug/pprof/heap", bobTok); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin = %d, want 403", rec.Code)
	}
	if rec := do("/debug/pprof/heap", adminCodeOnlyTok); rec.Code != http.StatusForbidden {
		t.Errorf("admin without site-admin scope = %d, want 403", rec.Code)
	}

	// metrics.token must NOT grant access to /debug/pprof/* (privilege separation)
	for _, p := range []string{"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/heap"} {
		if rec := do(p, cfg.Metrics.Token); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with metrics.token = %d, want 401", p, rec.Code)
		}
	}

	// Authorized access with site-admin token only
	for _, tc := range []struct {
		path string
		tok  string
	}{
		{"/debug/pprof/", adminFullTok},
		{"/debug/pprof/heap", adminFullTok},
		{"/debug/pprof/allocs", adminFullTok},
		{"/debug/pprof/goroutine?debug=1", adminFullTok},
		{"/debug/pprof/block?debug=1", adminFullTok},
		{"/debug/pprof/mutex?debug=1", adminFullTok},
	} {
		rec := do(tc.path, tc.tok)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200 (%s)", tc.path, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
			t.Errorf("GET %s Cache-Control = %q, want no-store", tc.path, cc)
		}
	}
}
