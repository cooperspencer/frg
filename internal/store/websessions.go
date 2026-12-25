package store

import (
	"context"
	"database/sql"
	"errors"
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
	Method    string // how it was opened: ssh
	KeyTitle  string // the SSH key it belongs to
	UserAgent string
	CreatedAt time.Time
	LastSeen  time.Time
}

// webKeyOK: only keys with full access may use the web UI, as with the TUI.
const webKeyOK = `(k.access='' OR k.access='full')`

// CreateWebLogin returns a one-time code that signs in the owner of an SSH key.
func (s *Store) CreateWebLogin(ctx context.Context, keyID int64) (string, error) {
	code, hash := RandomToken("")
	s.db.ExecContext(ctx, `DELETE FROM web_logins WHERE expires_at<?`, now())
	_, err := s.db.ExecContext(ctx, `INSERT INTO web_logins(code_hash,ssh_key_id,expires_at) VALUES (?,?,?)`,
		hash, keyID, time.Now().Add(WebLoginTTL).Unix())
	return code, err
}

// WebLoginUser says who a code signs in, without using it up.
func (s *Store) WebLoginUser(ctx context.Context, code string) (*User, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT k.user_id FROM web_logins l JOIN ssh_keys k ON k.id=l.ssh_key_id
		WHERE l.code_hash=? AND l.expires_at>=? AND `+webKeyOK, HashToken(code), now()).Scan(&id)
	if err != nil {
		return nil, notFound(err)
	}
	return s.UserByID(ctx, id)
}

// RedeemWebLogin uses up a code and opens a session. It returns the session's
// secret, which goes into the browser's cookie.
func (s *Store) RedeemWebLogin(ctx context.Context, code, userAgent string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var keyID int64
	// deleting first makes sure that of two requests only one gets a session
	err = tx.QueryRowContext(ctx, `DELETE FROM web_logins WHERE code_hash=? AND expires_at>=? RETURNING ssh_key_id`, HashToken(code), now()).Scan(&keyID)
	if err != nil {
		return "", notFound(err)
	}
	if len(userAgent) > 300 {
		userAgent = userAgent[:300]
	}
	token, hash := RandomToken("fgw_")
	res, err := tx.ExecContext(ctx, `INSERT INTO web_sessions(token_hash,user_id,ssh_key_id,method,user_agent,created_at,last_seen)
		SELECT ?, k.user_id, k.id, 'ssh', ?, ?, ? FROM ssh_keys k WHERE k.id=? AND `+webKeyOK, hash, userAgent, now(), now(), keyID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", ErrNotFound
	}
	return token, tx.Commit()
}

// UserByWebSession returns who a session belongs to, and its id.
func (s *Store) UserByWebSession(ctx context.Context, token string) (*User, int64, error) {
	var id, uid, seen int64
	t := time.Now()
	err := s.db.QueryRowContext(ctx, `SELECT s.id, s.user_id, s.last_seen FROM web_sessions s LEFT JOIN ssh_keys k ON k.id=s.ssh_key_id
		WHERE s.token_hash=? AND s.last_seen>=? AND s.created_at>=? AND (s.ssh_key_id IS NULL OR `+webKeyOK+`)`,
		HashToken(token), t.Add(-WebSessionIdle).Unix(), t.Add(-WebSessionMax).Unix()).Scan(&id, &uid, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrNotFound
	} else if err != nil {
		return nil, 0, err
	}
	u, err := s.UserByID(ctx, uid)
	if err != nil {
		return nil, 0, err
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
	rows, err := s.db.QueryContext(ctx, `SELECT s.id, s.method, COALESCE(k.title,''), s.user_agent, s.created_at, s.last_seen
		FROM web_sessions s LEFT JOIN ssh_keys k ON k.id=s.ssh_key_id WHERE s.user_id=? ORDER BY s.last_seen DESC, s.id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebSession
	for rows.Next() {
		var w WebSession
		var c, l int64
		if err := rows.Scan(&w.ID, &w.Method, &w.KeyTitle, &w.UserAgent, &c, &l); err != nil {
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
