package storage_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/storage/s3mock"
)

type errReader struct {
	data []byte
	sent int
	err  error
}

func (e *errReader) Read(p []byte) (int, error) {
	if e.sent < len(e.data) {
		n := copy(p, e.data[e.sent:])
		e.sent += n
		return n, nil
	}
	return 0, e.err
}

func testObjectStoreSuite(t *testing.T, st storage.ObjectStore) {
	t.Helper()
	ctx := t.Context()

	// Reject unsafe keys.
	for _, bad := range []string{"", "/abs", "../escape", "a/../b", "a\\b", "a\x00b", "a//b"} {
		if _, err := st.Put(ctx, bad, strings.NewReader("x"), 1); err == nil {
			t.Errorf("Put(%q) should fail", bad)
		}
	}

	// Put, Stat, Open, List, Delete.
	payload := "hello artifact storage world"
	n, err := st.Put(ctx, "artifacts/1/out.txt", strings.NewReader(payload), int64(len(payload)))
	if err != nil || n != int64(len(payload)) {
		t.Fatalf("Put: n=%d err=%v", n, err)
	}
	info, err := st.Stat(ctx, "artifacts/1/out.txt")
	if err != nil || info.Size != int64(len(payload)) || info.Key != "artifacts/1/out.txt" {
		t.Fatalf("Stat: %+v err=%v", info, err)
	}
	rc, size, err := st.Open(ctx, "artifacts/1/out.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if size != int64(len(payload)) || string(got) != payload {
		t.Fatalf("Open got size=%d %q", size, got)
	}

	// Unknown-size upload.
	if _, err := st.Put(ctx, "artifacts/1/stream.bin", strings.NewReader("streamed"), -1); err != nil {
		t.Fatalf("Put unknown size: %v", err)
	}

	// Interrupted upload must NOT become visible.
	boom := errors.New("network dropped")
	if _, err := st.Put(ctx, "artifacts/1/partial.bin", &errReader{data: []byte("half"), err: boom}, -1); !errors.Is(err, boom) {
		t.Fatalf("interrupted Put expected %v, got %v", boom, err)
	}
	if _, err := st.Stat(ctx, "artifacts/1/partial.bin"); !storage.IsNotFound(err) {
		t.Fatalf("interrupted upload became visible: err=%v", err)
	}

	// List by prefix.
	list, err := st.List(ctx, "artifacts/1/")
	if err != nil || len(list) != 2 {
		t.Fatalf("List: %+v err=%v", list, err)
	}

	// DeletePrefix.
	if err := st.DeletePrefix(ctx, "artifacts/1/"); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	if _, err := st.Stat(ctx, "artifacts/1/out.txt"); !storage.IsNotFound(err) {
		t.Fatalf("expected not found after DeletePrefix, got %v", err)
	}
	// Delete missing is idempotent.
	if err := st.Delete(ctx, "artifacts/1/missing.txt"); err != nil {
		t.Fatalf("Delete missing: %v", err)
	}
}

func TestLocalStore(t *testing.T) {
	st, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if st.Backend() != "local" {
		t.Fatalf("backend=%q", st.Backend())
	}
	testObjectStoreSuite(t, st)
}

func TestS3StoreSingleAndMultipart(t *testing.T) {
	srv := s3mock.New("frg-bucket", "AKIAEXAMPLE")
	defer srv.Close()

	st, err := storage.NewS3(storage.S3Config{
		Endpoint:      srv.URL,
		Region:        "us-east-1",
		Bucket:        "frg-bucket",
		Prefix:        "prod",
		AccessKey:     "AKIAEXAMPLE",
		SecretKey:     "secret-key",
		PathStyle:     true,
		PartSizeBytes: 5 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Backend() != "s3" {
		t.Fatalf("backend=%q", st.Backend())
	}
	testObjectStoreSuite(t, st)

	// Exercise streaming multipart upload (> 5 MiB).
	big := bytes.Repeat([]byte("A1B2C3D4"), 700_000) // ~5.6 MB
	n, err := st.Put(context.Background(), "caches/1/big.tar.zst", bytes.NewReader(big), -1)
	if err != nil || n != int64(len(big)) {
		t.Fatalf("multipart Put: n=%d err=%v", n, err)
	}
	if srv.MultipartDone != 1 || srv.ActiveUploads() != 0 {
		t.Fatalf("expected 1 completed multipart and 0 active, got done=%d active=%d", srv.MultipartDone, srv.ActiveUploads())
	}
	rc, sz, err := st.Open(context.Background(), "caches/1/big.tar.zst")
	if err != nil {
		t.Fatalf("Open big: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if sz != int64(len(big)) || !bytes.Equal(got, big) {
		t.Fatalf("multipart round-trip mismatch: sz=%d len=%d", sz, len(got))
	}

	// Interrupted multipart upload must abort cleanly and leave no visible object.
	boom := errors.New("connection reset")
	badStream := &errReader{data: bytes.Repeat([]byte("Z"), 5<<20+1024), err: boom}
	if _, err := st.Put(context.Background(), "caches/1/aborted.tar.zst", badStream, -1); !errors.Is(err, boom) {
		t.Fatalf("expected %v, got %v", boom, err)
	}
	if srv.AbortedCount != 1 || srv.ActiveUploads() != 0 {
		t.Fatalf("expected aborted multipart=1 active=0, got aborted=%d active=%d", srv.AbortedCount, srv.ActiveUploads())
	}
	if _, err := st.Stat(context.Background(), "caches/1/aborted.tar.zst"); !storage.IsNotFound(err) {
		t.Fatalf("aborted multipart object must not exist: %v", err)
	}
}
