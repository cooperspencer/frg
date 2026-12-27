package store

import (
	"context"
	"database/sql"
	"errors"
)

// CacheScope returns a stable opaque namespace token for a repository's
// runner-local dependency caches. It survives repository renames but not
// deletion and recreation, even if SQLite reuses the rowid.
func (s *Store) CacheScope(ctx context.Context, repoID int64) (string, error) {
	var scope string
	read := func() error {
		return s.read.QueryRowContext(ctx, `SELECT scope FROM cache_scopes WHERE repo_id=?`, repoID).Scan(&scope)
	}
	err := read()
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO cache_scopes(repo_id,scope) VALUES (?,lower(hex(randomblob(16))))`, repoID); err != nil {
			return "", err
		}
		err = read()
	}
	return scope, err
}
