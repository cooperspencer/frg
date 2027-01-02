package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		// not with CreateRepo, which needs the columns of today
		for name, id := range map[string]*int64{"frg": &frgID, "api": &apiID} {
			if err := s.db.QueryRowContext(ctx, `INSERT INTO repos(owner_id,name,created_at,updated_at) VALUES (?,?,1,1) RETURNING id`, alice.ID, name).Scan(id); err != nil {
				t.Fatal(err)
			}
		}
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

func TestMigrationRejectsIncompleteHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frg.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM schema_migrations WHERE version=2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err == nil {
		s.Close()
		t.Fatal("gap in migration history accepted")
	}
	if !strings.Contains(err.Error(), "inconsistent migration history") {
		t.Fatal(err)
	}
}

func TestMigrationCredentialLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frg.db")
	ctx := t.Context()
	var uid, keyID int64
	var sess, code string
	early := time.Now().Add(time.Hour).Unix()
	at(t, migrations[:54], func() {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		u, err := s.CreateUser(ctx, "alice", true, false)
		if err != nil {
			t.Fatal(err)
		}
		uid = u.ID
		if err := s.AddSSHKey(ctx, uid, "test", "fp", "ssh-ed25519 test"); err != nil {
			t.Fatal(err)
		}
		keys, err := s.SSHKeys(ctx, uid)
		if err != nil || len(keys) != 1 {
			t.Fatal("missing key")
		}
		keyID = keys[0].ID
		sess, err = s.OpenWebSession(ctx, WebSignIn{UserID: uid, KeyID: keyID, Method: "ssh"})
		if err != nil {
			t.Fatal(err)
		}
		code, err = s.CreateWebLogin(ctx, keyID)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetSSHKeyAccess(ctx, uid, keyID, KeyAccessGit); err != nil {
			t.Fatal(err)
		}
		for name, exp := range map[string]int64{"never": 0, "short": early, "long": time.Now().AddDate(2, 0, 0).Unix()} {
			if _, err := s.db.Exec("INSERT INTO access_tokens(user_id,name,token_hash,created_at,expires_at) VALUES (?,?,?,?,?)", uid, name, HashToken(name), now(), exp); err != nil {
				t.Fatal(err)
			}
		}
	})
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetSSHKeyAccess(ctx, uid, keyID, KeyAccessFull); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UserByWebSession(ctx, sess); err == nil {
		t.Error("legacy session revived")
	}
	if _, _, err := s.RedeemWebLogin(ctx, code); err == nil {
		t.Error("legacy code revived")
	}
	tokens, err := s.AccessTokens(ctx, uid)
	if err != nil || len(tokens) != 3 {
		t.Fatalf("tokens: %d, err=%v", len(tokens), err)
	}
	for _, tok := range tokens {
		remain := time.Until(tok.ExpiresAt)
		switch tok.Name {
		case "never":
			if remain < 89*24*time.Hour || remain > 91*24*time.Hour {
				t.Error("legacy token lifetime", remain)
			}
		case "long":
			if remain < 364*24*time.Hour || remain > 367*24*time.Hour {
				t.Error("long token lifetime", remain)
			}
		case "short":
			if tok.ExpiresAt.Unix() != early {
				t.Error("short token expiry changed")
			}
		}
	}
}
