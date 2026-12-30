package forge

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func newEnvTestForge(t *testing.T) *Forge {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := f.Store.CreateUser(context.Background(), "admin", true, false); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestEnvironmentAuthorizationAndBounds(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newEnvTestForge(t)
	admin, _ := f.Store.UserByName(ctx, "admin")
	writer, err := f.Store.CreateUser(ctx, "writer", false, false)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := f.Store.CreateUser(ctx, "reader", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, writer.ID, "write"); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, reader.ID, "read"); err != nil {
		t.Fatal(err)
	}

	// Non-admin cannot configure environments or manage environment secrets.
	if _, err := f.SetEnvironment(ctx, writer, r, store.Environment{Name: "production"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("writer SetEnvironment: %v", err)
	}
	if _, err := f.SetEnvironment(ctx, reader, r, store.Environment{Name: "production"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader SetEnvironment: %v", err)
	}
	// Read-only user cannot be configured as approver.
	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{Name: "production", Approvers: []string{"reader"}}); err == nil {
		t.Fatal("accepted read-only user as approver")
	}
	// Invalid ref patterns and URLs rejected.
	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{Name: "production", Refs: []string{"refs/pull/1/head"}}); err == nil {
		t.Fatal("accepted PR ref pattern")
	}
	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{Name: "production", URL: "javascript:alert(1)"}); err == nil {
		t.Fatal("accepted non-http URL")
	}

	// Admin configures environment; bare branch name normalizes to refs/heads/.
	env, err := f.SetEnvironment(ctx, admin, r, store.Environment{
		Name:      "production",
		URL:       "https://prod.example.com",
		Refs:      []string{"main", "refs/tags/v*"},
		Approvers: []string{"admin", "writer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(env.Refs) != 2 || env.Refs[0] != "refs/heads/main" || env.Refs[1] != "refs/tags/v*" {
		t.Fatalf("normalized refs: %+v", env.Refs)
	}
	// Reader can list environments, cannot view or edit environment secrets.
	if envs, err := f.Environments(ctx, reader, r); err != nil || len(envs) != 1 {
		t.Fatalf("reader Environments: %+v %v", envs, err)
	}
	if _, err := f.EnvironmentSecrets(ctx, writer, r, "production"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("writer EnvironmentSecrets: %v", err)
	}
	if err := f.SetEnvironmentSecret(ctx, writer, r, "production", "TOKEN", "secret"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("writer SetEnvironmentSecret: %v", err)
	}
	if err := f.DeleteEnvironment(ctx, writer, r, "production"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("writer DeleteEnvironment: %v", err)
	}

	// MaxEnvironmentsPerRepo bound enforced.
	for i := 1; i < MaxEnvironmentsPerRepo; i++ {
		if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{Name: fmt.Sprintf("env-%d", i)}); err != nil {
			t.Fatalf("create env-%d: %v", i, err)
		}
	}
	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{Name: "overflow"}); err == nil {
		t.Fatal("expected error exceeding MaxEnvironmentsPerRepo")
	}
	// Updating an existing environment at the limit still works.
	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{Name: "production", URL: "https://updated.example.com"}); err != nil {
		t.Fatalf("update existing at limit: %v", err)
	}
}

