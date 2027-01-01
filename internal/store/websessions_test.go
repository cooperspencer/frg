package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestWebSessions(t *testing.T) {
	t.Parallel()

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
	redeem := func(c string) (string, error) {
		who, key, err := s.RedeemWebLogin(ctx, c)
		if err != nil {
			return "", err
		}
		return s.OpenWebSession(ctx, WebSignIn{UserID: who.ID, KeyID: key, Method: "ssh", UserAgent: "test"})
	}
	open := func(key int64) string {
		t.Helper()
		tok, err := redeem(code(key))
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
	tok, err := redeem(c)
	if err != nil || !valid(tok) {
		t.Fatalf("session: %v", err)
	}
	if _, err := redeem(c); !errors.Is(err, ErrNotFound) {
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
	if _, err := redeem(c); !errors.Is(err, ErrNotFound) {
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
	if _, err := redeem(c); !errors.Is(err, ErrNotFound) {
		t.Errorf("a git-only key could sign in: %v", err)
	}

	if err := s.SetSSHKeyAccess(ctx, u.ID, key, KeyAccessFull); err != nil {
		t.Fatal(err)
	}
	if valid(tok) {
		t.Fatal("a restored key resurrected a revoked session")
	}
	if _, err := redeem(c); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restored key accepted old login code: %v", err)
	}
	tok, c = open(key), code(key)
	if err := s.DeleteAllWebSessions(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if valid(tok) {
		t.Fatal("session survived revoke all")
	}
	if _, err := redeem(c); !errors.Is(err, ErrNotFound) {
		t.Fatal("code survived revoke all")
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

	// a key that changes while its owner is still signing in
	c = code(k3)
	who, id3, err := s.RedeemWebLogin(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	s.SetSSHKeyAccess(ctx, u.ID, k3, KeyAccessGit)
	if _, err := s.OpenWebSession(ctx, WebSignIn{UserID: who.ID, KeyID: id3}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a key that lost its access meanwhile: %v", err)
	}
	s.SetSSHKeyAccess(ctx, u.ID, k3, KeyAccessFull)
	other, _ := s.CreateUser(ctx, "bob", false, false)
	if _, err := s.OpenWebSession(ctx, WebSignIn{UserID: other.ID, KeyID: id3}); !errors.Is(err, ErrNotFound) {
		t.Errorf("someone else's key: %v", err)
	}
	if _, err := s.OpenWebSession(ctx, WebSignIn{UserID: u.ID}); err == nil {
		t.Error("a session without a key")
	}

	// passkeys: their sessions end with them
	if err := s.AddPasskey(ctx, u.ID, []byte("cred"), "phone", "{}"); err != nil {
		t.Fatal(err)
	}
	ps, _ := s.Passkeys(ctx, u.ID)
	if _, err := s.OpenWebSession(ctx, WebSignIn{UserID: other.ID, PasskeyID: ps[0].ID}); !errors.Is(err, ErrNotFound) {
		t.Errorf("someone else's passkey: %v", err)
	}
	pt, err := s.OpenWebSession(ctx, WebSignIn{UserID: u.ID, PasskeyID: ps[0].ID, Method: "passkey"})
	if err != nil || !valid(pt) {
		t.Fatalf("passkey session: %v", err)
	}
	if err := s.DeletePasskey(ctx, other.ID, ps[0].ID); !errors.Is(err, ErrNotFound) || !valid(pt) {
		t.Errorf("someone else removed the passkey: %v", err)
	}
	if err := s.DeletePasskey(ctx, u.ID, ps[0].ID); err != nil || valid(pt) {
		t.Errorf("after removing the passkey: %v, session %v", err, valid(pt))
	}
}
