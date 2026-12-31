package sigverify

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	gossh "golang.org/x/crypto/ssh"
)

func makePGPEntity(t *testing.T, name, email string, lifetimeSecs uint32) (*openpgp.Entity, string) {
	t.Helper()
	cfg := &packet.Config{
		Algorithm:       packet.PubKeyAlgoEdDSA,
		KeyLifetimeSecs: lifetimeSecs,
		Time:            func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
	}
	ent, err := openpgp.NewEntity(name, "", email, cfg)
	if err != nil {
		t.Fatalf("NewEntity: %v", err)
	}
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ent.Serialize(w); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return ent, buf.String()
}

func makeSignedRawCommit(t *testing.T, committerEmail, subject string, signFn func(payload []byte) string) []byte {
	t.Helper()
	payload := fmt.Sprintf("tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nauthor Alice <%s> 1767225600 +0000\ncommitter Alice <%s> 1767225600 +0000\n\n%s\n", committerEmail, committerEmail, subject)
	if signFn == nil {
		return []byte(payload)
	}
	sig := strings.TrimRight(signFn([]byte(payload)), "\n")
	lines := strings.Split(sig, "\n")
	var hdr strings.Builder
	hdr.WriteString("gpgsig " + lines[0] + "\n")
	for _, l := range lines[1:] {
		hdr.WriteString(" " + l + "\n")
	}
	idx := strings.Index(payload, "\n\n")
	return []byte(payload[:idx+1] + hdr.String() + payload[idx+1:])
}

func signPGP(t *testing.T, ent *openpgp.Entity, payload []byte, now time.Time) string {
	t.Helper()
	var buf bytes.Buffer
	cfg := &packet.Config{Time: func() time.Time { return now }}
	if err := openpgp.ArmoredDetachSign(&buf, ent, bytes.NewReader(payload), cfg); err != nil {
		t.Fatalf("ArmoredDetachSign: %v", err)
	}
	return buf.String()
}

func TestParseGPGKey(t *testing.T) {
	ent, pub := makePGPEntity(t, "Alice", "Alice@Example.com", 3600)
	parsed, err := ParseGPGKey(pub)
	if err != nil {
		t.Fatalf("ParseGPGKey: %v", err)
	}
	if parsed.KeyID != strings.ToUpper(ent.PrimaryKey.KeyIdString()) {
		t.Errorf("KeyID = %q, want %q", parsed.KeyID, ent.PrimaryKey.KeyIdString())
	}
	if len(parsed.Emails) != 1 || parsed.Emails[0] != "alice@example.com" {
		t.Errorf("Emails = %v, want [alice@example.com]", parsed.Emails)
	}
	if parsed.ExpiresAt.IsZero() {
		t.Errorf("expected non-zero ExpiresAt")
	}

	// Private key must be rejected.
	var privBuf bytes.Buffer
	w, _ := armor.Encode(&privBuf, openpgp.PrivateKeyType, nil)
	ent.SerializePrivate(w, nil)
	w.Close()
	if _, err := ParseGPGKey(privBuf.String()); err == nil || !strings.Contains(err.Error(), "private") {
		t.Errorf("expected private key rejection, got %v", err)
	}

	// Garbage must be rejected.
	if _, err := ParseGPGKey("not a key"); err == nil {
		t.Errorf("expected error for garbage input")
	}
}

