package forge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

func TestEnvironmentVariablesMultiApproverLockAndAudit(t *testing.T) {
	t.Parallel()

	f := newEnvTestForge(t)
	ctx := context.Background()
	admin, err := f.Store.UserByName(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	alice, err := f.Store.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := f.Store.CreateUser(ctx, "reader", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "deployapp", "", false)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.SetCollaborator(ctx, admin, r, "alice", "write")
	_ = f.SetCollaborator(ctx, admin, r, "bob", "write")
	_ = f.SetCollaborator(ctx, admin, r, "reader", "read")

	// Configure production with 2 required approvers.
	env, err := f.SetEnvironment(ctx, admin, r, store.Environment{
		Name:              "production",
		URL:               "https://prod.example.com",
		Refs:              []string{"main"},
		Approvers:         []string{"alice", "bob"},
		RequiredApprovals: 2,
	})
	if err != nil {
		t.Fatalf("SetEnvironment: %v", err)
	}
	if env.RequiredApprovals != 2 {
		t.Fatalf("RequiredApprovals = %d, want 2", env.RequiredApprovals)
	}

	// Environment variables: reader cannot mutate, admin can set/list/delete; reserved names rejected.
	if err := f.SetEnvironmentVariable(ctx, reader, r, "production", "CLUSTER", "prod-eu"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader SetEnvironmentVariable: got %v, want ErrForbidden", err)
	}
	if err := f.SetEnvironmentVariable(ctx, admin, r, "production", "FRG_SECRET", "bad"); err == nil {
		t.Fatalf("expected reserved variable name error")
	}
	if err := f.SetEnvironmentVariable(ctx, admin, r, "production", "KUBE_NAMESPACE", "app-prod"); err != nil {
		t.Fatalf("SetEnvironmentVariable: %v", err)
	}
	vars, err := f.EnvironmentVariables(ctx, reader, r, "production")
	if err != nil || len(vars) != 1 || vars[0].Name != "KUBE_NAMESPACE" || vars[0].Value != "app-prod" {
		t.Fatalf("EnvironmentVariables: %+v err=%v", vars, err)
	}

	// Trigger a deployment run: should enter StatusReview and require BOTH alice & bob.
	specBytes, _ := json.Marshal(ci.JobSpec{
		Key:         "deploy",
		Name:        "deploy",
		Image:       "alpine:3.20",
		Environment: "production",
		Steps:       []ci.Step{{Run: "echo deploy"}},
	})
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "deploy", File: ".frg.yml", Trigger: "push",
		Ref: "refs/heads/main", SHA: strings.Repeat("a", 40), Actor: admin.Name, ActorID: admin.ID,
	}, admin.ID, []store.NewJob{{Key: "deploy", Name: "deploy", Spec: string(specBytes), Environment: "production", Labels: []string{"docker"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.Store.Jobs(ctx, run.ID)
	if len(jobs) != 1 || jobs[0].Status != store.StatusReview {
		t.Fatalf("job status = %q, want review", jobs[0].Status)
	}

	// First approval (alice) leaves job in review (1/2).
	j1, err := f.ApproveDeployment(ctx, alice, r, run, jobs[0].ID)
	if err != nil {
		t.Fatalf("first ApproveDeployment: %v", err)
	}
	if j1.Status != store.StatusReview {
		t.Fatalf("after 1/2 approvals status = %q, want review", j1.Status)
	}
	// Duplicate approval by alice must NOT satisfy 2nd approval.
	j1b, err := f.ApproveDeployment(ctx, alice, r, run, jobs[0].ID)
	if err != nil || j1b.Status != store.StatusReview {
		t.Fatalf("duplicate approval by alice should remain in review, got %q err=%v", j1b.Status, err)
	}
	// Second distinct approval (bob) queues the deployment (2/2)!
	j2, err := f.ApproveDeployment(ctx, bob, r, run, jobs[0].ID)
	if err != nil {
		t.Fatalf("second ApproveDeployment: %v", err)
	}
	if j2.Status != store.StatusQueued {
		t.Fatalf("after 2/2 approvals status = %q, want queued", j2.Status)
	}

	// Verify locked environment blocks new deployments.
	if _, err := f.SetEnvironmentLocked(ctx, admin, r, "production", true); err != nil {
		t.Fatalf("SetEnvironmentLocked: %v", err)
	}
	run2, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "deploy", File: ".frg.yml", Trigger: "push",
		Ref: "refs/heads/main", SHA: strings.Repeat("b", 40), Actor: admin.Name, ActorID: admin.ID,
	}, admin.ID, []store.NewJob{{Key: "deploy", Name: "deploy", Spec: string(specBytes), Environment: "production", Labels: []string{"docker"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, run2.ID); err != nil {
		t.Fatal(err)
	}
	jobs2, _ := f.Store.Jobs(ctx, run2.ID)
	if jobs2[0].Status != store.StatusError {
		t.Fatalf("locked environment deployment status = %q, want error", jobs2[0].Status)
	}

	// Verify structured audit records capture configured, variable_set, approved, and locked events.
	audit, err := f.DeploymentAudit(ctx, reader, r, "production", 20)
	if err != nil {
		t.Fatalf("DeploymentAudit: %v", err)
	}
	actions := map[string]bool{}
	for _, a := range audit {
		actions[a.Action] = true
	}
	for _, want := range []string{"configured", "variable_set", "approved", "locked"} {
		if !actions[want] {
			t.Errorf("missing audit action %q in %+v", want, audit)
		}
	}
}

func TestReviewEnvironmentLifecycleAndAutoStop(t *testing.T) {
	t.Parallel()

	f := newEnvTestForge(t)
	ctx := context.Background()
	admin, err := f.Store.UserByName(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "web", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// Seed a PR.
	g := f.Git(r)
	sig := gitx.Signature{Name: "admin", Email: "admin@test"}
	baseSHA, err := g.WriteFiles(ctx, "main", map[string][]byte{"index.html": []byte("v1\n")}, "init", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = g.UpdateRef(ctx, "refs/heads/feat", baseSHA, gitx.ZeroSHA)
	prSHA, err := g.WriteFiles(ctx, "feat", map[string][]byte{"index.html": []byte("v2\n")}, "feat", sig, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "Preview feature", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Fork PR must be refused even for a review environment.
	forkSpec, _ := json.Marshal(ci.JobSpec{
		Key:                 "deploy_review",
		Name:                "deploy_review",
		Image:               "alpine:3.20",
		Environment:         "review/pr-$FRG_PR_NUMBER",
		EnvironmentURL:      "https://pr-$FRG_PR_NUMBER.preview.example.com",
		EnvironmentAutoStop: time.Hour,
		Fork:                true,
		Steps:               []ci.Step{{Run: "echo preview"}},
	})
	forkRun, _ := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "review", File: ".frg.yml", Trigger: "pull_request",
		Ref: "refs/heads/feat", SHA: prSHA, PRNumber: pr.Number, IsFork: true, Actor: admin.Name, ActorID: admin.ID,
	}, admin.ID, []store.NewJob{{Key: "deploy_review", Name: "deploy_review", Spec: string(forkSpec), Environment: "review/pr-$FRG_PR_NUMBER", Labels: []string{"docker"}}})
	_ = f.CI.Advance(ctx, forkRun.ID)
	fJobs, _ := f.Store.Jobs(ctx, forkRun.ID)
	if fJobs[0].Status != store.StatusError {
		t.Fatalf("fork PR review env status = %q, want error", fJobs[0].Status)
	}

	// 2. Non-fork PR creates ephemeral review/pr-1 with on_stop cleanup job.
	startSpec, _ := json.Marshal(ci.JobSpec{
		Key:                 "deploy_review",
		Name:                "deploy_review",
		Image:               "alpine:3.20",
		Environment:         "review/pr-$FRG_PR_NUMBER",
		EnvironmentURL:      "https://pr-$FRG_PR_NUMBER.preview.example.com",
		EnvironmentAction:   "start",
		EnvironmentOnStop:   "stop_review",
		EnvironmentAutoStop: 2 * time.Hour,
		Steps:               []ci.Step{{Run: "echo deploy review"}},
	})
	stopSpec, _ := json.Marshal(ci.JobSpec{
		Key:               "stop_review",
		Name:              "stop_review",
		Image:             "alpine:3.20",
		Environment:       "review/pr-$FRG_PR_NUMBER",
		EnvironmentAction: "stop",
		When:              "manual",
		Steps:             []ci.Step{{Run: "echo stop review"}},
	})
	prRun, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "review", File: ".frg.yml", Trigger: "pull_request",
		Ref: "refs/heads/feat", SHA: prSHA, PRNumber: pr.Number, Actor: admin.Name, ActorID: admin.ID,
	}, admin.ID, []store.NewJob{
		{Key: "deploy_review", Name: "deploy_review", Spec: string(startSpec), Environment: "review/pr-$FRG_PR_NUMBER", Labels: []string{"docker"}},
		{Key: "stop_review", Name: "stop_review", Spec: string(stopSpec), Environment: "review/pr-$FRG_PR_NUMBER", Labels: []string{"docker"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, prRun.ID); err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.Store.Jobs(ctx, prRun.ID)
	if jobs[0].Status != store.StatusQueued || jobs[0].Environment != "review/pr-1" || jobs[0].EnvironmentURL != "https://pr-1.preview.example.com" {
		t.Fatalf("unexpected review deploy job: %+v", jobs[0])
	}
	if jobs[1].Status != store.StatusManual {
		t.Fatalf("stop_review should start in manual state, got %q", jobs[1].Status)
	}
	revEnv, err := f.Environment(ctx, admin, r, "review/pr-1")
	if err != nil || !revEnv.Ephemeral || revEnv.PRNumber != pr.Number || revEnv.State != store.EnvStateAvailable {
		t.Fatalf("unexpected review environment: %+v err=%v", revEnv, err)
	}

	// 3. Closing the PR automatically stops review/pr-1 and starts the stop_review cleanup job!
	if err := f.SetIssueState(ctx, admin, r, pr, "closed"); err != nil {
		t.Fatalf("SetIssueState closed: %v", err)
	}
	revEnvAfter, err := f.Environment(ctx, admin, r, "review/pr-1")
	if err != nil || revEnvAfter.State != store.EnvStateStopped {
		t.Fatalf("review env after PR close: state=%q err=%v", revEnvAfter.State, err)
	}
	jobsAfter, _ := f.Store.Jobs(ctx, prRun.ID)
	if jobsAfter[1].Status != store.StatusQueued {
		t.Fatalf("stop_review job should be queued after PR close, got %q", jobsAfter[1].Status)
	}

	// 4. Verify TTL auto-stop expiration sweep stops expired review environments.
	if _, err := f.Store.UpsertReviewEnvironment(ctx, r.ID, store.Environment{
		Name:      "review/expired-1",
		URL:       "https://expired.preview.example.com",
		Ephemeral: true,
		ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	stopped, _, err := f.ExpireEnvironments(ctx)
	if err != nil || stopped != 1 {
		t.Fatalf("ExpireEnvironments: stopped=%d err=%v", stopped, err)
	}
	expEnv, _ := f.Environment(ctx, admin, r, "review/expired-1")
	if expEnv.State != store.EnvStateStopped {
		t.Fatalf("expired review env state = %q, want stopped", expEnv.State)
	}
}
