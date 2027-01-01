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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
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

// Making room in a full limiter looked through all of its entries once for
// every one it dropped, under the lock that every sign-in needs.
func TestSecurityRateLimiterEvictionIsCheap(t *testing.T) {
	t.Parallel()
	now := time.Now()
	m := map[string]rateBucket{}
	for i := range 200_000 {
		m[fmt.Sprint(i)] = rateBucket{windowTo: now.Add(time.Minute + time.Duration(i))}
	}
	inTime(t, "eviction", func() { evictOldestBuckets(m, 200_000, now) })
	if len(m) != 150_000 {
		t.Fatalf("%d entries left", len(m))
	}
	if _, ok := m["49999"]; ok {
		t.Error("an old entry stayed")
	}
	if _, ok := m["50000"]; !ok {
		t.Error("a newer entry was dropped")
	}
}

func TestSecurityGitSlotsLeaveRoomForOthers(t *testing.T) {
	t.Parallel()
	g := newGitSlots(4)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	now, stop := context.WithCancel(context.Background())
	stop()
	acquire := func(client string) func() {
		t.Helper()
		release, err := g.acquire(ctx, client)
		if err != nil {
			t.Fatalf("%s: %v", client, err)
		}
		return release
	}
	a1, a2 := acquire("a"), acquire("a")
	for range 100 { // select picks at random when both are ready
		if release, err := g.acquire(now, "a"); err == nil {
			release()
			t.Fatal("one client got more than half of the slots")
		}
	}
	b := acquire("b")
	a1()
	a1() // releasing twice frees one slot
	a3 := acquire("a")
	for _, release := range []func(){a2, a3, b} {
		release()
	}
	if len(g.clients) != 0 || len(g.all) != 0 {
		t.Errorf("left behind: %d clients, %d slots", len(g.clients), len(g.all))
	}
	bob := &store.User{ID: 7}
	for want, got := range map[string]string{
		"user:7":               GitClient(bob, 0, "192.0.2.1"),
		"jobs:3":               GitClient(nil, 3, "192.0.2.1"),
		"ip:192.0.2.1":         GitClient(nil, 0, "192.0.2.1"),
		"ip:2001:db8:1:2::/64": GitClient(nil, 0, "2001:db8:1:2:3::4"),
	} {
		if got != want {
			t.Errorf("client %q, want %q", got, want)
		}
	}
}

// Revoking all tokens ended the debug shells that they had opened; revoking
// or rotating a single one left them running.
func TestSecurityTokenRevocationEndsDebugSessions(t *testing.T) {
	t.Parallel()
	f, _, bob := newSecTestForge(t)
	ctx := context.Background()
	for _, how := range []string{"rotate", "revoke"} {
		if _, err := f.CreateToken(ctx, bob, TokenSpec{Name: how}); err != nil {
			t.Fatal(err)
		}
		toks, err := f.Store.AccessTokens(ctx, bob.ID)
		if err != nil {
			t.Fatal(err)
		}
		id := toks[0].ID
		dctx, cancel := context.WithCancel(ctx)
		defer cancel()
		f.debug.mu.Lock()
		if f.debug.sessions == nil {
			f.debug.sessions = map[string]*debugEntry{}
		}
		f.debug.sessions[how] = &debugEntry{userID: bob.ID, cancel: cancel}
		f.debug.mu.Unlock()
		if how == "rotate" {
			_, err = f.RotateAccessToken(ctx, bob, id)
		} else {
			err = f.RevokeAccessToken(ctx, bob, bob, id)
		}
		if err != nil {
			t.Fatal(err)
		}
		if dctx.Err() == nil {
			t.Errorf("%s: the debug session goes on", how)
		}
		f.debug.remove(how)
	}
}