func TestVerifyGPGCommit(t *testing.T) {
	signTime := time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC)
	ent, pub := makePGPEntity(t, "Alice", "alice@example.com", 3600)
	parsed, err := ParseGPGKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	kr := NewKeyring([]GPGKeyRecord{{
		UserID:      1,
		Username:    "alice",
		UserEmail:   "alice@example.com",
		KeyID:       parsed.KeyID,
		Fingerprint: parsed.Fingerprint,
		SubkeyIDs:   parsed.SubkeyIDs,
		Emails:      parsed.Emails,
		PublicKey:   parsed.PublicKey,
		ExpiresAt:   parsed.ExpiresAt,
	}}, nil)
	kr.Now = func() time.Time { return signTime }

	// 1. Valid signature
	raw := makeSignedRawCommit(t, "alice@example.com", "hello world", func(p []byte) string {
		return signPGP(t, ent, p, signTime)
	})
	v := VerifyRawCommit(raw, kr)
	if !v.Verified || v.Reason != ReasonValid || v.Format != FormatGPG || v.Signer != "alice" || v.KeyID != parsed.KeyID {
		t.Fatalf("valid commit: got %+v", v)
	}

	// 2. Tampered commit -> bad_signature
	tampered := bytes.Replace(raw, []byte("hello world"), []byte("hello tampered"), 1)
	v = VerifyRawCommit(tampered, kr)
	if v.Verified || v.Reason != ReasonBadSignature || v.Signer != "alice" {
		t.Errorf("tampered commit: got %+v", v)
	}

	// 3. Email mismatch -> email_mismatch
	rawWrongEmail := makeSignedRawCommit(t, "bob@example.com", "wrong email", func(p []byte) string {
		return signPGP(t, ent, p, signTime)
	})
	v = VerifyRawCommit(rawWrongEmail, kr)
	if v.Verified || v.Reason != ReasonEmailMismatch || v.Signer != "alice" {
		t.Errorf("email mismatch: got %+v", v)
	}

	// 4. Unknown key -> unknown_key with KeyID still populated
	otherEnt, _ := makePGPEntity(t, "Bob", "bob@example.com", 0)
	rawUnknown := makeSignedRawCommit(t, "bob@example.com", "unknown", func(p []byte) string {
		return signPGP(t, otherEnt, p, signTime)
	})
	v = VerifyRawCommit(rawUnknown, kr)
	if v.Verified || v.Reason != ReasonUnknownKey || v.KeyID != strings.ToUpper(otherEnt.PrimaryKey.KeyIdString()) {
		t.Errorf("unknown key: got %+v", v)
	}

	// 5. Expired key -> expired_key
	kr.Now = func() time.Time { return time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC) }
	v = VerifyRawCommit(raw, kr)
	if v.Verified || v.Reason != ReasonExpiredKey {
		t.Errorf("expired key: got %+v", v)
	}

	// 6. Unsigned commit -> unsigned
	unsigned := makeSignedRawCommit(t, "alice@example.com", "no sig", nil)
	v = VerifyRawCommit(unsigned, kr)
	if v.Verified || v.Reason != ReasonUnsigned {
		t.Errorf("unsigned commit: got %+v", v)
	}
}

func TestVerifyGPGSubkey(t *testing.T) {
	signTime := time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC)
	ent, _ := makePGPEntity(t, "Alice", "alice@example.com", 0)
	cfg := &packet.Config{
		Algorithm: packet.PubKeyAlgoEdDSA,
		Time:      func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
	}
	if err := ent.AddSigningSubkey(cfg); err != nil {
		t.Fatalf("AddSigningSubkey: %v", err)
	}
	var buf bytes.Buffer
	w, _ := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	ent.Serialize(w)
	w.Close()

	parsed, err := ParseGPGKey(buf.String())
	if err != nil {
		t.Fatalf("ParseGPGKey: %v", err)
	}
	if len(parsed.SubkeyIDs) < 2 {
		t.Fatalf("expected primary + signing subkey, got %v", parsed.SubkeyIDs)
	}
	kr := NewKeyring([]GPGKeyRecord{{
		UserID:      1,
		Username:    "alice",
		UserEmail:   "alice@example.com",
		KeyID:       parsed.KeyID,
		Fingerprint: parsed.Fingerprint,
		SubkeyIDs:   parsed.SubkeyIDs,
		Emails:      parsed.Emails,
		PublicKey:   parsed.PublicKey,
	}}, nil)
	kr.Now = func() time.Time { return signTime }

	raw := makeSignedRawCommit(t, "alice@example.com", "signed with subkey", func(p []byte) string {
		return signPGP(t, ent, p, signTime)
	})
	v := VerifyRawCommit(raw, kr)
	if !v.Verified || v.Reason != ReasonValid || v.Signer != "alice" {
		t.Fatalf("subkey signature: got %+v", v)
	}

	// Regression: a GPG key with UID "alice@example.com" uploaded by a user
	// whose account email is different (or empty) must NOT verify as valid.
	spoofKR := NewKeyring([]GPGKeyRecord{{
		UserID:      2,
		Username:    "mallory",
		UserEmail:   "mallory@evil.example",
		KeyID:       parsed.KeyID,
		Fingerprint: parsed.Fingerprint,
		SubkeyIDs:   parsed.SubkeyIDs,
		Emails:      parsed.Emails,
		PublicKey:   parsed.PublicKey,
	}}, nil)
	spoofKR.Now = func() time.Time { return signTime }
	if sv := VerifyRawCommit(raw, spoofKR); sv.Verified || sv.Reason != ReasonEmailMismatch {
		t.Fatalf("expected unowned GPG UID email to be rejected, got %+v", sv)
	}
}

