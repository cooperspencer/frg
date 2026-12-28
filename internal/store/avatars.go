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

const maxAvatarVerCache = 2048

// SetAvatar stores a profile picture, replacing the previous one.
func (s *Store) SetAvatar(ctx context.Context, userID int64, typ string, data []byte) error {
	sum := sha256.Sum256(data)
	_, err := s.db.ExecContext(ctx, `INSERT INTO avatars(user_id, type, version, data) VALUES(?,?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET type=excluded.type, version=excluded.version, data=excluded.data`,
		userID, typ, hex.EncodeToString(sum[:8]), data)
	if err == nil {
		s.clearAvatarCache()
	}
	return err
}

func (s *Store) DeleteAvatar(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM avatars WHERE user_id=?`, userID)
	if err == nil {
		s.clearAvatarCache()
	}
	return err
}

// Avatar returns the picture of the user or organization called name.
func (s *Store) Avatar(ctx context.Context, name string) (*Avatar, error) {
	var a Avatar
	err := s.read.QueryRowContext(ctx, `SELECT a.type, a.version, a.data FROM avatars a JOIN users u ON u.id=a.user_id WHERE u.name=?`, name).
		Scan(&a.Type, &a.Version, &a.Data)
	if err != nil {
		return nil, notFound(err)
	}
	return &a, nil
}

// AvatarVersion is the version of name's picture, "" without one.
// Results are cached in a bounded in-memory map invalidated on avatar/user changes.
func (s *Store) AvatarVersion(ctx context.Context, name string) string {
	if name == "" {
		return ""
	}
	s.avatarVerMu.RLock()
	if s.avatarVer != nil {
		if v, ok := s.avatarVer[name]; ok {
			s.avatarVerMu.RUnlock()
			return v
		}
	}
	s.avatarVerMu.RUnlock()

	var v string
	s.read.QueryRowContext(ctx, `SELECT a.version FROM avatars a JOIN users u ON u.id=a.user_id WHERE u.name=?`, name).Scan(&v)

	s.avatarVerMu.Lock()
	if s.avatarVer == nil {
		s.avatarVer = make(map[string]string, 64)
	} else if len(s.avatarVer) >= maxAvatarVerCache {
		clear(s.avatarVer)
	}
	s.avatarVer[name] = v
	s.avatarVerMu.Unlock()
	return v
}
