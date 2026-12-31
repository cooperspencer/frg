package linuxpkg

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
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

func TestSecurityRPMQuadraticPathOOMAndHyphenVersionRejected(t *testing.T) {
	t.Parallel()

	// Build a minimal valid RPM header with a 1 MiB dirNames[0] repeated across
	// 4,096 baseNames (~4 GiB of naive concatenation) and verify ParseRPM
	// rejects it immediately due to rpmMaxFilePathsBytes / rpmMaxSinglePathLen.
	buildRPM := func(name, version, release, arch string, dirName string, baseCount int) string {
		t.Helper()
		var buf bytes.Buffer
		// 96-byte lead
		var lead [rpmLeadSize]byte
		copy(lead[0:4], rpmLeadMagic[:])
		lead[4] = 3 // major
		buf.Write(lead[:])

		writeHeader := func(entries []struct {
			tag  uint32
			typ  uint32
			cnt  uint32
			data []byte
		}) {
			var store bytes.Buffer
			type idx struct{ tag, typ, off, cnt uint32 }
			var idxs []idx
			for _, e := range entries {
				// Align int32 tags to 4 bytes
				if e.typ == rpmTypeInt32 {
					for store.Len()%4 != 0 {
						store.WriteByte(0)
					}
				}
				idxs = append(idxs, idx{e.tag, e.typ, uint32(store.Len()), e.cnt})
				store.Write(e.data)
			}
			buf.Write(rpmHeaderMagic[:])
			buf.Write([]byte{0, 0, 0, 0})
			var hdr [8]byte
			hdr[0], hdr[1], hdr[2], hdr[3] = byte(len(idxs)>>24), byte(len(idxs)>>16), byte(len(idxs)>>8), byte(len(idxs))
			sl := store.Len()
			hdr[4], hdr[5], hdr[6], hdr[7] = byte(sl>>24), byte(sl>>16), byte(sl>>8), byte(sl)
			buf.Write(hdr[:])
			for _, ix := range idxs {
				var ent [16]byte
				for j, v := range []uint32{ix.tag, ix.typ, ix.off, ix.cnt} {
					ent[j*4] = byte(v >> 24)
					ent[j*4+1] = byte(v >> 16)
					ent[j*4+2] = byte(v >> 8)
					ent[j*4+3] = byte(v)
				}
				buf.Write(ent[:])
			}
			buf.Write(store.Bytes())
		}

		// Empty signature header (0 entries, 0 store bytes)
		writeHeader(nil)

		var baseBuf, idxBuf bytes.Buffer
		for i := range baseCount {
			baseBuf.WriteString("f")
			baseBuf.WriteByte(0)
			_ = i
			idxBuf.Write([]byte{0, 0, 0, 0})
		}
		entries := []struct {
			tag  uint32
			typ  uint32
			cnt  uint32
			data []byte
		}{
			{rpmTagName, rpmTypeString, 1, append([]byte(name), 0)},
			{rpmTagVersion, rpmTypeString, 1, append([]byte(version), 0)},
			{rpmTagRelease, rpmTypeString, 1, append([]byte(release), 0)},
			{rpmTagArch, rpmTypeString, 1, append([]byte(arch), 0)},
		}
		if baseCount > 0 {
			entries = append(entries,
				struct {
					tag  uint32
					typ  uint32
					cnt  uint32
					data []byte
				}{rpmTagDirNames, rpmTypeStringArray, 1, append([]byte(dirName), 0)},
				struct {
					tag  uint32
					typ  uint32
					cnt  uint32
					data []byte
				}{rpmTagDirIndexes, rpmTypeInt32, uint32(baseCount), idxBuf.Bytes()},
				struct {
					tag  uint32
					typ  uint32
					cnt  uint32
					data []byte
				}{rpmTagBaseNames, rpmTypeStringArray, uint32(baseCount), baseBuf.Bytes()},
			)
		}
		writeHeader(entries)
		p := filepath.Join(t.TempDir(), name+".rpm")
		if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Quadratic expansion bomb (500-byte dir * 5000 files > 2 MiB) -> rejected!
	bomb := buildRPM("bomb", "1.0", "1", "x86_64", "/"+strings.Repeat("a", 500)+"/", 5000)
	if _, err := ParseRPM(bomb); err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Fatalf("ParseRPM accepted quadratic file-list bomb: %v", err)
	}

	// 2. Hyphenated Version (filename collision attack: core + lib-1.0 vs core-lib + 1.0) -> rejected!
	hyphenVer := buildRPM("core", "lib-1.0", "1", "x86_64", "", 0)
	if _, err := ParseRPM(hyphenVer); err == nil || !strings.Contains(err.Error(), "invalid rpm Version") {
		t.Fatalf("ParseRPM accepted hyphenated Version: %v", err)
	}
}

func TestSecurityAPKDuplicateAndCollidingVersionRejected(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"pkgname = victim\npkgname = attacker\npkgver = 1.0-r0\narch = x86_64\n",
		"pkgname = core\npkgver = lib-1.0-r0\narch = x86_64\n",
	} {
		if _, err := parsePKGINFO([]byte(bad)); err == nil {
			t.Errorf("parsePKGINFO accepted malformed/colliding metadata:\n%s", bad)
		}
	}
}

// Every tag of a header may point at the same bytes, so a store within its
// size limit could be copied many times over.
func TestSecurityRPMOverlappingStringsBounded(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	var lead [rpmLeadSize]byte
	copy(lead[:], rpmLeadMagic[:])
	out.Write(lead[:])
	header := func(store []byte, entries ...rpmIndexEntry) {
		out.Write(rpmHeaderMagic[:])
		binary.Write(&out, binary.BigEndian, []uint32{0, uint32(len(entries)), uint32(len(store))})
		for _, e := range entries {
			binary.Write(&out, binary.BigEndian, []uint32{e.tag, e.typ, e.offset, e.count})
		}
		out.Write(store)
	}
	header(nil)
	store := append([]byte("1\x00"), bytes.Repeat([]byte("a"), 4<<20)...)
	entries := []rpmIndexEntry{
		{rpmTagName, rpmTypeString, 0, 1}, {rpmTagVersion, rpmTypeString, 0, 1},
		{rpmTagRelease, rpmTypeString, 0, 1}, {rpmTagArch, rpmTypeString, 0, 1},
	}
	for _, tag := range []uint32{rpmTagSummary, rpmTagDescription, rpmTagLicense, rpmTagVendor, rpmTagGroup, rpmTagURL,
		rpmTagPackager, rpmTagBuildHost, rpmTagSourceRPM, rpmTagProvideName, rpmTagRequireName, rpmTagConflictName, rpmTagObsoleteName} {
		entries = append(entries, rpmIndexEntry{tag, rpmTypeString, 2, 1})
	}
	header(store, entries...)
	p := filepath.Join(t.TempDir(), "overlap.rpm")
	if err := os.WriteFile(p, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := ParseRPM(p); err == nil || !strings.Contains(err.Error(), "maximum total size") {
		t.Fatalf("ParseRPM = %v, %v; want the string limit", m != nil, err)
	}
}
