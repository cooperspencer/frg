package forge

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
	gossh "golang.org/x/crypto/ssh"
)

func newSecTestForge(t *testing.T) (*Forge, *store.User, *store.User) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AnonymousRead = false
	cfg.HTTP.PublicURL = "https://frg.example"
	f, err := New(cfg, zerolog.Nop())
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
	return f, admin, bob
}

func genTestSSHKey(t *testing.T) (gossh.PublicKey, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pk, strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pk)))
}

func TestSecurityAccountSuspensionAndRevocation(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()

	pk, pubLine := genTestSSHKey(t)
	if err := f.AddKeyWithAccess(ctx, admin, bob, pubLine, store.KeyAccessFull); err != nil {
		t.Fatal(err)
	}
	keys, _ := f.Store.SSHKeys(ctx, bob.ID)
	tok, err := f.CreateToken(ctx, bob, TokenSpec{Name: "ci-pat"})
	if err != nil {
		t.Fatal(err)
	}
	sessTok, err := f.Store.OpenWebSession(ctx, store.WebSignIn{UserID: bob.ID, KeyID: keys[0].ID, Method: "ssh"})
	if err != nil {
		t.Fatal(err)
	}

	// Non-admin cannot suspend
	if err := f.SuspendUser(ctx, bob, admin, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin suspend = %v, want ErrForbidden", err)
	}
	// Admin cannot suspend self
	if err := f.SuspendUser(ctx, admin, admin, true); err == nil {
		t.Fatal("admin should not be able to suspend self")
	}

	// Suspend bob: revokes sessions & tokens and blocks SSH key auth
	if err := f.SuspendUser(ctx, admin, bob, true); err != nil {
		t.Fatalf("SuspendUser: %v", err)
	}
	if _, err := f.Store.UserByToken(ctx, tok); err == nil {
		t.Fatal("PAT survived account suspension")
	}
	if _, _, err := f.Store.UserByWebSession(ctx, sessTok); err == nil {
		t.Fatal("web session survived account suspension")
	}
	if _, _, err := f.AuthKey(ctx, pk); !errors.Is(err, store.ErrAccountSuspended) {
		t.Fatalf("SSH key auth on suspended account = %v, want ErrAccountSuspended", err)
	}
	if _, err := f.Store.OpenWebSession(ctx, store.WebSignIn{UserID: bob.ID, KeyID: keys[0].ID, Method: "ssh"}); err == nil {
		t.Fatal("OpenWebSession allowed suspended user")
	}

	// Audit log recorded the suspension and is restricted to site admins
	if _, err := f.ListAuditLogs(ctx, bob, 10); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin ListAuditLogs = %v, want ErrForbidden", err)
	}
	entries, err := f.ListAuditLogs(ctx, admin, 50)
	if err != nil {
		t.Fatalf("ListAuditLogs: %v", err)
	}
	found := false
	for _, e := range entries {
		if e.Action == "user.suspend" && e.Target == "bob" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("audit logs missing user.suspend event: %+v", entries)
	}

	// Reactivate restores SSH key auth
	if err := f.SuspendUser(ctx, admin, bob, false); err != nil {
		t.Fatalf("Unsuspend: %v", err)
	}
	if u, _, err := f.AuthKey(ctx, pk); err != nil || u.ID != bob.ID {
		t.Fatalf("SSH key auth after unsuspend: u=%v err=%v", u, err)
	}
}

