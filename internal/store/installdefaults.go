package store

import (
	"context"
	"database/sql"
	"errors"
)

// installDefaults are defaults that only new installations get. They limit
// what is kept, so an upgrade must not bring them: it would delete files, or
// refuse uploads that worked before. They are saved when the database is
// created; without them the default is 0, no limit.
var installDefaults = map[string]int{
	"ci.keep_log_days":         180,
	"ci.keep_artifact_days":    180,
	"ci.max_job_artifacts_mb":  1024,
	"ci.max_repo_artifacts_mb": 10240,
}

// settingsVersion is the migration that creates the table settings.
const settingsVersion = 27

func saveInstallDefaults(tx *sql.Tx) error {
	for name, value := range installDefaults {
		if _, err := tx.Exec(`INSERT INTO settings(name,value) VALUES (?,?)`, name, value); err != nil {
			return err
		}
	}
	return nil
}

// InstallDefault is the default of the setting name in this installation.
func (s *Store) InstallDefault(ctx context.Context, name string) (int, error) {
	var v int
	err := s.read.QueryRowContext(ctx, `SELECT value FROM settings WHERE name=?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return v, err
}
