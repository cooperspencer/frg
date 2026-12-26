package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
)

// Avatar is the profile picture of a user or organization.
type Avatar struct {
	Type    string // image/jpeg or image/png
	Version string // changes with the picture
	Data    []byte
}

// SetAvatar stores a profile picture, replacing the previous one.
func (s *Store) SetAvatar(ctx context.Context, userID int64, typ string, data []byte) error {
	sum := sha256.Sum256(data)
	_, err := s.db.ExecContext(ctx, `INSERT INTO avatars(user_id, type, version, data) VALUES(?,?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET type=excluded.type, version=excluded.version, data=excluded.data`,
		userID, typ, hex.EncodeToString(sum[:8]), data)
	return err
}

func (s *Store) DeleteAvatar(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM avatars WHERE user_id=?`, userID)
	return err
}

// Avatar returns the picture of the user or organization called name.
func (s *Store) Avatar(ctx context.Context, name string) (*Avatar, error) {
	var a Avatar
	err := s.db.QueryRowContext(ctx, `SELECT a.type, a.version, a.data FROM avatars a JOIN users u ON u.id=a.user_id WHERE u.name=?`, name).
		Scan(&a.Type, &a.Version, &a.Data)
	if err != nil {
		return nil, notFound(err)
	}
	return &a, nil
}

// AvatarVersion is the version of name's picture, "" without one.
func (s *Store) AvatarVersion(ctx context.Context, name string) string {
	var v string
	s.db.QueryRowContext(ctx, `SELECT a.version FROM avatars a JOIN users u ON u.id=a.user_id WHERE u.name=?`, name).Scan(&v)
	return v
}

// AvatarByEmail finds the picture for a commit's author: whose it is, and
// its version. Addresses are not verified, so one that several accounts
// claim belongs to none of them.
func (s *Store) AvatarByEmail(ctx context.Context, email string) (name, version string) {
	if email == "" {
		return "", ""
	}
	rows, err := s.db.QueryContext(ctx, `SELECT u.name, COALESCE(a.version, '') FROM users u LEFT JOIN avatars a ON a.user_id=u.id
		WHERE u.is_org=0 AND lower(u.email)=lower(?) LIMIT 2`, email)
	if err != nil {
		return "", ""
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if rows.Scan(&name, &version) != nil {
			return "", ""
		}
		n++
	}
	if n != 1 || rows.Err() != nil || version == "" {
		return "", ""
	}
	return name, version
}
