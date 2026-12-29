package storage

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestSecurityLocalStoreRejectsSymlinkEscape(t *testing.T) {
	rootDir := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("host-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	ls, err := NewLocal(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(rootDir, "escape.txt")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ls.Open(context.Background(), "escape.txt"); err == nil {
		t.Fatal("LocalStore.Open followed symlink outside root")
	}
	if _, err := ls.Stat(context.Background(), "escape.txt"); err == nil {
		t.Fatal("LocalStore.Stat followed symlink outside root")
	}
}

func TestSecurityS3StoreRejectsBadBucketsAndRedirects(t *testing.T) {
	for _, bad := range []string{"evil@host", "buck?q=1", "buck#frag", "buck:9000"} {
		if _, err := NewS3(S3Config{Endpoint: "https://s3.example.com", Bucket: bad}); err == nil {
			t.Errorf("NewS3 accepted bad bucket %q", bad)
		}
	}
	s, err := NewS3(S3Config{Endpoint: "https://s3.example.com", Bucket: "valid-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	if s.client.CheckRedirect == nil {
		t.Fatal("S3Store HTTP client must disable redirects")
	}
	if err := s.client.CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
		t.Fatalf("CheckRedirect = %v, want http.ErrUseLastResponse", err)
	}
}
