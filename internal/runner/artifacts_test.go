package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUploadArtifactsBlocksSymlinkEscapes(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symlink/fifo test requires unix")
	}

	// Create an outside directory with a secret file that must never be uploaded.
	base := t.TempDir()
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	const secretPayload = "TOP_SECRET_HOST_DATA"
	if err := os.WriteFile(outsideSecret, []byte(secretPayload), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create the job workspace.
	ws := filepath.Join(base, "ws")
	outDir := filepath.Join(ws, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "ok.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "real.txt"), []byte("in-ws"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Absolute symlink to outside file
	if err := os.Symlink(outsideSecret, filepath.Join(ws, "abs-leak")); err != nil {
		t.Fatal(err)
	}
	// 2. Relative symlink to outside file
	if err := os.Symlink("../outside/secret.txt", filepath.Join(ws, "rel-leak")); err != nil {
		t.Fatal(err)
	}
	// 3. Symlink to outside directory
	if err := os.Symlink(outsideDir, filepath.Join(ws, "dir-leak")); err != nil {
		t.Fatal(err)
	}
	// 4. Symlinks inside a legitimate directory artifact
	if err := os.Symlink(outsideSecret, filepath.Join(outDir, "nested-abs-leak")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside/secret.txt", filepath.Join(outDir, "nested-rel-leak")); err != nil {
		t.Fatal(err)
	}
	// 5. In-workspace symlink to a regular file inside ws (allowed)
	if err := os.Symlink("real.txt", filepath.Join(ws, "in-ws-link")); err != nil {
		t.Fatal(err)
	}
	// 6. FIFO (named pipe) that would hang forever if opened
	if err := syscall.Mkfifo(filepath.Join(ws, "hang.fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(outDir, "nested.fifo"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	uploaded := map[string][]byte{}
	r := &Runner{
		cfg: Config{Server: "http://forge.test", Token: "fgr_test"},
		http: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				b, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				name := req.URL.Query().Get("name")
				mu.Lock()
				uploaded[name] = b
				mu.Unlock()
				return &http.Response{
					StatusCode: 201,
					Body:       io.NopCloser(strings.NewReader(`{"id":1}`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}

	p := &ci.JobPayload{
		JobID: 42,
		Spec: ci.JobSpec{
			Artifacts: []string{
				"abs-leak",
				"rel-leak",
				"dir-leak",
				"dir-leak/*",
				"../outside/secret.txt",
				"hang.fifo",
				"in-ws-link",
				"out",
			},
		},
	}

	var logBuf bytes.Buffer
	r.uploadArtifacts(context.Background(), p, ws, &logBuf)

	// No escaping symlink or FIFO may ever be uploaded.
	for _, forbidden := range []string{"abs-leak", "rel-leak", "dir-leak", "dir-leak.tar.gz", "secret.txt", "hang.fifo"} {
		if _, ok := uploaded[forbidden]; ok {
			t.Errorf("unexpectedly uploaded forbidden artifact %q", forbidden)
		}
	}
	// No uploaded payload may contain the outside secret.
	for name, data := range uploaded {
		if bytes.Contains(data, []byte(secretPayload)) {
			t.Errorf("artifact %q leaked outside secret", name)
		}
	}

	// In-workspace symlink to a regular file inside ws succeeds.
	if got := string(uploaded["in-ws-link"]); got != "in-ws" {
		t.Errorf("in-ws-link = %q, want %q", got, "in-ws")
	}

	// Directory artifact out.tar.gz must contain out/ok.txt and MUST NOT contain any symlinks or FIFOs.
	tgz, ok := uploaded["out.tar.gz"]
	if !ok {
		t.Fatalf("missing out.tar.gz; uploaded keys = %v; log:\n%s", uploadedKeys(uploaded), logBuf.String())
	}
	entries := readTarGz(t, tgz)
	if got := string(entries["out/ok.txt"]); got != "hello" {
		t.Errorf("out.tar.gz out/ok.txt = %q, want %q", got, "hello")
	}
	for _, bad := range []string{"out/nested-abs-leak", "out/nested-rel-leak", "out/nested.fifo"} {
		if _, exists := entries[bad]; exists {
			t.Errorf("out.tar.gz should not contain %q", bad)
		}
	}
}

func uploadedKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func readTarGz(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	entries := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			t.Errorf("archive contains link entry %q -> %q", hdr.Name, hdr.Linkname)
		}
		var b []byte
		if hdr.Typeflag == tar.TypeReg {
			b, err = io.ReadAll(tr)
			if err != nil {
				t.Fatalf("tar read %s: %v", hdr.Name, err)
			}
		}
		entries[hdr.Name] = b
	}
	return entries
}
