package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestInstallDefaults: only a database that this version creates gets limits.
// One from any older version has none after the upgrade, or its files would be
// deleted.
func TestInstallDefaults(t *testing.T) {
	ctx := context.Background()
	check := func(what, path string, limits bool) {
		t.Helper()
		for range 2 { // also after a restart
			s, err := Open(path)
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			for name, want := range installDefaults {
				if !limits {
					want = 0
				}
				if v, err := s.InstallDefault(ctx, name); err != nil || v != want {
					t.Errorf("%s: %s is %d, %v; want %d", what, name, v, err, want)
				}
			}
			s.Close()
		}
	}
	check("new", filepath.Join(t.TempDir(), "frg.db"), true)
	for v := 1; v < settingsVersion; v++ {
		path := filepath.Join(t.TempDir(), "frg.db")
		at(t, migrations[:v], func() {
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			s.Close()
		})
		check("upgraded", path, false)
	}
}

// TestArtifactsGetRepo: artifacts from before the upgrade count too.
func TestArtifactsGetRepo(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "frg.db")
	at(t, migrations[:settingsVersion-1], func() {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	})
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id,name,created_at) VALUES (1,'u',0)`,
		`INSERT INTO repos(id,owner_id,name,created_at,updated_at) VALUES (1,1,'a',0,0), (2,1,'b',0,0)`,
		`INSERT INTO pipeline_runs(id,repo_id,number,pipeline,file,trigger,ref,sha,status,created_at) VALUES (1,1,1,'p','f','push','r','s','success',0), (2,2,1,'p','f','push','r','s','success',0)`,
		`INSERT INTO jobs(id,run_id,key,name,spec,status) VALUES (1,1,'j','j','{}','success'), (2,1,'k','k','{}','success'), (3,2,'j','j','{}','success')`,
		`INSERT INTO artifacts(job_id,name,size,path,created_at) VALUES (1,'x',10,'',0), (2,'y',20,'',0), (3,'z',40,'',0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddArtifact(ctx, &Artifact{JobID: 2, Name: "new", Size: 5}); err != nil {
		t.Fatal(err)
	}
	if u, err := s.ArtifactUse(ctx, 1, 2); err != nil || u != (ArtifactUse{3, 2, 35, 25}) {
		t.Errorf("first repository: %+v, %v", u, err)
	}
	if u, err := s.ArtifactUse(ctx, 2, 1); err != nil || u != (ArtifactUse{1, 0, 40, 0}) {
		t.Errorf("second repository: %+v, %v", u, err)
	}
}
