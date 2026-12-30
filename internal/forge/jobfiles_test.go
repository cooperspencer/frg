package forge

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

func TestExpireJobFiles(t *testing.T) {
	t.Parallel()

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
		run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "p"}, 0, []store.NewJob{{Key: "j", Name: "j", Spec: `{"artifacts":["a"]}`}})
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
		if note := f.LogNote(r, run); (note == "") != log {
			t.Errorf("%s: log note %q", what, note)
		}
		jobs, _ := f.Store.Jobs(ctx, run.ID)
		if note := f.ArtifactNote(r, run, jobs); (note == "") != artifact {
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

	expire(0, 0) // a new installation keeps them for 180 days
	check("default", old, oldJob, true, true)
	f.Cfg.CI.KeepLogDays, f.Cfg.CI.KeepArtifactDays = 0, 0
	exec(`UPDATE pipeline_runs SET finished_at=1 WHERE id=?`, old.ID)
	expire(0, 0) // an upgraded one keeps everything
	exec(`UPDATE pipeline_runs SET finished_at=? WHERE id=?`, old.FinishedAt.Unix(), old.ID)
	check("no limit", old, oldJob, true, true)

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

// retention is a repository with runs of any age.
type retention struct {
	*testing.T
	f  *Forge
	r  *store.Repo
	db *sql.DB
}

func newRetention(t *testing.T) (*retention, *store.User) {
	t.Helper()
	f, admin, r := pushForge(t)
	db, err := sql.Open("sqlite", dbPath(f.Cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &retention{t, f, r, db}, admin
}

// run adds one with a log and, unless spec is "", an artifact.
func (e *retention) run(file, ref, status string, days int, spec string) int64 {
	e.Helper()
	ctx := context.Background()
	run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: e.r.ID, Pipeline: file, File: file, Ref: ref}, 0, []store.NewJob{{Key: "j", Name: "j", Spec: cmp.Or(spec, "{}")}})
	if err != nil {
		e.Fatal(err)
	}
	if _, err := e.db.Exec(`UPDATE pipeline_runs SET status=?, finished_at=? WHERE id=?`, status, time.Now().AddDate(0, 0, -days).Unix(), run.ID); err != nil {
		e.Fatal(err)
	}
	jobs, err := e.f.Store.Jobs(ctx, run.ID)
	if err != nil {
		e.Fatal(err)
	}
	id := jobs[0].ID
	if err := e.f.Logs.Append(id, []byte("output")); err != nil {
		e.Fatal(err)
	}
	if spec != "" {
		p := filepath.Join(e.f.ArtifactDir(id), "a")
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte("a"), 0o644),
			e.f.Store.AddArtifact(ctx, &store.Artifact{JobID: id, Name: "a", Path: p, Size: 1})); err != nil {
			e.Fatal(err)
		}
	}
	return id
}

func (e *retention) kept(id int64) (log, artifact bool) {
	b, _ := e.f.Logs.Read(id)
	_, err := os.Stat(filepath.Join(e.f.ArtifactDir(id), "a"))
	return len(b) > 0, err == nil
}

