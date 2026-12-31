package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/sigverify"
	"github.com/cooperspencer/frg/internal/sshd"
	gossh "golang.org/x/crypto/ssh"
)

func genGPGKey(t *testing.T, name, email string) (*openpgp.Entity, string) {
	t.Helper()
	cfg := &packet.Config{
		Algorithm: packet.PubKeyAlgoEdDSA,
		Time:      func() time.Time { return time.Now().Add(-time.Minute) },
	}
	ent, err := openpgp.NewEntity(name, "", email, cfg)
	if err != nil {
		t.Fatal(err)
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

// writeGPGSignedCommit creates a real git commit object with an OpenPGP gpgsig
// header and advances the current branch in dir to point to it.
func writeGPGSignedCommit(t *testing.T, dir, filename, content, subject, authorEmail string, ent *openpgp.Entity) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", filename)
	tree := git(t, dir, "write-tree")
	var parentLine string
	if parent, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "HEAD").Output(); err == nil {
		parentLine = "parent " + strings.TrimSpace(string(parent)) + "\n"
	}
	ts := time.Now().Unix()
	payload := fmt.Sprintf("tree %s\n%sauthor Admin <%s> %d +0000\ncommitter Admin <%s> %d +0000\n\n%s\n",
		tree, parentLine, authorEmail, ts, authorEmail, ts, subject)

	raw := payload
	if ent != nil {
		var sigBuf bytes.Buffer
		if err := openpgp.ArmoredDetachSign(&sigBuf, ent, strings.NewReader(payload), nil); err != nil {
			t.Fatal(err)
		}
		sigLines := strings.Split(strings.TrimRight(sigBuf.String(), "\n"), "\n")
		var hdr strings.Builder
		hdr.WriteString("gpgsig " + sigLines[0] + "\n")
		for _, l := range sigLines[1:] {
			hdr.WriteString(" " + l + "\n")
		}
		idx := strings.Index(payload, "\n\n")
		raw = payload[:idx+1] + hdr.String() + payload[idx+1:]
	}

	c := exec.Command("git", "hash-object", "-t", "commit", "-w", "--stdin")
	c.Dir = dir
	c.Stdin = strings.NewReader(raw)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git hash-object: %v\n%s", err, out)
	}
	sha := strings.TrimSpace(string(out))
	git(t, dir, "reset", "--hard", "-q", sha)
	return sha
}

