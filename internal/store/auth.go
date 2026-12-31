package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ExternalIdentity binds a local FRG user to an external OIDC or LDAP identity.
type ExternalIdentity struct {
	ID        int64
	UserID    int64
	Provider  string // "oidc:<name>" or "ldap"
	Subject   string // OIDC "sub" or LDAP DN
	Email     string
	CreatedAt time.Time
}

// ErrIdentityTaken is returned when an external (provider, subject) is already
// linked to another user account.
var ErrIdentityTaken = errors.New("this identity is already linked to another account")

// ErrOnlySignInMethod is returned when a user tries to unlink their only sign-in method.
var ErrOnlySignInMethod = errors.New("cannot unlink your only sign-in method; add an SSH key, passkey, or another identity first")

// OIDCState holds single-use state, nonce and PKCE verifier for an in-flight OIDC flow.
type OIDCState struct {
	Provider     string
	Nonce        string
	CodeVerifier string
	NextURL      string
	LinkUserID   int64 // 0 for login, >0 for linking to an existing signed-in user
	ExpiresAt    time.Time
}

// UserByExternalIdentity looks up a user and external identity by (provider, subject).
func (s *Store) UserByExternalIdentity(ctx context.Context, provider, subject string) (*ExternalIdentity, *User, error) {
	var e ExternalIdentity
	var u User
	var notif, adm, org, susp int
	var ets, uts, suspAt int64
	uCols := `u.id, u.name, u.full_name, u.email, u.email_notifications, u.is_admin, u.is_org, u.suspended, u.suspended_at, u.created_at`
	if s.schemaVer > 0 && s.schemaVer < 39 {
		uCols = `u.id, u.name, u.full_name, u.email, 0, u.is_admin, u.is_org, 0, 0, u.created_at`
	} else if s.schemaVer > 0 && s.schemaVer < 49 {
		uCols = `u.id, u.name, u.full_name, u.email, u.email_notifications, u.is_admin, u.is_org, 0, 0, u.created_at`
	}
	err := s.read.QueryRowContext(ctx, `SELECT e.id, e.user_id, e.provider, e.subject, e.email, e.created_at, `+uCols+`
		FROM external_identities e JOIN users u ON u.id=e.user_id
		WHERE e.provider=? AND e.subject=?`, provider, subject).
		Scan(&e.ID, &e.UserID, &e.Provider, &e.Subject, &e.Email, &ets,
			&u.ID, &u.Name, &u.FullName, &u.Email, &notif, &adm, &org, &susp, &suspAt, &uts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	e.CreatedAt = time.Unix(ets, 0)
	u.EmailNotifications = notif != 0
	u.IsAdmin, u.IsOrg, u.Suspended = adm != 0, org != 0, susp != 0
	if suspAt > 0 {
		u.SuspendedAt = time.Unix(suspAt, 0)
	}
	u.CreatedAt = time.Unix(uts, 0)
	return &e, &u, nil
}

// ExternalIdentities lists all linked external identities for a user.
func (s *Store) ExternalIdentities(ctx context.Context, userID int64) ([]ExternalIdentity, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, user_id, provider, subject, email, created_at
		FROM external_identities WHERE user_id=? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExternalIdentity
	for rows.Next() {
		var e ExternalIdentity
		var ts int64
		if err := rows.Scan(&e.ID, &e.UserID, &e.Provider, &e.Subject, &e.Email, &ts); err != nil {
			return nil, err
		}
		e.CreatedAt = time.Unix(ts, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// UpdateExternalIdentityEmail updates the cached email for an external identity.
func (s *Store) UpdateExternalIdentityEmail(ctx context.Context, id int64, email string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE external_identities SET email=? WHERE id=?`, email, id)
	return err
}

// LinkExternalIdentity binds (provider, subject) to userID. If already linked to
// userID, updates its email and returns it; if linked to another user, returns ErrIdentityTaken.
func (s *Store) LinkExternalIdentity(ctx context.Context, userID int64, provider, subject, email string) (*ExternalIdentity, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var existingID, existingUser int64
	var existingCreated int64
	err = tx.QueryRowContext(ctx, `SELECT id, user_id, created_at FROM external_identities WHERE provider=? AND subject=?`, provider, subject).
		Scan(&existingID, &existingUser, &existingCreated)
	if err == nil {
		if existingUser != userID {
			return nil, ErrIdentityTaken
		}
		if _, err := tx.ExecContext(ctx, `UPDATE external_identities SET email=? WHERE id=?`, email, existingID); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &ExternalIdentity{
			ID:        existingID,
			UserID:    userID,
			Provider:  provider,
			Subject:   subject,
			Email:     email,
			CreatedAt: time.Unix(existingCreated, 0),
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	ts := now()
	res, err := tx.ExecContext(ctx, `INSERT INTO external_identities(user_id, provider, subject, email, created_at) VALUES (?,?,?,?,?)`,
		userID, provider, subject, email, ts)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrIdentityTaken
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ExternalIdentity{
		ID:        id,
		UserID:    userID,
		Provider:  provider,
		Subject:   subject,
		Email:     email,
		CreatedAt: time.Unix(ts, 0),
	}, nil
}

// CreateExternalUser atomically provisions a new user and binds their external identity.
// It tries baseName, then baseName-2, baseName-3, ... on username collisions.
// If (provider, subject) already exists (e.g. concurrent first login), it returns the existing user.
func (s *Store) CreateExternalUser(ctx context.Context, baseName, fullName, email string, isAdmin bool, provider, subject string) (*ExternalIdentity, *User, error) {
	if err := ValidUserName(baseName); err != nil {
		return nil, nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	// Check inside the write transaction if a concurrent login already provisioned this identity.
	var existingID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM external_identities WHERE provider=? AND subject=?`, provider, subject).Scan(&existingID); err == nil {
		tx.Rollback()
		return s.UserByExternalIdentity(ctx, provider, subject)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, err
	}

	ts := now()
	var uid int64
	var chosen string
	for attempt := range 200 {
		candidate := baseName
		if attempt > 0 {
			suffix := fmt.Sprintf("-%d", attempt+1)
			prefix := baseName
			if len(prefix)+len(suffix) > 64 {
				prefix = prefix[:64-len(suffix)]
			}
			candidate = prefix + suffix
		}
		if err := ValidUserName(candidate); err != nil {
			continue
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO users(name, full_name, email, is_admin, is_org, created_at) VALUES (?,?,?,?,0,?)`,
			candidate, fullName, email, b2i(isAdmin), ts)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				continue
			}
			return nil, nil, err
		}
		uid, _ = res.LastInsertId()
		chosen = candidate
		break
	}
	if chosen == "" {
		return nil, nil, fmt.Errorf("could not allocate a unique username for %q", baseName)
	}

	res, err := tx.ExecContext(ctx, `INSERT INTO external_identities(user_id, provider, subject, email, created_at) VALUES (?,?,?,?,?)`,
		uid, provider, subject, email, ts)
	if err != nil {
		return nil, nil, err
	}
	eid, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	ext := &ExternalIdentity{
		ID:        eid,
		UserID:    uid,
		Provider:  provider,
		Subject:   subject,
		Email:     email,
		CreatedAt: time.Unix(ts, 0),
	}
	usr := &User{
		ID:        uid,
		Name:      chosen,
		FullName:  fullName,
		Email:     email,
		IsAdmin:   isAdmin,
		IsOrg:     false,
		CreatedAt: time.Unix(ts, 0),
	}
	return ext, usr, nil
}

// HasOtherLoginMethod reports whether userID has another way to sign in besides
// the external identity excludeExtID (a full-access SSH key, a passkey, or another
// external identity).
func (s *Store) HasOtherLoginMethod(ctx context.Context, userID, excludeExtID int64) (bool, error) {
	var ok bool
	err := s.read.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM external_identities WHERE user_id=? AND id<>?) OR
		EXISTS (SELECT 1 FROM ssh_keys WHERE user_id=? AND access IN ('','full')) OR
		EXISTS (SELECT 1 FROM passkeys WHERE user_id=?)`,
		userID, excludeExtID, userID, userID).Scan(&ok)
	return ok, err
}

// DeleteExternalIdentity removes a linked external identity. If requireOtherLogin is
// true, refuses to delete the user's only sign-in method atomically in a transaction.
// Deleting the identity also cascades to any web_sessions opened with it.
func (s *Store) DeleteExternalIdentity(ctx context.Context, userID, id int64, requireOtherLogin bool) (provider string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `SELECT provider FROM external_identities WHERE id=? AND user_id=?`, id, userID).Scan(&provider); err != nil {
		return "", notFound(err)
	}
	if requireOtherLogin {
		var hasOther bool
		err := tx.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM external_identities WHERE user_id=? AND id<>?) OR
			EXISTS (SELECT 1 FROM ssh_keys WHERE user_id=? AND access IN ('','full')) OR
			EXISTS (SELECT 1 FROM passkeys WHERE user_id=?)`,
			userID, id, userID, userID).Scan(&hasOther)
		if err != nil {
			return "", err
		}
		if !hasOther {
			return "", ErrOnlySignInMethod
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM external_identities WHERE id=? AND user_id=?`, id, userID); err != nil {
		return "", err
	}
	return provider, tx.Commit()
}

// CreateOIDCState persists a short-lived single-use OIDC state record and prunes expired entries.
func (s *Store) CreateOIDCState(ctx context.Context, stateToken string, st OIDCState) error {
	s.db.ExecContext(ctx, `DELETE FROM oidc_states WHERE expires_at<?`, now())
	var linkUser any
	if st.LinkUserID != 0 {
		linkUser = st.LinkUserID
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO oidc_states(state_hash, provider, nonce, code_verifier, next_url, link_user_id, expires_at)
		VALUES (?,?,?,?,?,?,?)`,
		HashToken(stateToken), st.Provider, st.Nonce, st.CodeVerifier, st.NextURL, linkUser, st.ExpiresAt.Unix())
	return err
}

// ConsumeOIDCState atomically deletes and returns a valid, unexpired OIDC state record.
func (s *Store) ConsumeOIDCState(ctx context.Context, stateToken string) (*OIDCState, error) {
	var st OIDCState
	var linkUser sql.NullInt64
	var exp int64
	err := s.db.QueryRowContext(ctx, `DELETE FROM oidc_states WHERE state_hash=? AND expires_at>=?
		RETURNING provider, nonce, code_verifier, next_url, link_user_id, expires_at`,
		HashToken(stateToken), now()).Scan(&st.Provider, &st.Nonce, &st.CodeVerifier, &st.NextURL, &linkUser, &exp)
	if err != nil {
		return nil, notFound(err)
	}
	if linkUser.Valid {
		st.LinkUserID = linkUser.Int64
	}
	st.ExpiresAt = time.Unix(exp, 0)
	return &st, nil
}
