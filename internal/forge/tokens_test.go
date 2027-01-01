package forge

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestGrantFrom(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ scopes, repos, want string }{
		{"*", "", "*"},
		{"code:read,issues:write", "", "code:read issues:write"},
		{"issues code:read admin", "a/b, c/*", "code:read issues:write admin"},
		{"code:read code:write", "", "code:write"},
		{"site-admin ci:read packages:none", "", "ci:read site-admin"},
	} {
		g, err := GrantFrom(c.scopes, c.repos)
		if err != nil || g.String() != c.want {
			t.Errorf("GrantFrom(%q): %v %q, want %q", c.scopes, err, g, c.want)
		}
	}
	for _, c := range []struct{ scopes, repos string }{
		{"", ""}, {"*:read", ""}, {"code:admin", ""}, {"admin:write", ""}, {"repo", ""}, {"code", "noslash"}, {"code", "a/b/c"}, {"code", "*/x"}, {"code", "a/x*"}, {"*", "a/b"},
	} {
		if _, err := GrantFrom(c.scopes, c.repos); err == nil {
			t.Errorf("GrantFrom(%q, %q) accepted", c.scopes, c.repos)
		}
	}

	g, _ := GrantFrom("code:read issues:write", "Alice/App bob/*")
	switch {
	case !g.Covers("alice", "app"), !g.Covers("bob", "x"), g.Covers("alice", "other"):
		t.Error("Covers")
	case g.CoversOwner("alice"), !g.CoversOwner("bob"):
		t.Error("CoversOwner")
	case !g.Allows(store.ScopeCode, store.AccessRead), g.Allows(store.ScopeCode, store.AccessWrite), g.Allows(store.ScopeAdmin, store.AccessAdmin), g.Allows(store.ScopeCI, store.AccessRead):
		t.Error("Allows")
	case g.Cap() != store.AccessWrite:
		t.Errorf("Cap %v", g.Cap())
	}
	if ro, _ := GrantFrom("ci:read", ""); ro.Cap() != store.AccessRead {
		t.Error("read-only cap")
	}
	if a, _ := GrantFrom("admin", ""); a.Cap() != store.AccessAdmin {
		t.Error("admin cap")
	}
	var none *store.Grant // SSH sessions: no limits
	if !none.Allows(store.ScopeSite, store.AccessAdmin) || !none.Covers("x", "y") || none.Cap() != store.AccessAdmin {
		t.Error("nil grant")
	}
	admin := &store.User{IsAdmin: true, Grant: g}
	if admin.SiteAdmin() {
		t.Error("an admin's token without site-admin acts as site admin")
	}
	admin.Grant = store.FullGrant()
	if !admin.SiteAdmin() {
		t.Error("full token of an admin")
	}
}