// TestLatestArtifactsStay: of each pipeline the latest successful run with
// artifacts, on the default branch and of the tags. Not its logs.
func TestLatestArtifactsStay(t *testing.T) {
	t.Parallel()

	e, _ := newRetention(t)
	const main, spec, ok = "refs/heads/main", `{}`, store.StatusSuccess
	type run struct {
		name, file, ref, status, spec string
		stays                         bool
	}
	runs := []run{
		{"older", "ci", main, ok, spec, false},
		{"latest", "ci", main, ok, spec, true},
		{"failed", "ci", main, store.StatusFailure, spec, false},
		{"branch", "ci", "refs/heads/x", ok, spec, false},
		{"pull request", "ci", "refs/pull/1/head", ok, spec, false},
		{"old tag", "ci", "refs/tags/v1", ok, spec, false},
		{"latest tag", "ci", "refs/tags/v2", ok, spec, true},
		{"other pipeline", "docs", main, ok, spec, true},
		{"without artifacts", "ci", main, ok, "", false},
	}
	ids := make([]int64, len(runs))
	for i, r := range runs {
		ids[i] = e.run(r.file, r.ref, r.status, 1000-i, r.spec)
	}
	if _, _, err := e.f.ExpireJobFiles(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i, r := range runs {
		if log, artifact := e.kept(ids[i]); log || artifact != r.stays {
			t.Errorf("%s: log %v, artifact %v; want false, %v", r.name, log, artifact, r.stays)
		}
	}
}

// TestKeepDays: the server, the repository and the job each can only shorten
// how long something is kept.
func TestKeepDays(t *testing.T) {
	t.Parallel()

	e, admin := newRetention(t)
	ctx := t.Context()
	f := e.f
	set := func(logs, artifacts int, want string) {
		t.Helper()
		r := *e.r
		r.KeepLogDays, r.KeepArtifactDays = logs, artifacts
		err := f.UpdateRepo(ctx, admin, &r)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%d, %d: %v, want %q", logs, artifacts, err, want)
		}
		if err == nil {
			if e.r, err = f.Store.RepoByID(ctx, r.ID); err != nil || e.r.KeepLogDays != logs || e.r.KeepArtifactDays != artifacts {
				t.Errorf("saved %+v, %v", e.r, err)
			}
		}
	}
	check := func(what string, id int64, log, artifact bool) {
		t.Helper()
		if _, _, err := f.ExpireJobFiles(ctx); err != nil {
			t.Fatal(err)
		}
		if l, a := e.kept(id); l != log || a != artifact {
			t.Errorf("%s: log %v, artifact %v; want %v, %v", what, l, a, log, artifact)
		}
	}
	run := func(days int, spec string) int64 { return e.run("ci", "refs/heads/x", store.StatusSuccess, days, spec) }

	set(-1, 0, "negative")
	set(0, 181, "keeps artifacts for 180 days")
	set(50, 10, "")
	check("repository, both", run(60, `{}`), false, false)
	check("repository, artifacts", run(20, `{}`), true, false)
	check("job", run(5, `{"keep_artifact_days":3}`), true, false)
	check("job wants longer", run(20, `{"keep_artifact_days":100}`), true, false)
	check("neither", run(5, `{"keep_artifact_days":100}`), true, true)

	// the server's own limit falls: other settings can still be changed
	f.Cfg.CI.KeepLogDays, f.Cfg.CI.KeepArtifactDays = 7, 0
	check("server", run(8, `{}`), false, true)
	r := *e.r
	r.Description = "x"
	if err := f.UpdateRepo(ctx, admin, &r); err != nil {
		t.Errorf("changing the description: %v", err)
	}
	set(50, 5000, "") // without a limit of the server
	set(0, 0, "")
	check("job only", run(5, `{"keep_artifact_days":3}`), true, false)
	check("nobody", run(5000, `{}`), false, true)

	writer, err := f.Store.CreateUser(ctx, "writer", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, e.r, "writer", "write"); err != nil {
		t.Fatal(err)
	}
	r.KeepArtifactDays = 1
	if err := f.UpdateRepo(ctx, writer, &r); !errors.Is(err, ErrForbidden) {
		t.Errorf("a writer changed it: %v", err)
	}
}

