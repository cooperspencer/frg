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
