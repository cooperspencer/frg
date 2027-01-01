package protect

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestSecurityCheckPushBlocksDisallowedInternalRefs(t *testing.T) {
	t.Parallel()

	ff := func(old, new string) bool { return true }
	// Even with ZERO protection rules and admin access, refs/replace/*,
	// refs/pull/*, and HEAD must be unconditionally rejected.
	for _, ref := range []string{
		"refs/replace/deadbeef",
		"refs/replace",
		"refs/REPLACE/deadbeef",
		"refs/pull/1/head",
		"refs/pull/1/merge",
		"refs/PULL/1/head",
		"HEAD",
		"head",
	} {
		if err := CheckPush(nil, PushAdmin, Update{Old: ZeroSHA, New: "abc123", Ref: ref}, ff); err == nil {
			t.Errorf("CheckPush allowed disallowed ref %q with empty rules", ref)
		}
	}
}

func TestSecurityCheckPushCaseFoldMatchesProtectedBranchesAndTags(t *testing.T) {
	t.Parallel()

	ff := func(old, new string) bool { return true }
	rules := []Rule{
		{Pattern: "main", Push: PushNone},
		{Pattern: "refs/tags/v*", Push: PushWrite, AllowForce: false, AllowDelete: false},
	}
	if err := CheckPushFold(rules, PushWrite, Update{Old: ZeroSHA, New: "abc", Ref: "refs/heads/MAIN"}, ff, true); err == nil {
		t.Fatal("CheckPushFold(caseFold=true) allowed push to refs/heads/MAIN when main is protected")
	}
	if err := CheckPushFold(rules, PushWrite, Update{Old: "aaa", New: ZeroSHA, Ref: "refs/tags/V1.0"}, ff, true); err == nil {
		t.Fatal("CheckPushFold(caseFold=true) allowed deleting refs/tags/V1.0 when refs/tags/v* is protected")
	}
}

func TestSecurityLivePreReceiveDetectsSuspensionRevocationMirrorAndNewRules(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "live.db")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	schema := `
	CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT, is_admin INTEGER DEFAULT 0, suspended INTEGER DEFAULT 0);
	CREATE TABLE repos (id INTEGER PRIMARY KEY, owner_id INTEGER, name TEXT);
	CREATE TABLE mirrors (id INTEGER PRIMARY KEY, repo_id INTEGER, direction TEXT);
	CREATE TABLE org_members (org_id INTEGER, user_id INTEGER, role TEXT);
	CREATE TABLE collaborators (repo_id INTEGER, user_id INTEGER, role TEXT);
	CREATE TABLE branch_protections (
		repo_id INTEGER, pattern TEXT, push TEXT, allow_force INTEGER, allow_delete INTEGER,
		approvals INTEGER, checks TEXT, block_changes INTEGER, admin_bypass INTEGER,
		require_signed INTEGER, merge_result INTEGER
	);
	INSERT INTO users(id, name, is_admin, suspended) VALUES (1, 'owner', 0, 0), (2, 'bob', 0, 0);
	INSERT INTO repos(id, owner_id, name) VALUES (10, 1, 'app');
	INSERT INTO collaborators(repo_id, user_id, role) VALUES (10, 2, 'write');
	`
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}

	// 1. Valid collaborator before any revocation -> allowed.
	rules, access, err := loadLivePushState(dbPath, 10, 2, true, pushCredential{})
	if err != nil || access != PushWrite || len(rules) != 0 {
		t.Fatalf("initial live state: rules=%v access=%q err=%v", rules, access, err)
	}

	// 2. Protection rule added after push started -> picked up live.
	if _, err := db.Exec(`INSERT INTO branch_protections VALUES (10,'main','none',0,0,1,'',0,0,0,0)`); err != nil {
		t.Fatal(err)
	}
	rules, _, err = loadLivePushState(dbPath, 10, 2, true, pushCredential{})
	if err != nil || len(rules) != 1 || rules[0].Pattern != "main" {
		t.Fatalf("expected live rule reload, got rules=%+v err=%v", rules, err)
	}

	// 3. Collaborator suspended mid-push -> rejected!
	if _, err := db.Exec(`UPDATE users SET suspended=1 WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadLivePushState(dbPath, 10, 2, true, pushCredential{}); err == nil || !strings.Contains(err.Error(), "suspended") {
		t.Fatalf("expected suspended rejection, got %v", err)
	}

	// 4. Unsuspend but revoke collaborator write access -> rejected!
	if _, err := db.Exec(`UPDATE users SET suspended=0 WHERE id=2; UPDATE collaborators SET role='read' WHERE repo_id=10 AND user_id=2`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadLivePushState(dbPath, 10, 2, true, pushCredential{}); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("expected revoked access rejection, got %v", err)
	}

	// Being a site administrator does not confer site scope on a restricted
	// token after its separate collaborator access disappears.
	if _, err := db.Exec(`UPDATE users SET is_admin=1 WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadLivePushState(dbPath, 10, 2, false, pushCredential{}); err == nil {
		t.Fatal("site-wide access added to scoped credential")
	}
	if _, access, err := loadLivePushState(dbPath, 10, 2, true, pushCredential{siteAdmin: true}); err != nil || access != PushAdmin {
		t.Fatalf("site administrator denied: %v", err)
	}

	// 5. Repo turned into pull mirror mid-push -> rejected even for owner!
	if _, err := db.Exec(`INSERT INTO mirrors(id, repo_id, direction) VALUES (1, 10, 'pull')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadLivePushState(dbPath, 10, 1, true, pushCredential{}); err == nil || !strings.Contains(err.Error(), "mirror") {
		t.Fatalf("expected mirror rejection, got %v", err)
	}

	// 6. Verify RunHook fails closed when live DB check fails.
	t.Setenv(EnvDB, dbPath)
	t.Setenv(EnvRepoID, "10")
	t.Setenv(EnvActorID, "1")
	t.Setenv(EnvGrantAdmin, "1")
	var stderr bytes.Buffer
	if code := RunHook(strings.NewReader(ZeroSHA+" abcdef1234567890abcdef1234567890abcdef12 refs/heads/dev\n"), &stderr); code == 0 {
		t.Fatalf("RunHook unexpectedly succeeded on mirror repo: stderr=%q", stderr.String())
	}

	// 7. Whether it is a mirror can't be found out -> rejected.
	if _, err := db.Exec(`DROP TABLE mirrors`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadLivePushState(dbPath, 10, 1, true, pushCredential{}); err == nil {
		t.Fatal("a push goes on although the mirror check failed")
	}
}

func TestHookRejectsIncompleteUpdateLists(t *testing.T) {
	t.Setenv("GIT_DIR", t.TempDir())
	t.Setenv(EnvRules, `[{"pattern":"*","push":"none"}]`)
	t.Setenv(EnvAccess, PushWrite)
	for _, input := range []string{"a b refs/heads/one\u2003two\n", "a b\n", "a b refs/notes/" + strings.Repeat("x", 70000) + "\na b refs/heads/main\n", strings.Repeat("a b refs/notes/n\n", 4097)} {
		var stderr bytes.Buffer
		if RunHook(strings.NewReader(input), &stderr) == 0 {
			t.Errorf("accepted unchecked updates of size %d", len(input))
		}
	}
	for _, ref := range []string{"refs/HEADS/main", "refs/Tags/v1"} {
		if CheckPushFold(nil, PushWrite, Update{Ref: ref}, nil, true) == nil {
			t.Errorf("accepted alias %s", ref)
		}
	}
}