func TestParseExpiry(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"":           now.AddDate(0, 0, 90),
		"12h":        now.Add(12 * time.Hour),
		"30d":        now.AddDate(0, 0, 30),
		"90 days":    now.AddDate(0, 0, 90),
		"1 year":     now.AddDate(1, 0, 0),
		"6w":         now.AddDate(0, 0, 42),
		"2027-03-31": time.Date(2027, 3, 31, 23, 59, 59, 0, time.UTC),
	} {
		got, err := ParseExpiry(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("ParseExpiry(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"never", "0", "soon", "-3d", "3x", "d"} {
		if _, err := ParseExpiry(bad, now); err == nil {
			t.Errorf("ParseExpiry(%q) accepted", bad)
		}
	}
}

func TestRepoScopedTokenIsolation(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AnonymousRead = true
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	alice, _ := f.Store.CreateUser(ctx, "alice", false, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	aliceRepo, err := f.CreateRepo(ctx, alice, "alice", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	bobPublic, err := f.CreateRepo(ctx, bob, "bob", "open", "", false)
	if err != nil {
		t.Fatal(err)
	}
	sig := gitx.Signature{Name: "bob", Email: "bob@forge"}
	baseSHA, err := f.Git(bobPublic).WriteFiles(ctx, "main", map[string][]byte{"a.txt": []byte("hi\n")}, "init", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Git(bobPublic).UpdateRef(ctx, "refs/heads/feat", baseSHA, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Git(bobPublic).WriteFiles(ctx, "feat", map[string][]byte{"a.txt": []byte("v2\n")}, "feat", sig, baseSHA); err != nil {
		t.Fatal(err)
	}

	// Alice creates an issue on bob/open using her SSH identity (no token grant).
	aliceIssue, err := f.CreateIssue(ctx, alice, bobPublic, "authored by alice", "")
	if err != nil {
		t.Fatal(err)
	}
	board, err := f.Board(ctx, alice, bobPublic)
	if err != nil || len(board.Lanes) < 2 {
		t.Fatalf("board: %v", err)
	}

	// Token scoped ONLY to alice/app with issues:write + code:read.
	g, err := GrantFrom("issues:write code:read", "alice/app")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := f.CreateToken(ctx, alice, TokenSpec{Name: "scoped", Grant: g})
	if err != nil {
		t.Fatal(err)
	}
	scopedAlice, err := f.Store.UserByToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}

	// Even with AnonymousRead=true, a repo-scoped token must NOT mutate repos outside its allowlist.
	if _, err := f.CreateIssue(ctx, scopedAlice, bobPublic, "sneaky", ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("CreateIssue outside Grant.Repos: %v, want ErrForbidden", err)
	}
	if err := f.Comment(ctx, scopedAlice, bobPublic, aliceIssue, &store.Comment{Body: "sneaky"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("Comment outside Grant.Repos: %v, want ErrForbidden", err)
	}
	if _, err := f.OpenPR(ctx, scopedAlice, bobPublic, "main", bobPublic, "feat", "sneaky", ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("OpenPR outside Grant.Repos: %v, want ErrForbidden", err)
	}
	if err := f.EditIssue(ctx, scopedAlice, bobPublic, aliceIssue); !errors.Is(err, ErrForbidden) {
		t.Errorf("EditIssue outside Grant.Repos: %v, want ErrForbidden", err)
	}
	if err := f.SetIssueState(ctx, scopedAlice, bobPublic, aliceIssue, "closed"); !errors.Is(err, ErrForbidden) {
		t.Errorf("SetIssueState outside Grant.Repos: %v, want ErrForbidden", err)
	}
	if err := f.MoveCard(ctx, scopedAlice, bobPublic, aliceIssue, board.Lanes[1].Column.ID, 0); !errors.Is(err, ErrForbidden) {
		t.Errorf("MoveCard outside Grant.Repos: %v, want ErrForbidden", err)
	}

	// With AnonymousRead=true, reading bob/open is allowed (same as anonymous).
	if acc := f.AccessLevel(ctx, scopedAlice, bobPublic); acc != store.AccessRead {
		t.Errorf("AnonymousRead=true AccessLevel(bob/open) = %v, want read", acc)
	}

	// With AnonymousRead=false, a repo-scoped token must NOT read non-private repos outside Grant.Repos.
	f.Cfg.AnonymousRead = false
	if acc := f.AccessLevel(ctx, scopedAlice, bobPublic); acc != store.AccessNone {
		t.Errorf("AnonymousRead=false AccessLevel(bob/open) = %v, want none", acc)
	}
	if _, _, err := f.ResolveRepo(ctx, scopedAlice, "bob/open", store.AccessRead); !errors.Is(err, ErrNotFound) {
		t.Errorf("AnonymousRead=false ResolveRepo(bob/open) = %v, want ErrNotFound", err)
	}
	if acc := f.AccessLevel(ctx, scopedAlice, aliceRepo); acc != store.AccessWrite {
		t.Errorf("AnonymousRead=false AccessLevel(alice/app) = %v, want write", acc)
	}
	vis, err := f.VisibleRepos(ctx, scopedAlice)
	if err != nil || len(vis) != 1 || vis[0].FullName() != "alice/app" {
		t.Errorf("AnonymousRead=false VisibleRepos = %v (err=%v), want only [alice/app]", vis, err)
	}
	if res, err := f.SearchCode(ctx, scopedAlice, nil, CodeQuery{Text: "hi"}); err != nil || len(res.Matches) != 0 {
		t.Errorf("AnonymousRead=false SearchCode leaked bob/open: %+v err=%v", res, err)
	}
}

func TestServiceMutationsEnforceTheirOwnScope(t *testing.T) {
	t.Parallel()
	f, owner, r := pushForge(t)
	ctx := t.Context()
	org, err := f.CreateOrg(ctx, owner, "team")
	if err != nil {
		t.Fatal(err)
	}
	actor := *owner
	actor.Grant, err = GrantFrom("packages:write code:read", "")
	if err != nil {
		t.Fatal(err)
	}
	if f.CanManageOrg(ctx, &actor, org) || f.CanManageOwnerSecrets(ctx, &actor, owner) {
		t.Fatal("package grant managed account settings")
	}
	_, issueErr := f.CreateIssue(ctx, &actor, r, "x", "")
	_, ciErr := f.TriggerManual(ctx, &actor, r, "main", "")
	_, pushErr := f.BeginPush(ctx, &actor, r, false)
	_, runnerErr := f.CreateOrgRunner(ctx, &actor, org, "agent", nil, false)
	_, repoErr := f.CreateRepo(ctx, &actor, "", "wrong", "", true)
	for name, err := range map[string]error{"issue": issueErr, "ci": ciErr, "push": pushErr, "runner": runnerErr, "repo": repoErr,
		"branch": f.CreateBranch(ctx, &actor, r, "topic", "main"), "secret": f.SetOwnerSecret(ctx, &actor, org, "A", "secret", nil),
		"sessions": f.RevokeUserSessions(ctx, &actor, owner), "tokens": f.RevokeUserTokens(ctx, &actor, owner),
		"key": f.SetKeyAccess(ctx, &actor, 1, "git")} {
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
