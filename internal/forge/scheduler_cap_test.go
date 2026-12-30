package forge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

func TestCapabilityBasedRunnerScheduling(t *testing.T) {
	t.Parallel()

	f, u, repo := pushForge(t)
	ctx := context.Background()
	// Register one shell runner (no FeatureServices) and one docker runner (full features).
	shellTok, err := f.Store.CreateRunner(ctx, "shell-1", []string{"linux", "shell"})
	if err != nil {
		t.Fatal(err)
	}
	shellRn, _ := f.Store.RunnerByToken(ctx, shellTok)
	_ = f.Store.SetRunnerRepos(ctx, shellRn.ID, true, []int64{repo.ID})

	dockerTok, err := f.Store.CreateRunner(ctx, "docker-1", []string{"linux", "docker"})
	if err != nil {
		t.Fatal(err)
	}
	dockerRn, _ := f.Store.RunnerByToken(ctx, dockerTok)

	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: repo.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main",
		SHA: "0123456789012345678901234567890123456789",
	}, u.ID, []store.NewJob{
		{
			Key: "integration", Name: "integration",
			Labels:           []string{"linux"},
			RequiredFeatures: []string{ci.FeatureServices},
			Spec:             `{"services":[{"name":"db","image":"postgres:16"}]}`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Shell runner (without FeatureServices) must NOT claim the services job.
	shellFeatures := []string{ci.RunnerFeatureDownload, ci.FeatureCache, ci.FeatureDebug}
	if j, err := f.ClaimJobWithFeatures(ctx, shellRn.ID, []string{"linux", "shell"}, shellFeatures); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("shell runner should not claim services job: got job=%v err=%v", j, err)
	}

	// 2. Docker runner (with FeatureServices) claims it cleanly.
	j, err := f.ClaimJobWithFeatures(ctx, dockerRn.ID, []string{"linux", "docker"}, ci.RunnerFeatures)
	if err != nil || j == nil || j.Key != "integration" {
		t.Fatalf("docker runner failed to claim services job: job=%v err=%v", j, err)
	}

	// 3. WaitingFor reports concurrency group & resource lock explanations clearly.
	r2, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: repo.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main",
		SHA: "0123456789012345678901234567890123456789", Group: "deploy",
	}, u.ID, []store.NewJob{{Key: "j1", Name: "j1", Spec: "{}"}})
	if err != nil {
		t.Fatal(err)
	}
	r3, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: repo.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main",
		SHA: "0123456789012345678901234567890123456789", Group: "deploy",
	}, u.ID, []store.NewJob{{Key: "j2", Name: "j2", Spec: "{}"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = r2
	r3Jobs, _ := f.Store.Jobs(ctx, r3.ID)
	notes := f.WaitingFor(ctx, repo, r3, r3Jobs)
	if !strings.Contains(notes[r3Jobs[0].ID], "concurrency group deploy") {
		t.Fatalf("WaitingFor note = %q, want concurrency group message", notes[r3Jobs[0].ID])
	}
	_ = run
}