func TestGPGAndSSHCommitVerification(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := setup(t)
	ctx := context.Background()
	f := e.f

	// Set admin email for SSH signature email matching.
	e.admin.Email = "admin@example.com"
	if err := f.Store.SetProfile(ctx, e.admin.ID, e.admin.FullName, e.admin.Email); err != nil {
		t.Fatal(err)
	}

	// Register an SSH key for admin (used for SSH commit signing).
	_, sshPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshSigner, err := gossh.NewSignerFromKey(sshPriv)
	if err != nil {
		t.Fatal(err)
	}
	sshPubLine := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(sshSigner.PublicKey())))
	if err := f.AddKey(ctx, e.admin, sshPubLine); err != nil {
		t.Fatal(err)
	}

	// Generate two GPG keys: admin's registered key and an unregistered stranger key.
	adminGPG, adminGPGPub := genGPGKey(t, "Admin", "admin@example.com")
	strangerGPG, _ := genGPGKey(t, "Stranger", "stranger@example.com")

	// 1. Add, list, and delete GPG keys via HTTP API and SSH CLI.
	var created struct {
		ID    int64    `json:"id"`
		KeyID string   `json:"key_id"`
		Email []string `json:"emails"`
	}
	if code := e.api("POST", "/api/v1/user/gpg-keys", map[string]string{"armored_public_key": adminGPGPub}, &created); code != 201 {
		t.Fatalf("POST /api/v1/user/gpg-keys = %d", code)
	}
	if created.KeyID == "" || len(created.Email) != 1 || created.Email[0] != "admin@example.com" {
		t.Fatalf("unexpected GPG key DTO: %+v", created)
	}

	var listed []struct {
		ID    int64  `json:"id"`
		KeyID string `json:"key_id"`
	}
	if code := e.api("GET", "/api/v1/users/admin/gpg-keys", nil, &listed); code != 200 || len(listed) != 1 {
		t.Fatalf("GET /api/v1/users/admin/gpg-keys = %d, len=%d", code, len(listed))
	}

	// Verify SSH CLI `gpg list`, `gpg rm`, `gpg add` (stdin).
	runCLI := func(stdin string, args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		c := &sshd.CLI{F: f, User: e.admin, In: strings.NewReader(stdin), Out: &out, Err: &errb, Ctx: ctx}
		if code := c.Run(args); code != 0 {
			t.Fatalf("cli %v failed (%d): %s", args, code, errb.String())
		}
		return out.String()
	}
	if out := runCLI("", "gpg", "list"); !strings.Contains(out, created.KeyID) || !strings.Contains(out, "admin@example.com") {
		t.Fatalf("gpg list: %s", out)
	}
	runCLI("", "gpg", "rm", fmt.Sprint(created.ID))
	if out := runCLI(adminGPGPub, "gpg", "add"); !strings.Contains(out, created.KeyID) {
		t.Fatalf("gpg add via stdin: %s", out)
	}

	// 2. Create repository and push signed & unsigned commits to an unprotected branch.
	r, err := f.CreateRepo(ctx, e.admin, "admin", "signed", "", false)
	if err != nil {
		t.Fatal(err)
	}
	remote := strings.Replace(e.srv.URL, "http://", "http://admin:"+e.token+"@", 1) + "/admin/signed.git"
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")

	gpgValidSHA := writeGPGSignedCommit(t, work, "a.txt", "1\n", "gpg valid", "admin@example.com", adminGPG)
	unsignedSHA := writeGPGSignedCommit(t, work, "b.txt", "2\n", "unsigned commit", "admin@example.com", nil)
	unknownKeySHA := writeGPGSignedCommit(t, work, "c.txt", "3\n", "unknown gpg key", "stranger@example.com", strangerGPG)
	emailMismatchSHA := writeGPGSignedCommit(t, work, "d.txt", "4\n", "gpg wrong email", "other@example.com", adminGPG)
	git(t, work, "push", "-q", remote, "main:dev")

	// Check HTTP API commits verification.
	var commits []struct {
		SHA          string                  `json:"sha"`
		Verification *sigverify.Verification `json:"verification"`
	}
	if code := e.api("GET", "/api/v1/repos/admin/signed/commits?ref=dev", nil, &commits); code != 200 {
		t.Fatalf("GET commits = %d", code)
	}
	bySHA := map[string]*sigverify.Verification{}
	for _, c := range commits {
		bySHA[c.SHA] = c.Verification
	}
	checkVer := func(sha string, wantOK bool, wantReason, wantFmt, wantSigner string) {
		t.Helper()
		v := bySHA[sha]
		if v == nil {
			t.Fatalf("%s: nil verification", sha)
		}
		if v.Verified != wantOK || v.Reason != wantReason || v.Format != wantFmt || v.Signer != wantSigner {
			t.Errorf("%s: got %+v, want verified=%v reason=%q format=%q signer=%q", sha[:8], v, wantOK, wantReason, wantFmt, wantSigner)
		}
	}
	checkVer(gpgValidSHA, true, sigverify.ReasonValid, sigverify.FormatGPG, "admin")
	checkVer(unsignedSHA, false, sigverify.ReasonUnsigned, "", "")
	checkVer(unknownKeySHA, false, sigverify.ReasonUnknownKey, sigverify.FormatGPG, "")
	checkVer(emailMismatchSHA, false, sigverify.ReasonEmailMismatch, sigverify.FormatGPG, "admin")

	// Check SSH CLI repo log & repo show output.
	if out := runCLI("", "repo", "log", "admin/signed", "dev"); !strings.Contains(out, "gpg valid [verified]") || !strings.Contains(out, "unknown gpg key [unverified]") {
		t.Errorf("repo log output:\n%s", out)
	}
	if out := runCLI("", "repo", "show", "admin/signed", gpgValidSHA); !strings.Contains(out, "Signed: verified (gpg, key "+created.KeyID+", by admin)") {
		t.Errorf("repo show verified:\n%s", out)
	}

	// 3. Branch protection: require signed commits on main!
	if err := f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: "main", Push: protect.PushWrite, RequireSigned: true}); err != nil {
		t.Fatal(err)
	}

	push := func(dir string, refspec string) (string, error) {
		c := exec.Command("git", "push", remote, refspec)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		out, err := c.CombinedOutput()
		return string(out), err
	}

	// Pushing unsigned commit to protected main must fail.
	workMain := t.TempDir()
	git(t, workMain, "init", "-q", "-b", "main")
	writeGPGSignedCommit(t, workMain, "init.txt", "unsigned\n", "unsigned init", "admin@example.com", nil)
	if out, err := push(workMain, "main"); err == nil || !strings.Contains(out, "is not signed") {
		t.Fatalf("expected unsigned push rejection, err=%v\n%s", err, out)
	}

	// Start fresh with a GPG-signed commit -> must succeed!
	workGood := t.TempDir()
	git(t, workGood, "init", "-q", "-b", "main")
	writeGPGSignedCommit(t, workGood, "init.txt", "signed\n", "signed init", "admin@example.com", adminGPG)
	if out, err := push(workGood, "main"); err != nil {
		t.Fatalf("GPG-signed push to protected main failed: %v\n%s", err, out)
	}

	// Pushing unknown-key GPG commit on top of main -> must fail.
	baseHead := git(t, workGood, "rev-parse", "HEAD")
	writeGPGSignedCommit(t, workGood, "bad.txt", "x\n", "stranger", "stranger@example.com", strangerGPG)
	if out, err := push(workGood, "main"); err == nil || !strings.Contains(out, "unverified signature") {
		t.Fatalf("expected unknown-key push rejection, err=%v\n%s", err, out)
	}
	git(t, workGood, "reset", "--hard", "-q", baseHead)

	// Pushing email-mismatch GPG commit -> must fail.
	writeGPGSignedCommit(t, workGood, "bad2.txt", "y\n", "wrong email", "wrong@example.com", adminGPG)
	if out, err := push(workGood, "main"); err == nil || !strings.Contains(out, "unverified signature") {
		t.Fatalf("expected email-mismatch push rejection, err=%v\n%s", err, out)
	}
	git(t, workGood, "reset", "--hard", "-q", baseHead)

	// Pushing a real SSH-signed commit (if ssh-keygen is available) -> must succeed!
	if _, err := exec.LookPath("ssh-keygen"); err == nil {
		pemBlock, err := gossh.MarshalPrivateKey(sshPriv, "")
		if err != nil {
			t.Fatal(err)
		}
		keyFile := filepath.Join(t.TempDir(), "id_ed25519")
		if err := os.WriteFile(keyFile, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(workGood, "ssh.txt"), []byte("ssh\n"), 0o644)
		git(t, workGood, "add", "ssh.txt")
		c := exec.Command("git", "-c", "gpg.format=ssh", "-c", "user.signingkey="+keyFile, "commit", "-S", "-q", "-m", "ssh signed commit")
		c.Dir = workGood
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Admin", "GIT_AUTHOR_EMAIL=admin@example.com",
			"GIT_COMMITTER_NAME=Admin", "GIT_COMMITTER_EMAIL=admin@example.com",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git ssh commit -S: %v\n%s", err, out)
		}
		sshSHA := git(t, workGood, "rev-parse", "HEAD")
		if out, err := push(workGood, "main"); err != nil {
			t.Fatalf("SSH-signed push to protected main failed: %v\n%s", err, out)
		}
		var detail struct {
			Commit struct {
				Verification *sigverify.Verification `json:"verification"`
			} `json:"commit"`
		}
		if code := e.api("GET", "/api/v1/repos/admin/signed/commits/"+sshSHA, nil, &detail); code != 200 {
			t.Fatalf("GET ssh commit = %d", code)
		}
		if v := detail.Commit.Verification; v == nil || !v.Verified || v.Format != sigverify.FormatSSH || v.Signer != "admin" {
			t.Fatalf("SSH commit verification = %+v", v)
		}
	}

	// 4. PR merge enforcement: PR with unsigned commit is blocked; PR with verified commit succeeds.
	git(t, workGood, "checkout", "-q", "-b", "unsigned-pr")
	writeGPGSignedCommit(t, workGood, "u.txt", "u\n", "unsigned pr commit", "admin@example.com", nil)
	if out, err := push(workGood, "unsigned-pr"); err != nil {
		t.Fatalf("push unprotected branch: %v\n%s", err, out)
	}
	prBad, err := f.OpenPR(ctx, e.admin, r, "main", r, "unsigned-pr", "unsigned PR", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.MergePR(ctx, e.admin, r, prBad, "merge"); err == nil || !strings.Contains(err.Error(), "lack a verified signature") {
		t.Fatalf("expected PR merge block for unsigned commit, got: %v", err)
	}

	git(t, workGood, "checkout", "-q", "main")
	git(t, workGood, "checkout", "-q", "-b", "signed-pr")
	writeGPGSignedCommit(t, workGood, "s.txt", "s\n", "signed pr commit", "admin@example.com", adminGPG)
	if out, err := push(workGood, "signed-pr"); err != nil {
		t.Fatalf("push signed-pr: %v\n%s", err, out)
	}
	prGood, err := f.OpenPR(ctx, e.admin, r, "main", r, "signed-pr", "signed PR", "")
	if err != nil {
		t.Fatal(err)
	}
	// Unsigned server-created merge/squash commits are refused on RequireSigned branches;
	// fast-forward preserves the contributor's verified signed commit.
	if _, err := f.MergePR(ctx, e.admin, r, prGood, "merge"); err == nil || !strings.Contains(err.Error(), "only fast-forward merges") {
		t.Fatalf("expected unsigned merge commit refusal on RequireSigned branch, got: %v", err)
	}
	if _, err := f.MergePR(ctx, e.admin, r, prGood, "ff"); err != nil {
		t.Fatalf("expected verified fast-forward PR merge to succeed, got: %v", err)
	}
}

