package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrAccountSuspended is returned when a suspended user attempts to authenticate.
var ErrAccountSuspended = errors.New("account is suspended")

// SetUserSuspended suspends or reactivates a user account.
// Suspending a user refuses to suspend the last active site admin and
// atomically revokes all active web sessions, one-time web login codes,
// personal access tokens, and pending OIDC state records for that user.
func (s *Store) SetUserSuspended(ctx context.Context, userID int64, suspended bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var isOrg, isAdmin int
	if err := tx.QueryRowContext(ctx, `SELECT is_org, is_admin FROM users WHERE id=?`, userID).Scan(&isOrg, &isAdmin); err != nil {
		return notFound(err)
	}
	if isOrg != 0 {
		return errors.New("organizations cannot be suspended")
	}
	if suspended && isAdmin != 0 {
		var otherAdmins int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE is_admin=1 AND is_org=0 AND suspended=0 AND id<>?`, userID).Scan(&otherAdmins); err != nil {
			return err
		}
		if otherAdmins == 0 {
			return errors.New("cannot suspend the last active site administrator")
		}
	}

	var suspendedAt int64
	if suspended {
		suspendedAt = now()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET suspended=?, suspended_at=? WHERE id=?`, b2i(suspended), suspendedAt, userID); err != nil {
		return err
	}
	if suspended {
		if _, err := tx.ExecContext(ctx, `DELETE FROM web_sessions WHERE user_id=?`, userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM web_logins WHERE ssh_key_id IN (SELECT id FROM ssh_keys WHERE user_id=?)`, userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM access_tokens WHERE user_id=?`, userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM oidc_states WHERE link_user_id=?`, userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM watches WHERE user_id=?`, userID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.bumpKeyring()
	return nil
}

// DeleteAllWebSessions terminates every active web session for userID.
func (s *Store) DeleteAllWebSessions(ctx context.Context, userID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM web_sessions WHERE user_id=?", userID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM web_logins WHERE ssh_key_id IN (SELECT id FROM ssh_keys WHERE user_id=?)", userID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM oidc_states WHERE link_user_id=?", userID); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteAllAccessTokens revokes every personal access token belonging to userID.
func (s *Store) DeleteAllAccessTokens(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM access_tokens WHERE user_id=?`, userID)
	return err
}

// RotateAccessToken replaces the secret hash of an existing access token while
// preserving its name, scopes, repository filter, and expiry. The old token is
// revoked immediately and the new plaintext token is returned.
func (s *Store) RotateAccessToken(ctx context.Context, userID, id int64) (string, error) {
	tok, hash := RandomToken("fgp_")
	res, err := s.db.ExecContext(ctx, `UPDATE access_tokens SET token_hash=?, last_used=0 WHERE id=? AND user_id=? AND expires_at>unixepoch() AND user_id IN (SELECT id FROM users WHERE suspended=0 AND is_org=0)`, hash, id, userID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	return tok, nil
}

// PruneExpiredTokens deletes expired personal access tokens.
func (s *Store) PruneExpiredTokens(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM access_tokens WHERE expires_at>0 AND expires_at<=?`, now())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ------------------------------------------------------------------ persistent audit logs

// AuditEntry is a security-relevant event persisted in SQLite.
type AuditEntry struct {
	ID        int64
	ActorID   int64
	Actor     string
	Action    string
	Target    string
	Outcome   string // "ok", "denied", "failed"
	RemoteIP  string
	Detail    string
	CreatedAt time.Time
}

const maxAuditDetailBytes = 2048

// RecordAuditLog persists a structured security audit record.
func (s *Store) RecordAuditLog(ctx context.Context, e AuditEntry) error {
	if s.schemaVer > 0 && s.schemaVer < 49 {
		return nil
	}
	if e.Outcome == "" {
		e.Outcome = "ok"
	}
	if len(e.Detail) > maxAuditDetailBytes {
		e.Detail = e.Detail[:maxAuditDetailBytes]
	}
	ts := e.CreatedAt.Unix()
	if e.CreatedAt.IsZero() {
		ts = now()
	}
	var actorID any
	if e.ActorID != 0 {
		actorID = e.ActorID
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO audit_logs(actor_id, actor, action, target, outcome, remote_ip, detail, created_at)
		VALUES (?,?,?,?,?,?,?,?)`, actorID, e.Actor, e.Action, e.Target, e.Outcome, e.RemoteIP, e.Detail, ts)
	return err
}

// ListAuditLogs returns the most recent security audit records.
func (s *Store) ListAuditLogs(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.read.QueryContext(ctx, `SELECT id, COALESCE(actor_id,0), actor, action, target, outcome, remote_ip, detail, created_at
		FROM audit_logs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var ts int64
		if err := rows.Scan(&e.ID, &e.ActorID, &e.Actor, &e.Action, &e.Target, &e.Outcome, &e.RemoteIP, &e.Detail, &ts); err != nil {
			return nil, err
		}
		e.CreatedAt = time.Unix(ts, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// PruneAuditLogs deletes audit log rows older than cutoff and caps the total
// row count at maxRows (keeping the newest rows) so audit_logs stays bounded.
func (s *Store) PruneAuditLogs(ctx context.Context, cutoff time.Time, maxRows int) (int64, error) {
	if s.schemaVer > 0 && s.schemaVer < 49 {
		return 0, nil
	}
	var total int64
	if !cutoff.IsZero() {
		res, err := s.db.ExecContext(ctx, `DELETE FROM audit_logs WHERE created_at < ?`, cutoff.Unix())
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			total += n
		}
	}
	if maxRows > 0 {
		res, err := s.db.ExecContext(ctx, `DELETE FROM audit_logs WHERE id <= (
			SELECT id FROM audit_logs ORDER BY id DESC LIMIT 1 OFFSET ?
		)`, maxRows)
		if err != nil {
			return total, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			total += n
		}
	}
	return total, nil
}

// ------------------------------------------------------------------ persistent anti-replay tickets

// IsTicketUsed reports whether ticketID has already been consumed.
func (s *Store) IsTicketUsed(ctx context.Context, ticketID string) (bool, error) {
	if s.schemaVer > 0 && s.schemaVer < 49 {
		return false, nil
	}
	var one int
	err := s.read.QueryRowContext(ctx, `SELECT 1 FROM used_tickets WHERE ticket_id=?`, ticketID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ConsumeTicket records ticketID as used atomically. It returns false if the
// ticket was already consumed.
func (s *Store) ConsumeTicket(ctx context.Context, ticketID string, expiresAt int64) (bool, error) {
	if s.schemaVer > 0 && s.schemaVer < 49 {
		return true, nil
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM used_tickets WHERE expires_at<?`, now())
	res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO used_tickets(ticket_id, expires_at) VALUES (?,?)`, ticketID, expiresAt)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ------------------------------------------------------------------ persistent MFA lockout tracking

// TakeMFAAttempt records an MFA verification attempt for userID inside SQLite
// so brute-force lockouts survive server restarts. Returns true if allowed,
// false if the user has exceeded maxAttempts within window.
func (s *Store) TakeMFAAttempt(ctx context.Context, userID int64, maxAttempts int, window time.Duration) (bool, error) {
	if s.schemaVer > 0 && s.schemaVer < 49 {
		return true, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	t := now()
	var attempts int
	var windowEnd int64
	err = tx.QueryRowContext(ctx, `SELECT attempts, window_end FROM mfa_attempts WHERE user_id=?`, userID).Scan(&attempts, &windowEnd)
	if errors.Is(err, sql.ErrNoRows) || t > windowEnd {
		attempts = 0
		windowEnd = t + int64(window/time.Second)
	} else if err != nil {
		return false, err
	}
	if attempts >= maxAttempts {
		return false, nil
	}
	attempts++
	if _, err := tx.ExecContext(ctx, `INSERT INTO mfa_attempts(user_id, attempts, window_end) VALUES (?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET attempts=excluded.attempts, window_end=excluded.window_end`,
		userID, attempts, windowEnd); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// ClearMFAAttempts resets the MFA attempt counter for userID after a valid code.
func (s *Store) ClearMFAAttempts(ctx context.Context, userID int64) error {
	if s.schemaVer > 0 && s.schemaVer < 49 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM mfa_attempts WHERE user_id=?`, userID)
	return err
}

// AllCaches lists every stored CI cache entry for backup/restore/verify.
func (s *Store) AllCaches(ctx context.Context) ([]CacheEntry, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+cacheCols+` FROM ci_caches`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CacheEntry
	for rows.Next() {
		c, err := scanCache(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ValidateFKs verifies there are no foreign key violations on the given tx.
func validateFKsTx(tx *sql.Tx) error {
	rows, err := tx.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return fmt.Errorf("foreign key check failed after migration")
	}
	return rows.Err()
}
