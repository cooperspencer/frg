package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Sessions of the web UI. Only hashes of codes and session tokens are stored.

const (
	WebLoginTTL    = 5 * time.Minute     // a one-time code
	WebSessionIdle = 14 * 24 * time.Hour // a session nobody uses
	WebSessionMax  = 60 * 24 * time.Hour // any session
)

type WebSession struct {
	ID        int64
	Method    string // see WebSignIn
	KeyTitle  string // the SSH key it belongs to
	Passkey   string // the passkey it belongs to
	UserAgent string
	CreatedAt time.Time
	LastSeen  time.Time
}

// With says what a session was opened with, "" if there is nothing to say.
func (w WebSession) With() string {
	var parts []string
	if w.KeyTitle != "" {
		parts = append(parts, "key "+w.KeyTitle)
	} else if strings.HasPrefix(w.Method, "ssh") {
		parts = append(parts, "an SSH key")
	} else if prov, ok := strings.CutPrefix(w.Method, "oidc:"); ok {
		parts = append(parts, "OIDC ("+prov+")")
	} else if w.Method == "ldap" || strings.HasPrefix(w.Method, "ldap+") {
		parts = append(parts, "LDAP")
	}
	if w.Passkey != "" {
		parts = append(parts, "passkey "+w.Passkey)
	}
	switch w.Method {
	case "ssh+app", "ldap+app":
		parts = append(parts, "an app code")
	case "ssh+recovery", "ldap+recovery":
		parts = append(parts, "a recovery code")
	}
	return strings.Join(parts, " and ")
}

// webKeyOK: only keys with full access may use the web UI, as with the TUI.
const webKeyOK = `(k.access='' OR k.access='full')`

// CreateWebLogin returns a one-time code that signs in the owner of an SSH key.
func (s *Store) CreateWebLogin(ctx context.Context, keyID int64) (string, error) {
	code, hash := RandomToken("")
	s.db.ExecContext(ctx, `DELETE FROM web_logins WHERE expires_at<?`, now())
	res, err := s.db.ExecContext(ctx, `INSERT INTO web_logins(code_hash,ssh_key_id,expires_at)
		SELECT ?,k.id,? FROM ssh_keys k JOIN users u ON u.id=k.user_id
		WHERE u.suspended=0 AND k.id=? AND `+webKeyOK, hash, time.Now().Add(WebLoginTTL).Unix(), keyID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", ErrNotFound
	}
	return code, nil
}

// WebLoginUser says who a code signs in, without using it up.
func (s *Store) WebLoginUser(ctx context.Context, code string) (*User, error) {
	var id int64
	err := s.read.QueryRowContext(ctx, `SELECT k.user_id FROM web_logins l JOIN ssh_keys k ON k.id=l.ssh_key_id
		WHERE l.code_hash=? AND l.expires_at>=? AND `+webKeyOK, HashToken(code), now()).Scan(&id)
	if err != nil {
		return nil, notFound(err)
	}
	u, err := s.UserByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if u.Suspended {
		return nil, ErrAccountSuspended
	}
	return u, nil
}

// RedeemWebLogin uses up a code and returns whose it was and the SSH key it
// belongs to. Whether that is enough to sign in is up to the caller.
func (s *Store) RedeemWebLogin(ctx context.Context, code string) (u *User, keyID int64, err error) {
	// deleting it at once makes sure that of two requests only one gets it
	err = s.db.QueryRowContext(ctx, `DELETE FROM web_logins WHERE code_hash=? AND expires_at>=? RETURNING ssh_key_id`, HashToken(code), now()).Scan(&keyID)
	if err != nil {
		return nil, 0, notFound(err)
	}
	var uid int64
	if err := s.read.QueryRowContext(ctx, `SELECT k.user_id FROM ssh_keys k WHERE k.id=? AND `+webKeyOK, keyID).Scan(&uid); err != nil {
		return nil, 0, notFound(err)
	}
	u, err = s.UserByID(ctx, uid)
	if err != nil {
		return nil, 0, err
	}
	if u.Suspended {
		return nil, 0, ErrAccountSuspended
	}
	return u, keyID, nil
}

// WebSignIn is what a session is opened with. It ends with the SSH key,
// passkey or external identity used, 0 for none.
type WebSignIn struct {
	UserID, KeyID, PasskeyID, ExternalID int64
	Method                               string // ssh, passkey, ssh+passkey, ssh+app, ssh+recovery, oidc:<provider>, ldap, ldap+...
	UserAgent                            string
}