// TestSignedCommitsOnNewBranch: a new branch that requires signatures doesn't
// accept unsigned commits because they are on some other branch or tag.
func TestSignedCommitsOnNewBranch(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	e.admin.Email = "admin@example.com"
	if err := f.Store.SetProfile(ctx, e.admin.ID, e.admin.FullName, e.admin.Email); err != nil {
		t.Fatal(err)
	}
	key, pub := genGPGKey(t, "Admin", "admin@example.com")
	if _, err := f.AddGPGKey(ctx, e.admin, e.admin, pub); err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, e.admin, "admin", "signed", "", false)
	if err != nil {
		t.Fatal(err)
	}
	remote := strings.Replace(e.srv.URL, "http://", "http://admin:"+e.token+"@", 1) + "/admin/signed.git"
	work := t.TempDir()
	push := func(refspec string) error {
		t.Helper()
		c := exec.Command("git", "push", remote, refspec)
		c.Dir = work
		out, err := c.CombinedOutput()
		if err != nil && !strings.Contains(string(out), "is not signed") {
			t.Fatalf("push %s: %v\n%s", refspec, err, out)
		}
		return err
	}
	accept := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s was refused: %v", what, err)
		}
	}
	refuse := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s was accepted", what)
		}
	}

	// main is older than the rule and has unsigned commits
	git(t, work, "init", "-q", "-b", "main")
	writeGPGSignedCommit(t, work, "old.txt", "1\n", "first", "admin@example.com", nil)
	old := writeGPGSignedCommit(t, work, "old.txt", "2\n", "old unsigned", "admin@example.com", nil)
	accept("main", push("main"))
	for _, p := range []string{"release/*", "revert-*"} {
		if err := f.SetProtection(ctx, e.admin, r, protect.Rule{Pattern: p, Push: protect.PushWrite, RequireSigned: true}); err != nil {
			t.Fatal(err)
		}
	}
	accept("a branch from main", push("main:refs/heads/release/1"))
	accept("creating a branch from main", f.CreateBranch(ctx, e.admin, r, "release/2", "main"))

	writeGPGSignedCommit(t, work, "u.txt", "u\n", "unsigned", "admin@example.com", nil)
	refuse("an unsigned commit", push("main:refs/heads/release/3"))
	accept("an unprotected branch", push("main:refs/heads/tmp"))
	refuse("an unsigned commit on an unprotected branch", push("main:refs/heads/release/3"))
	refuse("creating a branch from an unprotected one", f.CreateBranch(ctx, e.admin, r, "release/3", "tmp"))
	accept("a tag", push("main:refs/tags/v1"))
	refuse("an unsigned commit with a tag", push("main:refs/heads/release/3"))
	refuse("creating a branch from a tag", f.CreateBranch(ctx, e.admin, r, "release/3", "v1"))

	git(t, work, "reset", "--hard", "-q", old)
	writeGPGSignedCommit(t, work, "s.txt", "s\n", "signed", "admin@example.com", key)
	accept("a signed commit", push("main:refs/heads/release/4"))
	accept("creating a branch from one that requires signatures", f.CreateBranch(ctx, e.admin, r, "release/5", "release/4"))

	// the commit of a revert is the server's, which can't sign it
	_, err = f.RevertCommit(ctx, e.admin, r, old, forge.RevertOptions{PullRequest: true})
	refuse("a revert on a branch that requires signatures", err)
	if err != nil && !strings.Contains(err.Error(), "is not signed") {
		t.Errorf("revert: %v", err)
	}
	if bs, _ := f.Git(r).Branches(ctx); len(bs) != 6 { // main, tmp, release/1, 2, 4, 5
		t.Errorf("branches: %v", bs)
	}
}
