package forge

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

func TestExpireJobFiles(t *testing.T) {
	f, admin, r := pushForge(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dbPath(f.Cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	write := func(id int64) {
		t.Helper()
		dir := f.ArtifactDir(id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a"), []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := f.Logs.Append(id, []byte("output")); err != nil {
			t.Fatal(err)
		}
	}
	// a run that finished some days ago (-1: still running)
	job := func(days int) (*store.Run, int64) {
		t.Helper()
		run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "p"}, 0, []store.NewJob{{Key: "j", Name: "j", Spec: "{}"}})
		if err != nil {
			t.Fatal(err)
		}
		jobs, _ := f.Store.Jobs(ctx, run.ID)
		id := jobs[0].ID
		write(id)
		if err := f.Store.AddArtifact(ctx, &store.Artifact{JobID: id, Name: "a", Path: filepath.Join(f.ArtifactDir(id), "a")}); err != nil {
			t.Fatal(err)
		}
		status, fin := "success", time.Now().AddDate(0, 0, -days).Unix()
		if days < 0 {
			// started long ago: neither that nor the files' age counts
			status, fin = "running", 0
		}
		exec(`UPDATE jobs SET status=?, started_at=1, finished_at=? WHERE id=?`, status, fin, id)
		exec(`UPDATE pipeline_runs SET status=?, created_at=1, started_at=1, finished_at=? WHERE id=?`, status, fin, run.ID)
		run, err = f.Store.RunByID(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return run, id
	}
	age := func(id int64, days int) {
		t.Helper()
		at := time.Now().AddDate(0, 0, -days)
		for _, p := range []string{f.ArtifactDir(id), f.Cfg.Path("logs", filepath.Base(f.ArtifactDir(id))+".log")} {
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(what string, run *store.Run, id int64, log, artifact bool) {
		t.Helper()
		if b, _ := f.Logs.Read(id); (len(b) > 0) != log {
			t.Errorf("%s: log kept: %v, want %v", what, !log, log)
		}
		if _, err := os.Stat(filepath.Join(f.ArtifactDir(id), "a")); (err == nil) != artifact {
			t.Errorf("%s: artifact kept: %v, want %v", what, !artifact, artifact)
		}
		if run == nil {
			return
		}
		if as, err := f.Store.RunArtifacts(ctx, run.ID); err != nil || (len(as) == 1) != artifact {
			t.Errorf("%s: listed artifacts: %v, %v", what, as, err)
		}
		if note := f.ExpiredNote(run, "log"); (note == "") != log {
			t.Errorf("%s: log note %q", what, note)
		}
		if note := f.ExpiredNote(run, "artifact"); (note == "") != artifact {
			t.Errorf("%s: artifact note %q", what, note)
		}
	}
	expire := func(wantLogs, wantArtifacts int) {
		t.Helper()
		if l, a, err := f.ExpireJobFiles(ctx); err != nil || l != wantLogs || a != wantArtifacts {
			t.Errorf("deleted %d logs, %d artifacts, %v; want %d, %d", l, a, err, wantLogs, wantArtifacts)
		}
	}

	recent, recentJob := job(1)
	middle, middleJob := job(10)
	old, oldJob := job(100)
	running, runningJob := job(-1)
	age(recentJob, 500)
	age(runningJob, 500)
	// jobs of repositories deleted by an older version
	const goneOld, goneNew = 5000, 5001
	write(goneOld)
	write(goneNew)
	age(goneOld, 100)
	// files that aren't frg's
	other := f.Cfg.Path("logs", "notes.log")
	if err := os.WriteFile(other, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(other, time.Unix(1, 0), time.Unix(1, 0))

	expire(0, 0) // the default keeps everything
	check("default", old, oldJob, true, true)

	f.Cfg.CI.KeepLogDays, f.Cfg.CI.KeepArtifactDays = 30, 7
	expire(2, 3)
	check("recent", recent, recentJob, true, true)
	check("middle", middle, middleJob, true, false)
	check("old", old, oldJob, false, false)
	check("running", running, runningJob, true, true)
	check("old leftover", nil, goneOld, false, false)
	check("new leftover", nil, goneNew, true, true)
	if _, err := os.Stat(other); err != nil {
		t.Error("deleted a file that isn't a job log")
	}
	expire(0, 0)

	// a run that is started again is safe
	if err := f.RerunRun(ctx, admin, r, old, false); err != nil {
		t.Fatal(err)
	}
	write(oldJob)
	expire(0, 0)
	if b, _ := f.Logs.Read(oldJob); len(b) == 0 {
		t.Error("the log of a run in progress was deleted")
	}

	// if the database can't be read nothing is deleted
	_, id := job(100)
	exec(`ALTER TABLE pipeline_runs RENAME TO runs_gone`)
	if l, a, err := f.ExpireJobFiles(ctx); err == nil || l+a != 0 {
		t.Errorf("without a database: %d, %d, %v", l, a, err)
	}
	if b, _ := f.Logs.Read(id); len(b) == 0 {
		t.Error("deleted a log without knowing its age")
	}
}
