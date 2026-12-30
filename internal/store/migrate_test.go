package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// at runs f with the migrations of an older or newer version.
func at(t *testing.T, ms []string, f func()) {
	t.Helper()
	all := migrations
	defer func() { migrations = all }()
	migrations = ms
	f()
}

func names(t *testing.T, dir string) (out []string) {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func oldDB(t *testing.T, path string, version int) {
	t.Helper()
	at(t, migrations[:version], func() {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := s.CreateUser(context.Background(), "alice", true, false); err != nil {
			t.Fatal(err)
		}
	})
}

func TestNewerDatabaseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frg.db")
	oldDB(t, path, len(migrations))
	at(t, migrations[:len(migrations)-1], func() {
		s, err := Open(path)
		if err == nil {
			s.Close()
			t.Fatal("opened a database of a newer version")
		}
		for _, want := range []string{path, fmt.Sprintf("version %d", len(migrations)+1), fmt.Sprintf("knows %d", len(migrations))} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q doesn't mention %q", err, want)
			}
		}
	})
	s, err := Open(path)
	if err != nil {
		t.Fatalf("the right version: %v", err)
	}
	s.Close()
	if n := names(t, filepath.Dir(path)); len(n) != 1 {
		t.Errorf("a new database and a refused one need no copy: %v", n)
	}
}

func TestCopyBeforeMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frg.db")
	last := len(migrations) - 1
	oldDB(t, path, last)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	bak := fmt.Sprintf("%s.schema-%d.bak", path, last)

	// a migration that fails: the copy is named, and the old version runs with it
	at(t, append(migrations[:last:last], "CREATE TABLE half (a); BROKEN"), func() {
		s, err := Open(path)
		if err == nil {
			s.Close()
			t.Fatal("the broken migration worked")
		}
		if !strings.Contains(err.Error(), bak) {
			t.Errorf("%q doesn't name the copy", err)
		}
	})
	fi, err := os.Stat(bak)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Errorf("the copy has mode %v", fi.Mode())
	}
	for _, p := range []string{path, bak} {
		at(t, migrations[:last], func() {
			s, err := Open(p)
			if err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			defer s.Close()
			if n, err := s.CountUsers(context.Background()); err != nil || n != 1 {
				t.Errorf("%s: %d users, %v", p, n, err)
			}
		})
	}

	// the next try works, and replaces the copy
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if n := names(t, filepath.Dir(path)); len(n) != 2 {
		t.Errorf("files: %v", n)
	}
}

// Without room for the copy nothing is migrated.
func TestNoCopyNoMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frg.db")
	last := len(migrations) - 1
	oldDB(t, path, last)
	// a directory in the way fails like a full disk does
	if err := os.MkdirAll(filepath.Join(fmt.Sprintf("%s.schema-%d.bak.tmp", path, last), "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("migrated without a copy")
	} else if !strings.Contains(err.Error(), "nothing was changed") {
		t.Error(err)
	}
	at(t, migrations[:last], func() {
		s, err := Open(path)
		if err != nil {
			t.Fatalf("the old version: %v", err)
		}
		s.Close()
	})
}

func TestMigration50BackfillsPackageRepoLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frg.db")
	ctx := context.Background()
	var frgID, apiID int64
	at(t, migrations[:49], func() {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		alice, err := s.CreateUser(ctx, "alice", true, false)
		if err != nil {
			t.Fatal(err)
		}
		r1, err := s.CreateRepo(ctx, alice.ID, "frg", "", false, 0, "")
		if err != nil {
			t.Fatal(err)
		}
		r2, err := s.CreateRepo(ctx, alice.ID, "api", "", false, 0, "")
		if err != nil {
			t.Fatal(err)
		}
		frgID, apiID = r1.ID, r2.ID
		for _, p := range []struct{ typ, name string }{
			{PkgContainer, "frg"},
			{PkgContainer, "frg/runner"},
			{PkgContainer, "standalone"},
			{PkgNPM, "@alice/api"},
		} {
			if _, err := s.db.ExecContext(ctx, `INSERT INTO packages(owner_id,type,name,created_at,updated_at) VALUES (?,?,?,?,?)`,
				alice.ID, p.typ, p.name, 1, 1); err != nil {
				t.Fatalf("insert %s/%s: %v", p.typ, p.name, err)
			}
		}
	})

	s, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade to latest: %v", err)
	}
	defer s.Close()
	alice, err := s.UserByName(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		typ, name string
		wantRepo  int64
	}{
		{PkgContainer, "frg", frgID},
		{PkgContainer, "frg/runner", frgID},
		{PkgContainer, "standalone", 0},
		{PkgNPM, "@alice/api", apiID},
	} {
		p, err := s.PackageByName(ctx, alice.ID, tc.typ, tc.name)
		if err != nil {
			t.Fatalf("PackageByName(%s, %s): %v", tc.typ, tc.name, err)
		}
		if p.RepoID != tc.wantRepo {
			t.Errorf("%s %s: RepoID = %d, want %d", tc.typ, tc.name, p.RepoID, tc.wantRepo)
		}
	}
}