// OpenWebSession returns the session's secret, which goes into the browser's
// cookie. The keys are checked again: signing in can take a few minutes.
func (s *Store) OpenWebSession(ctx context.Context, in WebSignIn) (string, error) {
	if in.KeyID == 0 && in.PasskeyID == 0 && in.ExternalID == 0 {
		return "", errors.New("a session needs a key")
	}
	if len(in.UserAgent) > 300 {
		in.UserAgent = in.UserAgent[:300]
	}
	token, hash := RandomToken("fgw_")
	res, err := s.db.ExecContext(ctx, `INSERT INTO web_sessions(token_hash,user_id,ssh_key_id,passkey_id,external_id,method,user_agent,created_at,last_seen,verified_at)
		SELECT ?, u.id, NULLIF(?,0), NULLIF(?,0), NULLIF(?,0), ?, ?, ?, ?, ? FROM users u WHERE u.id=? AND u.suspended=0
		AND (?=0 OR EXISTS (SELECT 1 FROM ssh_keys k WHERE k.id=? AND k.user_id=u.id AND `+webKeyOK+`))
		AND (?=0 OR EXISTS (SELECT 1 FROM passkeys p WHERE p.id=? AND p.user_id=u.id))
		AND (?=0 OR EXISTS (SELECT 1 FROM external_identities e WHERE e.id=? AND e.user_id=u.id))`,
		hash, in.KeyID, in.PasskeyID, in.ExternalID, in.Method, in.UserAgent, now(), now(), now(), in.UserID,
		in.KeyID, in.KeyID, in.PasskeyID, in.PasskeyID, in.ExternalID, in.ExternalID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", ErrNotFound
	}
	return token, nil
}

// WebSessionVerified is when a session last proved who uses it: when it was
// signed in to, or when it was asked for the second factor again.
func (s *Store) WebSessionVerified(ctx context.Context, id int64) (time.Time, error) {
	var t int64
	err := s.read.QueryRowContext(ctx, `SELECT verified_at FROM web_sessions WHERE id=?`, id).Scan(&t)
	return time.Unix(t, 0), notFound(err)
}

func (s *Store) VerifyWebSession(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE web_sessions SET verified_at=? WHERE id=?`, now(), id)
	return err
}

// DeleteOtherWebSessions signs a user out everywhere but in one session.
func (s *Store) DeleteOtherWebSessions(ctx context.Context, userID, keep int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE user_id=? AND id<>?`, userID, keep)
	return err
}

// UserByWebSession returns who a session belongs to, and its id.
func (s *Store) UserByWebSession(ctx context.Context, token string) (*User, int64, error) {
	var id, seen int64
	t := time.Now()
	u, err := scanUser(s.read.QueryRowContext(ctx, `SELECT `+authUserCols+`,s.id,s.last_seen FROM web_sessions s
		JOIN users u ON u.id=s.user_id
		LEFT JOIN ssh_keys k ON k.id=s.ssh_key_id AND k.user_id=u.id
		WHERE s.token_hash=? AND s.last_seen>=? AND s.created_at>=? AND (s.ssh_key_id IS NULL OR `+webKeyOK+`)`,
		HashToken(token), t.Add(-WebSessionIdle).Unix(), t.Add(-WebSessionMax).Unix()), &id, &seen)
	if err != nil {
		return nil, 0, err
	}
	if u.Suspended || u.IsOrg {
		return nil, 0, ErrNotFound
	}
	if t.Unix()-seen > 600 { // not on every request
		s.db.ExecContext(ctx, `UPDATE web_sessions SET last_seen=? WHERE id=?`, t.Unix(), id)
	}
	return u, id, nil
}

// WebSessions lists a user's open sessions, the last used first.
func (s *Store) WebSessions(ctx context.Context, userID int64) ([]WebSession, error) {
	t := time.Now()
	s.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE last_seen<? OR created_at<?`, t.Add(-WebSessionIdle).Unix(), t.Add(-WebSessionMax).Unix())
	rows, err := s.read.QueryContext(ctx, `SELECT s.id, s.method, COALESCE(k.title,''), COALESCE(p.name,''), s.user_agent, s.created_at, s.last_seen
		FROM web_sessions s LEFT JOIN ssh_keys k ON k.id=s.ssh_key_id LEFT JOIN passkeys p ON p.id=s.passkey_id WHERE s.user_id=? ORDER BY s.last_seen DESC, s.id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebSession
	for rows.Next() {
		var w WebSession
		var c, l int64
		if err := rows.Scan(&w.ID, &w.Method, &w.KeyTitle, &w.Passkey, &w.UserAgent, &c, &l); err != nil {
			return nil, err
		}
		w.CreatedAt, w.LastSeen = time.Unix(c, 0), time.Unix(l, 0)
		out = append(out, w)
	}
	return out, rows.Err()
}

// DeleteWebSession signs a session of the user out.
func (s *Store) DeleteWebSession(ctx context.Context, userID, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE id=? AND user_id=?`, id, userID)
	return err
}
