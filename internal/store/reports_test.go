package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestJobReportsStore(t *testing.T) {
	t.Parallel()

	s, err := Open(filepath.Join(t.TempDir(), "frg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	u, err := s.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.CreateRepo(ctx, u.ID, "app", "", false, 0, "main")
	if err != nil {
		t.Fatal(err)
	}

	// Push baseline run on main
	baseRun, err := s.CreateRun(ctx, &Run{
		RepoID: repo.ID, Pipeline: "ci", File: ".frg.yml", Trigger: "push", Ref: "refs/heads/main", SHA: "aaa",
	}, 0, []NewJob{{Key: "test", Name: "test", Spec: `{}`}})
	if err != nil {
		t.Fatal(err)
	}
	baseJobs, _ := s.Jobs(ctx, baseRun.ID)
	if err := s.SetJobReport(ctx, &JobReport{
		JobID: baseJobs[0].ID, Attempt: 1, HasTests: true, Tests: 10, Failed: 0, Skipped: 1, Covered: 80, Lines: 100, Details: `{}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunStatus(ctx, baseRun.ID, StatusSuccess, ""); err != nil {
		t.Fatal(err)
	}

	// Manual run on main should NOT replace push baseline
	manualRun, err := s.CreateRun(ctx, &Run{
		RepoID: repo.ID, Pipeline: "ci", File: ".frg.yml", Trigger: "manual", Ref: "refs/heads/main", SHA: "bbb",
	}, 0, []NewJob{{Key: "test", Name: "test", Spec: `{}`}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunStatus(ctx, manualRun.ID, StatusSuccess, ""); err != nil {
		t.Fatal(err)
	}

	// Failed push run on main should NOT replace successful push baseline
	failedPush, err := s.CreateRun(ctx, &Run{
		RepoID: repo.ID, Pipeline: "ci", File: ".frg.yml", Trigger: "push", Ref: "refs/heads/main", SHA: "ccc",
	}, 0, []NewJob{{Key: "test", Name: "test", Spec: `{}`}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunStatus(ctx, failedPush.ID, StatusFailure, ""); err != nil {
		t.Fatal(err)
	}

	gotBase, err := s.BaseReportRun(ctx, repo.ID, "refs/heads/main", ".frg.yml")
	if err != nil || gotBase != baseRun.ID {
		t.Fatalf("BaseReportRun = %d, %v; want %d", gotBase, err, baseRun.ID)
	}

	// RunReports reads back stored counts and details
	reps, err := s.RunReports(ctx, []int64{baseRun.ID})
	if err != nil || len(reps) != 1 {
		t.Fatalf("RunReports = %+v, %v", reps, err)
	}
	if !reps[0].HasTests || reps[0].Tests != 10 || reps[0].Skipped != 1 || reps[0].Covered != 80 || reps[0].Lines != 100 || reps[0].Attempt != 1 {
		t.Errorf("unexpected report: %+v", reps[0])
	}

	// LatestReport protects the latest successful push baseline
	keep, err := s.LatestReport(ctx, baseJobs[0].ID)
	if err != nil || !keep {
		t.Errorf("LatestReport(baseline) = %v, %v; want true", keep, err)
	}

	// ResetJobsForRetry clears reports for reset jobs
	if err := s.SetJobStatus(ctx, baseJobs[0].ID, StatusFailure); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetJobsForRetry(ctx, baseRun.ID, true); err != nil {
		t.Fatal(err)
	}
	reps, err = s.RunReports(ctx, []int64{baseRun.ID})
	if err != nil || len(reps) != 0 {
		t.Errorf("expected reports cleared on retry, got %+v, %v", reps, err)
	}
}
