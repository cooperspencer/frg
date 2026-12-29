package linuxpkg

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecurityDebDuplicatePackageRejected(t *testing.T) {
	// Duplicate Package: header (hijacking victim-pkg while passing authz as attacker-pkg)
	ctrl := []byte("Package: victim-pkg\nPackage: attacker-pkg\nVersion: 1.0-1\nArchitecture: amd64\n")
	if _, err := parseDebControl(ctrl); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate Package error, got: %v", err)
	}
	// Duplicate Version / Architecture rejected too
	for _, bad := range []string{
		"Package: ok\nVersion: 1.0\nVersion: 2.0\nArchitecture: amd64\n",
		"Package: ok\nVersion: 1.0\nArchitecture: amd64\nArchitecture: arm64\n",
		"Bad Field: x\nPackage: ok\nVersion: 1.0\nArchitecture: amd64\n",
	} {
		if _, err := parseDebControl([]byte(bad)); err == nil {
			t.Errorf("accepted malformed control:\n%s", bad)
		}
	}
}

func TestSecurityDebControlDecompressionBombRejected(t *testing.T) {
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	tw := tar.NewWriter(gw)
	// 20 MiB padding entry before control exceeds maxControlArchiveBytes (16 MiB)
	const padSize = 20 << 20
	if err := tw.WriteHeader(&tar.Header{Name: "pad.bin", Mode: 0o644, Size: padSize, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 1<<20)
	for range 20 {
		if _, err := tw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	ctrl := []byte("Package: ok\nVersion: 1.0\nArchitecture: amd64\n")
	_ = tw.WriteHeader(&tar.Header{Name: "control", Mode: 0o644, Size: int64(len(ctrl)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(ctrl)
	tw.Close()
	gw.Close()

	if _, err := extractDebControl("control.tar.gz", bytes.NewReader(gzBuf.Bytes())); err == nil {
		t.Fatal("extractDebControl accepted >16 MiB decompression bomb")
	}
}

func TestSecurityAPKDecompressionBombRejected(t *testing.T) {
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	tw := tar.NewWriter(gw)
	const padSize = 20 << 20
	if err := tw.WriteHeader(&tar.Header{Name: "pad.bin", Mode: 0o644, Size: padSize, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 1<<20)
	for range 20 {
		if _, err := tw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gw.Close()

	p := filepath.Join(t.TempDir(), "bomb.apk")
	if err := os.WriteFile(p, gzBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseAPK(p); err == nil {
		t.Fatal("ParseAPK accepted >16 MiB gzip bomb")
	}
}

func TestSecurityRPMGetStringsBounded(t *testing.T) {
	// Simulated malicious header claiming 1,000,000 NUL-terminated empty strings
	store := make([]byte, 1_000_000)
	h := &rpmHeader{
		entries: map[uint32]rpmIndexEntry{
			rpmTagBaseNames: {tag: rpmTagBaseNames, typ: rpmTypeStringArray, offset: 0, count: 1_000_000},
		},
		store: store,
	}
	got := h.getStrings(rpmTagBaseNames)
	if len(got) > maxRPMStringArray {
		t.Fatalf("getStrings returned %d items, exceeding cap %d", len(got), maxRPMStringArray)
	}
}
