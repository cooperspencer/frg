//go:build !windows

package runner

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A process that a job left in its container could replace a file that was
// about to be uploaded with a FIFO: opening it blocked the runner for good.
func TestSecurityFIFODoesNotBlockCollecting(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(ws, "report.xml"), 0o644); err != nil {
		t.Skip(err)
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	done := make(chan error, 1)
	go func() {
		f, _, err := openRegular(root, "report.xml")
		if err == nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO was opened as a file")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("opening a FIFO blocks")
	}
	if err := os.WriteFile(filepath.Join(ws, "a"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, fi, err := openRegular(root, "a")
	if err != nil || fi.Size() != 5 {
		t.Fatal(fi, err)
	}
	f.Close()
}
