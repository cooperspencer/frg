package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestWebSessions(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "frg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u, err := s.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	addKey := func(fp string) int64 {
		t.Helper()
		if err := s.AddSSHKey(ctx, u.ID, fp, fp, "ssh-ed25519 "+fp); err != nil {
			t.Fatal(err)
		}
		ks, err := s.SSHKeys(ctx, u.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range ks {
			if k.Fingerprint == fp {
				return k.ID
			}
		}
		t.Fatal("no key")
		return 0
	}
	code := func(key int64) string {
		t.Helper()
		c, err := s.CreateWebLogin(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	open := func(key int64) string {
		t.Helper()
		tok, err := s.RedeemWebLogin(ctx, code(key), "test")
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	valid := func(tok string) bool {
		t.Helper()
		got, _, err := s.UserByWebSession(ctx, tok)
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		return err == nil && got.ID == u.ID
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	key := addKey("one")

	// a code can be looked at often and used once
	c := code(key)
	for range 2 {
		if got, err := s.WebLoginUser(ctx, c); err != nil || got.ID != u.ID {
			t.Fatalf("code: %v %v", got, err)
		}
	}
	tok, err := s.RedeemWebLogin(ctx, c, "test")
	if err != nil || !valid(tok) {
		t.Fatalf("session: %v", err)
	}
	if _, err := s.RedeemWebLogin(ctx, c, "test"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a code worked twice: %v", err)
	}
	if valid("") || valid(c) || valid(HashToken(tok)) {
		t.Error("something other than the session's token was accepted")
	}

	c = code(key)
	exec(`UPDATE web_logins SET expires_at=?`, time.Now().Add(-time.Second).Unix())
	if _, err := s.WebLoginUser(ctx, c); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired code: %v", err)
	}
	if _, err := s.RedeemWebLogin(ctx, c, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired code: %v", err)
	}

	// time limits
	exec(`UPDATE web_sessions SET last_seen=?`, time.Now().Add(-WebSessionIdle-time.Minute).Unix())
	if valid(tok) {
		t.Error("an idle session is still open")
	}
	tok = open(key)
	exec(`UPDATE web_sessions SET created_at=?`, time.Now().Add(-WebSessionMax-time.Minute).Unix())
	if valid(tok) {
		t.Error("a session outlived its maximum age")
	}

	// a key that loses full access takes its sessions and codes with it
	tok, c = open(key), code(key)
	if err := s.SetSSHKeyAccess(ctx, u.ID, key, KeyAccessGit); err != nil {
		t.Fatal(err)
	}
	if valid(tok) {
		t.Error("a git-only key still has a session")
	}
	if _, err := s.RedeemWebLogin(ctx, c, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("a git-only key could sign in: %v", err)
	}

	// so does a key that is removed, but not the other keys' sessions
	k2 := addKey("two")
	gone, k3 := open(k2), addKey("three")
	stays := open(k3)
	if err := s.DeleteSSHKey(ctx, u.ID, k2); err != nil {
		t.Fatal(err)
	}
	if valid(gone) || !valid(stays) {
		t.Errorf("after removing a key: its session %v, another %v", valid(gone), valid(stays))
	}

	// others can't end a session
	_, id, _ := s.UserByWebSession(ctx, stays)
	s.DeleteWebSession(ctx, u.ID+1, id)
	if !valid(stays) {
		t.Error("another user ended the session")
	}
	s.DeleteWebSession(ctx, u.ID, id)
	if valid(stays) {
		t.Error("the session is still open")
	}
}
