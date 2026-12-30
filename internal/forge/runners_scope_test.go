package forge

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

func TestScopedRunnersDrainingRotationAndRegTokens(t *testing.T) {
	t.Parallel()

	e := newLoopEnv(t)
	f, ctx := e.f, t.Context()

	// Create org "acme" owned by alice, and an unrelated user bob.
	alice, err := f.Store.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	org, err := f.CreateOrg(ctx, alice, "acme")
	if err != nil {
		t.Fatal(err)
	}
	orgRepo, err := f.CreateRepo(ctx, alice, "acme", "service", "", false)
	if err != nil {
		t.Fatal(err)
	}
	bobRepo, err := f.CreateRepo(ctx, bob, "bob", "personal", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Org owner creates an org-scoped runner; bob is forbidden.
	if _, err := f.CreateOrgRunner(ctx, bob, org, "rogue-org", nil, false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bob should be forbidden from creating org runner, got %v", err)
	}
	orgTok, err := f.CreateOrgRunner(ctx, alice, org, "acme-pool", []string{"linux", "arm64"}, false)
	if err != nil {
		t.Fatalf("CreateOrgRunner: %v", err)
	}
	orgRn, err := f.Store.RunnerByToken(ctx, orgTok)
	if err != nil || orgRn.Scope != store.RunnerScopeOrg || orgRn.OwnerName != "acme" {
		t.Fatalf("unexpected org runner: %+v err=%v", orgRn, err)
	}
	if !f.serves(orgRn, orgRepo.FullName()) {
		t.Fatalf("org runner should serve acme/service")
	}
	if f.serves(orgRn, bobRepo.FullName()) {
		t.Fatalf("org runner must NOT serve bob/personal")
	}

	// 2. Repo admin creates a project-scoped runner; serves ONLY bob/personal.
	if _, err := f.CreateRepoRunner(ctx, alice, bobRepo, "rogue-repo", nil, false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("alice should be forbidden from creating bob repo runner, got %v", err)
	}
	repoTok, err := f.CreateRepoRunner(ctx, bob, bobRepo, "bob-box", []string{"shell"}, false)
	if err != nil {
		t.Fatalf("CreateRepoRunner: %v", err)
	}
	repoRn, err := f.Store.RunnerByToken(ctx, repoTok)
	if err != nil || repoRn.Scope != store.RunnerScopeRepo || repoRn.RepoName != "bob/personal" {
		t.Fatalf("unexpected repo runner: %+v err=%v", repoRn, err)
	}
	if !f.serves(repoRn, bobRepo.FullName()) || f.serves(repoRn, orgRepo.FullName()) {
		t.Fatalf("repo runner scope violation: bob=%v acme=%v", f.serves(repoRn, bobRepo.FullName()), f.serves(repoRn, orgRepo.FullName()))
	}

	// 3. Token rotation immediately revokes old token and issues new working token.
	newTok, err := f.RotateRunnerToken(ctx, bob, repoRn.ID)
	if err != nil || newTok == repoTok || !strings.HasPrefix(newTok, "fgr_") {
		t.Fatalf("RotateRunnerToken: tok=%q err=%v", newTok, err)
	}
	if _, err := f.Store.RunnerByToken(ctx, repoTok); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old token should be revoked, got %v", err)
	}
	if _, err := f.Store.RunnerByToken(ctx, newTok); err != nil {
		t.Fatalf("new rotated token should work, got %v", err)
	}

	// 4. Draining stops claiming new jobs without disabling the runner.
	if err := f.SetRunnerDraining(ctx, bob, repoRn.ID, true); err != nil {
		t.Fatalf("SetRunnerDraining: %v", err)
	}
	if cl, err := f.claimer(ctx, repoRn.ID, []string{"shell"}); err != nil || cl != nil {
		t.Fatalf("draining runner should not claim new work: cl=%+v err=%v", cl, err)
	}
	if err := f.SetRunnerDraining(ctx, bob, repoRn.ID, false); err != nil {
		t.Fatal(err)
	}
	if cl, err := f.claimer(ctx, repoRn.ID, []string{"shell"}); err != nil || cl == nil {
		t.Fatalf("undrained repo runner should claim work: cl=%+v err=%v", cl, err)
	}

	// 5. Short-lived single-use registration token exchange.
	regTok, rt, err := f.CreateRunnerRegToken(ctx, alice, store.RunnerScopeOrg, org, nil, []string{"gpu"}, true, 10*time.Minute)
	if err != nil || !strings.HasPrefix(regTok, "fgrreg_") || rt.Scope != store.RunnerScopeOrg {
		t.Fatalf("CreateRunnerRegToken: tok=%q rt=%+v err=%v", regTok, rt, err)
	}
	regRn, issuedTok, err := f.RegisterRunner(ctx, regTok, "acme-gpu-1", []string{"linux", "amd64"})
	if err != nil || !strings.HasPrefix(issuedTok, "fgr_") || !regRn.Protected || regRn.Scope != store.RunnerScopeOrg {
		t.Fatalf("RegisterRunner: rn=%+v tok=%q err=%v", regRn, issuedTok, err)
	}
	// Second use of single-use registration token must fail!
	if _, _, err := f.RegisterRunner(ctx, regTok, "acme-gpu-2", nil); err == nil {
		t.Fatalf("reusing single-use registration token should fail")
	}

	// 6. Persisted capability & platform metadata.
	f.Store.RunnerSeenMeta(ctx, regRn.ID, store.RunnerMeta{
		Version:     "v1.2.3",
		Labels:      []string{"kubernetes", "linux", "arm64"},
		Features:    []string{"services", "download", "cache", "debug"},
		OS:          "linux",
		Arch:        "arm64",
		Executor:    "kubernetes",
		Concurrency: 4,
		MaxMemory:   "4Gi",
		MaxCPUs:     "2",
	})
	reloaded, err := f.Store.RunnerByID(ctx, regRn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.OS != "linux" || reloaded.Arch != "arm64" || reloaded.Executor != "kubernetes" || reloaded.Concurrency != 4 || !reloaded.SupportsServices() {
		t.Fatalf("metadata not persisted: %+v", reloaded)
	}
}