// TestInterruptedUploads: what a stopped server leaves of an upload goes, but
// nothing of one in progress.
func TestInterruptedUploads(t *testing.T) {
	t.Parallel()

	e, _ := newRetention(t)
	f := e.f
	id := e.run("ci", "refs/heads/x", store.StatusSuccess, 1, `{}`)
	if err := os.MkdirAll(f.Cfg.Path("lfs", "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]bool{ // stays?
		f.Cfg.Path("artifacts", ".upload-old"):   false,
		f.Cfg.Path("artifacts", ".upload-new"):   true,
		f.Cfg.Path("lfs", "tmp", "upload-old"):   false,
		f.Cfg.Path("lfs", "tmp", "upload-new"):   true,
		f.Cfg.Path("artifacts", "notes"):         true,
		filepath.Join(f.ArtifactDir(id), "gone"): false, // not in the database
		filepath.Join(f.ArtifactDir(id), "a"):    true,
	}
	for p := range files {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(p, "new") {
			at := time.Now().Add(-2 * time.Hour)
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { f.ExpireLoop(ctx); close(done) }()
	defer func() { stop(); <-done }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var wrong []string
		for p, stays := range files {
			if _, err := os.Stat(p); (err == nil) != stays {
				wrong = append(wrong, p)
			}
		}
		if len(wrong) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("wrong: %v", wrong)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestArtifactLimits: per file, job and repository, also if uploads that would
// fit alone arrive together.
func TestArtifactLimits(t *testing.T) {
	t.Parallel()

	e := newLoopEnv(t)
	f, ctx := e.f, t.Context()
	const mb = 1 << 20
	f.Cfg.CI.MaxArtifactMB, f.Cfg.CI.MaxJobArtifactsMB, f.Cfg.CI.MaxRepoArtifactsMB = 3, 5, 8
	save := func(job *store.Job, name string, size int, known bool, want string) {
		t.Helper()
		n := int64(-1)
		if known {
			n = int64(size)
		}
		_, err := f.SaveArtifact(ctx, job, name, false, bytes.NewReader(make([]byte, size)), n)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", name, err, want)
		}
	}
	use := func(count int, size int64) {
		t.Helper()
		u, err := f.ArtifactUsage(ctx, e.r)
		if err != nil || u != (ArtifactUsage{count, size, 8 * mb}) {
			t.Errorf("usage %+v, %v; want %d, %d", u, err, count, size)
		}
		if left, _ := filepath.Glob(f.Cfg.Path("artifacts", ".upload-*")); len(left) > 0 {
			t.Errorf("left: %v", left)
		}
	}
	_, one := e.start("one")
	for _, known := range []bool{true, false} {
		save(one, "big", 3*mb+1, known, "exceeds 3 MB")
	}
	save(one, "a", 3*mb, false, "")
	save(one, "a", 1, true, "already exists")
	save(one, "b", 2*mb+1, false, "those of one job can have 5 MB")
	save(one, "../b", 2*mb, true, "")
	save(one, "empty", 0, true, "")
	save(one, "c", 1, true, "those of one job can have 5 MB")
	use(3, 5*mb)

	_, two := e.start("two")
	var wg sync.WaitGroup
	var saved atomic.Int32
	for i := range 6 { // 2 MB each, 3 MB left
		wg.Go(func() {
			if _, err := f.SaveArtifact(ctx, two, fmt.Sprint(i), false, bytes.NewReader(make([]byte, 2*mb)), -1); err == nil {
				saved.Add(1)
			} else if !strings.Contains(err.Error(), "this repository's artifacts can have 8 MB") {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if saved.Load() != 1 {
		t.Errorf("%d of the parallel uploads were saved, want 1", saved.Load())
	}
	use(4, 7*mb)

	// 0 is no limit
	f.Cfg.CI.MaxJobArtifactsMB, f.Cfg.CI.MaxRepoArtifactsMB = 0, 0
	for i := range 3 {
		save(two, fmt.Sprint("more", i), 3*mb, true, "")
	}
	// for a job that isn't running any more nothing is saved
	if err := f.CI.JobFinished(ctx, one, store.StatusSuccess, 0); err != nil {
		t.Fatal(err)
	}
	save(one, "late", 1, true, "not found")
	if _, err := os.Stat(filepath.Join(f.ArtifactDir(one.ID), "late")); err == nil {
		t.Error("the file is there")
	}
}

func TestExpireOldAttemptArtifacts(t *testing.T) {
	t.Parallel()

	e := newLoopEnv(t)
	f, r, ctx := e.f, e.r, t.Context()
	f.Cfg.CI.KeepLogDays, f.Cfg.CI.KeepArtifactDays = 30, 7
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "p", File: ".frg.yml", Ref: "refs/heads/main"}, e.admin.ID, []store.NewJob{{Key: "build", Name: "build", Spec: "{}"}})
	if err != nil {
		t.Fatal(err)
	}
	js, _ := f.Store.Jobs(ctx, run.ID)
	first := e.assign(js[0].ID)
	f.Logs.Append(first.ID, []byte("attempt 1\n"))
	if _, err := f.SaveArtifact(ctx, first, "out.txt", false, strings.NewReader("v1"), 2); err != nil {
		t.Fatal(err)
	}
	if err := f.CI.JobFinished(ctx, first, store.StatusFailure, 1); err != nil {
		t.Fatal(err)
	}
	run, _ = f.Store.RunByID(ctx, run.ID)
	second, err := f.RetryJob(ctx, e.admin, r, run, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	second = e.assign(second.ID)
	f.Logs.Append(second.ID, []byte("attempt 2\n"))
	if _, err := f.SaveArtifact(ctx, second, "out.txt", false, strings.NewReader("v2"), 2); err != nil {
		t.Fatal(err)
	}
	if err := f.CI.JobFinished(ctx, second, store.StatusSuccess, 0); err != nil {
		t.Fatal(err)
	}
	// Backdate run finish by 10 days (> KeepArtifactDays=7, < KeepLogDays=30).
	old := time.Now().AddDate(0, 0, -10).Unix()
	db, err := sql.Open("sqlite", f.Cfg.Path("frg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE pipeline_runs SET finished_at=? WHERE id=?`, old, run.ID); err != nil {
		t.Fatal(err)
	}
	logs, arts, err := f.ExpireJobFiles(ctx)
	if err != nil || logs != 0 || arts != 1 {
		t.Fatalf("expired logs=%d arts=%d err=%v; want 0, 1", logs, arts, err)
	}
	// Old attempt's artifact expired; current attempt's artifact stayed (latest on default branch).
	if _, err := os.Stat(filepath.Join(f.ArtifactDir(first.ID), "out.txt")); !os.IsNotExist(err) {
		t.Errorf("archived attempt artifact kept: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(f.ArtifactDir(second.ID), "out.txt")); err != nil || string(b) != "v2" {
		t.Errorf("current attempt artifact lost: %q %v", b, err)
	}
	// Both logs are still within KeepLogDays.
	if b, _ := f.Logs.Read(first.ID); string(b) != "attempt 1\n" {
		t.Errorf("archived attempt log lost: %q", b)
	}
	if b, _ := f.Logs.Read(second.ID); string(b) != "attempt 2\n" {
		t.Errorf("current attempt log lost: %q", b)
	}
}
