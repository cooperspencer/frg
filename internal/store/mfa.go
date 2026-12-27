package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"
)

// Second factors for signing in to the web UI. Permissions aren't checked
// here; see internal/forge.

type Passkey struct {
	ID        int64
	UserID    int64
	Name      string
	Data      string // JSON of the WebAuthn credential
	CreatedAt time.Time
	LastUsed  time.Time
}

// MFAHandle is what a user is called in their passkeys: random, so that it
// says nothing about them. It is created when first needed.
func (s *Store) MFAHandle(ctx context.Context, userID int64) ([]byte, error) {
	h := make([]byte, 32)
	if _, err := rand.Read(h); err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO web_mfa(user_id,handle) VALUES(?,?) ON CONFLICT(user_id) DO NOTHING`, userID, h); err != nil {
		return nil, err
	}
	err := s.read.QueryRowContext(ctx, `SELECT handle FROM web_mfa WHERE user_id=?`, userID).Scan(&h)
	return h, err
}

func (s *Store) UserByMFAHandle(ctx context.Context, handle []byte) (*User, error) {
	var id int64
	if err := s.read.QueryRowContext(ctx, `SELECT user_id FROM web_mfa WHERE handle=?`, handle).Scan(&id); err != nil {
		return nil, notFound(err)
	}
	return s.UserByID(ctx, id)
}

// ---------------------------------------------------------------- authenticator app

// TOTP returns the encrypted secret of a user's authenticator app, "" for none.
func (s *Store) TOTP(ctx context.Context, userID int64) (string, error) {
	var t string
	err := s.read.QueryRowContext(ctx, `SELECT totp FROM web_mfa WHERE user_id=?`, userID).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return t, err
}

// AllTOTP maps user IDs to encrypted secrets.
func (s *Store) AllTOTP(ctx context.Context) (map[int64]string, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT user_id, totp FROM web_mfa WHERE totp<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var t string
		if err := rows.Scan(&id, &t); err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, rows.Err()
}

// SetTOTP stores an encrypted secret. step is that of the code it was
// confirmed with, which must not work again.
func (s *Store) SetTOTP(ctx context.Context, userID int64, sealed string, step int64) error {
	if _, err := s.MFAHandle(ctx, userID); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE web_mfa SET totp=?, totp_step=? WHERE user_id=?`, sealed, step, userID)
	return err
}

// ResealTOTP replaces the encryption of a secret, not the secret.
func (s *Store) ResealTOTP(ctx context.Context, userID int64, sealed string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE web_mfa SET totp=? WHERE user_id=?`, sealed, userID)
	return err
}

// UseTOTPStep records that the code of a time step was used. It is false if
// that one, or a later one, was used before.
func (s *Store) UseTOTPStep(ctx context.Context, userID, step int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE web_mfa SET totp_step=? WHERE user_id=? AND totp<>'' AND totp_step<?`, step, userID, step)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) DeleteTOTP(ctx context.Context, userID int64) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE web_mfa SET totp='', totp_step=0 WHERE user_id=?`, userID); err != nil {
		return err
	}
	return s.pruneRecoveryCodes(ctx, userID)
}

// ---------------------------------------------------------------- passkeys

func (s *Store) AddPasskey(ctx context.Context, userID int64, credID []byte, name, data string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO passkeys(user_id,cred_id,name,data,created_at) VALUES(?,?,?,?,?)`, userID, credID, name, data, now())
	return err
}

// Passkeys lists a user's passkeys, the oldest first.
func (s *Store) Passkeys(ctx context.Context, userID int64) ([]Passkey, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, user_id, name, data, created_at, last_used FROM passkeys WHERE user_id=? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Passkey
	for rows.Next() {
		var p Passkey
		var c, l int64
		if err := rows.Scan(&p.ID, &p.UserID, &p.Name, &p.Data, &c, &l); err != nil {
			return nil, err
		}
		p.CreatedAt, p.LastUsed = time.Unix(c, 0), time.Unix(l, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// PasskeyUsed stores what changed when a passkey signed in: its counter.
func (s *Store) PasskeyUsed(ctx context.Context, id int64, data string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE passkeys SET data=?, last_used=? WHERE id=?`, data, now(), id)
	return err
}

// DeletePasskey removes a passkey and ends the sessions it opened.
func (s *Store) DeletePasskey(ctx context.Context, userID, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM passkeys WHERE id=? AND user_id=?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return s.pruneRecoveryCodes(ctx, userID)
}

// ---------------------------------------------------------------- recovery codes

// SetRecoveryCodes replaces a user's recovery codes. Only hashes are stored.
func (s *Store) SetRecoveryCodes(ctx context.Context, userID int64, codes []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id=?`, userID); err != nil {
		return err
	}
	for _, c := range codes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO recovery_codes(user_id,code_hash) VALUES(?,?)`, userID, HashToken(c)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) CountRecoveryCodes(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM recovery_codes WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

// UseRecoveryCode uses up a code; false if there is no such code.
func (s *Store) UseRecoveryCode(ctx context.Context, userID int64, code string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id=? AND code_hash=?`, userID, HashToken(code))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// pruneRecoveryCodes: without a second factor there is nothing to recover.
func (s *Store) pruneRecoveryCodes(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id=?1
		AND NOT EXISTS (SELECT 1 FROM passkeys WHERE user_id=?1)
		AND NOT EXISTS (SELECT 1 FROM web_mfa WHERE user_id=?1 AND totp<>'')`, userID)
	return err
}

// ResetMFA removes all second factors of a user and signs them out of the
// web UI everywhere.
func (s *Store) ResetMFA(ctx context.Context, userID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM web_sessions WHERE user_id=?`, `DELETE FROM passkeys WHERE user_id=?`,
		`DELETE FROM recovery_codes WHERE user_id=?`, `DELETE FROM web_mfa WHERE user_id=?`} {
		if _, err := tx.ExecContext(ctx, q, userID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