func signSSHSig(t *testing.T, signer gossh.Signer, payload []byte) string {
	t.Helper()
	sum := sha512.Sum512(payload)
	toSign := append([]byte(sshSigMagic), gossh.Marshal(sshSigData{
		Namespace:     "git",
		HashAlgorithm: "sha512",
		Hash:          sum[:],
	})...)
	sig, err := signer.Sign(rand.Reader, toSign)
	if err != nil {
		t.Fatal(err)
	}
	blob := append([]byte(sshSigMagic), gossh.Marshal(sshSigEnvelope{
		Version:       1,
		PublicKey:     signer.PublicKey().Marshal(),
		Namespace:     "git",
		HashAlgorithm: "sha512",
		Signature:     gossh.Marshal(sig),
	})...)
	b64 := base64.StdEncoding.EncodeToString(blob)
	var lines []string
	lines = append(lines, sshSigBegin)
	for len(b64) > 70 {
		lines = append(lines, b64[:70])
		b64 = b64[70:]
	}
	if b64 != "" {
		lines = append(lines, b64)
	}
	lines = append(lines, sshSigEnd)
	return strings.Join(lines, "\n")
}

func TestVerifySSHCommit(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	fp := gossh.FingerprintSHA256(signer.PublicKey())

	kr := NewKeyring(nil, []SSHKeyRecord{{
		UserID:      1,
		Username:    "alice",
		UserEmail:   "alice@example.com",
		Fingerprint: fp,
		PublicKey:   strings.TrimSpace(string(gossh.MarshalAuthorizedKey(signer.PublicKey()))),
	}})

	raw := makeSignedRawCommit(t, "alice@example.com", "ssh signed", func(p []byte) string {
		return signSSHSig(t, signer, p)
	})
	v := VerifyRawCommit(raw, kr)
	if !v.Verified || v.Reason != ReasonValid || v.Format != FormatSSH || v.Signer != "alice" || v.KeyID != fp {
		t.Fatalf("valid SSH commit: got %+v", v)
	}

	// Tampered -> bad_signature
	tampered := bytes.Replace(raw, []byte("ssh signed"), []byte("ssh hacked"), 1)
	v = VerifyRawCommit(tampered, kr)
	if v.Verified || v.Reason != ReasonBadSignature || v.Signer != "alice" {
		t.Errorf("tampered SSH commit: got %+v", v)
	}

	// Email mismatch -> email_mismatch
	rawWrongEmail := makeSignedRawCommit(t, "other@example.com", "wrong email", func(p []byte) string {
		return signSSHSig(t, signer, p)
	})
	v = VerifyRawCommit(rawWrongEmail, kr)
	if v.Verified || v.Reason != ReasonEmailMismatch || v.Signer != "alice" {
		t.Errorf("SSH email mismatch: got %+v", v)
	}

	// Missing account email -> email_mismatch
	krNoEmail := NewKeyring(nil, []SSHKeyRecord{{
		UserID:      1,
		Username:    "alice",
		UserEmail:   "",
		Fingerprint: fp,
	}})
	v = VerifyRawCommit(raw, krNoEmail)
	if v.Verified || v.Reason != ReasonEmailMismatch {
		t.Errorf("SSH missing account email: got %+v", v)
	}

	// Unknown SSH key -> unknown_key
	v = VerifyRawCommit(raw, NewKeyring(nil, nil))
	if v.Verified || v.Reason != ReasonUnknownKey || v.KeyID != fp {
		t.Errorf("unknown SSH key: got %+v", v)
	}
}

// TestVerifyRealGitSSHCommit verifies a commit signed by real `git commit -S`
// with `gpg.format=ssh` (uses ssh-keygen -Y sign) to confirm exact wire-format
// interoperability with git and OpenSSH.
func TestVerifyRealGitSSHCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not installed")
	}
	dir := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pubLine := string(gossh.MarshalAuthorizedKey(signer.PublicKey()))
	if err := os.WriteFile(keyPath+".pub", []byte(pubLine), 0o644); err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(dir, "repo")
	run := func(args ...string) []byte {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = repo
		c.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL="+filepath.Join(dir, "gitconfig"),
			"GIT_AUTHOR_NAME=Alice",
			"GIT_AUTHOR_EMAIL=alice@example.com",
			"GIT_COMMITTER_NAME=Alice",
			"GIT_COMMITTER_EMAIL=alice@example.com",
		)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return out
	}
	os.MkdirAll(repo, 0o755)
	run("init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("hi\n"), 0o644)
	run("add", "hello.txt")
	run("-c", "gpg.format=ssh", "-c", "user.signingkey="+keyPath, "commit", "-S", "-q", "-m", "real ssh signed commit")
	raw := run("cat-file", "commit", "HEAD")

	fp := gossh.FingerprintSHA256(signer.PublicKey())
	kr := NewKeyring(nil, []SSHKeyRecord{{
		UserID:      1,
		Username:    "alice",
		UserEmail:   "alice@example.com",
		Fingerprint: fp,
		PublicKey:   strings.TrimSpace(pubLine),
	}})
	v := VerifyRawCommit(raw, kr)
	if !v.Verified || v.Reason != ReasonValid || v.Format != FormatSSH || v.Signer != "alice" || v.KeyID != fp {
		t.Fatalf("real git SSH-signed commit verification failed: %+v\nraw:\n%s", v, raw)
	}
}