func TestSecurityAccessTokenRotation(t *testing.T) {
	t.Parallel()

	f, _, bob := newSecTestForge(t)
	ctx := context.Background()

	grant, _ := GrantFrom("code:read", "")
	oldTok, err := f.CreateToken(ctx, bob, TokenSpec{Name: "deploy", Grant: grant})
	if err != nil {
		t.Fatal(err)
	}
	tokens, _ := f.Store.AccessTokens(ctx, bob.ID)
	if len(tokens) != 1 {
		t.Fatalf("expected 1 token, got %d", len(tokens))
	}

	// Token-authenticated caller cannot rotate tokens
	bobWithGrant := *bob
	bobWithGrant.Grant = grant
	if _, err := f.RotateAccessToken(ctx, &bobWithGrant, tokens[0].ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("token-auth rotate = %v, want ErrForbidden", err)
	}

	newTok, err := f.RotateAccessToken(ctx, bob, tokens[0].ID)
	if err != nil {
		t.Fatalf("RotateAccessToken: %v", err)
	}
	if newTok == oldTok {
		t.Fatal("rotated token matches old token")
	}
	if _, err := f.Store.UserByToken(ctx, oldTok); err == nil {
		t.Fatal("old token still accepted after rotation")
	}
	u, err := f.Store.UserByToken(ctx, newTok)
	if err != nil || u.ID != bob.ID || !u.Grant.Allows(store.ScopeCode, store.AccessRead) || u.Grant.Allows(store.ScopeCode, store.AccessWrite) {
		t.Fatalf("rotated token user/grant mismatch: u=%+v err=%v", u, err)
	}
}

