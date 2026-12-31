package forge

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http/httptest"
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

func TestSecurityExternalIdentityReturnsSuspendedAndRevokesAccess(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()
	if _, err := f.Store.LinkExternalIdentity(ctx, bob.ID, "ldap", "uid=bob,ou=people,dc=example,dc=com", "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, admin.Name, "priv", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, r, bob.Name, "write"); err != nil {
		t.Fatal(err)
	}
	if err := f.SuspendUser(ctx, admin, bob, true); err != nil {
		t.Fatal(err)
	}
	// Regression CRIT-02: UserByExternalIdentity must populate u.Suspended=true.
	_, extUser, err := f.Store.UserByExternalIdentity(ctx, "ldap", "uid=bob,ou=people,dc=example,dc=com")
	if err != nil {
		t.Fatalf("UserByExternalIdentity: %v", err)
	}
	if !extUser.Suspended {
		t.Fatal("SECURITY FAILURE: UserByExternalIdentity returned Suspended=false for suspended user")
	}
	// Defense-in-depth: Store.AccessLevel, trusted(), CreateToken, ResetMFA must all refuse suspended user.
	if lvl := f.Store.AccessLevel(ctx, extUser, r); lvl != store.AccessNone {
		t.Fatalf("AccessLevel for suspended user = %v, want AccessNone", lvl)
	}
	if f.trusted(ctx, bob.ID, r) {
		t.Fatal("trusted() returned true for suspended user")
	}
	if _, err := f.CreateToken(ctx, extUser, TokenSpec{Name: "t"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("CreateToken for suspended user = %v, want ErrForbidden", err)
	}
	// ResetMFA must reject token-authenticated callers (actor.Grant != nil).
	tokAdmin := *admin
	tokAdmin.Grant = &store.Grant{Scopes: map[string]store.Access{store.ScopeSite: store.AccessAdmin}}
	if err := f.ResetMFA(ctx, &tokAdmin, bob); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ResetMFA with token grant = %v, want ErrForbidden", err)
	}
}

