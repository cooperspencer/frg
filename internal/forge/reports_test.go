package forge

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestSaveAndAuthorizeReports(t *testing.T) {
	f, admin, r := pushForge(t)
	ctx := context.Background()

	// Make repository private so we can verify service-layer authorization.
	r.Private = true
	if err := f.UpdateRepo(ctx, admin, r); err != nil {
		t.Fatal(err)
	}
	outsider, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}

	// Create a runner and two jobs: one without reports, one with reports.
	if _, err := f.CreateRunner(ctx, admin, "r1", []string{"shell"}, RunnerAccess{Repos: []string{"*"}}); err != nil {
		t.Fatal(err)
	}
	rn, err := f.Store.RunnerByName(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "ci", File: ".frg.yml", Trigger: "push", Ref: "refs/heads/main", SHA: "deadbeef",
	}, 0, []store.NewJob{
		{Key: "plain", Name: "plain", Spec: `{"key":"plain","name":"plain","image":"alpine","steps":[{"run":"true"}]}`},
		{Key: "test", Name: "test", Spec: `{"key":"test","name":"test","image":"alpine","steps":[{"run":"true"}],"reports":{"junit":["r.xml"]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	plainJob, err := f.ClaimJob(ctx, rn.ID, []string{"shell"})
	if err != nil {
		t.Fatal(err)
	}
	repJob, err := f.ClaimJob(ctx, rn.ID, []string{"shell"})
	if err != nil {
		t.Fatal(err)
	}

	// Job without declared reports is rejected.
	if err := f.SaveTestReport(ctx, plainJob, &ci.TestReport{HasTests: true, Tests: 1}); err == nil {
		t.Fatal("expected error saving report for job without reports spec")
	}

	// Stale attempt is rejected by PublishJobFile.
	stale := *repJob
	stale.Attempt = repJob.Attempt + 1
	if err := f.SaveTestReport(ctx, &stale, &ci.TestReport{HasTests: true, Tests: 1}); err == nil {
		t.Fatal("expected error saving report for mismatched attempt")
	}

	// Hostile payload is sanitized on save.
	hostile := &ci.TestReport{
		HasTests: true,
		Tests:    2,
		Failed:   1,
		Covered:  90,
		Lines:    100,
		Failures: []ci.TestFailure{{
			Suite:   "pkg\x1b[31m",
			Name:    "Test<script>\nline2",
			Message: "boom\x00\u202edetail",
		}},
	}
	if err := f.SaveTestReport(ctx, repJob, hostile); err != nil {
		t.Fatalf("SaveTestReport: %v", err)
	}

	// Outsider cannot read reports of a private repository.
	if _, err := f.RunReports(ctx, outsider, r, run); !errors.Is(err, ErrForbidden) {
		t.Fatalf("RunReports(outsider) = %v, want ErrForbidden", err)
	}
	if _, err := f.RunReports(ctx, nil, r, run); !errors.Is(err, ErrForbidden) {
		t.Fatalf("RunReports(nil) = %v, want ErrForbidden", err)
	}

	// Admin reads sanitized report.
	got, err := f.RunReports(ctx, admin, r, run)
	if err != nil || len(got) != 1 {
		t.Fatalf("RunReports(admin) = %+v, %v", got, err)
	}
	if got[0].Summary() != "2 tests, 1 failed · coverage 90.0%" {
		t.Errorf("Summary = %q", got[0].Summary())
	}
	if len(got[0].Failures) != 1 || strings.Contains(got[0].Failures[0].Suite, "\x1b") || strings.Contains(got[0].Failures[0].Name, "\n") || strings.ContainsRune(got[0].Failures[0].Message, '\u202e') {
		t.Errorf("unsanitized failure: %+v", got[0].Failures)
	}
}

func TestExpireJobReportsAndBackupRestore(t *testing.T) {
	f, admin, r := pushForge(t)
	ctx := context.Background()
	f.Cfg.CI.KeepArtifactDays = 30

	db, err := sql.Open("sqlite", dbPath(f.Cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	makeRun := func(daysAgo int, trigger, ref string, covered, lines int64) (*store.Run, int64) {
		t.Helper()
		run, err := f.Store.CreateRun(ctx, &store.Run{
			RepoID: r.ID, Pipeline: "ci", File: ".frg.yml", Trigger: trigger, Ref: ref, SHA: "abc",
		}, 0, []store.NewJob{{Key: "test", Name: "test", Spec: `{"reports":{"go-coverage":["c.out"]}}`}})
		if err != nil {
			t.Fatal(err)
		}
		jobs, _ := f.Store.Jobs(ctx, run.ID)
		jid := jobs[0].ID
		if err := f.Store.SetJobReport(ctx, &store.JobReport{
			JobID: jid, Attempt: 1, HasTests: true, Tests: 5, Covered: covered, Lines: lines, Details: `{}`,
		}); err != nil {
			t.Fatal(err)
		}
		fin := time.Now().AddDate(0, 0, -daysAgo).Unix()
		if _, err := db.Exec(`UPDATE jobs SET status='success', started_at=1, finished_at=? WHERE id=?`, fin, jid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE pipeline_runs SET status='success', started_at=1, finished_at=? WHERE id=?`, fin, run.ID); err != nil {
			t.Fatal(err)
		}
		run, _ = f.Store.RunByID(ctx, run.ID)
		return run, jid
	}

	// Two old push runs on main: older one should expire, newer one is the latest
	// baseline and must be kept even when older than 30 days.
	olderPush, _ := makeRun(90, "push", "refs/heads/main", 50, 100)
	latestPush, _ := makeRun(60, "push", "refs/heads/main", 80, 100)
	// Old manual run should expire.
	oldManual, _ := makeRun(60, "manual", "refs/heads/main", 70, 100)
	// Recent manual run should stay.
	recentManual, _ := makeRun(5, "manual", "refs/heads/main", 75, 100)

	deleted, err := f.ExpireJobReports(ctx)
	if err != nil || deleted != 2 {
		t.Fatalf("ExpireJobReports = %d, %v; want 2", deleted, err)
	}
	for _, tc := range []struct {
		name string
		run  *store.Run
		want int
	}{
		{"olderPush expired", olderPush, 0},
		{"latestPush kept as baseline", latestPush, 1},
		{"oldManual expired", oldManual, 0},
		{"recentManual kept", recentManual, 1},
	} {
		reps, err := f.RunReports(ctx, admin, r, tc.run)
		if err != nil || len(reps) != tc.want {
			t.Errorf("%s: got %d reports (%v), want %d", tc.name, len(reps), err, tc.want)
		}
	}

	// Backup and restore must preserve persisted job_reports.
	var archive bytes.Buffer
	if _, err := Backup(ctx, f.Cfg, zerolog.Nop(), &archive, BackupOptions{Version: "test", Keys: true}); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	dstCfg := config.Default()
	dstCfg.DataDir = t.TempDir()
	if _, err := Restore(ctx, dstCfg, zerolog.Nop(), bytes.NewReader(archive.Bytes()), RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restoredStore, err := store.OpenCurrent(dbPath(dstCfg))
	if err != nil {
		t.Fatalf("OpenCurrent restored: %v", err)
	}
	defer restoredStore.Close()
	restoredReps, err := restoredStore.RunReports(ctx, []int64{latestPush.ID, recentManual.ID})
	if err != nil || len(restoredReps) != 2 {
		t.Fatalf("restored RunReports = %+v, %v; want 2", restoredReps, err)
	}
	if restoredReps[0].Covered != 80 || restoredReps[0].Lines != 100 {
		t.Errorf("restored baseline = %+v", restoredReps[0])
	}
}
