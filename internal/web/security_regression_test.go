package web

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func TestSecurityIsFRGTokenPrefix(t *testing.T) {
	t.Parallel()

	for _, tok := range []string{"fgp_abc", "fgw_abc", "fgr_abc", "fgrreg_abc", "fgt_abc", "fg_abc"} {
		if !isFRGTokenPrefix(tok) {
			t.Errorf("isFRGTokenPrefix(%q) = false, want true", tok)
		}
	}
	for _, pw := range []string{"my-ldap-password", "correct-horse-battery-staple"} {
		if isFRGTokenPrefix(pw) {
			t.Errorf("isFRGTokenPrefix(%q) = true, want false", pw)
		}
	}
}

func TestSecurityRunnerProtocolCrossChunkAndReportRedaction(t *testing.T) {
	t.Parallel()

	var rs runnerProtocolState
	secret := "super-secret-token-12345"
	rs.setMasks(42, 1, map[string]string{"API_KEY": secret})

	// Split secret across two log POST chunks: NEITHER half nor the full secret
	// may ever appear in the emitted bytes.
	c1 := rs.redact(42, 1, []byte("prefix super-secret-"))
	c2 := rs.redact(42, 1, []byte("token-12345 suffix"))
	c3 := rs.flushTail(42, 1)
	combined := string(c1) + string(c2) + string(c3)
	for _, forbidden := range []string{secret, "super-secret-", "token-12345"} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("cross-chunk secret fragment %q leaked in %q", forbidden, combined)
		}
	}
	if !strings.Contains(combined, "prefix ") || !strings.Contains(combined, "***") || !strings.Contains(combined, " suffix") {
		t.Fatalf("unexpected redacted output: %q", combined)
	}

	// Report failure/security/secret/SBOM/problem fields must ALL be redacted.
	rep := &ci.TestReport{
		Failures: []ci.TestFailure{{Suite: "s", Name: "t", File: "/tmp/" + secret, Message: "failed with " + secret}},
		Security: &ci.SecurityReport{Findings: []ci.SecurityFinding{{
			Message: "found " + secret, File: "a/" + secret, RuleID: "r-" + secret,
			Tool: "t-" + secret, Package: "pkg-" + secret, InstalledVersion: secret,
			FixedVersion: secret, Fingerprint: secret,
		}}},
		Secrets: &ci.SecretReport{Findings: []ci.SecretFinding{{
			Message: "leak " + secret, File: "b/" + secret, RuleID: "sr-" + secret,
			Tool: "st-" + secret, Fingerprint: secret,
		}}},
		SBOM: &ci.SBOMReport{
			Formats:      []string{"cyclonedx-" + secret},
			SpecVersions: []string{"1.5-" + secret},
			Licenses:     []ci.SBOMLicenseCount{{Name: "MIT-" + secret, Count: 1}},
			Packages:     []ci.SBOMComponent{{Name: "lib-" + secret, Version: secret, PURL: "pkg:generic/" + secret, License: secret}},
		},
		Problems: []string{"err: " + secret},
	}
	rs.redactReport(42, 1, rep)
	for _, field := range []string{
		rep.Failures[0].File, rep.Failures[0].Message,
		rep.Security.Findings[0].Message, rep.Security.Findings[0].File, rep.Security.Findings[0].RuleID,
		rep.Security.Findings[0].Tool, rep.Security.Findings[0].Package, rep.Security.Findings[0].InstalledVersion,
		rep.Security.Findings[0].FixedVersion, rep.Security.Findings[0].Fingerprint,
		rep.Secrets.Findings[0].Message, rep.Secrets.Findings[0].File, rep.Secrets.Findings[0].RuleID,
		rep.Secrets.Findings[0].Tool, rep.Secrets.Findings[0].Fingerprint,
		rep.SBOM.Formats[0], rep.SBOM.SpecVersions[0], rep.SBOM.Licenses[0].Name,
		rep.SBOM.Packages[0].Name, rep.SBOM.Packages[0].Version, rep.SBOM.Packages[0].PURL, rep.SBOM.Packages[0].License,
		rep.Problems[0],
	} {
		if strings.Contains(field, secret) {
			t.Fatalf("report secret was not redacted in field %q", field)
		}
	}
}

func TestSecurityWriteErrSanitizesInternalErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		err      error
		wantCode int
		forbid   string
	}{
		{"os path error", &os.PathError{Op: "open", Path: "/var/lib/frg/secret.db", Err: os.ErrPermission}, http.StatusInternalServerError, "/var/lib/frg"},
		{"url error", &url.Error{Op: "Get", URL: "http://10.0.0.5:9000/bucket/key", Err: errors.New("connection refused")}, http.StatusInternalServerError, "10.0.0.5"},
		{"s3 error", errors.New("s3 put: 403: AccessDenied internal bucket policy"), http.StatusBadGateway, "bucket policy"},
		{"sqlite error", errors.New("SQLITE_BUSY: database is locked"), http.StatusInternalServerError, "SQLITE_BUSY"},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		writeErr(rec, tc.err)
		if rec.Code != tc.wantCode {
			t.Errorf("%s: status = %d, want %d (body=%s)", tc.name, rec.Code, tc.wantCode, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), tc.forbid) {
			t.Errorf("%s: leaked %q in body %s", tc.name, tc.forbid, rec.Body.String())
		}
	}
}

func TestSecurityGzipSkipsNoStoreAndZeroQuality(t *testing.T) {
	t.Parallel()

	// q=0.0 must disable gzip per RFC 9110
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip;q=0.0")
	if clientAcceptsGzip(req) {
		t.Fatal("clientAcceptsGzip accepted gzip;q=0.0")
	}

	// Cache-Control: no-store must NEVER be gzip-compressed (BREACH mitigation)
	srv := &Server{}
	h := srv.compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(strings.Repeat("secret-token-body ", 200)))
	}))
	rec := httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/-/account/tokens", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	h.ServeHTTP(rec, req2)
	if enc := rec.Header().Get("Content-Encoding"); enc != "" {
		t.Fatalf("expected no gzip on Cache-Control: no-store response, got Content-Encoding=%q", enc)
	}
}

func TestSecurityLFSBaseOnlyTrustsForwardedProtoFromTrustedProxies(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.HTTP.PublicURL = "https://git.example.com"
	cfg.HTTP.TrustedProxies = []string{"127.0.0.1/32"}
	srv := &Server{F: &forge.Forge{Cfg: cfg}}

	// Untrusted peer spoofing X-Forwarded-Proto: https must be ignored.
	r1 := httptest.NewRequest("POST", "http://10.0.0.9:23232/a/b.git/info/lfs/objects/batch", nil)
	r1.RemoteAddr = "203.0.113.50:4444"
	r1.Header.Set("X-Forwarded-Proto", "https")
	if got := srv.lfsBase(r1); !strings.HasPrefix(got, "http://") {
		t.Fatalf("untrusted peer spoofed lfsBase scheme: %q", got)
	}

	// Trusted proxy setting X-Forwarded-Proto: https is honored.
	r2 := httptest.NewRequest("POST", "http://10.0.0.9:23232/a/b.git/info/lfs/objects/batch", nil)
	r2.RemoteAddr = "127.0.0.1:5555"
	r2.Header.Set("X-Forwarded-Proto", "https")
	if got := srv.lfsBase(r2); !strings.HasPrefix(got, "https://") {
		t.Fatalf("trusted proxy X-Forwarded-Proto was ignored: %q", got)
	}
}

