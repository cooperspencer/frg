package forge

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
)

// Data directories from before the rename to frg keep their forge.db.
func TestDBPath(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	if got := dbPath(cfg); filepath.Base(got) != "frg.db" {
		t.Errorf("new data dir: %s", got)
	}
	os.WriteFile(filepath.Join(cfg.DataDir, "forge.db"), nil, 0o600)
	if got := dbPath(cfg); filepath.Base(got) != "forge.db" {
		t.Errorf("old data dir: %s", got)
	}
	os.WriteFile(filepath.Join(cfg.DataDir, "frg.db"), nil, 0o600)
	if got := dbPath(cfg); filepath.Base(got) != "frg.db" {
		t.Errorf("both: %s", got)
	}
}
