package forge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestParseCodeQueryLimits(t *testing.T) {
	t.Parallel()

	if _, err := ParseCodeQuery(strings.Repeat("a", maxSearchQueryBytes+1)); err == nil {
		t.Error("oversized search query was accepted")
	}
	var paths []string
	for i := 0; i <= maxSearchPaths; i++ {
		paths = append(paths, "path:*.go")
	}
	if _, err := ParseCodeQuery("hello " + strings.Join(paths, " ")); err == nil {
		t.Error("excessive path filters were accepted")
	}

	// truncateUTF8 must never split a multi-byte UTF-8 rune.
	s := strings.Repeat("é", 250) // 500 bytes, 2 bytes per rune
	got := truncateUTF8(s, 399)
	if !utf8.ValidString(got) || len(got) != 398 {
		t.Errorf("truncateUTF8(399) valid=%v len=%d, want valid=true len=398", utf8.ValidString(got), len(got))
	}
}

func TestPackageStageBlobLimitAndNonBlockingGC(t *testing.T) {
	t.Parallel()

	f := newTestMirrorForge(t)
	ctx := context.Background()
	f.Cfg.Packages.MaxBlobMB = 1 // 1 MiB

	// Oversized blob rejected cleanly and temp file removed.
	tooBig := bytes.NewReader(make([]byte, (1<<20)+1))
	if tmp, _, err := f.StageBlob(tooBig); !errors.Is(err, ErrPackageTooLarge) {
		t.Fatalf("StageBlob(>1MiB) = %q, %v; want ErrPackageTooLarge", tmp, err)
	}

	// Chunked upload enforces cumulative size limit without growing past limit.
	u, err := f.Store.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := f.Store.EnsurePackage(ctx, u.ID, "container", "app")
	if err != nil {
		t.Fatal(err)
	}
	upID, err := f.StartUpload(ctx, pkg)
	if err != nil {
		t.Fatal(err)
	}
	up, err := f.Store.UploadByID(ctx, upID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.AppendUpload(ctx, up, bytes.NewReader(make([]byte, 700<<10))); err != nil {
		t.Fatalf("first chunk failed: %v", err)
	}
	if _, err := f.AppendUpload(ctx, up, bytes.NewReader(make([]byte, 500<<10))); !errors.Is(err, ErrPackageTooLarge) {
		t.Fatalf("second chunk exceeding limit: got %v, want ErrPackageTooLarge", err)
	}
	if st, err := os.Stat(f.UploadPath(upID)); err != nil || st.Size() != 700<<10 {
		t.Errorf("upload file size after rejected chunk = %v (%v), want %d", st, err, 700<<10)
	}

	// StageBlob must NOT hold pkgMu, so GCPackages can acquire the write lock
	// while a slow upload is blocked reading from the client.
	pr, pw := io.Pipe()
	stageDone := make(chan error, 1)
	go func() {
		tmp, _, err := f.StageBlob(pr)
		if tmp != "" {
			os.Remove(tmp)
		}
		stageDone <- err
	}()
	// Write 1 byte so StageBlob is actively inside io.Copy.
	if _, err := pw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	gcDone := make(chan error, 1)
	go func() {
		_, err := f.GCPackages(ctx)
		gcDone <- err
	}()
	select {
	case err := <-gcDone:
		if err != nil {
			t.Fatalf("GCPackages failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		pw.Close()
		t.Fatal("GCPackages deadlocked while StageBlob was reading slow upload")
	}
	pw.Close()
	if err := <-stageDone; err != nil {
		t.Fatalf("StageBlob failed: %v", err)
	}
}