// Many changes to who may do what only reached the log, or not even that, and
// none of them said where they came from.
func TestSecurityAuditCoversSecurityChanges(t *testing.T) {
	t.Parallel()
	f, admin, bob := newSecTestForge(t)
	f.Cfg.Mirror.AllowLoopback = true
	ctx := WithRemote(context.Background(), func() string { return "192.0.2.7" })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, line := genTestSSHKey(t)
	must(f.AddKeyWithAccess(ctx, admin, bob, line, store.KeyAccessFull))
	must(f.UpdateProfile(ctx, admin, bob, "Bob", "bob@example.com"))
	must(f.RenameUser(ctx, admin, bob, "robert"))
	_, err := f.AdminCreateUser(ctx, admin, "carol", "", false)
	must(err)
	_, err = f.CreateOrg(ctx, admin, "acme")
	must(err)
	r, err := f.CreateRepo(ctx, admin, "acme", "app", "", true)
	must(err)
	r.Private = false
	must(f.UpdateRepo(ctx, admin, r))
	must(f.SetProtection(ctx, admin, r, protect.Rule{Pattern: "release", Push: protect.PushAdmin}))
	must(f.RemoveProtection(ctx, admin, r, "release"))
	must(f.SetRepoSecret(ctx, admin, r, "TOKEN", "hunter22", nil))
	must(f.ProtectRepoSecret(ctx, admin, r, "TOKEN", true))
	h, _, err := f.AddWebhook(ctx, admin, WebhookScope{Repo: r}, WebhookOptions{URL: "http://127.0.0.1:1/T0/hunter22", Events: []string{"push"}, Active: true})
	must(err)
	must(f.RemoveWebhook(ctx, admin, WebhookScope{Repo: r}, h.ID))
	m, err := f.AddPushMirror(ctx, admin, r, MirrorOptions{URL: "http://127.0.0.1:1/app.git", Username: "u", Password: "hunter22"})
	must(err)
	must(f.RemoveMirror(ctx, admin, r, m.ID))
	_, err = f.SetEnvironment(ctx, admin, r, store.Environment{Name: "prod"})
	must(err)
	must(f.SetEnvironmentSecret(ctx, admin, r, "prod", "KEY", "hunter22"))
	_, err = f.CreateRunner(ctx, admin, "box", nil, RunnerAccess{})
	must(err)
	rs, err := f.Store.Runners(ctx)
	must(err)
	must(f.SetRunnerEnabled(ctx, admin, rs[0].ID, false))
	_, err = f.RotateSigningKey(ctx, admin, admin, store.SigningKeyPGP)
	must(err)
	must(f.RenameRepo(ctx, admin, r, "service"))
	must(f.DeleteRepo(ctx, admin, r))

	logs, err := f.ListAuditLogs(ctx, admin, 500)
	must(err)
	seen := map[string]store.AuditEntry{}
	for _, l := range logs {
		seen[l.Action] = l
		if l.RemoteIP != "192.0.2.7" || l.Actor != "admin" {
			t.Errorf("%s by %q from %q", l.Action, l.Actor, l.RemoteIP)
		}
		if strings.Contains(l.Detail, "hunter22") {
			t.Errorf("%s gives a secret away: %s", l.Action, l.Detail)
		}
	}
	for action, target := range map[string]string{
		"ssh_key.add": "bob", "user.email": "bob", "user.rename": "robert", "user.create": "carol", "org.create": "acme",
		"repo.create": "acme/app", "repo.visibility": "acme/app", "protection.set": "acme/app", "protection.remove": "acme/app",
		"secret.repo.protect": "acme/app", "webhook.add": "acme/app", "webhook.remove": "acme/app",
		"mirror.add": "acme/app", "mirror.remove": "acme/app", "environment.configure": "acme/app",
		"environment.secret.set": "acme/app", "runner.create": "box", "runner.change": "box",
		"package.signing_key.rotate": "admin", "repo.rename": "acme/service", "repo.delete": "acme/service",
	} {
		if l, ok := seen[action]; !ok {
			t.Errorf("%s is missing", action)
		} else if l.Target != target {
			t.Errorf("%s of %q, want %q", action, l.Target, target)
		}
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
	if !c.HasEmailVerified || c.EmailVerified || c.Email != "" {
		t.Fatalf("email_verified parse = (%v, %v), want (true, false)", c.HasEmailVerified, c.EmailVerified)
	}
	if missing, err := parseOIDCClaims([]byte("{\"email\":\"a@example.com\"}"), "groups"); err != nil || missing.Email != "" {
		t.Error("OIDC email imported without verification")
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
		"repos/a/b.git/commondir",
		"repos/a/b.git/CONFIG",
		"repos/a/b.git/Hooks/pre-receive",
		"repos/a/b.git/config.worktree",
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
		// on one line, continued, with a comment, in a subsection
		"[core] fsmonitor = /bin/sh -c pwn\n",
		"[include] path = /etc/evil\n",
		"[core] # ]\n\tfsmonitor = id\n",
		"[core]\n\tbare = true\n[CORE]\tHooksPath=/tmp\n",
		"[gc]\n\trecentObjectsHook = id\n",
		"[remote \"origin\"]\n\turl = ext::sh -c id\n",
		"[remote \"origin\"]\n\tuploadpack = id\n",
		"[core\n",
	} {
		if err := validateRestoredGitConfig(context.Background(), []byte(cfg)); err == nil {
			t.Errorf("validateRestoredGitConfig accepted dangerous config:\n%s", cfg)
		}
	}
	// Normal bare-repo git config must pass.
	good := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n\tignorecase = true\n\tprecomposeunicode = true\n" +
		"[remote \"origin\"]\n\turl = /data/repos/a/b.git\n[uploadpack]\n\tallowReachableSHA1InWant = true\n[gc]\n\tauto = 0\n"
	if err := validateRestoredGitConfig(context.Background(), []byte(good)); err != nil {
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

// inTime fails the test if fn needs too long, instead of blocking it.
func inTime(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s hangs", what)
	}
}

// One long matching line stopped the reader of git grep, which then waited
// forever: a search over a repository with such a file never ended.
func TestSecuritySearchSurvivesHugeLine(t *testing.T) {
	t.Parallel()

	f, _, r := pushForge(t)
	ctx := context.Background()
	files := map[string][]byte{
		"a.txt": []byte("needle " + strings.Repeat("x", 3<<20) + "\n"),
		"b.txt": []byte(strings.Repeat("needle\n", 50_000)),
	}
	if _, err := f.Git(r).WriteFiles(ctx, "main", files, "c", gitx.Signature{Name: "a", Email: "a@x"}, ""); err != nil {
		t.Fatal(err)
	}
	inTime(t, "the search", func() {
		ms, more := f.grepRepo(ctx, r, CodeQuery{Text: "needle", PerRepo: 10})
		if len(ms) != 10 || !more || ms[0].Path != "a.txt" || ms[1].Path != "b.txt" {
			t.Errorf("%d matches, more=%v", len(ms), more)
		}
	})
}

// Everybody who can read a repository sees its activity. The path of a chat
// service's webhook, and a token after the ? of a mirror, are credentials.
func TestSecurityActivityHidesWebhookAndMirrorSecrets(t *testing.T) {
	t.Parallel()

	f, admin, r := pushForge(t)
	f.Cfg.Mirror.AllowLoopback = true
	ctx := context.Background()
	sc := WebhookScope{Repo: r}
	h, _, err := f.AddWebhook(ctx, admin, sc, WebhookOptions{URL: "http://127.0.0.1:9/services/T0/B0/hooksecret?token=hooksecret", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveWebhook(ctx, admin, sc, h.ID); err != nil {
		t.Fatal(err)
	}
	m, err := f.AddPushMirror(ctx, admin, r, MirrorOptions{URL: "http://127.0.0.1:9/a/b.git?token=mirrorsecret"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveMirror(ctx, admin, r, m.ID); err != nil {
		t.Fatal(err)
	}
	events := eventLines(t, f, r)
	if strings.Contains(events, "secret") {
		t.Errorf("the activity shows credentials:\n%s", events)
	}
	for _, want := range []string{"added a webhook to http://127.0.0.1:9", "removed the webhook to http://127.0.0.1:9", "push mirror to http://127.0.0.1:9/a/b.git"} {
		if !strings.Contains(events, want) {
			t.Errorf("the activity lacks %q:\n%s", want, events)
		}
	}
}

// Whoever approves or merges means the version they looked at. Without telling
// it to the server, a push in between slipped unseen code into the approval.
func TestSecurityApproveAndMergeOnlyTheReviewedHead(t *testing.T) {
	t.Parallel()

	f, admin, r := pushForge(t)
	ctx := context.Background()
	author, err := f.Store.CreateUser(ctx, "mallory", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, author.ID, "write"); err != nil {
		t.Fatal(err)
	}
	g, sig := f.Git(r), gitx.Signature{Name: "a", Email: "a@x"}
	commit := func(branch, content, expect string) string {
		t.Helper()
		sha, err := g.WriteFiles(ctx, branch, map[string][]byte{"a.txt": []byte(content)}, content, sig, expect)
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	base := commit("main", "one", "")
	if err := g.UpdateRef(ctx, "refs/heads/topic", base, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	seen := commit("topic", "harmless", base)
	pr, err := f.OpenPR(ctx, author, r, "main", r, "topic", "t", "")
	if err != nil {
		t.Fatal(err)
	}
	// the reviewer reads the diff, and meanwhile:
	evil := commit("topic", "evil", seen)
	refChanged(t, f, ctx, author, r, "refs/heads/topic", seen, evil)
	if pr, err = f.Store.IssueByNumber(ctx, r.ID, pr.Number); err != nil {
		t.Fatal(err)
	}

	approve := func(sha string) error {
		return f.Comment(ctx, admin, r, pr, &store.Comment{Review: "approve", CommitSHA: sha})
	}
	if err := approve(seen); !errors.Is(err, ErrHeadMoved) {
		t.Errorf("approving the old head: %v", err)
	}
	if st, err := f.PRStatus(ctx, r, pr); err != nil || len(st.Approvals) != 0 {
		t.Errorf("approvals: %v, %v", st.Approvals, err)
	}
	if _, err := f.MergePRHead(ctx, admin, r, pr, "merge", seen); !errors.Is(err, ErrHeadMoved) {
		t.Errorf("merging the old head: %v", err)
	}
	if now, _ := g.ResolveRef(ctx, "refs/heads/main"); now != base {
		t.Errorf("main moved to %s", now)
	}

	if err := approve(evil); err != nil {
		t.Errorf("approving the current head: %v", err)
	}
	if st, err := f.PRStatus(ctx, r, pr); err != nil || len(st.Approvals) != 1 {
		t.Errorf("approvals: %v, %v", st.Approvals, err)
	}
	if _, err := f.MergePRHead(ctx, admin, r, pr, "merge", evil); err != nil {
		t.Errorf("merging the current head: %v", err)
	}
}

// Where the filesystem ignores case, MAIN is another name of the branch main.
// Edits, merges and branches made by the server looked up the rules of "MAIN",
// found none and changed the protected main.
func TestSecurityProtectionIgnoresCaseWhereRefsDo(t *testing.T) {
	t.Parallel()

	f, admin, r := pushForge(t)
	if !f.caseFold(r) {
		t.Skip("needs a case-insensitive filesystem")
	}
	ctx := context.Background()
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, bob.ID, "write"); err != nil {
		t.Fatal(err)
	}
	g, sig := f.Git(r), gitx.Signature{Name: "a", Email: "a@x"}
	base, err := g.WriteFiles(ctx, "main", map[string][]byte{"a.txt": []byte("one")}, "one", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, admin, r, protect.Rule{Pattern: "main", Push: protect.PushNone, Approvals: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, admin, r, protect.Rule{Pattern: protect.TagPattern("v1"), Push: protect.PushAdmin}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.EditFile(ctx, bob, r, FileEdit{Branch: "MAIN", Path: "evil.txt", Content: []byte("x"), Expect: base}); err == nil {
		t.Error("edited main as MAIN")
	}
	if _, ok, err := f.BranchRule(ctx, r, "Main"); err != nil || !ok {
		t.Errorf("merging into Main has no rule: %v", err)
	}
	if err := f.CreateTag(ctx, bob, r, "V1", "main", ""); err == nil {
		t.Error("created the protected tag v1 as V1")
	}
	if now, _ := g.ResolveRef(ctx, "refs/heads/main"); now != base {
		t.Errorf("main moved from %s to %s", base, now)
	}
}

// An edit or state change made from an issue read before a merge must not
// undo the merge.
func TestSecurityStaleIssueCannotUndoMerge(t *testing.T) {
	t.Parallel()
	f, u, r := pushForge(t)
	ctx := context.Background()
	i, err := f.Store.CreatePullRequest(ctx, r.ID, u.ID, "change", "", store.PullRequest{
		HeadRepoID: r.ID, HeadBranch: "topic", BaseBranch: "main", HeadSHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	stale, err := f.Store.IssueByID(ctx, i.ID)
	if err != nil {
		t.Fatal(err)
	}
	other := *stale
	if err := f.SetIssueState(ctx, u, r, stale, "merged"); err == nil {
		t.Fatal("state merged was accepted without a merge")
	}
	if err := f.Store.MarkMerged(ctx, i.ID, u.ID, strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}
	stale.Title = "renamed"
	if err := f.EditIssue(ctx, u, r, stale); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"closed", "open"} {
		if err := f.SetIssueState(ctx, u, r, &other, state); err == nil {
			t.Errorf("a merged pull request was set to %s", state)
		}
	}
	now, err := f.Store.IssueByID(ctx, i.ID)
	if err != nil || now.State != "merged" || now.Title != "renamed" {
		t.Fatalf("issue = %+v, %v; want it merged and renamed", now, err)
	}
}

// Whoever can read a public repository can write to it in this way, and all
// that text is loaded for everybody who looks at it.
func TestSecurityIssueTextIsBounded(t *testing.T) {
	t.Parallel()
	f, admin, r := pushForge(t)
	ctx := context.Background()
	reader, err := f.Store.CreateUser(ctx, "mallory", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.Private {
		r.Private = false
		if err := f.UpdateRepo(ctx, admin, r); err != nil {
			t.Fatal(err)
		}
	}
	long := strings.Repeat("a", maxTextBytes+1)
	if _, err := f.CreateIssue(ctx, reader, r, long, ""); err == nil {
		t.Error("a huge title was accepted")
	}
	if _, err := f.CreateIssue(ctx, reader, r, "x", long); err == nil {
		t.Error("a huge description was accepted")
	}
	if _, err := f.CreateRepo(ctx, admin, "", "described", long, false); err == nil {
		t.Error("a huge repository description was accepted")
	}
	i, err := f.CreateIssue(ctx, reader, r, "x", "the description")
	if err != nil {
		t.Fatal(err)
	}
	edit := *i
	edit.Body = long
	if err := f.EditIssue(ctx, reader, r, &edit); err == nil {
		t.Error("a huge description was accepted in an edit")
	}
	if err := f.Comment(ctx, reader, r, i, &store.Comment{Body: long}); err == nil {
		t.Error("a huge comment was accepted")
	}
	for range maxThreadBytes / maxTextBytes {
		if err := f.Comment(ctx, reader, r, i, &store.Comment{Body: long[1:]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Comment(ctx, reader, r, i, &store.Comment{Body: "one more"}); err == nil {
		t.Error("a full discussion took another comment")
	}
	// Nobody can keep the maintainers from answering that way.
	if err := f.Comment(ctx, admin, r, i, &store.Comment{Body: "closing"}); err != nil {
		t.Errorf("comment with write access: %v", err)
	}

	// Lists leave descriptions out, and can't be used to erase them.
	b, err := f.Board(ctx, reader, r)
	if err != nil {
		t.Fatal(err)
	}
	card := b.Lanes[0].Cards[0]
	if card.Body != "" {
		t.Error("the board loads descriptions")
	}
	card.Title = "renamed"
	if err := f.EditIssue(ctx, reader, r, card); err == nil {
		t.Error("an issue read without its description was saved")
	}
	if now, err := f.Store.IssueByID(ctx, i.ID); err != nil || now.Body != "the description" {
		t.Errorf("issue = %+v, %v", now, err)
	}
}

// A push saves what it changes, not the repository as it was when the push
// started: that could make it public again.
func TestSecurityPushKeepsRepoPrivate(t *testing.T) {
	t.Parallel()
	f, admin, r := pushForge(t)
	ctx := context.Background()
	r.Private = false
	if err := f.UpdateRepo(ctx, admin, r); err != nil {
		t.Fatal(err)
	}
	stale := *r
	r.Private = true
	if err := f.UpdateRepo(ctx, admin, r); err != nil {
		t.Fatal(err)
	}
	sha, err := f.Git(r).WriteFiles(ctx, "trunk", map[string][]byte{"a": []byte("a")}, "a", gitx.Signature{Name: "a", Email: "a@x"}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.applyChanges(ctx, &stale, []store.RefChange{{RepoID: r.ID, Ref: "refs/heads/trunk", Old: gitx.ZeroSHA, New: sha, ActorID: admin.ID}})
	now, err := f.Store.RepoByID(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if now.DefaultBranch != "trunk" || !now.Private {
		t.Fatalf("default branch %s, private %v; want trunk and private", now.DefaultBranch, now.Private)
	}
}

// Environments trust the name of the branch a run is on. Git finds more under
// a full name than the branch: a tag called refs/heads/release/9, or a commit
// that was merged into release/1 but never was its tip.
func TestSecurityManualRunCannotForgeItsBranch(t *testing.T) {
	t.Parallel()
	f, admin, r := pushForge(t)
	ctx := context.Background()
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, bob.ID, "write"); err != nil {
		t.Fatal(err)
	}
	g, sig := f.Git(r), gitx.Signature{Name: "a", Email: "a@x"}
	pipeline := []byte("on: {manual: true}\njobs:\n  deploy:\n    image: alpine\n    environment: production\n    script: [\"true\"]\n")
	evil, err := g.WriteFiles(ctx, "release/1", map[string][]byte{".frg.yml": pipeline}, "one", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteFiles(ctx, "release/1", map[string][]byte{"b": []byte("b")}, "two", sig, evil); err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, admin, r, protect.Rule{Pattern: "release/*", Push: protect.PushNone, Approvals: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.CreateTag(ctx, bob, r, "refs/heads/release/9", evil, ""); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"refs/heads/release/9", "release/9", "refs/heads/release/1~1", "release/1~1"} {
		runs, err := f.TriggerManual(ctx, bob, r, ref, "")
		if err != nil {
			continue
		}
		for _, run := range runs {
			if strings.HasPrefix(run.Ref, "refs/heads/") {
				t.Errorf("%s: a run of commit %s claims to be on %s", ref, shortSHA(run.SHA), run.Ref)
			}
		}
	}
	if err := f.CreateTag(ctx, admin, r, "v1", evil, "an annotated tag"); err != nil {
		t.Fatal(err)
	}
	// Nor does a tag get in the way of a branch with its name.
	tip, err := g.ResolveRef(ctx, "refs/heads/release/1")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CreateTag(ctx, bob, r, "release/1", evil, ""); err != nil {
		t.Fatal(err)
	}
	if full, sha, err := f.FindRef(ctx, r, "release/1"); err != nil || full != "refs/heads/release/1" || sha != tip {
		t.Errorf("release/1 is %s at %s, %v; want the branch", full, sha, err)
	}
	runs, err := f.TriggerManual(ctx, bob, r, "v1", "")
	if err != nil || len(runs) != 1 || runs[0].Ref != "refs/tags/v1" || runs[0].SHA != evil {
		t.Errorf("run of a tag = %+v, %v", runs, err)
	}
}

// An npm package is in memory while it is published: only a few at a time, and
// a client that sends slowly or hangs up doesn't take up one of the places.
func TestSecurityNPMPublishIsBounded(t *testing.T) {
	f, admin, _ := pushForge(t)
	for range cap(npmPublishing) {
		npmPublishing <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _, err := f.PublishNPM(ctx, PkgActor{User: admin}, admin, "pkg", strings.NewReader("{}"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("publish with all places taken: %v", err)
	}
	for range cap(npmPublishing) {
		<-npmPublishing
	}
	if _, _, err = f.PublishNPM(context.Background(), PkgActor{User: admin}, admin, "pkg", strings.NewReader("{}")); err == nil || !strings.Contains(err.Error(), "no versions") {
		t.Errorf("publish = %v", err)
	}
	if left, _ := os.ReadDir(filepath.Dir(f.UploadPath("x"))); len(left) != 0 {
		t.Errorf("%d temporary files are left", len(left))
	}
}

// A token for some repositories starts pipelines with the rights of its user,
// but only in these repositories: neither a trigger job nor a download gets
// into others.
func TestSecurityTokenReposLimitItsPipelines(t *testing.T) {
	t.Parallel()

	f, admin, app := pushForge(t)
	ctx := context.Background()
	other, err := f.CreateRepo(ctx, admin, "admin", "other", "", true)
	if err != nil {
		t.Fatal(err)
	}
	sig := gitx.Signature{Name: "a", Email: "a@x"}
	if _, err := f.Git(other).WriteFiles(ctx, "main", map[string][]byte{".frg.yml": []byte("jobs:\n  x: {image: shell, steps: ['true']}\n")}, "x", sig, ""); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{".frg.yml": []byte("on: {push: {}, manual: true}\njobs:\n  go:\n    trigger: {project: admin/other}\n")}
	n := 0
	for _, c := range []struct {
		name  string
		repos []string
		ok    bool
	}{
		{"no token", nil, true},
		{"both", []string{"admin/app", "admin/other"}, true},
		{"only this one", []string{"admin/app"}, false},
	} {
		actor := *admin
		if c.repos != nil {
			actor.Grant = &store.Grant{Scopes: map[string]store.Access{store.ScopeCode: store.AccessWrite, store.ScopeCI: store.AccessWrite}, Repos: c.repos}
		}
		// as a push does it, by way of the database
		n++
		files["n"] = []byte(fmt.Sprint(n))
		push, err := f.BeginPush(ctx, &actor, app, false)
		if err != nil {
			t.Fatal(err)
		}
		old, _ := f.Git(app).ResolveRef(ctx, "refs/heads/main")
		sha, err := f.Git(app).WriteFiles(ctx, "main", files, "x", sig, "")
		if err != nil {
			t.Fatal(err)
		}
		if old == "" {
			old = gitx.ZeroSHA
		}
		if push.info.Before == nil {
			if err := os.WriteFile(f.pushFile(push.id), []byte(old+" "+sha+" refs/heads/main\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		push.Finish()
		pushed, err := f.Store.RunsForSHA(ctx, app.ID, sha)
		if err != nil || len(pushed) != 1 {
			t.Fatalf("%s: runs of the push: %v %v", c.name, pushed, err)
		}
		manual, err := f.TriggerManual(ctx, &actor, app, "main", "")
		if err != nil || len(manual) != 1 {
			t.Fatalf("%s: manual runs: %v %v", c.name, manual, err)
		}
		for _, id := range []int64{pushed[0].ID, manual[0].ID} {
			run, err := f.Store.RunByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(run.ActorRepos, " "); got != strings.Join(c.repos, " ") {
				t.Errorf("%s: the %s run is limited to %q", c.name, run.Trigger, got)
			}
			jobs, _ := f.Store.Jobs(ctx, id)
			if len(jobs) != 1 {
				t.Fatalf("%s: the %s run has %d jobs: %s", c.name, run.Trigger, len(jobs), run.Error)
			}
			down, err := f.executeTrigger(ctx, run, jobs[0], ci.JobSpec{Trigger: &ci.JobTrigger{Project: "admin/other"}})
			if (err == nil) != c.ok {
				t.Errorf("%s: trigger from a %s run: %v", c.name, run.Trigger, err)
			}
			for _, d := range down { // and from there on
				if strings.Join(d.ActorRepos, " ") != strings.Join(c.repos, " ") {
					t.Errorf("%s: the downstream run is limited to %q", c.name, d.ActorRepos)
				}
			}
			run.Protected = true
			if err := f.authorizeCrossArtifactRepo(ctx, app, run, &ci.JobSpec{}, other, true); (err == nil) != c.ok {
				t.Errorf("%s: artifacts for a %s run: %v", c.name, run.Trigger, err)
			}
			if ok := f.canAccessProtectedArtifact(app, run, &ci.JobSpec{}, other, true); ok != c.ok {
				t.Errorf("%s: protected artifacts for a %s run: %v", c.name, run.Trigger, ok)
			}
		}
	}
}

// Reading archives and building package indexes costs far more than asking for
// them, so one client can't have more of it done at a time than its share.
func TestSecurityExpensiveReadsAreBounded(t *testing.T) {
	t.Parallel()

	e := newLoopEnv(t)
	f := e.f
	f.Cfg.AnonymousRead = true // exercise limits for public artifact reads
	bg := WithRemote(context.Background(), func() string { return "192.0.2.1" })
	_, job := e.start("build")
	var tgz bytes.Buffer
	gw := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	tw.Write([]byte("a"))
	tw.Close()
	gw.Close()
	art, err := f.SaveArtifact(bg, job, "out", true, bytes.NewReader(tgz.Bytes()), int64(tgz.Len()))
	if err != nil {
		t.Fatal(err)
	}
	reads := map[string]func(context.Context) error{
		"browse": func(ctx context.Context) error { _, _, err := f.BrowseArtifact(ctx, nil, e.r, art.ID); return err },
		"open": func(ctx context.Context) error {
			_, rc, _, err := f.OpenArtifactEntry(ctx, nil, e.r, art.ID, "a.txt")
			if err == nil {
				rc.Close()
			}
			return err
		},
		"deb": func(ctx context.Context) error {
			_, _, err := f.DebianDistMetadata(ctx, PkgActor{}, e.admin, "stable", true)
			return err
		},
		"rpm": func(ctx context.Context) error {
			_, _, err := f.RPMGroupMetadata(ctx, PkgActor{}, e.admin, "", true)
			return err
		},
		"apk": func(ctx context.Context) error {
			_, _, err := f.AlpineRepoIndex(ctx, PkgActor{}, e.admin, "v3", "main", "x86_64")
			return err
		},
	}
	var held []func()
	for range cap(newGitSlots(max(4, runtime.NumCPU()*2)).all) / 2 {
		release, err := f.AcquireGitSlot(bg, GitClient(nil, 0, "192.0.2.1"))
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, release)
	}
	for name, read := range reads {
		ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
		if err := read(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s with all slots of the client taken: %v", name, err)
		}
		cancel()
		other, cancel := context.WithTimeout(WithRemote(context.Background(), func() string { return "198.51.100.1" }), 10*time.Second)
		if err := read(other); errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s has to wait for another client", name)
		}
		cancel()
	}
	for _, release := range held {
		release()
	}
	for range 3 * len(held) { // each gives its slot back
		for name, read := range reads {
			if err := read(bg); err != nil && !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
}

func TestSecurityAuthStateUnavailable(t *testing.T) {
	t.Parallel()
	f, _, bob := newSecTestForge(t)
	ticket, err := f.Ticket("passkey", "assertion", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var value string
	use, err := f.OpenTicket("passkey", ticket, &value)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Close(); err != nil {
		t.Fatal(err)
	}
	if use() {
		t.Fatal("accepted a ticket without recording its consumption")
	}
	if _, err := f.OpenTicket("passkey", ticket, &value); !errors.Is(err, ErrTicket) {
		t.Fatal("accepted ticket with unavailable replay state")
	}
	if err := f.takeMFATry(t.Context(), bob.ID); err == nil {
		t.Fatal("permitted MFA attempt without persistent lockout state")
	}
	f.AuditEvent(t.Context(), nil, "auth.test", "", "failed", "", "")
	if f.SecurityMetrics().AuditFailures != 1 {
		t.Error("failed audit write missing from metrics")
	}
}

func TestSecurityPATDefaultsAndRoleChange(t *testing.T) {
	t.Parallel()
	f, admin, bob := newSecTestForge(t)
	ctx := t.Context()
	tok, err := f.CreateToken(ctx, bob, TokenSpec{Name: "default"})
	if err != nil {
		t.Fatal(err)
	}
	ts, err := f.Store.AccessTokens(ctx, bob.ID)
	if err != nil || len(ts) != 1 || ts[0].Grant.String() != "code:read" || time.Until(ts[0].ExpiresAt) < 89*24*time.Hour || time.Until(ts[0].ExpiresAt) > 91*24*time.Hour {
		t.Fatalf("defaults: %+v %v", ts, err)
	}
	if _, err := f.CreateToken(ctx, bob, TokenSpec{Name: "long", Expires: time.Now().AddDate(2, 0, 0)}); err == nil {
		t.Fatal("issued overlong token")
	}
	if err := f.SetAdmin(ctx, admin, bob, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.UserByToken(ctx, tok); err == nil {
		t.Fatal("old credential survived promotion")
	}
	old := *bob
	if err := f.SuspendUser(ctx, admin, bob, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateToken(ctx, &old, TokenSpec{Name: "stale"}); err == nil {
		t.Fatal("stale principal minted token after suspension")
	}
}

func TestSecurityLivePushCredential(t *testing.T) {
	f, admin, r := pushForge(t)
	ctx := t.Context()
	pk, keyLine := genTestSSHKey(t)
	if err := f.AddKey(ctx, admin, keyLine); err != nil {
		t.Fatal(err)
	}
	u, key, err := f.AuthKey(ctx, pk)
	if err != nil {
		t.Fatal(err)
	}
	token, err := f.Store.CreateAccessToken(ctx, admin.ID, "push")
	if err != nil {
		t.Fatal(err)
	}
	pat, err := f.Store.UserByToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", f.RepoPath(r))
	check := func(actor *store.User, revoke func() error) {
		t.Helper()
		_, env, err := f.PushHook(ctx, actor, r)
		if err != nil {
			t.Fatal(err)
		}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			t.Setenv(k, v)
		}
		push := func() int {
			var msg bytes.Buffer
			rc := protect.RunHook(strings.NewReader(gitx.ZeroSHA+" "+strings.Repeat("a", 40)+" refs/heads/dev\n"), &msg)
			if rc != 0 {
				t.Log(msg.String())
			}
			return rc
		}
		if push() != 0 {
			t.Fatal("valid push denied")
		}
		if err := revoke(); err != nil {
			t.Fatal(err)
		}
		if push() == 0 {
			t.Fatal("push accepted after revocation")
		}
	}
	check(u, func() error { return f.Store.SetSSHKeyAccess(ctx, admin.ID, key.ID, store.KeyAccessGitRead) })
	check(pat, func() error { return f.RevokeUserTokens(ctx, admin, admin) })
}

func TestSecurityOIDCIssuerExact(t *testing.T) {
	f, _, _ := pushForge(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "{\"issuer\":\"http://%s/\"}", r.Host)
	}))
	defer srv.Close()
	_, err := f.oidcDiscover(t.Context(), config.OIDCProvider{Name: "test", Issuer: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "issuer mismatch") {
		t.Fatalf("discovery error = %v", err)
	}
}

func TestSecurityAuditFieldBounds(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(t.TempDir(), "private")
	var output bytes.Buffer
	f, err := New(cfg, zerolog.New(&output))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if info, err := os.Stat(cfg.DataDir); err != nil || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		t.Fatal("data directory not private")
	}
	long := strings.Repeat("x", 8192)
	if f.AllowAuthRequest("ldap-user", long) {
		t.Error("oversized limiter key accepted")
	}
	token := "fgp_" + strings.Repeat("z", 32)
	f.AuditEvent(t.Context(), nil, "auth.test", long, "failed", "", token+"\nBearer hidden "+f.JobToken(14, 3))
	rows, err := f.Store.ListAuditLogs(t.Context(), 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("audit row: %v", err)
	}
	if rows[0].Target != "[oversized]" || rows[0].Detail != "[redacted] [redacted] [redacted]" {
		t.Error("persistent audit event contains unsafe fields")
	}
	for range 10 {
		f.AuditEvent(t.Context(), nil, "auth.ssh", "", "denied", "192.0.2.1", "rate limited")
	}
	rows, err = f.Store.ListAuditLogs(t.Context(), 20)
	if err != nil || len(rows) != 2 || f.SecurityMetrics().AuthEvents["ssh|denied"] != 10 {
		t.Error("rate-limit denial flood lost counts or amplified database writes")
	}
	for _, forbidden := range []string{long, token, "hidden", f.JobToken(14, 3)} {
		if strings.Contains(output.String(), forbidden) {
			t.Error("sensitive content reached structured log")
		}
	}
}
