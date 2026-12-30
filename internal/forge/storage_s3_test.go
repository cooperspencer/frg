package forge

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/storage/s3mock"
	"github.com/rs/zerolog"
)

func TestForgeS3BackendLFSAndPackageBlobs(t *testing.T) {
	t.Parallel()

	srv := s3mock.New("frg-objs", "AKIAFRG")
	defer srv.Close()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Storage.Backend = "s3"
	cfg.Storage.S3.Endpoint = srv.URL
	cfg.Storage.S3.Region = "us-east-1"
	cfg.Storage.S3.Bucket = "frg-objs"
	cfg.Storage.S3.Prefix = "inst1"
	cfg.Storage.S3.AccessKey = "AKIAFRG"
	cfg.Storage.S3.SecretKey = "secret123"
	pathStyle := true
	cfg.Storage.S3.PathStyle = &pathStyle
	cfg.Storage.S3.PartSizeMB = 5

	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	ctx := t.Context()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "media", "", false)
	if err != nil {
		t.Fatal(err)
	}
	r.LFS = true
	if err := f.Store.UpdateRepo(ctx, r); err != nil {
		t.Fatal(err)
	}

	// 1. LFS object stored in S3, readable, and not written to local objects dir.
	data := []byte("large binary lfs payload")
	sum := sha256.Sum256(data)
	oid := hex.EncodeToString(sum[:])
	if err := f.PutLFSObject(ctx, r, oid, int64(len(data)), bytes.NewReader(data)); err != nil {
		t.Fatalf("PutLFSObject: %v", err)
	}
	if _, err := os.Stat(f.lfsPath(oid)); !os.IsNotExist(err) {
		t.Fatalf("expected LFS object only in S3, not local disk")
	}
	rc, sz, err := f.OpenLFSObject(ctx, r, oid)
	if err != nil || sz != int64(len(data)) {
		t.Fatalf("OpenLFSObject: sz=%d err=%v", sz, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, data) {
		t.Fatalf("LFS mismatch: %q", got)
	}

	// 2. Package blob stored in S3 and readable via OpenBlob.
	tmp := f.UploadPath("test-pkg-blob")
	if err := os.MkdirAll(f.pkgDir("uploads"), 0o755); err != nil {
		t.Fatal(err)
	}
	pkgData := []byte("oci layer content in s3")
	if err := os.WriteFile(tmp, pkgData, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, psz, err := f.StoreBlob(ctx, tmp, "")
	if err != nil || psz != int64(len(pkgData)) {
		t.Fatalf("StoreBlob: digest=%s psz=%d err=%v", digest, psz, err)
	}
	if _, ok := f.BlobAvailable(ctx, digest); !ok {
		t.Fatalf("BlobAvailable=false for %s", digest)
	}
	brc, bsz, _, err := f.OpenBlob(ctx, digest)
	if err != nil || bsz != int64(len(pkgData)) {
		t.Fatalf("OpenBlob: bsz=%d err=%v", bsz, err)
	}
	gotPkg, _ := io.ReadAll(brc)
	brc.Close()
	if !bytes.Equal(gotPkg, pkgData) {
		t.Fatalf("blob mismatch: %q", gotPkg)
	}
	if srv.ObjectCount() != 2 {
		t.Fatalf("expected 2 objects in S3 mock, got %d", srv.ObjectCount())
	}
}
