package store

import (
	"context"
	"path/filepath"
	"testing"
)

// TestJobIDsNotReused: also in databases from before migration 18, whose
// jobs and artifacts are kept.
func TestJobIDsNotReused(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "frg.db")
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:17]
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	newJob := func(repo string) (repoID, jobID int64) {
		t.Helper()
		r, err := s.CreateRepo(ctx, u.ID, repo, "", false, 0, "main")
		if err != nil {
			t.Fatal(err)
		}
		// not CreateRun, which needs the columns of later migrations
		res, err := s.db.Exec(`INSERT INTO pipeline_runs(repo_id,number,pipeline,file,trigger,ref,sha,status,created_at) VALUES (?,1,'p','','','','',?,0)`, r.ID, StatusPending)
		if err != nil {
			t.Fatal(err)
		}
		run, _ := res.LastInsertId()
		if res, err = s.db.Exec(`INSERT INTO jobs(run_id,key,name,spec,needs,labels,status) VALUES (?,'a','a','{}','','x',?)`, run, StatusQueued); err != nil {
			t.Fatal(err)
		}
		jobID, _ = res.LastInsertId()
		return r.ID, jobID
	}
	_, first := newJob("one")
	art := &Artifact{JobID: first, Name: "f", Path: "p"}
	if err := s.AddArtifact(ctx, art); err != nil {
		t.Fatal(err)
	}
	s.Close()

	migrations = all
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if j, err := s.JobByID(ctx, first); err != nil || j.Key != "a" || j.Status != StatusQueued || len(j.Labels) != 1 {
		t.Errorf("job after the migration: %+v, %v", j, err)
	}
	if a, err := s.ArtifactByID(ctx, art.ID); err != nil || a.JobID != first {
		t.Errorf("artifact after the migration: %+v, %v", a, err)
	}
	two, second := newJob("two")
	if err := s.DeleteRepo(ctx, two); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JobByID(ctx, second); err != ErrNotFound {
		t.Errorf("deleting a repository keeps its jobs: %v", err)
	}
	if _, third := newJob("three"); third <= second {
		t.Errorf("job id %d after deleted job %d", third, second)
	}
	if err := s.ReserveJobIDs(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveJobIDs(ctx, 5); err != nil { // never goes back
		t.Fatal(err)
	}
	if _, id := newJob("four"); id != 101 {
		t.Errorf("job id %d after reserving up to 100", id)
	}
}

func TestReserveJobIDsEmpty(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "frg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for range 2 {
		if err := s.ReserveJobIDs(ctx, 7); err != nil {
			t.Fatal(err)
		}
	}
	var n, seq int
	if err := s.db.QueryRow(`SELECT COUNT(*), MAX(seq) FROM sqlite_sequence WHERE name='jobs'`).Scan(&n, &seq); err != nil || n != 1 || seq != 7 {
		t.Errorf("%d rows, seq %d, %v", n, seq, err)
	}
}