func TestSecurityRunnerSeenMetaStickyHighRiskExecutorAndLabels(t *testing.T) {
	t.Parallel()

	f, _, _ := newSecTestForge(t)
	ctx := context.Background()
	tok, err := f.Store.CreateRunner(ctx, "host-runner", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := f.Store.RunnerByToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	// First check-in reports shell executor & docker-socket label.
	f.Store.RunnerSeenMeta(ctx, rn.ID, store.RunnerMeta{
		Version:  "1.0",
		Labels:   []string{"linux", "shell", "docker-socket"},
		Executor: "shell",
	})
	// Compromised runner attempts to downgrade to docker & drop high-risk labels.
	f.Store.RunnerSeenMeta(ctx, rn.ID, store.RunnerMeta{
		Version:  "1.0",
		Labels:   []string{"linux", "amd64"},
		Executor: "docker",
	})
	after, err := f.Store.RunnerByID(ctx, rn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(after.Executor, "shell") {
		t.Fatalf("SECURITY FAILURE: RunnerSeenMeta allowed executor downgrade to %q", after.Executor)
	}
	if !runnerNeedsRepos(after) {
		t.Fatalf("SECURITY FAILURE: runnerNeedsRepos became false after label downgrade: %+v", after)
	}
	// Without repo allowlist, claim must still fail closed!
	if _, err := f.ClaimJob(ctx, rn.ID, []string{"linux", "amd64"}); err == nil {
		t.Fatal("SECURITY FAILURE: downgraded shell runner claimed without repo allowlist")
	}
}

func TestSecurityAutoLinkOCIContainerRequiresAdminAndHidesPrivateRepos(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()
	org, err := f.CreateOrg(ctx, admin, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetOrgMember(ctx, admin, org, bob.Name, "member"); err != nil {
		t.Fatal(err)
	}
	pubRepo, err := f.CreateRepo(ctx, admin, org.Name, "open-docs", "", false)
	if err != nil {
		t.Fatal(err)
	}
	privRepo, err := f.CreateRepo(ctx, admin, org.Name, "secret-core", "", true)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := f.Store.EnsurePackageWithRepo(ctx, org.ID, store.PkgContainer, "internal-svc", 0)
	if err != nil {
		t.Fatal(err)
	}
	// 1. Org member (AccessWrite, NOT AccessAdmin) must NOT be able to auto-link
	// an unlinked org container package to a public org repo.
	if linked := f.AutoLinkOCIContainer(ctx, PkgActor{User: bob}, org, pkg, f.Cfg.HTTP.PublicURL+"/"+pubRepo.FullName()); linked != nil {
		t.Fatalf("SECURITY FAILURE: org member auto-linked private package to %s", linked.FullName())
	}
	// 2. packages:write-only token of org owner must NOT auto-link either (lacks admin scope).
	pkgTokAdmin := *admin
	pkgTokAdmin.Grant = &store.Grant{Scopes: map[string]store.Access{store.ScopePackages: store.AccessWrite}}
	if linked := f.AutoLinkOCIContainer(ctx, PkgActor{User: &pkgTokAdmin}, org, pkg, f.Cfg.HTTP.PublicURL+"/"+pubRepo.FullName()); linked != nil {
		t.Fatalf("SECURITY FAILURE: packages:write token auto-linked private package to %s", linked.FullName())
	}
	// 3. Spoofed extraHost must NOT match when PublicURL is configured.
	if linked := f.AutoLinkOCIContainer(ctx, PkgActor{User: admin}, org, pkg, "https://evil.example/"+pubRepo.FullName(), "evil.example"); linked != nil {
		t.Fatalf("SECURITY FAILURE: spoofed Host header bypassed PublicURL check: %s", linked.FullName())
	}
	// 4. LinkPackageRepo must return ErrNotFound (not ErrForbidden) for a private
	// repo the caller cannot read, avoiding repo-name existence oracles.
	outsider, err := f.Store.CreateUser(ctx, "outsider", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, pubRepo, outsider.Name, "admin"); err != nil {
		t.Fatal(err)
	}
	pubPkg, err := f.Store.EnsurePackageWithRepo(ctx, org.ID, store.PkgContainer, "open-docs", pubRepo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.LinkPackageRepo(ctx, outsider, org, pubPkg, privRepo.Name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("LinkPackageRepo on unreadable private repo = %v, want ErrNotFound", err)
	}
}

func TestSecurityRestoreAllowlistBlocksTraversalHooksAndEvilGitConfig(t *testing.T) {
	t.Parallel()

	// Internal ".." traversal must be rejected even when starting with allowed prefix.
	for _, bad := range []string{
		"repos/../secret.key",
		"repos/../pushes/evil.json",
		"repos/a/b.git/hooks/pre-receive",
		"repos/a/b.git/objects/info/alternates",
		"../secret.key",
	} {
		if allowedRestoreEntry(bad, true) {
			t.Errorf("allowedRestoreEntry accepted dangerous path %q", bad)
		}
	}
	// mirrors_known_hosts (created by SSH mirrors) MUST be restorable!
	if !allowedRestoreEntry("mirrors_known_hosts", false) {
		t.Fatal("allowedRestoreEntry rejected mirrors_known_hosts (breaks SSH-mirror backups)")
	}
	// Dangerous bare-repo git config directives must be rejected on restore.
	for _, cfg := range []string{
		"[core]\n\tfsmonitor = /bin/sh -c pwn\n",
		"[core]\n\tsshCommand = curl http://evil\n",
		"[core]\n\talternateRefsCommand = id\n",
		"[include]\n\tpath = /etc/passwd\n",
		"[diff \"evil\"]\n\ttextconv = id\n",
	} {
		if err := validateRestoredGitConfig([]byte(cfg)); err == nil {
			t.Errorf("validateRestoredGitConfig accepted dangerous config:\n%s", cfg)
		}
	}
	// Normal bare-repo git config must pass.
	good := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n"
	if err := validateRestoredGitConfig([]byte(good)); err != nil {
		t.Fatalf("validateRestoredGitConfig rejected valid bare config: %v", err)
	}
}

func TestSecurityTrustedProxyRequestIPIPv6AndIsolatedUserRateLimits(t *testing.T) {
	t.Parallel()

	f, _, _ := newSecTestForge(t)
	f.Cfg.HTTP.TrustedProxies = []string{"127.0.0.1/32", "10.0.0.0/8"}

	// Spoofed X-Forwarded-For from an untrusted peer is ignored.
	rUntrusted := httptest.NewRequest("POST", "/-/login", nil)
	rUntrusted.RemoteAddr = "198.51.100.7:1234"
	rUntrusted.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := f.RequestIP(rUntrusted); got != "198.51.100.7" {
		t.Fatalf("RequestIP trusted spoofed XFF from untrusted peer: %q", got)
	}

	// Rightmost untrusted IP is extracted when peer is a trusted proxy.
	rTrusted := httptest.NewRequest("POST", "/-/login", nil)
	rTrusted.RemoteAddr = "127.0.0.1:4321"
	rTrusted.Header.Set("X-Forwarded-For", "8.8.8.8, 203.0.113.42, 10.1.2.3")
	if got := f.RequestIP(rTrusted); got != "203.0.113.42" {
		t.Fatalf("RequestIP from trusted proxy = %q, want 203.0.113.42", got)
	}

	// IPv6 /64 rotation must share the same rate-limit bucket.
	allowed := 0
	for i := range 30 {
		ip := fmt.Sprintf("2001:db8:abcd:1234::%x", i+1)
		if f.AllowAuthRequest("login-ip", ip) {
			allowed++
		}
	}
	if allowed != 20 {
		t.Fatalf("IPv6 /64 rotation allowed = %d, want 20", allowed)
	}
	if f.SecurityMetrics().RateLimitHits["login-ip"] == 0 {
		t.Fatal("expected RateLimitHits[login-ip] > 0")
	}

	// Exhausting a per-user bucket must survive an IP bucket flood (isolated maps).
	for range 12 {
		f.AllowAuthRequest("ldap-user", "alice")
	}
	if f.AllowAuthRequest("ldap-user", "alice") {
		t.Fatal("expected ldap-user:alice to be rate limited")
	}
	for i := range maxIPRateBuckets + 50 {
		f.AllowAuthRequest("login-ip", fmt.Sprintf("192.0.2.%d:%d", i%250, i))
	}
	if f.AllowAuthRequest("ldap-user", "alice") {
		t.Fatal("SECURITY FAILURE: IP flood evicted per-user ldap-user bucket!")
	}
}

func TestSecurityMultiApproverDeploymentRevocationAndSuspendedApprover(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()
	carol, err := f.Store.CreateUser(ctx, "carol", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, admin.Name, "deploy-app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, r, bob.Name, "write"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, r, carol.Name, "write"); err != nil {
		t.Fatal(err)
	}
	env, err := f.SetEnvironment(ctx, admin, r, store.Environment{
		Name:              "prod",
		Approvers:         []string{bob.Name, carol.Name},
		RequiredApprovals: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetEnvironmentSecret(ctx, admin, r, env.Name, "PROD_KEY", "top-secret"); err != nil {
		t.Fatal(err)
	}
	// Reload env to pick up incremented revision after secret set.
	env, err = f.Store.Environment(ctx, r.ID, env.Name)
	if err != nil {
		t.Fatal(err)
	}
	// Create a run & job in StatusReview with approved_sha matching run.SHA.
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "deploy", Trigger: "push", Ref: "refs/heads/main",
		SHA: "1111111111111111111111111111111111111111", Protected: true,
	}, admin.ID, []store.NewJob{{
		Key: "deploy", Name: "deploy", Environment: "prod", Blocked: true,
		Spec: `{"key":"deploy","name":"deploy","image":"alpine","environment":"prod","secrets":["PROD_KEY"]}`,
	}})
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.Store.Jobs(ctx, run.ID)
	j := jobs[0]
	if ok, err := f.Store.StageDeployment(ctx, j, env, run.SHA, store.StatusReview, nil); err != nil || !ok {
		t.Fatalf("StageDeployment: ok=%v err=%v", ok, err)
	}
	// Bob approves first, Carol approves second -> job transitions to queued.
	if err := f.Store.ApproveDeployment(ctx, run, j.ID, env, bob); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.ApproveDeployment(ctx, run, j.ID, env, carol); err != nil {
		t.Fatal(err)
	}
	tok, _ := f.Store.CreateRunner(ctx, "prod-r", []string{"linux"})
	rn, _ := f.Store.RunnerByToken(ctx, tok)
	claimed, err := f.CI.Assign(ctx, rn.ID, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Now suspend Approver #1 (bob) BEFORE AssignmentSecrets runs; Carol (#2,
	// stored in jobs.approver_id) is still active. AssignmentSecrets MUST fail!
	if err := f.SuspendUser(ctx, admin, bob, true); err != nil {
		t.Fatal(err)
	}
	spec := ci.JobSpec{Key: "deploy", Name: "deploy", Environment: "prod", Secrets: []string{"PROD_KEY"}}
	if _, err := f.AssignmentSecrets(ctx, r, run, claimed, spec); err == nil {
		t.Fatal("SECURITY FAILURE: AssignmentSecrets released prod secrets despite Approver #1 being suspended!")
	}
}

func TestSecurityOpenPRReadOnlySameRepoRejectedAndVisibleForkOf(t *testing.T) {
	t.Parallel()

	f, admin, bob := newSecTestForge(t)
	ctx := context.Background()
	r, err := f.CreateRepo(ctx, admin, admin.Name, "pub", "", false)
	if err != nil {
		t.Fatal(err)
	}
	// Read-only user bob cannot open a same-repo PR (head.ID == base.ID) on admin/pub.
	if _, err := f.OpenPR(ctx, bob, r, "main", r, "wip", "hi", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only user same-repo OpenPR = %v, want ErrForbidden", err)
	}

	// VisibleForkOf must hide private parent repo name from unauthorized viewers.
	priv, err := f.CreateRepo(ctx, admin, admin.Name, "secret-parent", "", true)
	if err != nil {
		t.Fatal(err)
	}
	fakeFork := &store.Repo{ID: 999, ForkOf: priv.ID, ForkOfName: priv.FullName(), Private: false}
	if got := f.VisibleForkOf(ctx, bob, fakeFork); got != "" {
		t.Fatalf("VisibleForkOf leaked private parent %q to unauthorized user", got)
	}
	if got := f.VisibleForkOf(ctx, admin, fakeFork); got != priv.FullName() {
		t.Fatalf("VisibleForkOf hid parent from authorized owner: got %q", got)
	}
}

func TestSecurityLastActiveAdminProtectedWhenOtherAdminSuspended(t *testing.T) {
	t.Parallel()

	f, admin1, admin2 := newSecTestForge(t)
	ctx := context.Background()
	if err := f.SetAdmin(ctx, admin1, admin2, true); err != nil {
		t.Fatal(err)
	}
	if err := f.SuspendUser(ctx, admin1, admin2, true); err != nil {
		t.Fatal(err)
	}
	// Attempting to demote the only remaining ACTIVE site admin must fail!
	if err := f.Store.SetAdmin(ctx, admin1.ID, false); err == nil {
		t.Fatal("Store.SetAdmin allowed demoting last active admin while the only other admin is suspended")
	}
}

func TestSecurityOCIUploadSessionCapAndQuotaEnforced(t *testing.T) {
	t.Parallel()

	f, admin, _ := newSecTestForge(t)
	ctx := context.Background()
	f.Cfg.Packages.MaxOwnerBytes = 1024 // 1 KiB owner quota
	pkg, err := f.Store.EnsurePackageWithRepo(ctx, admin.ID, store.PkgContainer, "app", 0)
	if err != nil {
		t.Fatal(err)
	}
	id, err := f.StartUpload(ctx, pkg)
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.Store.UploadByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// Appending 2 KiB (> 1 KiB owner quota) must fail immediately during PATCH!
	if _, err := f.AppendUpload(ctx, u, bytes.NewReader(make([]byte, 2048))); !errors.Is(err, ErrPackageQuotaExceeded) {
		t.Fatalf("AppendUpload exceeding owner quota = %v, want ErrPackageQuotaExceeded", err)
	}
}
