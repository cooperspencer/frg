package linuxpkg

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

// BuildTestDeb creates a valid .deb archive using the specified compression ("gz", "xz", "zst", or "").
func BuildTestDeb(t *testing.T, control, comp string) []byte {
	t.Helper()
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	cb := []byte(control)
	if err := tw.WriteHeader(&tar.Header{Name: "./control", Mode: 0o644, Size: int64(len(cb)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	tw.Write(cb)
	tw.Close()

	var compBuf bytes.Buffer
	memberName := "control.tar"
	switch comp {
	case "gz":
		memberName = "control.tar.gz"
		gw := gzip.NewWriter(&compBuf)
		gw.Write(tarBuf.Bytes())
		gw.Close()
	case "xz":
		memberName = "control.tar.xz"
		xw, err := xz.NewWriter(&compBuf)
		if err != nil {
			t.Fatal(err)
		}
		xw.Write(tarBuf.Bytes())
		xw.Close()
	case "zst":
		memberName = "control.tar.zst"
		zw, err := zstd.NewWriter(&compBuf)
		if err != nil {
			t.Fatal(err)
		}
		zw.Write(tarBuf.Bytes())
		zw.Close()
	default:
		compBuf = tarBuf
	}

	var ar bytes.Buffer
	ar.WriteString("!<arch>\n")
	writeArMember := func(name string, body []byte) {
		fmt.Fprintf(&ar, "%-16s%-12d%-6d%-6d%-8o%-10d`\n", name, 1700000000, 0, 0, 0o100644, len(body))
		ar.Write(body)
		if len(body)%2 == 1 {
			ar.WriteByte('\n')
		}
	}
	writeArMember("debian-binary", []byte("2.0\n"))
	writeArMember(memberName, compBuf.Bytes())
	writeArMember("data.tar.gz", []byte{})
	return ar.Bytes()
}

// BuildTestRPM constructs a minimal valid binary RPM v4 file.
func BuildTestRPM(t *testing.T, name, ver, rel, arch string) []byte {
	t.Helper()
	var out bytes.Buffer

	// 96-byte Lead
	var lead [96]byte
	copy(lead[0:4], rpmLeadMagic[:])
	lead[4] = 3                              // major
	lead[5] = 0                              // minor
	binary.BigEndian.PutUint16(lead[6:8], 0) // binary rpm
	copy(lead[10:], name+"-"+ver+"-"+rel)
	out.Write(lead[:])

	// Signature header with 3-byte store to test 8-byte alignment padding!
	sigStore := []byte{1, 2, 3}
	writeHeader := func(entries []rpmIndexEntry, store []byte, pad8 bool) {
		out.Write(rpmHeaderMagic[:])
		out.Write([]byte{0, 0, 0, 0})
		binary.Write(&out, binary.BigEndian, uint32(len(entries)))
		binary.Write(&out, binary.BigEndian, uint32(len(store)))
		for _, e := range entries {
			binary.Write(&out, binary.BigEndian, e.tag)
			binary.Write(&out, binary.BigEndian, e.typ)
			binary.Write(&out, binary.BigEndian, e.offset)
			binary.Write(&out, binary.BigEndian, e.count)
		}
		out.Write(store)
		if pad8 && len(store)%8 != 0 {
			out.Write(make([]byte, 8-len(store)%8))
		}
	}
	writeHeader([]rpmIndexEntry{{tag: 1000, typ: rpmTypeBin, offset: 0, count: 3}}, sigStore, true)

	// Main header builder
	var store bytes.Buffer
	var entries []rpmIndexEntry
	addStr := func(tag uint32, typ uint32, s string) {
		off := uint32(store.Len())
		store.WriteString(s)
		store.WriteByte(0)
		entries = append(entries, rpmIndexEntry{tag: tag, typ: typ, offset: off, count: 1})
	}
	addStrArray := func(tag uint32, ss []string) {
		off := uint32(store.Len())
		for _, s := range ss {
			store.WriteString(s)
			store.WriteByte(0)
		}
		entries = append(entries, rpmIndexEntry{tag: tag, typ: rpmTypeStringArray, offset: off, count: uint32(len(ss))})
	}
	addU32 := func(tag uint32, vals ...uint32) {
		for store.Len()%4 != 0 {
			store.WriteByte(0)
		}
		off := uint32(store.Len())
		for _, v := range vals {
			binary.Write(&store, binary.BigEndian, v)
		}
		entries = append(entries, rpmIndexEntry{tag: tag, typ: rpmTypeInt32, offset: off, count: uint32(len(vals))})
	}
	addU16 := func(tag uint32, vals ...uint16) {
		for store.Len()%2 != 0 {
			store.WriteByte(0)
		}
		off := uint32(store.Len())
		for _, v := range vals {
			binary.Write(&store, binary.BigEndian, v)
		}
		entries = append(entries, rpmIndexEntry{tag: tag, typ: rpmTypeInt16, offset: off, count: uint32(len(vals))})
	}

	addStr(rpmTagName, rpmTypeString, name)
	addStr(rpmTagVersion, rpmTypeString, ver)
	addStr(rpmTagRelease, rpmTypeString, rel)
	addStr(rpmTagArch, rpmTypeString, arch)
	addStr(rpmTagSummary, rpmTypeI18NString, "Test RPM summary")
	addStr(rpmTagDescription, rpmTypeI18NString, "Longer test description")
	addStr(rpmTagLicense, rpmTypeString, "MIT")
	addStr(rpmTagURL, rpmTypeString, "https://example.com/"+name)
	addStr(rpmTagSourceRPM, rpmTypeString, name+"-"+ver+"-"+rel+".src.rpm")
	addU32(rpmTagBuildTime, 1700000000)
	addU32(rpmTagSize, 12345)
	addU32(rpmTagArchiveSize, 6789)
	addStrArray(rpmTagProvideName, []string{name})
	addU32(rpmTagProvideFlags, 0x08) // EQ
	addStrArray(rpmTagProvideVersion, []string{ver + "-" + rel})
	addStrArray(rpmTagRequireName, []string{"libc.so.6", "/bin/sh"})
	addU32(rpmTagRequireFlags, 0x0c, 0x200) // GE, SCRIPT_PRE
	addStrArray(rpmTagRequireVersion, []string{"2.34", ""})
	addStrArray(rpmTagDirNames, []string{"/usr/bin/", "/etc/"})
	addStrArray(rpmTagBaseNames, []string{name, name + ".conf"})
	addU32(rpmTagDirIndexes, 0, 1)
	addU16(rpmTagFileModes, 0o100755, 0o100644)
	addU32(rpmTagFileFlags, 0, 0)
	addU32(rpmTagChangelogTime, 1700000000)
	addStrArray(rpmTagChangelogName, []string{"Alice <alice@example.com>"})
	addStrArray(rpmTagChangelogText, []string{"- initial build"})

	writeHeader(entries, store.Bytes(), false)
	out.Write([]byte("fake-cpio-payload"))
	return out.Bytes()
}

// BuildTestAPK constructs a valid multi-stream Alpine .apk (optional signature stream + control + data).
func BuildTestAPK(t *testing.T, pkginfo string, withSig bool) (apkBytes []byte, wantChecksum string) {
	t.Helper()
	makeTarGZ := func(name string, body []byte, omitEOF bool) []byte {
		var tb bytes.Buffer
		tw := tar.NewWriter(&tb)
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		tw.Write(body)
		if omitEOF {
			tw.Flush()
		} else {
			tw.Close()
		}
		var gb bytes.Buffer
		gw := gzip.NewWriter(&gb)
		gw.Write(tb.Bytes())
		gw.Close()
		return gb.Bytes()
	}

	var out bytes.Buffer
	if withSig {
		out.Write(makeTarGZ(".SIGN.RSA256.test.rsa.pub", []byte("dummy-sig-bytes"), true))
	}
	ctrl := makeTarGZ(".PKGINFO", []byte(pkginfo), false)
	sum := sha1.Sum(ctrl)
	wantChecksum = "Q1" + base64.StdEncoding.EncodeToString(sum[:])
	out.Write(ctrl)
	out.Write(makeTarGZ("usr/bin/tool", []byte("#!/bin/sh\necho hi\n"), false))
	return out.Bytes(), wantChecksum
}

func TestDebParseBuildAndSign(t *testing.T) {
	control := `Package: mytool
Version: 1.2.3-1
Architecture: amd64
Maintainer: Alice <alice@example.com>
Depends: libc6 (>= 2.34)
Description: A sample tool
 Second line of description.
`
	for _, comp := range []string{"gz", "xz", "zst", ""} {
		t.Run("comp="+comp, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "mytool.deb")
			if err := os.WriteFile(p, BuildTestDeb(t, control, comp), 0o644); err != nil {
				t.Fatal(err)
			}
			m, err := ParseDeb(p)
			if err != nil {
				t.Fatalf("ParseDeb(%s): %v", comp, err)
			}
			if m.Package != "mytool" || m.Version != "1.2.3-1" || m.Architecture != "amd64" {
				t.Fatalf("unexpected meta: %+v", m)
			}
			if !strings.Contains(m.Description, "Second line") {
				t.Errorf("multiline description lost: %q", m.Description)
			}
			if m.Filename() != "mytool_1.2.3-1_amd64.deb" {
				t.Errorf("filename = %q", m.Filename())
			}
			if len(m.MD5) != 32 || len(m.SHA256) != 64 || len(m.SHA512) != 128 {
				t.Errorf("bad hashes: md5=%d sha256=%d sha512=%d", len(m.MD5), len(m.SHA256), len(m.SHA512))
			}

			pkgs := BuildDebPackages([]DebIndexEntry{{Meta: m, Filename: "pool/bookworm/main/mytool/" + m.Filename()}})
			if !strings.Contains(string(pkgs), "Package: mytool\n") || !strings.Contains(string(pkgs), "SHA256: "+m.SHA256) {
				t.Fatalf("bad Packages output:\n%s", pkgs)
			}
			pkgsGZ, err := GzipBytes(pkgs)
			if err != nil {
				t.Fatal(err)
			}
			rel := BuildDebRelease("frg", "acme", "bookworm", []string{"main"}, []string{"amd64"}, time.Unix(1700000000, 0), []DebReleaseFile{
				{Path: "main/binary-amd64/Packages", Data: pkgs},
				{Path: "main/binary-amd64/Packages.gz", Data: pkgsGZ},
			})
			if !strings.Contains(string(rel), "Codename: bookworm\n") || !strings.Contains(string(rel), "main/binary-amd64/Packages.gz") {
				t.Fatalf("bad Release:\n%s", rel)
			}
		})
	}

	// Test OpenPGP key generation, clearsign (InRelease), and detach sign (Release.gpg).
	pub, priv, fp, err := GeneratePGPKey("acme", "frg package repository signing key", "acme@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(fp) != 40 {
		t.Errorf("unexpected fingerprint %q", fp)
	}
	rel := []byte("Origin: frg\nSuite: bookworm\nCodename: bookworm\n")
	inRel, err := ClearSignPGP(priv, rel)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := VerifyPGPClearSign(pub, inRel)
	if err != nil {
		t.Fatalf("VerifyPGPClearSign: %v", err)
	}
	if strings.TrimSpace(string(plain)) != strings.TrimSpace(string(rel)) {
		t.Errorf("plaintext mismatch: %q vs %q", plain, rel)
	}
	sig, err := DetachSignPGP(priv, rel)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyPGPDetachSign(pub, rel, sig); err != nil {
		t.Fatalf("VerifyPGPDetachSign: %v", err)
	}
}

func TestRPMParseAndRepodata(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mytool.rpm")
	if err := os.WriteFile(p, BuildTestRPM(t, "mytool", "2.0.0", "1.el9", "x86_64"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := ParseRPM(p)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "mytool" || m.Version != "2.0.0" || m.Release != "1.el9" || m.Arch != "x86_64" {
		t.Fatalf("unexpected rpm meta: %+v", m)
	}
	if len(m.Provides) != 1 || m.Provides[0].Flags != "EQ" || m.Provides[0].Version != "2.0.0" || m.Provides[0].Release != "1.el9" {
		t.Errorf("provides = %+v", m.Provides)
	}
	if len(m.Requires) != 2 || !m.Requires[1].Pre {
		t.Errorf("requires = %+v", m.Requires)
	}
	if len(m.Files) != 2 || m.Files[0].Path != "/usr/bin/mytool" || m.Files[1].Path != "/etc/mytool.conf" {
		t.Errorf("files = %+v", m.Files)
	}
	if len(m.Changelogs) != 1 || m.Changelogs[0].Author != "Alice <alice@example.com>" {
		t.Errorf("changelogs = %+v", m.Changelogs)
	}

	rd, err := BuildRPMMetadata([]RPMIndexEntry{{Meta: m, Location: "packages/x86_64/" + m.Filename(), FileTime: 1700000100}}, time.Unix(1700000200, 0))
	if err != nil {
		t.Fatal(err)
	}
	var parsed xmlRepomd
	if err := xml.Unmarshal(rd.RepomdXML, &parsed); err != nil {
		t.Fatalf("repomd xml invalid: %v\n%s", err, rd.RepomdXML)
	}
	if len(parsed.Data) != 3 {
		t.Fatalf("expected 3 repomd data entries, got %d", len(parsed.Data))
	}
	gz, err := gzip.NewReader(bytes.NewReader(rd.PrimaryGZ))
	if err != nil {
		t.Fatal(err)
	}
	primBytes, _ := io.ReadAll(gz)
	gz.Close()
	if !strings.Contains(string(primBytes), `<name>mytool</name>`) || !strings.Contains(string(primBytes), `/usr/bin/mytool`) {
		t.Fatalf("unexpected primary.xml:\n%s", primBytes)
	}
}

func TestAPKParseAndIndexSign(t *testing.T) {
	pkginfo := `# generated
pkgname = mytool
pkgver = 1.0.0-r0
pkgdesc = Sample Alpine tool
url = https://example.com/mytool
builddate = 1700000000
size = 4096
arch = x86_64
origin = mytool
license = MIT
depend = musl
provides = cmd:mytool=1.0.0-r0
`
	for _, withSig := range []bool{false, true} {
		t.Run(fmt.Sprintf("signed=%v", withSig), func(t *testing.T) {
			raw, wantSum := BuildTestAPK(t, pkginfo, withSig)
			p := filepath.Join(t.TempDir(), "mytool.apk")
			if err := os.WriteFile(p, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			m, err := ParseAPK(p)
			if err != nil {
				t.Fatalf("ParseAPK: %v", err)
			}
			if m.Name != "mytool" || m.Version != "1.0.0-r0" || m.Arch != "x86_64" {
				t.Fatalf("unexpected apk meta: %+v", m)
			}
			if m.Checksum != wantSum {
				t.Errorf("checksum = %q, want %q", m.Checksum, wantSum)
			}
			if len(m.Depends) != 1 || m.Depends[0] != "musl" {
				t.Errorf("depends = %v", m.Depends)
			}

			pub, priv, _, err := GenerateRSAKey()
			if err != nil {
				t.Fatal(err)
			}
			idxBytes, err := BuildAPKIndex("acme alpine repo", []*APKMeta{m}, "acme@example.com.rsa.pub", priv, time.Unix(1700000000, 0))
			if err != nil {
				t.Fatal(err)
			}

			// Verify APKINDEX.tar.gz consists of 2 gzip streams and stream 1's signature verifies stream 2!
			br := bufio.NewReader(bytes.NewReader(idxBytes))
			gz1, err := gzip.NewReader(br)
			if err != nil {
				t.Fatal(err)
			}
			gz1.Multistream(false)
			sigTarBytes, err := io.ReadAll(gz1)
			if err != nil {
				t.Fatal(err)
			}
			gz1.Close()
			// Signature tar must NOT end with 1024 zero EOF blocks (just 512 header + padded sig).
			if len(sigTarBytes) != 1024 { // 512 header + 384-byte RSA3072 sig padded to 512 = 1024
				t.Errorf("unexpected sig tar size %d (should not include 1024-byte EOF trailer)", len(sigTarBytes))
			}
			tr1 := tar.NewReader(bytes.NewReader(sigTarBytes))
			hdr, err := tr1.Next()
			if err != nil {
				t.Fatal(err)
			}
			if hdr.Name != ".SIGN.RSA256.acme@example.com.rsa.pub" {
				t.Errorf("sig name = %q", hdr.Name)
			}
			sigBytes, _ := io.ReadAll(tr1)

			// Remaining bytes are Stream 2 (exact gzip bytes signed by sigBytes).
			stream2, err := io.ReadAll(br)
			if err != nil {
				t.Fatal(err)
			}
			if err := VerifyRSA256(pub, stream2, sigBytes); err != nil {
				t.Fatalf("VerifyRSA256 on stream2 failed: %v", err)
			}

			// Decompress Stream 2 and check DESCRIPTION + APKINDEX.
			gz2, err := gzip.NewReader(bytes.NewReader(stream2))
			if err != nil {
				t.Fatal(err)
			}
			tr2 := tar.NewReader(gz2)
			files := map[string]string{}
			for {
				h, err := tr2.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(tr2)
				files[h.Name] = string(b)
			}
			gz2.Close()
			if !strings.Contains(files["APKINDEX"], "C:"+wantSum+"\nP:mytool\nV:1.0.0-r0\n") {
				t.Errorf("unexpected APKINDEX:\n%s", files["APKINDEX"])
			}
			if !strings.Contains(files["DESCRIPTION"], "acme alpine repo") {
				t.Errorf("unexpected DESCRIPTION: %q", files["DESCRIPTION"])
			}
		})
	}
}
