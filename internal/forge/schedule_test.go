package forge

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestRunSchedulesSkipsPullMirrorWithoutRunCI(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "upstream-mirror", "", false)
	if err != nil {
		t.Fatal(err)
	}
	pipe := []byte("name: every-min\non:\n  schedule:\n    - \"* * * * *\"\njobs:\n  t:\n    image: alpine:3\n    steps: [\"echo hi\"]\n")
	if _, err := f.Git(r).WriteFiles(ctx, r.DefaultBranch, map[string][]byte{".frg.yml": pipe}, "add schedule", gitx.Signature{Name: "admin", Email: "admin@forge"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.indexSchedules(ctx, r); err != nil { // as a push would
		t.Fatal(err)
	}

	// Mark repo as a pull mirror with RunCI=false (the default).
	m := &store.Mirror{RepoID: r.ID, Direction: MirrorPull, URL: "https://example.com/org/repo.git", Interval: DefaultMirrorInterval, RunCI: false}
	if err := f.Store.CreateMirror(ctx, m); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if n, err := f.RunSchedules(ctx, now); err != nil || n != 0 {
		t.Fatalf("pull mirror with run_ci=false: got %d runs, err=%v; want 0", n, err)
	}
	if runs, _ := f.Store.Runs(ctx, r.ID, 10); len(runs) != 0 {
		t.Fatalf("expected no runs for pull mirror with run_ci=false, got %d", len(runs))
	}

	// Enabling RunCI on the pull mirror allows its scheduled pipelines to run.
	m.RunCI = true
	if err := f.Store.UpdateMirror(ctx, m); err != nil {
		t.Fatal(err)
	}
	if n, err := f.RunSchedules(ctx, now); err != nil || n != 1 {
		t.Fatalf("pull mirror with run_ci=true: got %d runs, err=%v; want 1", n, err)
	}

	// Turning RunCI back off stops future scheduled runs and evicts the cache.
	m.RunCI = false
	if err := f.Store.UpdateMirror(ctx, m); err != nil {
		t.Fatal(err)
	}
	if n, err := f.RunSchedules(ctx, now.Add(time.Minute)); err != nil || n != 0 {
		t.Fatalf("pull mirror after disabling run_ci: got %d runs, err=%v; want 0", n, err)
	}
}

// countGit places a git wrapper first in PATH that counts git invocations.
func countGit(t *testing.T) func() int {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	script := "#!/bin/sh\necho >> '" + count + "'\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		b, _ := os.ReadFile(count)
		return strings.Count(string(b), "\n")
	}
}

// TestIdleSchedulesRunNoGit verifies that with many repositories (some with
// schedules, some without, some empty), an idle server spawns zero git
// processes even across a restart until a schedule actually fires.
func TestIdleSchedulesRunNoGit(t *testing.T) {
	gits := countGit(t)
	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	nightly := []byte("name: nightly\non:\n  schedule:\n    - cron: \"0 3 * * *\"\n      timezone: Europe/Vienna\njobs:\n  t:\n    image: alpine:3\n    steps: [\"true\"]\n")
	plain := []byte("name: ci\non: {push: {}}\njobs:\n  t:\n    image: alpine:3\n    steps: [\"true\"]\n")
	for i := range 30 {
		r, err := f.CreateRepo(ctx, admin, "admin", fmt.Sprintf("repo%d", i), "", false)
		if err != nil {
			t.Fatal(err)
		}
		if i%3 == 2 {
			continue // empty
		}
		file := plain
		if i%3 == 0 {
			file = nightly
		}
		if _, err := f.Git(r).WriteFiles(ctx, r.DefaultBranch, map[string][]byte{".frg.yml": file}, "init", gitx.Signature{Name: "admin", Email: "admin@forge"}, ""); err != nil {
			t.Fatal(err)
		}
		if err := f.indexSchedules(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()

	// Restart from disk: stored schedules load without invoking git.
	f, err = New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	before := gits()
	loopCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { f.ScheduleLoop(loopCtx); close(done) }()
	vienna, err := time.LoadLocation("Europe/Vienna")
	if err != nil {
		t.Skip(err)
	}
	day := time.Date(2026, 12, 7, 0, 0, 0, 0, vienna)
	for m := 0; m < 24*60; m += 7 {
		at := day.Add(time.Duration(m) * time.Minute)
		if at.Hour() == 3 && at.Minute() == 0 {
			continue
		}
		if n, err := f.RunSchedules(ctx, at); err != nil || n != 0 {
			t.Fatalf("%s: %d runs, %v", at, n, err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n := gits() - before; n != 0 {
		t.Errorf("idle scheduler started git %d times, want 0", n)
	}
	now := time.Now()
	next := f.nextSchedule(now)
	want := time.Date(now.In(vienna).Year(), now.In(vienna).Month(), now.In(vienna).Day(), 3, 0, 0, 0, vienna)
	if !next.Equal(want) && !next.Equal(want.AddDate(0, 0, 1)) {
		t.Errorf("next schedule %s, want 03:00 Vienna", next)
	}
	stop()
	<-done

	// When due, all 10 scheduled repositories fire.
	if n, err := f.RunSchedules(ctx, day.Add(3*time.Hour)); err != nil || n != 10 {
		t.Errorf("03:00: %d runs, %v", n, err)
	}
}

// TestDefaultBranchChangeReadsSchedules checks that switching default branch
// updates stored schedules and deleting the repository drops them.
func TestDefaultBranchChangeReadsSchedules(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	sig := gitx.Signature{Name: "admin", Email: "admin@forge"}
	g := f.Git(r)
	if _, err := g.WriteFiles(ctx, "main", map[string][]byte{"README": []byte("hi")}, "init", sig, ""); err != nil {
		t.Fatal(err)
	}
	pipe := []byte("on:\n  schedule: [\"0 12 * * *\"]\njobs:\n  t:\n    image: alpine:3\n    steps: [\"true\"]\n")
	if _, err := g.WriteFiles(ctx, "nightly", map[string][]byte{".frg.yml": pipe}, "schedule", sig, ""); err != nil {
		t.Fatal(err)
	}
	noon := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if err := f.UpdateRepo(ctx, admin, r); err != nil {
		t.Fatal(err)
	}
	if n, err := f.RunSchedules(ctx, noon); err != nil || n != 0 {
		t.Fatalf("on main: %d runs, %v", n, err)
	}
	r.DefaultBranch = "nightly"
	if err := f.UpdateRepo(ctx, admin, r); err != nil {
		t.Fatal(err)
	}
	if n, err := f.RunSchedules(ctx, noon); err != nil || n != 1 {
		t.Fatalf("on nightly: %d runs, %v", n, err)
	}
	if next := f.nextSchedule(noon); next.IsZero() {
		t.Fatal("expected next schedule on nightly")
	}
	if err := f.DeleteRepo(ctx, admin, r); err != nil {
		t.Fatal(err)
	}
	if next := f.nextSchedule(noon); !next.IsZero() {
		t.Errorf("deleted repo still scheduled at %s", next)
	}
}
