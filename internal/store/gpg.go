package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// GPGKey is a user's registered OpenPGP public key.
type GPGKey struct {
	ID          int64
	UserID      int64
	Username    string // populated by AllGPGKeys
	UserEmail   string // populated by AllGPGKeys
	KeyID       string
	Fingerprint string
	SubkeyIDs   []string
	Emails      []string
	PrimaryUID  string
	PublicKey   string
	ExpiresAt   time.Time
	CreatedAt   time.Time
}

// AddGPGKey stores a parsed GPG public key for a user.
func (s *Store) AddGPGKey(ctx context.Context, k *GPGKey) (*GPGKey, error) {
	var exp int64
	if !k.ExpiresAt.IsZero() {
		exp = k.ExpiresAt.Unix()
	}
	ts := now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO gpg_keys(user_id,key_id,fingerprint,subkey_ids,emails,primary_uid,public_key,expires_at,created_at)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		k.UserID, k.KeyID, k.Fingerprint, strings.Join(k.SubkeyIDs, ","), strings.Join(k.Emails, ","), k.PrimaryUID, k.PublicKey, exp, ts)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("GPG key is already registered")
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	cp := *k
	cp.ID = id
	cp.CreatedAt = time.Unix(ts, 0)
	s.bumpKeyring()
	return &cp, nil
}

// GPGKeys lists a user's registered GPG public keys.
func (s *Store) GPGKeys(ctx context.Context, userID int64) ([]GPGKey, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id,user_id,key_id,fingerprint,subkey_ids,emails,primary_uid,public_key,expires_at,created_at
		FROM gpg_keys WHERE user_id=? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GPGKey
	for rows.Next() {
		var k GPGKey
		var subIDs, emails string
		var exp, ts int64
		if err := rows.Scan(&k.ID, &k.UserID, &k.KeyID, &k.Fingerprint, &subIDs, &emails, &k.PrimaryUID, &k.PublicKey, &exp, &ts); err != nil {
			return nil, err
		}
		k.SubkeyIDs = splitCSV(subIDs)
		k.Emails = splitCSV(emails)
		if exp > 0 {
			k.ExpiresAt = time.Unix(exp, 0)
		}
		k.CreatedAt = time.Unix(ts, 0)
		out = append(out, k)
	}
	return out, rows.Err()
}

// DeleteGPGKey removes one GPG key owned by userID.
func (s *Store) DeleteGPGKey(ctx context.Context, userID, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM gpg_keys WHERE id=? AND user_id=?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.bumpKeyring()
	return nil
}

// AllGPGKeys returns every registered GPG key of non-suspended users along with
// its owner's username and email.
func (s *Store) AllGPGKeys(ctx context.Context) ([]GPGKey, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT k.id,k.user_id,u.name,u.email,k.key_id,k.fingerprint,k.subkey_ids,k.emails,k.primary_uid,k.public_key,k.expires_at,k.created_at
		FROM gpg_keys k JOIN users u ON u.id=k.user_id WHERE u.suspended=0 ORDER BY k.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GPGKey
	for rows.Next() {
		var k GPGKey
		var subIDs, emails string
		var exp, ts int64
		if err := rows.Scan(&k.ID, &k.UserID, &k.Username, &k.UserEmail, &k.KeyID, &k.Fingerprint, &subIDs, &emails, &k.PrimaryUID, &k.PublicKey, &exp, &ts); err != nil {
			return nil, err
		}
		k.SubkeyIDs = splitCSV(subIDs)
		k.Emails = splitCSV(emails)
		if exp > 0 {
			k.ExpiresAt = time.Unix(exp, 0)
		}
		k.CreatedAt = time.Unix(ts, 0)
		out = append(out, k)
	}
	return out, rows.Err()
}

// SSHKeyOwner pairs a registered SSH key with its owning user's name and email.
type SSHKeyOwner struct {
	UserID      int64
	Username    string
	UserEmail   string
	Fingerprint string
	PublicKey   string
}

// AllSSHKeysWithUser returns every registered SSH key of non-suspended users
// with its owner's username and email.
func (s *Store) AllSSHKeysWithUser(ctx context.Context) ([]SSHKeyOwner, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT k.user_id,u.name,u.email,k.fingerprint,k.public_key
		FROM ssh_keys k JOIN users u ON u.id=k.user_id WHERE u.suspended=0 ORDER BY k.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SSHKeyOwner
	for rows.Next() {
		var k SSHKeyOwner
		if err := rows.Scan(&k.UserID, &k.Username, &k.UserEmail, &k.Fingerprint, &k.PublicKey); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