func TestEnvironmentPolicyChangeInvalidatesApprovalAndSelfApprovalRules(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newEnvTestForge(t)
	admin, _ := f.Store.UserByName(ctx, "admin")
	alice, _ := f.Store.CreateUser(ctx, "alice", false, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	f.Store.SetCollaborator(ctx, r.ID, alice.ID, "write")
	f.Store.SetCollaborator(ctx, r.ID, bob.ID, "write")

	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{
		Name:      "production",
		Refs:      []string{"refs/heads/main"},
		Approvers: []string{"admin", "alice"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetRepoSecret(ctx, admin, r, "SHARED", "repo-val", nil); err != nil {
		t.Fatal(err)
	}
	if err := f.SetEnvironmentSecret(ctx, admin, r, "production", "SHARED", "env-val"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetEnvironmentSecret(ctx, admin, r, "production", "PROD_ONLY", "prod-secret"); err != nil {
		t.Fatal(err)
	}

	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "deploy", Ref: "refs/heads/main", SHA: "1111111111111111111111111111111111111111"}, admin.ID, []store.NewJob{
		{Key: "deploy", Name: "deploy", Spec: `{"environment":"production","secrets":["SHARED","PROD_ONLY"]}`, Blocked: true, Environment: "production"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.Store.Jobs(ctx, run.ID)
	if jobs[0].Status != store.StatusReview {
		t.Fatalf("want review, got %s", jobs[0].Status)
	}

	// Non-approver bob is refused.
	if _, err := f.ApproveDeployment(ctx, bob, r, run, jobs[0].ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bob should be forbidden: %v", err)
	}
	// Self-approval by pusher admin is refused by default.
	if _, err := f.ApproveDeployment(ctx, admin, r, run, jobs[0].ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("self-approval should be forbidden: %v", err)
	}
	// Configured approver alice approves.
	j, err := f.ApproveDeployment(ctx, alice, r, run, jobs[0].ID)
	if err != nil || j.Status != store.StatusQueued || j.ApprovedBy != "alice" {
		t.Fatalf("alice approve failed: %+v %v", j, err)
	}

	// Changing an environment secret before claim invalidates the prior approval!
	if err := f.SetEnvironmentSecret(ctx, admin, r, "production", "PROD_ONLY", "rotated-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.CreateRunner(ctx, "r1", nil); err != nil {
		t.Fatal(err)
	}
	rn, _ := f.Store.RunnerByName(ctx, "r1")
	claimed, err := f.ClaimJob(ctx, rn.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.AssignmentSecrets(ctx, r, run, claimed, ci.JobSpec{Environment: "production", Secrets: []string{"SHARED", "PROD_ONLY"}}); err == nil {
		t.Fatal("expected AssignmentSecrets to fail closed after env secret changed post-approval")
	}
	// Finish failed attempt, retry as alice -> fresh approval needed; alice cannot self-approve her retry.
	if err := f.CI.JobFinished(ctx, claimed, store.StatusError, -1); err != nil {
		t.Fatal(err)
	}
	nj, err := f.RetryJob(ctx, alice, r, run, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if nj.Status != store.StatusReview || nj.ApprovedBy != "" {
		t.Fatalf("retry should require fresh approval: %+v", nj)
	}
	// Enable AllowSelfApprove explicitly -> now alice can approve.
	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{
		Name:             "production",
		Refs:             []string{"refs/heads/main"},
		Approvers:        []string{"admin", "alice"},
		AllowSelfApprove: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ApproveDeployment(ctx, alice, r, run, nj.ID); err != nil {
		t.Fatalf("approve with AllowSelfApprove: %v", err)
	}
	claimed2, err := f.ClaimJob(ctx, rn.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.AssignmentSecrets(ctx, r, run, claimed2, ci.JobSpec{Environment: "production", Secrets: []string{"SHARED", "PROD_ONLY"}})
	if err != nil {
		t.Fatalf("AssignmentSecrets: %v", err)
	}
	if got.Values["SHARED"] != "env-val" || got.Values["PROD_ONLY"] != "rotated-secret" {
		t.Fatalf("env secrets mismatch: %+v", got.Values)
	}
	// Non-environment job cannot see PROD_ONLY and gets repo-level SHARED.
	plainSecrets, err := f.AssignmentSecrets(ctx, r, run, &store.Job{}, ci.JobSpec{Secrets: []string{"SHARED", "PROD_ONLY"}})
	if err != nil {
		t.Fatal(err)
	}
	if plainSecrets.Values["SHARED"] != "repo-val" || plainSecrets.Values["PROD_ONLY"] != "" {
		t.Fatalf("non-env job leaked env secrets: %+v", plainSecrets.Values)
	}
	// Mismatched job/spec environment fails closed.
	if _, err := f.AssignmentSecrets(ctx, r, run, claimed2, ci.JobSpec{Secrets: []string{"SHARED"}}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on mismatched job/spec env, got %v", err)
	}
}

func TestEnvironmentWaitTimerAndRejectionAndProtectedOnly(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newEnvTestForge(t)
	admin, _ := f.Store.UserByName(ctx, "admin")
	alice, _ := f.Store.CreateUser(ctx, "alice", false, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	f.Store.SetCollaborator(ctx, r.ID, alice.ID, "write")

	// Environment with 1s wait timer and required approver.
	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{
		Name:        "staging",
		Refs:        []string{"refs/heads/main"},
		Approvers:   []string{"alice"},
		WaitSeconds: 1,
	}); err != nil {
		t.Fatal(err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "deploy", Ref: "refs/heads/main", SHA: "2222222222222222222222222222222222222222"}, admin.ID, []store.NewJob{
		{Key: "deploy", Name: "deploy", Spec: `{"environment":"staging"}`, Blocked: true, Environment: "staging"},
		{Key: "notify", Name: "notify", Spec: `{}`, Needs: []string{"deploy"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.Store.Jobs(ctx, run.ID)
	if jobs[0].Status != store.StatusDelayed || !jobs[0].EnvWaited {
		t.Fatalf("expected delayed with env_waited=true, got %+v", jobs[0])
	}
	// Writer cannot bypass environment wait timer with StartJob.
	if _, err := f.StartJob(ctx, admin, r, run, jobs[0].ID); err == nil {
		t.Fatal("StartJob should not bypass environment wait timer")
	}
	// Wait for the timer to expire and release via store + Advance.
	time.Sleep(1100 * time.Millisecond)
	if err := f.Store.ReleaseJob(ctx, run.ID, jobs[0].ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	jobs, _ = f.Store.Jobs(ctx, run.ID)
	if jobs[0].Status != store.StatusReview {
		t.Fatalf("expected review after wait timer, got %s", jobs[0].Status)
	}
	// Reject deployment -> job cancelled, downstream notify skipped, deployment recorded as rejected.
	if _, err := f.RejectDeployment(ctx, alice, r, run, jobs[0].ID, "bad build"); err != nil {
		t.Fatal(err)
	}
	jobs, _ = f.Store.Jobs(ctx, run.ID)
	if jobs[0].Status != store.StatusCancelled || jobs[1].Status != store.StatusSkipped {
		t.Fatalf("after reject: deploy=%s notify=%s", jobs[0].Status, jobs[1].Status)
	}
	dep, err := f.Store.DeploymentByJob(ctx, jobs[0].ID)
	if err != nil || dep.Status != "rejected" || dep.RejectedBy != "alice" || dep.RejectComment != "bad build" {
		t.Fatalf("rejected deployment record: %+v %v", dep, err)
	}

	// ProtectedOnly refuses unprotected runs even when ref matches.
	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{
		Name:          "strict",
		Refs:          []string{"refs/heads/main"},
		ProtectedOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetProtection(ctx, admin, r, protect.Rule{Pattern: "main", Push: protect.PushWrite}); err != nil {
		t.Fatal(err)
	}
	run2, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "deploy", Ref: "refs/heads/main", SHA: "3333333333333333333333333333333333333333", Protected: false}, admin.ID, []store.NewJob{
		{Key: "deploy", Name: "deploy", Spec: `{"environment":"strict"}`, Blocked: true, Environment: "strict"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, run2.ID); err != nil {
		t.Fatal(err)
	}
	jobs2, _ := f.Store.Jobs(ctx, run2.ID)
	if jobs2[0].Status != store.StatusError {
		t.Fatalf("ProtectedOnly should fail closed on unprotected run, got %s", jobs2[0].Status)
	}
}
