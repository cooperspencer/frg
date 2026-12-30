package web

import (
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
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

	// Split secret across two log POST chunks
	c1 := rs.redact(42, 1, []byte("prefix super-secret-"))
	c2 := rs.redact(42, 1, []byte("token-12345 suffix"))
	combined := string(c1) + string(c2)
	if strings.Contains(combined, secret) {
		t.Fatalf("cross-chunk secret leaked: %q", combined)
	}

	// Report failure/security/secret/problem fields must be redacted
	rep := &ci.TestReport{
		Failures: []ci.TestFailure{{Suite: "s", Name: "t", Message: "failed with " + secret}},
		Security: &ci.SecurityReport{Findings: []ci.SecurityFinding{{Message: "found " + secret}}},
		Secrets:  &ci.SecretReport{Findings: []ci.SecretFinding{{Message: "leak " + secret}}},
		Problems: []string{"err: " + secret},
	}
	rs.redactReport(42, 1, rep)
	if strings.Contains(rep.Failures[0].Message, secret) ||
		strings.Contains(rep.Security.Findings[0].Message, secret) ||
		strings.Contains(rep.Secrets.Findings[0].Message, secret) ||
		strings.Contains(rep.Problems[0], secret) {
		t.Fatalf("report secret was not redacted: %+v", rep)
	}
}