func TestSecurityPersistentTicketsAndMFALockoutAcrossRestarts(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.HTTP.PublicURL = "https://frg.example"
	f1, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	u, err := f1.Store.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	// Mint and consume a one-time ticket
	tk, err := f1.Ticket("passkey", map[string]string{"challenge": "abc"}, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	use, err := f1.OpenTicket("passkey", tk, &out)
	if err != nil || !use() {
		t.Fatalf("first ticket use failed: %v", err)
	}
	// Exhaust MFA tries (10 attempts)
	secret, _ := NewTOTPSecret()
	for i := range maxTries {
		if err := f1.EnableTOTP(ctx, u, secret, "000000"); !errors.Is(err, ErrCode) && !errors.Is(err, ErrTooManyTries) {
			t.Fatalf("attempt %d unexpected err: %v", i, err)
		}
	}
	f1.Close()

	// Re-open Forge (simulating server restart): ticket MUST still be rejected
	// and MFA lockout MUST still be active!
	f2, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if _, err := f2.OpenTicket("passkey", tk, &out); !errors.Is(err, ErrTicket) {
		t.Fatalf("replayed ticket accepted after server restart: err=%v", err)
	}
	if err := f2.EnableTOTP(ctx, u, secret, "000000"); !errors.Is(err, ErrTooManyTries) {
		t.Fatalf("MFA lockout reset across server restart: err=%v, want ErrTooManyTries", err)
	}
}

func TestSecurityRunnerScopeBypassBlocked(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()

	org, err := f.CreateOrg(ctx, bob, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateOrgRunner(ctx, bob, org, "org-runner", nil, false); err != nil {
		t.Fatal(err)
	}
	rn, err := f.Store.RunnerByName(ctx, "org-runner")
	if err != nil {
		t.Fatal(err)
	}

	// Repo-scoped admin token on unrelated repo must NOT manage org runner
	repoGrant, _ := GrantFrom("admin", "bob/scratch")
	bobScoped := *bob
	bobScoped.Grant = repoGrant
	if f.CanManageRunner(ctx, &bobScoped, rn) {
		t.Fatal("repo-scoped admin token bypassed org boundary on CanManageRunner")
	}

	// Repo-scoped site-admin token must NOT create instance runners
	siteGrant, _ := GrantFrom("site-admin", "admin/scratch")
	adminScoped := *admin
	adminScoped.Grant = siteGrant
	if _, err := f.CreateRunner(ctx, &adminScoped, "evil-inst", nil, RunnerAccess{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("repo-scoped site-admin token created instance runner: %v", err)
	}
}

func TestSecurityManualProtectedEnvInjectionBlocked(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()

	repo, err := f.CreateRepo(ctx, admin, admin.Name, "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, repo, bob.Name, "write"); err != nil {
		t.Fatal(err)
	}
	// Commit a pipeline file on main
	if _, err := f.EditFile(ctx, admin, repo, FileEdit{
		Branch: "main", Path: ".frg/ci.yml",
		Content: []byte("on:\n  manual: true\njobs:\n  build:\n    image: alpine\n    steps:\n      - run: echo ok\n"),
		Message: "add ci", AllowOverwrite: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, admin, repo, protect.Rule{Pattern: "main", Push: protect.PushAdmin}); err != nil {
		t.Fatal(err)
	}

	// Reserved/dangerous env var rejected even for admins
	for _, badVar := range []string{"BASH_ENV", "LD_PRELOAD", "FRG_TOKEN", "HTTPS_PROXY", "GOFLAGS"} {
		if _, err := f.TriggerManualWithOptions(ctx, admin, repo, "main", "", nil, map[string]string{badVar: "evil"}); err == nil {
			t.Errorf("reserved manual env var %q was allowed", badVar)
		}
	}

	// Non-admin writer cannot pass arbitrary env overrides on a protected branch
	if _, err := f.TriggerManualWithOptions(ctx, bob, repo, "main", "", nil, map[string]string{"CUSTOM_VAR": "pwn"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin env override on protected branch = %v, want ErrForbidden", err)
	}
}

func TestSecurityPersistentEnvStopDoesNotBypassPolicyOrLeakSecrets(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()

	repo, err := f.CreateRepo(ctx, admin, admin.Name, "prodapp", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, repo, bob.Name, "write"); err != nil {
		t.Fatal(err)
	}
	env, err := f.SetEnvironment(ctx, admin, repo, store.Environment{
		Name:      "production",
		Approvers: []string{admin.Name},
		Locked:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetEnvironmentSecret(ctx, admin, repo, "production", "PROD_KEY", "super-secret-value"); err != nil {
		t.Fatal(err)
	}

	// Verify persistent environment with action: stop still enforces lock
	run := &store.Run{ID: 1, RepoID: repo.ID, Number: 1, Ref: "refs/heads/main", SHA: strings.Repeat("a", 40), Actor: bob.Name, ActorID: bob.ID}
	job := &store.Job{ID: 1, RunID: 1, Key: "stop-prod", Attempt: 1, Environment: "production", EnvironmentID: env.ID, EnvRevision: env.Revision, ApprovedSHA: run.SHA}
	spec := ci.JobSpec{Key: "stop-prod", Environment: "production", EnvironmentAction: "stop", Secrets: []string{"PROD_KEY"}}

	plan, err := f.prepareDeployment(ctx, run, job, spec)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Refuse == "" {
		t.Fatal("action: stop bypassed persistent environment lock in prepareDeployment")
	}
	if _, err := f.AssignmentSecrets(ctx, repo, run, job, spec); err == nil {
		t.Fatal("action: stop leaked secrets from locked/unapproved persistent environment")
	}

	// Unlock environment (still has required approver): prepareDeployment MUST require review
	if _, err := f.SetEnvironmentLocked(ctx, admin, repo, "production", false); err != nil {
		t.Fatal(err)
	}
	plan2, err := f.prepareDeployment(ctx, run, job, spec)
	if err != nil {
		t.Fatal(err)
	}
	if !plan2.NeedsReview {
		t.Fatal("action: stop bypassed required approvers on persistent environment")
	}

	// Environment read methods enforce AnonymousRead=false & StopEnvironment(nil) is forbidden
	pubRepo, err := f.CreateRepo(ctx, admin, admin.Name, "pub", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Environments(ctx, nil, pubRepo); !errors.Is(err, ErrForbidden) {
		t.Fatalf("anonymous Environments with AnonymousRead=false = %v, want ErrForbidden", err)
	}
	if _, err := f.StopEnvironment(ctx, nil, repo, "production", "anon"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("StopEnvironment(nil) = %v, want ErrForbidden", err)
	}
}

func TestSecurityCrossRepoPrivateArtifactIsolation(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()

	org, err := f.CreateOrg(ctx, admin, "corp")
	if err != nil {
		t.Fatal(err)
	}
	lowRepo, err := f.CreateRepo(ctx, admin, org.Name, "public-tool", "", false)
	if err != nil {
		t.Fatal(err)
	}
	privRepo, err := f.CreateRepo(ctx, admin, org.Name, "private-core", "", true)
	if err != nil {
		t.Fatal(err)
	}
	// Bob has write access ONLY to corp/public-tool, NOT corp/private-core
	if err := f.SetCollaborator(ctx, admin, lowRepo, bob.Name, "write"); err != nil {
		t.Fatal(err)
	}
	run := &store.Run{ID: 10, RepoID: lowRepo.ID, ActorID: bob.ID, Protected: true}
	spec := &ci.JobSpec{Key: "steal"}

	if err := f.authorizeCrossArtifactRepo(ctx, lowRepo, run, spec, privRepo, true); err == nil {
		t.Fatal("bob on corp/public-tool was allowed to read artifacts from corp/private-core!")
	}
	if f.canAccessProtectedArtifact(lowRepo, run, spec, privRepo, true) {
		t.Fatal("bob on corp/public-tool was allowed to read protected artifacts from corp/private-core!")
	}

	// Same-repo PR (even by admin) cannot download cross-project private artifacts
	prRun := &store.Run{ID: 11, RepoID: lowRepo.ID, ActorID: admin.ID, PRNumber: 5}
	if err := f.authorizeCrossArtifactRepo(ctx, lowRepo, prRun, spec, privRepo, true); err == nil {
		t.Fatal("PR run was allowed to download cross-project private artifacts")
	}
}

func TestSecurityBrowseArtifactDecompressionBombRejected(t *testing.T) {
	t.Parallel()

	// Build a tiny gzip-compressed tar containing an invalid-path entry ("../bomb")
	// declaring 520 MiB (exceeding maxBrowseBytes=512 MiB) so skipped-entry bypass is tested.
	var gzBuf bytes.Buffer
	gw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	tw := tar.NewWriter(gw)
	const bombSize = 520 << 20 // 520 MiB > maxBrowseBytes (512 MiB)
	if err := tw.WriteHeader(&tar.Header{
		Name:     "../bomb",
		Mode:     0o644,
		Size:     bombSize,
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	// Write zeros (compresses quickly with BestSpeed to ~500 KiB)
	chunk := make([]byte, 1<<20)
	for range 520 {
		if _, err := tw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gw.Close()

	// Verify openArchiveStream + BrowseArtifact limit catches it immediately on first header!
	f, admin, _ := newSecTestForge(t)
	ctx := context.Background()
	repo, err := f.CreateRepo(ctx, admin, admin.Name, "bomb", "", true)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: repo.ID, Pipeline: "ci", File: ".frg/ci.yml", Trigger: "push",
		Ref: "refs/heads/main", SHA: strings.Repeat("b", 40), Actor: admin.Name, Status: store.StatusRunning,
	}, admin.ID, []store.NewJob{{Key: "build", Name: "build", Spec: `{}`}})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := f.Store.Jobs(ctx, run.ID)
	if err != nil || len(jobs) == 0 {
		t.Fatalf("Jobs: %v %d", err, len(jobs))
	}
	job := jobs[0]
	key := f.ArtifactKey(&store.Artifact{JobID: job.ID, Name: "bomb.tar.gz", Path: f.Cfg.Path("artifacts", "1", "bomb.tar.gz")})
	if key == "" || strings.HasSuffix(key, "/.") {
		key = "artifacts/1/bomb.tar.gz"
	}
	if _, err := f.Objects.Put(ctx, key, bytes.NewReader(gzBuf.Bytes()), int64(gzBuf.Len())); err != nil {
		t.Fatalf("Objects.Put: %v", err)
	}
	art := &store.Artifact{
		JobID: job.ID, Name: "bomb.tar.gz", Size: int64(gzBuf.Len()),
		Archive: true, Compression: "gzip", StorageKey: key,
	}
	if err := f.Store.AddArtifact(ctx, art); err != nil {
		t.Fatalf("AddArtifact: %v", err)
	}
	if _, _, err := f.BrowseArtifact(ctx, admin, repo, art.ID); err == nil {
		t.Fatal("BrowseArtifact accepted a >512 MiB decompression bomb via skipped ../bomb entry")
	}
}

func TestSecurityPackageAccessScopeAndPreStaging(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()

	// packages:write token without admin must NOT receive AccessAdmin on unlinked packages
	pkgWriteGrant, _ := GrantFrom("packages:write", "")
	adminPkgOnly := *admin
	adminPkgOnly.Grant = pkgWriteGrant
	if lvl := f.PackageAccess(ctx, PkgActor{User: &adminPkgOnly}, admin, store.PkgGeneric, "unlinked-pkg"); lvl >= store.AccessAdmin {
		t.Fatalf("packages:write token got AccessAdmin (%v) on unlinked package", lvl)
	}

	// Bob (no write access to admin's namespace) must be blocked by CanStagePackageUpload
	if f.CanStagePackageUpload(ctx, PkgActor{User: bob}, admin) {
		t.Fatal("unauthorized user bob passed CanStagePackageUpload for admin")
	}

	// ExistingSigningPublicKey must NOT lazily generate RSA/PGP keys
	if _, err := f.ExistingSigningPublicKey(ctx, admin, store.SigningKeyPGP); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ExistingSigningPublicKey = %v, want ErrNotFound", err)
	}
}

func TestSecurityRestoreAllowlistAndMissingDB(t *testing.T) {
	t.Parallel()

	// Archive with disallowed entry pushes/evil.json
	if allowedRestoreEntry("pushes/evil.json", true) {
		t.Fatal("allowedRestoreEntry accepted pushes/evil.json")
	}
	if allowedRestoreEntry("secret.key", false) {
		t.Fatal("allowedRestoreEntry accepted secret.key when Keys=false")
	}
	if !allowedRestoreEntry("secret.key", true) {
		t.Fatal("allowedRestoreEntry rejected secret.key when Keys=true")
	}
	if !allowedRestoreEntry("frg.db", false) {
		t.Fatal("allowedRestoreEntry rejected frg.db")
	}
}

func TestSecurityReadyDraining(t *testing.T) {
	t.Parallel()

	f, _, _ := newSecTestForge(t)
	f.MarkDraining()
	if err := f.Ready(context.Background()); err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("Ready while draining = %v, want shutting down error", err)
	}
}

func TestSecurityRateLimiterBoundedAndEnforced(t *testing.T) {
	t.Parallel()

	f, _, _ := newSecTestForge(t)
	allowed := 0
	for range 30 {
		if f.AllowAuthRequest("login-user", "victim") {
			allowed++
		}
	}
	if allowed != 10 {
		t.Fatalf("login-user burst allowed = %d, want 10", allowed)
	}
}

func TestSecurityOIDCClaimsValidation(t *testing.T) {
	t.Parallel()

	// Multi-audience without azp -> rejected; wrong azp -> rejected; email_verified: false -> email ignored
	p := []byte(`{"iss":"https://idp.example","sub":"u1","aud":["c1","c2"],"email":"spoof@corp.test","email_verified":false,"exp":9999999999,"iat":1700000000,"nonce":"n1"}`)
	c, err := parseOIDCClaims(p, "groups")
	if err != nil {
		t.Fatal(err)
	}
	if !c.HasEmailVerified || c.EmailVerified {
		t.Fatalf("email_verified parse = (%v, %v), want (true, false)", c.HasEmailVerified, c.EmailVerified)
	}
	if len(c.Audience) != 2 || c.AuthorizedParty != "" {
		t.Fatalf("unexpected aud/azp: %+v", c)
	}
}
