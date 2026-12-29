package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStorageS3ConfigValidation(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "s3.secret")
	if err := os.WriteFile(secretFile, []byte("super-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "frg.yaml")
	yaml := `
storage:
  backend: s3
  s3:
    endpoint: http://127.0.0.1:9000
    region: us-west-2
    bucket: frg-test
    prefix: ci
    access_key: minioadmin
    secret_key_file: ` + secretFile + `
    path_style: true
    part_size_mb: 32
ci:
  max_total_artifacts_mb: 4096
  cache_enabled: true
  max_cache_entry_mb: 128
  max_repo_cache_mb: 1024
  max_total_cache_mb: 8192
  cache_ttl_days: 7
`
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Storage.Backend != "s3" || cfg.Storage.S3.SecretKey != "super-secret-key" || !cfg.StorageS3PathStyle() || cfg.Storage.S3.PartSizeMB != 32 {
		t.Fatalf("unexpected s3 config: %+v", cfg.Storage)
	}
	if !cfg.CICacheEnabled() || cfg.CI.MaxTotalArtifactsMB != 4096 || cfg.CI.MaxCacheEntryMB != 128 || cfg.CI.MaxRepoCacheMB != 1024 || cfg.CI.MaxTotalCacheMB != 8192 || cfg.CI.CacheTTLDays != 7 {
		t.Fatalf("unexpected ci cache config: %+v", cfg.CI)
	}

	// Invalid backend rejected.
	badPath := filepath.Join(dir, "bad.yaml")
	_ = os.WriteFile(badPath, []byte("storage:\n  backend: gcs\n"), 0o600)
	if _, err := Load(badPath); err == nil || !strings.Contains(err.Error(), "storage.backend") {
		t.Fatalf("expected invalid backend error, got %v", err)
	}

	// S3 missing endpoint rejected.
	_ = os.WriteFile(badPath, []byte("storage:\n  backend: s3\n  s3:\n    bucket: b\n"), 0o600)
	if _, err := Load(badPath); err == nil || !strings.Contains(err.Error(), "endpoint") {
		t.Fatalf("expected missing endpoint error, got %v", err)
	}
}
