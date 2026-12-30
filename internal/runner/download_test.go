package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type entry struct {
	name, body, link string
	typ              byte
}

func tgz(t *testing.T, es ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, e := range es {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Typeflag: typ, Mode: 0o755, Size: int64(len(e.body)), Linkname: e.link}
		if typ != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return b.Bytes()
}

func newUnpacker(t *testing.T, ws string, bytes int64, files int) *unpacker {
	t.Helper()
	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return &unpacker{root: root, bytes: bytes, files: files}
}

func TestUnpackRoundTrip(t *testing.T) {
	t.Parallel()

	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "dist", "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "dist", "app"), []byte("binary"), 0o755)
	os.WriteFile(filepath.Join(src, "dist", "sub", "data.txt"), []byte("data"), 0o644)
	root, err := os.OpenRoot(src)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var b bytes.Buffer
	if err := tarDir(&b, root, "dist"); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	u := newUnpacker(t, ws, 1<<20, 100)
	if err := u.unpack("in", &b); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "in", "dist", "sub", "data.txt")); string(got) != "data" {
		t.Errorf("data.txt: %q", got)
	}
	fi, err := os.Stat(filepath.Join(ws, "in", "dist", "app"))
	if err != nil || (runtime.GOOS != "windows" && fi.Mode()&0o100 == 0) {
		t.Errorf("app: %v %v", fi, err)
	}
	// a second copy would replace files
	b.Reset()
	tarDir(&b, root, "dist")
	if err := u.unpack("in", &b); err == nil || !strings.Contains(err.Error(), "exists already") {
		t.Errorf("overwrite: %v", err)
	}
}

func TestUnpackRefusesEscapes(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	os.MkdirAll(ws, 0o755)
	os.MkdirAll(outside, 0o755)
	if runtime.GOOS != "windows" {
		// a symlink in the checkout that points outside
		os.Symlink(outside, filepath.Join(ws, "link"))
	}
	for name, es := range map[string][]entry{
		"dot dot":       {{name: "../evil", body: "x"}},
		"nested":        {{name: "a/../../evil", body: "x"}},
		"absolute":      {{name: "/tmp/evil", body: "x"}},
		"symlink entry": {{name: "s", typ: tar.TypeSymlink, link: "/etc"}},
		"hard link":     {{name: "h", typ: tar.TypeLink, link: "../outside/x"}},
		"through link":  {{name: "link/evil", body: "x"}},
		"device":        {{name: "d", typ: tar.TypeChar}},
	} {
		if name == "through link" && runtime.GOOS == "windows" {
			continue
		}
		u := newUnpacker(t, ws, 1<<20, 100)
		if err := u.unpack(".", bytes.NewReader(tgz(t, es...))); err == nil {
			t.Errorf("%s: unpacked", name)
		}
	}
	if es, _ := os.ReadDir(outside); len(es) > 0 {
		t.Errorf("wrote outside the workspace: %v", es)
	}
	if _, err := os.Lstat(filepath.Join(base, "evil")); err == nil {
		t.Error("wrote ../evil")
	}
	// plain files with a bad name, or into a path through the link
	u := newUnpacker(t, ws, 1<<20, 100)
	if _, err := localPath(".", "../x"); err == nil {
		t.Error("localPath ../x")
	}
	if runtime.GOOS != "windows" {
		if err := u.file("link/x", 0, strings.NewReader("x")); err == nil {
			t.Error("file through symlink")
		}
	}
}

func TestUnpackLimits(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	u := newUnpacker(t, ws, 10, 100)
	err := u.unpack(".", bytes.NewReader(tgz(t, entry{name: "big", body: strings.Repeat("x", 11)})))
	if !errors.Is(err, errDownloadLimit) {
		t.Errorf("size: %v", err)
	}
	u = newUnpacker(t, ws, 1<<20, 3)
	err = u.unpack("many", bytes.NewReader(tgz(t, entry{name: "a"}, entry{name: "b"}, entry{name: "c"}, entry{name: "d"})))
	if !errors.Is(err, errDownloadLimit) {
		t.Errorf("files: %v", err)
	}
	// the budget is shared by all downloads of the job
	u = newUnpacker(t, ws, 10, 100)
	if err := u.file("one", 0, strings.NewReader("123456")); err != nil {
		t.Fatal(err)
	}
	if err := u.file("two", 0, strings.NewReader("123456")); !errors.Is(err, errDownloadLimit) {
		t.Errorf("shared budget: %v", err)
	}
}
