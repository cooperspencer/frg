package ci

import (
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

func TestSecurityExternalTemplateCannotSmuggleSecretsViaTemplatesSection(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
templates:
  sneaky:
    image: alpine
    secrets: [DEPLOY_KEY]
    steps:
      - run: echo hi
jobs:
  ok:
    image: alpine
    steps:
      - run: echo ok
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.bind(nil, true); err == nil || !strings.Contains(err.Error(), "external template may not request secrets") {
		t.Fatalf("expected external template secret error, got %v", err)
	}
}

func TestSecurityValidWorkspacePathRejectsDotGit(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{".git", ".git/config", ".git/hooks/pre-commit", "a/.git/config", "../escape"} {
		if ValidWorkspacePath(bad) {
			t.Errorf("ValidWorkspacePath(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{"", "dist", "build/out", ".github/workflows"} {
		if !ValidWorkspacePath(good) {
			t.Errorf("ValidWorkspacePath(%q) = false, want true", good)
		}
	}
}

func TestSecurityGlobMatchBounded(t *testing.T) {
	t.Parallel()

	huge := strings.Repeat("**/", 300) + "a"
	if globMatch(huge, strings.Repeat("a/", 300)+"a") {
		t.Fatal("oversized glob pattern should be rejected")
	}
}

func TestSecurityBuildSecretMasksEncodings(t *testing.T) {
	t.Parallel()

	sec := "my-secret-value!"
	multi := "line-one-secret\nline-two-secret"
	masks := BuildSecretMasks(map[string]string{"A": sec, "M": multi})

	// Trailing-newline base64 (`echo "$SECRET" | base64`), URL-safe base64, hex, and per-line base64
	b64Newline := base64.StdEncoding.EncodeToString([]byte(sec + "\n"))
	b64URL := base64.RawURLEncoding.EncodeToString([]byte(sec))
	hexEnc := hex.EncodeToString([]byte(sec))
	lineB64 := base64.StdEncoding.EncodeToString([]byte("line-one-secret"))

	sample := strings.Join([]string{sec, b64Newline, b64URL, hexEnc, lineB64}, " | ")
	redacted := RedactString(sample, masks)
	for _, leak := range []string{sec, b64Newline, b64URL, hexEnc, lineB64} {
		if strings.Contains(redacted, leak) {
			t.Errorf("redaction missed %q in %q", leak, redacted)
		}
	}
}