func TestSecurityHTTPBoundaries(t *testing.T) {
	t.Parallel()
	s, f := metricsServer(t, true)
	h := s.Handler()
	request := func(method, path, auth, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if got := request("POST", "/api/v1/user/repos", "Basic dTpw", "https://elsewhere.test"); got.Code != 403 || got.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("cross-site basic request: %d", got.Code)
	}
	for _, path := range []string{"/a/b.git/info/refs?service=git-upload-pack&service=git-receive-pack", "/a/b.git/git-receive-pack", "/a/b.git/info/refs?service=unknown"} {
		if got := request("GET", path, "", ""); got.Code != 400 {
			t.Errorf("%s: %d", path, got.Code)
		}
	}
	for _, path := range []string{"/a/b.git/info/refs/extra", "/a/b.git/objects/f", "/a/b.git/git-upload-pack/other", "/a/b.git/HEAD"} {
		if _, _, ok := s.isGitRequest(httptest.NewRequest("GET", path, nil)); ok {
			t.Errorf("accepted %q", path)
		}
	}
	req := httptest.NewRequest("POST", "/a/b.git/git-upload-pack", nil)
	req.SetBasicAuth("a", "credential")
	req.Header.Set("Cookie", "session=private")
	req.Header.Set("Git-Protocol", "version=2")
	if headers := gitBackendRequest(req).Header; len(headers) != 1 || headers.Get("Git-Protocol") != "version=2" {
		t.Error("unexpected header forwarded to Git")
	}
	token, err := f.Store.CreateRunner(t.Context(), "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := request("POST", "/api/v1/runner/claim", token, ""); r.Code != 401 {
		t.Errorf("raw runner token accepted: %d", r.Code)
	}
	for range 32 {
		f.AllowAuthRequest("token-fail", "192.0.2.1")
	}
	for _, path := range []string{"/api/v1/user", "/a/b.git/info/refs?service=git-upload-pack"} {
		if got := request("GET", path, "Bearer invalid", ""); got.Code != 429 || got.Header().Get("Retry-After") == "" {
			t.Errorf("rate limit %s: %d", path, got.Code)
		}
	}
}

func TestShutdownProbesAndMetrics(t *testing.T) {
	t.Parallel()
	s, _ := metricsServer(t, true)
	h := s.Handler()
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 503, "/api/v1/user": 503} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != want {
			t.Errorf("%s: %d", path, rec.Code)
		}
		if path != "/api/v1/user" && rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("cacheable probe: %s", path)
		}
	}
	resp, body := scrape(t, h, testMetricsToken)
	if resp.StatusCode != 200 || !strings.Contains(body, "frg_draining 1\n") || !strings.Contains(body, "frg_audit_write_failures_total 0\n") {
		t.Error("missing shutdown metrics")
	}
}

func TestSecurityPersistedForkPolicy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := metricsServer(t, false)
	owner, err := f.Store.CreateUser(ctx, "owner", true, false)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := f.CreateRepo(ctx, owner, owner.Name, "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetRepoSecret(ctx, owner, repo, "KEY", "sensitive", nil); err != nil {
		t.Fatal(err)
	}
	// Simulate older job data with a missing spec flag. The persisted
	// run is still a fork, including for registry credentials.
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "ci", Ref: "refs/pull/1/head", SHA: strings.Repeat("a", 40), Trigger: "pull_request", IsFork: true, PRNumber: 1}, owner.ID, []store.NewJob{{Name: "build", Key: "build", Spec: "{\"secrets\":[\"KEY\"]}"}})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := f.Store.CreateRunner(ctx, "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := f.Store.RunnerByToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.RunnerSeenMeta(ctx, rn.ID, store.RunnerMeta{Executor: "docker"}); err != nil {
		t.Fatal(err)
	}
	job, err := f.ClaimJob(ctx, rn.ID, nil)
	if err != nil || job.RunID != run.ID {
		t.Fatalf("claim: %v", err)
	}
	payload, err := s.payload(ctx, job, ci.RunnerFeatures)
	if err != nil || !payload.Spec.Fork || len(payload.Secrets) != 0 || len(payload.Spec.Secrets) != 0 {
		t.Fatalf("fork policy lost during assignment: %v", err)
	}
	req := httptest.NewRequest("GET", "/v2/", nil)
	req.SetBasicAuth("frg-job", payload.CloneToken)
	actor, err := s.pkgActor(req)
	if err != nil || !actor.JobFork || f.PackageAccess(ctx, actor, owner, "container", repo.Name) >= store.AccessWrite {
		t.Fatalf("fork registry write permitted: %v", err)
	}
}
