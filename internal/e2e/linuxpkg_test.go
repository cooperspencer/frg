package e2e

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/linuxpkg"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

func makeDebBytes(t *testing.T, pkg, ver, arch, comp string) []byte {
	t.Helper()
	control := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: Test <test@example.com>\nDescription: %s package\n", pkg, ver, arch, pkg)
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	tw.WriteHeader(&tar.Header{Name: "./control", Mode: 0o644, Size: int64(len(control)), Typeflag: tar.TypeReg})
	tw.Write([]byte(control))
	tw.Close()

	var compBuf bytes.Buffer
	member := "control.tar.gz"
	switch comp {
	case "xz":
		member = "control.tar.xz"
		xw, _ := xz.NewWriter(&compBuf)
		xw.Write(tarBuf.Bytes())
		xw.Close()
	case "zst":
		member = "control.tar.zst"
		zw, _ := zstd.NewWriter(&compBuf)
		zw.Write(tarBuf.Bytes())
		zw.Close()
	default:
		gw := gzip.NewWriter(&compBuf)
		gw.Write(tarBuf.Bytes())
		gw.Close()
	}

	var ar bytes.Buffer
	ar.WriteString("!<arch>\n")
	writeMember := func(name string, body []byte) {
		fmt.Fprintf(&ar, "%-16s%-12d%-6d%-6d%-8o%-10d`\n", name, 1700000000, 0, 0, 0o100644, len(body))
		ar.Write(body)
		if len(body)%2 == 1 {
			ar.WriteByte('\n')
		}
	}
	writeMember("debian-binary", []byte("2.0\n"))
	writeMember(member, compBuf.Bytes())
	writeMember("data.tar.gz", []byte("payload-"+pkg+"-"+ver))
	return ar.Bytes()
}

func makeRPMBytes(t *testing.T, name, ver, rel, arch string) []byte {
	t.Helper()
	var out bytes.Buffer
	var lead [96]byte
	copy(lead[0:4], []byte{0xed, 0xab, 0xee, 0xdb})
	lead[4] = 3
	out.Write(lead[:])

	writeHdr := func(entries [][4]uint32, st []byte, pad8 bool) {
		out.Write([]byte{0x8e, 0xad, 0xe8, 0x01, 0, 0, 0, 0})
		binary.Write(&out, binary.BigEndian, uint32(len(entries)))
		binary.Write(&out, binary.BigEndian, uint32(len(st)))
		for _, e := range entries {
			for _, v := range e {
				binary.Write(&out, binary.BigEndian, v)
			}
		}
		out.Write(st)
		if pad8 && len(st)%8 != 0 {
			out.Write(make([]byte, 8-len(st)%8))
		}
	}
	writeHdr([][4]uint32{{1000, 7, 0, 2}}, []byte{1, 2}, true)

	var st bytes.Buffer
	var entries [][4]uint32
	addStr := func(tag uint32, s string) {
		off := uint32(st.Len())
		st.WriteString(s)
		st.WriteByte(0)
		entries = append(entries, [4]uint32{tag, 6, off, 1})
	}
	addStr(1000, name)
	addStr(1001, ver)
	addStr(1002, rel)
	addStr(1022, arch)
	addStr(1004, name+" summary")
	addStr(1005, name+" description")
	addStr(1014, "MIT")
	writeHdr(entries, st.Bytes(), false)
	out.WriteString("rpm-payload-" + name + "-" + ver)
	return out.Bytes()
}

func makeAPKBytes(t *testing.T, name, ver, arch string) ([]byte, string) {
	t.Helper()
	pkginfo := fmt.Sprintf("pkgname = %s\npkgver = %s\narch = %s\nsize = 2048\npkgdesc = %s apk\nlicense = MIT\n", name, ver, arch, name)
	tarGZ := func(fname string, body []byte, omitEOF bool) []byte {
		var tb bytes.Buffer
		tw := tar.NewWriter(&tb)
		tw.WriteHeader(&tar.Header{Name: fname, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg, Format: tar.FormatUSTAR})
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
	ctrl := tarGZ(".PKGINFO", []byte(pkginfo), false)
	sum := sha1.Sum(ctrl)
	want := "Q1" + base64.StdEncoding.EncodeToString(sum[:])
	var out bytes.Buffer
	out.Write(tarGZ(".SIGN.RSA256.builder.rsa.pub", []byte("sig"), true))
	out.Write(ctrl)
	out.Write(tarGZ("usr/bin/"+name, []byte("#!/bin/sh\n"), false))
	return out.Bytes(), want
}

func TestDebianRepository(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "mytool", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "secrettool", "", true); err != nil {
		t.Fatal(err)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")

	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	anon := &reg{t: t, base: e.srv.URL}
	asBob := &reg{t: t, base: e.srv.URL, user: "bob", pass: bobTok}

	debAmd64 := makeDebBytes(t, "mytool", "1.0.0-1", "amd64", "zst")
	debAll := makeDebBytes(t, "mytool", "1.0.0-1", "all", "xz")
	debSecret := makeDebBytes(t, "secrettool", "1.0.0-1", "amd64", "gz")

	// Auth checks on upload.
	if resp, _ := anon.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/upload", debAmd64, nil); resp.StatusCode != 401 {
		t.Fatalf("anon upload = %d, want 401", resp.StatusCode)
	}
	if resp, _ := asBob.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/upload", debAmd64, nil); resp.StatusCode != 403 {
		t.Fatalf("bob upload = %d, want 403", resp.StatusCode)
	}

	// Upload public + arch-all + private .debs.
	if resp, body := admin.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/upload", debAmd64, nil); resp.StatusCode != 201 {
		t.Fatalf("upload amd64: %d %s", resp.StatusCode, body)
	}
	if resp, _ := admin.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/upload", debAmd64, nil); resp.StatusCode != 409 {
		t.Errorf("duplicate upload = %d, want 409", resp.StatusCode)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/mytool_1.0.0-1_all.deb", debAll, nil); resp.StatusCode != 201 {
		t.Fatalf("upload all: %d %s", resp.StatusCode, body)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/upload", debSecret, nil); resp.StatusCode != 201 {
		t.Fatalf("upload secret: %d %s", resp.StatusCode, body)
	}

	// Fetch PGP public key anonymously.
	resp, pubKey := anon.do("GET", "/api/packages/admin/debian/repository.key", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(pubKey), "BEGIN PGP PUBLIC KEY BLOCK") {
		t.Fatalf("repository.key: %d %s", resp.StatusCode, pubKey)
	}

	// Fetch & verify Release, InRelease, Release.gpg anonymously.
	resp, rel := anon.do("GET", "/api/packages/admin/debian/dists/bookworm/Release", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("Release: %d %s", resp.StatusCode, rel)
	}
	resp, inRel := anon.do("GET", "/api/packages/admin/debian/dists/bookworm/InRelease", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("InRelease: %d", resp.StatusCode)
	}
	if _, err := linuxpkg.VerifyPGPClearSign(string(pubKey), inRel); err != nil {
		t.Fatalf("InRelease signature invalid: %v", err)
	}
	resp, relSig := anon.do("GET", "/api/packages/admin/debian/dists/bookworm/Release.gpg", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("Release.gpg: %d", resp.StatusCode)
	}
	if err := linuxpkg.VerifyPGPDetachSign(string(pubKey), rel, relSig); err != nil {
		t.Fatalf("Release.gpg signature invalid: %v", err)
	}

	// Anonymous Packages contains mytool (amd64 + all), does NOT leak secrettool!
	resp, pkgs := anon.do("GET", "/api/packages/admin/debian/dists/bookworm/main/binary-amd64/Packages", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("anon Packages: %d", resp.StatusCode)
	}
	if !strings.Contains(string(pkgs), "Package: mytool\n") || !strings.Contains(string(pkgs), "Architecture: all\n") {
		t.Errorf("anon Packages missing mytool/all:\n%s", pkgs)
	}
	if strings.Contains(string(pkgs), "secrettool") {
		t.Errorf("anon Packages leaked private secrettool:\n%s", pkgs)
	}
	resp, pkgsGZ := anon.do("GET", "/api/packages/admin/debian/dists/bookworm/main/binary-amd64/Packages.gz", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("Packages.gz: %d", resp.StatusCode)
	}
	gz, err := gzip.NewReader(bytes.NewReader(pkgsGZ))
	if err != nil {
		t.Fatal(err)
	}
	ungz, _ := io.ReadAll(gz)
	gz.Close()
	if !bytes.Equal(ungz, pkgs) {
		t.Error("Packages.gz content differs from Packages")
	}

	// Authenticated admin sees both mytool and secrettool!
	resp, adminPkgs := admin.do("GET", "/api/packages/admin/debian/dists/bookworm/main/binary-amd64/Packages", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(adminPkgs), "Package: secrettool\n") {
		t.Errorf("admin Packages missing secrettool: %d\n%s", resp.StatusCode, adminPkgs)
	}

	// Download public .deb anonymously, private .deb blocked.
	resp, dl := anon.do("GET", "/api/packages/admin/debian/pool/bookworm/main/mytool/mytool_1.0.0-1_amd64.deb", nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(dl, debAmd64) {
		t.Fatalf("download public deb: %d len=%d", resp.StatusCode, len(dl))
	}
	if resp, _ := anon.do("GET", "/api/packages/admin/debian/pool/bookworm/main/secrettool/secrettool_1.0.0-1_amd64.deb", nil, nil); resp.StatusCode != 401 {
		t.Errorf("anon download private deb = %d, want 401", resp.StatusCode)
	}
	if resp, _ := asBob.do("GET", "/api/packages/admin/debian/pool/bookworm/main/secrettool/secrettool_1.0.0-1_amd64.deb", nil, nil); resp.StatusCode != 404 {
		t.Errorf("bob download private deb = %d, want 404", resp.StatusCode)
	}

	// Delete & re-upload.
	if resp, _ := admin.do("DELETE", "/api/packages/admin/debian/pool/bookworm/main/mytool/mytool_1.0.0-1_amd64.deb", nil, nil); resp.StatusCode != 204 {
		t.Fatalf("delete deb = %d, want 204", resp.StatusCode)
	}
	if resp, _ := admin.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/upload", debAmd64, nil); resp.StatusCode != 201 {
		t.Fatalf("re-upload after delete = %d, want 201", resp.StatusCode)
	}
}

func TestRPMRepository(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "mytool", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "secrettool", "", true); err != nil {
		t.Fatal(err)
	}

	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	anon := &reg{t: t, base: e.srv.URL}

	rpmPub := makeRPMBytes(t, "mytool", "2.0.0", "1.el9", "x86_64")
	rpmPriv := makeRPMBytes(t, "secrettool", "1.0.0", "1.el9", "x86_64")

	// Upload into root repo and into el9 group.
	if resp, body := admin.do("PUT", "/api/packages/admin/rpm/upload", rpmPub, nil); resp.StatusCode != 201 {
		t.Fatalf("upload root rpm: %d %s", resp.StatusCode, body)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/rpm/el9/upload", rpmPub, nil); resp.StatusCode != 201 {
		t.Fatalf("upload el9 rpm: %d %s", resp.StatusCode, body)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/rpm/el9/upload", rpmPriv, nil); resp.StatusCode != 201 {
		t.Fatalf("upload el9 private rpm: %d %s", resp.StatusCode, body)
	}

	// .repo files.
	resp, repoFile := anon.do("GET", "/api/packages/admin/rpm/el9.repo", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(repoFile), "repo_gpgcheck=1") || !strings.Contains(string(repoFile), "/api/packages/admin/rpm/el9") {
		t.Fatalf("el9.repo: %d\n%s", resp.StatusCode, repoFile)
	}
	resp, rootRepoFile := anon.do("GET", "/api/packages/admin/rpm.repo", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(rootRepoFile), "/api/packages/admin/rpm\n") {
		t.Fatalf("rpm.repo: %d\n%s", resp.StatusCode, rootRepoFile)
	}

	// Verify repomd.xml + repomd.xml.asc against repository.key.
	_, pubKey := anon.do("GET", "/api/packages/admin/rpm/repository.key", nil, nil)
	resp, repomdBytes := anon.do("GET", "/api/packages/admin/rpm/el9/repodata/repomd.xml", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("repomd.xml: %d %s", resp.StatusCode, repomdBytes)
	}
	resp, repomdSig := anon.do("GET", "/api/packages/admin/rpm/el9/repodata/repomd.xml.asc", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("repomd.xml.asc: %d", resp.StatusCode)
	}
	if err := linuxpkg.VerifyPGPDetachSign(string(pubKey), repomdBytes, repomdSig); err != nil {
		t.Fatalf("repomd.xml.asc signature invalid: %v", err)
	}

	var parsed struct {
		Data []struct {
			Type     string `xml:"type,attr"`
			Location struct {
				Href string `xml:"href,attr"`
			} `xml:"location"`
		} `xml:"data"`
	}
	if err := xml.Unmarshal(repomdBytes, &parsed); err != nil {
		t.Fatal(err)
	}
	var primaryHref string
	for _, d := range parsed.Data {
		if d.Type == "primary" {
			primaryHref = d.Location.Href
		}
	}
	if primaryHref == "" {
		t.Fatal("primary href missing from repomd.xml")
	}

	// Fetch primary.xml.gz anonymously: mytool yes, secrettool no.
	resp, primGZ := anon.do("GET", "/api/packages/admin/rpm/el9/"+primaryHref, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("primary.xml.gz: %d", resp.StatusCode)
	}
	gz, err := gzip.NewReader(bytes.NewReader(primGZ))
	if err != nil {
		t.Fatal(err)
	}
	primXML, _ := io.ReadAll(gz)
	gz.Close()
	if !strings.Contains(string(primXML), "<name>mytool</name>") || strings.Contains(string(primXML), "secrettool") {
		t.Errorf("unexpected anon primary.xml:\n%s", primXML)
	}

	// Authenticated admin sees secrettool in primary.xml.gz too.
	resp, adminPrimGZ := admin.do("GET", "/api/packages/admin/rpm/el9/repodata/primary.xml.gz", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("admin primary.xml.gz: %d", resp.StatusCode)
	}
	gz2, _ := gzip.NewReader(bytes.NewReader(adminPrimGZ))
	adminPrimXML, _ := io.ReadAll(gz2)
	gz2.Close()
	if !strings.Contains(string(adminPrimXML), "<name>secrettool</name>") {
		t.Errorf("admin primary.xml missing secrettool:\n%s", adminPrimXML)
	}

	// Download public .rpm anonymously.
	resp, dl := anon.do("GET", "/api/packages/admin/rpm/el9/packages/x86_64/mytool-2.0.0-1.el9.x86_64.rpm", nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(dl, rpmPub) {
		t.Fatalf("download rpm: %d len=%d", resp.StatusCode, len(dl))
	}

	// Delete RPM.
	if resp, _ := admin.do("DELETE", "/api/packages/admin/rpm/el9/packages/x86_64/mytool-2.0.0-1.el9.x86_64.rpm", nil, nil); resp.StatusCode != 204 {
		t.Fatalf("delete rpm = %d", resp.StatusCode)
	}
	// Now el9 only has private secrettool, so anonymous repomd.xml returns 401 (auth challenge)!
	if resp, _ := anon.do("GET", "/api/packages/admin/rpm/el9/repodata/repomd.xml", nil, nil); resp.StatusCode != 401 {
		t.Errorf("anon repomd with only private rpms = %d, want 401", resp.StatusCode)
	}
}

func TestAlpineRepository(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "mytool", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "secrettool", "", true); err != nil {
		t.Fatal(err)
	}

	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	anon := &reg{t: t, base: e.srv.URL}

	apkPub, wantSum := makeAPKBytes(t, "mytool", "1.0.0-r0", "x86_64")
	apkPriv, _ := makeAPKBytes(t, "secrettool", "1.0.0-r0", "x86_64")

	if resp, body := admin.do("PUT", "/api/packages/admin/alpine/v3.20/main", apkPub, nil); resp.StatusCode != 201 {
		t.Fatalf("upload public apk: %d %s", resp.StatusCode, body)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/alpine/v3.20/main/secrettool-1.0.0-r0.apk", apkPriv, nil); resp.StatusCode != 201 {
		t.Fatalf("upload private apk: %d %s", resp.StatusCode, body)
	}

	// Fetch RSA public key.
	resp, pubPEM := anon.do("GET", "/api/packages/admin/alpine/key", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(pubPEM), "BEGIN PUBLIC KEY") {
		t.Fatalf("alpine key: %d %s", resp.StatusCode, pubPEM)
	}

	// Fetch & verify APKINDEX.tar.gz anonymously.
	resp, idxBytes := anon.do("GET", "/api/packages/admin/alpine/v3.20/main/x86_64/APKINDEX.tar.gz", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("APKINDEX.tar.gz: %d", resp.StatusCode)
	}
	br := bufio.NewReader(bytes.NewReader(idxBytes))
	gz1, err := gzip.NewReader(br)
	if err != nil {
		t.Fatal(err)
	}
	gz1.Multistream(false)
	sigTar, _ := io.ReadAll(gz1)
	gz1.Close()
	tr1 := tar.NewReader(bytes.NewReader(sigTar))
	hdr, err := tr1.Next()
	if err != nil || !strings.HasPrefix(hdr.Name, ".SIGN.RSA256.") {
		t.Fatalf("sig tar header: %v %v", hdr, err)
	}
	sig, _ := io.ReadAll(tr1)
	stream2, _ := io.ReadAll(br)
	if err := linuxpkg.VerifyRSA256(string(pubPEM), stream2, sig); err != nil {
		t.Fatalf("APKINDEX RSA signature invalid: %v", err)
	}

	gz2, _ := gzip.NewReader(bytes.NewReader(stream2))
	tr2 := tar.NewReader(gz2)
	var idxText string
	for {
		h, err := tr2.Next()
		if err == io.EOF {
			break
		}
		if h.Name == "APKINDEX" {
			b, _ := io.ReadAll(tr2)
			idxText = string(b)
		}
	}
	gz2.Close()
	if !strings.Contains(idxText, "C:"+wantSum+"\nP:mytool\n") {
		t.Errorf("APKINDEX missing mytool:\n%s", idxText)
	}
	if strings.Contains(idxText, "secrettool") {
		t.Errorf("anon APKINDEX leaked secrettool:\n%s", idxText)
	}

	// Download public .apk anonymously, private .apk blocked.
	resp, dl := anon.do("GET", "/api/packages/admin/alpine/v3.20/main/x86_64/mytool-1.0.0-r0.apk", nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(dl, apkPub) {
		t.Fatalf("download apk: %d len=%d", resp.StatusCode, len(dl))
	}
	if resp, _ := anon.do("GET", "/api/packages/admin/alpine/v3.20/main/x86_64/secrettool-1.0.0-r0.apk", nil, nil); resp.StatusCode != 401 {
		t.Errorf("anon download private apk = %d, want 401", resp.StatusCode)
	}
}

func TestLinuxPackagesCLIAPIGCRekeyAndCI(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	f := e.f
	repo, err := f.CreateRepo(ctx, e.admin, "admin", "mytool", "", false)
	if err != nil {
		t.Fatal(err)
	}
	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}

	deb := makeDebBytes(t, "mytool", "1.0.0", "amd64", "gz")
	rpm := makeRPMBytes(t, "mytool", "1.0.0", "1", "x86_64")
	apk, _ := makeAPKBytes(t, "mytool", "1.0.0-r0", "x86_64")

	// CI job token can push a deb for its own repo, NOT for another package!
	spec, _ := json.Marshal(ci.JobSpec{Key: "j", Name: "j", Image: "x"})
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "p", Trigger: "push", Ref: "refs/heads/main", SHA: "abc"}, e.admin.ID,
		[]store.NewJob{{Key: "j", Name: "j", Spec: string(spec)}})
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.Store.Jobs(ctx, run.ID)
	f.Store.SetJobStatus(ctx, jobs[0].ID, store.StatusRunning)
	jobTok := f.JobToken(jobs[0].ID, 1)
	asCI := &reg{t: t, base: e.srv.URL, user: "frg-job", pass: jobTok}

	if resp, body := asCI.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/upload", deb, nil); resp.StatusCode != 201 {
		t.Fatalf("CI deb upload: %d %s", resp.StatusCode, body)
	}
	otherDeb := makeDebBytes(t, "otherpkg", "1.0.0", "amd64", "gz")
	if resp, _ := asCI.do("PUT", "/api/packages/admin/debian/pool/bookworm/main/upload", otherDeb, nil); resp.StatusCode != 403 {
		t.Errorf("CI upload for other package = %d, want 403", resp.StatusCode)
	}

	if resp, body := admin.do("PUT", "/api/packages/admin/rpm/upload", rpm, nil); resp.StatusCode != 201 {
		t.Fatalf("rpm upload: %d %s", resp.StatusCode, body)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/alpine/v3.20/main", apk, nil); resp.StatusCode != 201 {
		t.Fatalf("apk upload: %d %s", resp.StatusCode, body)
	}

	// JSON API list + detail.
	var list []map[string]any
	if code := e.api("GET", "/api/v1/packages/admin", nil, &list); code != 200 || len(list) != 3 {
		t.Fatalf("GET /api/v1/packages/admin: %d %v", code, list)
	}
	var detail map[string]any
	if code := e.api("GET", "/api/v1/packages/admin/debian/mytool", nil, &detail); code != 200 || detail["key"] == nil {
		t.Fatalf("GET /api/v1/packages/admin/debian/mytool: %d %v", code, detail)
	}

	// SSH CLI: package show, package key, package key --rotate.
	runCLI := func(args ...string) (string, int) {
		var out, errb bytes.Buffer
		c := &sshd.CLI{F: f, User: e.admin, In: strings.NewReader(""), Out: &out, Err: &errb, Ctx: ctx}
		code := c.Run(args)
		return out.String() + errb.String(), code
	}
	out, code := runCLI("package", "show", "--type", "debian", "admin/mytool")
	if code != 0 || !strings.Contains(out, "bookworm/main") {
		t.Fatalf("ssh package show debian: %d %s", code, out)
	}
	oldKey, code := runCLI("package", "key", "admin")
	if code != 0 || !strings.Contains(oldKey, "BEGIN PGP PUBLIC KEY BLOCK") {
		t.Fatalf("ssh package key: %d %s", code, oldKey)
	}
	newKey, code := runCLI("package", "key", "--rotate", "admin")
	if code != 0 || newKey == oldKey || !strings.Contains(newKey, "BEGIN PGP PUBLIC KEY BLOCK") {
		t.Fatalf("ssh package key --rotate failed: %d %s", code, newKey)
	}
	// New InRelease must verify with the rotated key!
	resp, inRel := admin.do("GET", "/api/packages/admin/debian/dists/bookworm/InRelease", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("InRelease after rotate: %d", resp.StatusCode)
	}
	if _, err := linuxpkg.VerifyPGPClearSign(newKey, inRel); err != nil {
		t.Fatalf("InRelease after rotate did not verify with new key: %v", err)
	}

	// Rekey: ensure pkg_signing_keys are re-encrypted and remain usable.
	// Trigger RSA key generation too first.
	if resp, _ := admin.do("GET", "/api/packages/admin/alpine/key", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("alpine key: %d", resp.StatusCode)
	}
	oldSecret, err := os.ReadFile(f.Cfg.Path("secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	f.Cfg.SecretKey = "brand-new-master-key-for-rekey-test-32bytes"
	f2, err := forge.New(f.Cfg, f.Log)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	n, err := f2.Rekey(ctx, oldSecret)
	if err != nil || n < 2 {
		t.Fatalf("Rekey: n=%d err=%v (expected >= 2 signing keys)", n, err)
	}
	if _, _, err := f2.EnsureSigningKey(ctx, e.admin, store.SigningKeyPGP); err != nil {
		t.Fatalf("PGP signing key unreadable after rekey: %v", err)
	}
	if _, _, err := f2.EnsureSigningKey(ctx, e.admin, store.SigningKeyRSA); err != nil {
		t.Fatalf("RSA signing key unreadable after rekey: %v", err)
	}

	// Private instance mode (AnonymousRead=false) blocks unauthenticated access to keys and metadata.
	f.Cfg.AnonymousRead = false
	anon := &reg{t: t, base: e.srv.URL}
	for _, path := range []string{
		"/api/packages/admin/debian/repository.key",
		"/api/packages/admin/debian/dists/bookworm/InRelease",
		"/api/packages/admin/rpm.repo",
		"/api/packages/admin/alpine/key",
	} {
		if resp, _ := anon.do("GET", path, nil, nil); resp.StatusCode != 401 {
			t.Errorf("AnonymousRead=false GET %s = %d, want 401", path, resp.StatusCode)
		}
	}
	f.Cfg.AnonymousRead = true

	// GC: live linux package blobs survive, deleted ones get collected.
	origGrace := forge.PackageGCGrace
	forge.PackageGCGrace = -time.Second
	defer func() { forge.PackageGCGrace = origGrace }()

	st, err := f.GCPackages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Blobs != 0 {
		t.Errorf("GC deleted live linux package blobs: %+v", st)
	}

	if out, code := runCLI("package", "rm", "--type", "debian", "admin/mytool"); code != 0 {
		t.Fatalf("ssh package rm debian failed: %d %s", code, out)
	}
	st, err = f.GCPackages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Blobs != 1 {
		t.Errorf("GC after deleting deb package: removed %d blobs, want 1", st.Blobs)
	}
}

func TestPackageReplaceAndCIPublish(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "nib", "", false); err != nil {
		t.Fatal(err)
	}
	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}

	// 1. Generic ?replace=1 overwrites existing version/file cleanly.
	if resp, _ := admin.do("PUT", "/api/packages/admin/generic/nib/0.1.0/app.bin", []byte("v1"), nil); resp.StatusCode != 201 {
		t.Fatalf("generic v1 put: %d", resp.StatusCode)
	}
	if resp, _ := admin.do("PUT", "/api/packages/admin/generic/nib/0.1.0/app.bin", []byte("v2"), nil); resp.StatusCode != 409 {
		t.Fatalf("generic dup without replace = %d, want 409", resp.StatusCode)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/generic/nib/0.1.0/app.bin?replace=1", []byte("v2"), nil); resp.StatusCode != 201 {
		t.Fatalf("generic put with replace=1: %d %s", resp.StatusCode, body)
	}
	if resp, got := admin.do("GET", "/api/packages/admin/generic/nib/0.1.0/app.bin", nil, nil); resp.StatusCode != 200 || string(got) != "v2" {
		t.Fatalf("generic get after replace: %d %q", resp.StatusCode, got)
	}

	// 2. Debian, RPM, Alpine ?replace=1 overwrite cleanly.
	deb1 := makeDebBytes(t, "nib", "0.1.0", "amd64", "gz")
	deb2 := makeDebBytes(t, "nib", "0.1.0", "amd64", "gz")
	if resp, _ := admin.do("PUT", "/api/packages/admin/debian/pool/stable/main/upload", deb1, nil); resp.StatusCode != 201 {
		t.Fatalf("deb upload 1: %d", resp.StatusCode)
	}
	if resp, _ := admin.do("PUT", "/api/packages/admin/debian/pool/stable/main/upload", deb2, nil); resp.StatusCode != 409 {
		t.Fatalf("deb dup = %d, want 409", resp.StatusCode)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/debian/pool/stable/main/upload?replace=1", deb2, nil); resp.StatusCode != 201 {
		t.Fatalf("deb replace=1: %d %s", resp.StatusCode, body)
	}

	rpm1 := makeRPMBytes(t, "nib", "0.1.0", "1", "x86_64")
	if resp, _ := admin.do("PUT", "/api/packages/admin/rpm/upload", rpm1, nil); resp.StatusCode != 201 {
		t.Fatalf("rpm upload 1: %d", resp.StatusCode)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/rpm/upload?replace=1", rpm1, nil); resp.StatusCode != 201 {
		t.Fatalf("rpm replace=1: %d %s", resp.StatusCode, body)
	}

	apk1, _ := makeAPKBytes(t, "nib", "0.1.0-r0", "x86_64")
	if resp, _ := admin.do("PUT", "/api/packages/admin/alpine/edge/main", apk1, nil); resp.StatusCode != 201 {
		t.Fatalf("apk upload 1: %d", resp.StatusCode)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/alpine/edge/main?replace=1", apk1, nil); resp.StatusCode != 201 {
		t.Fatalf("apk replace=1: %d %s", resp.StatusCode, body)
	}

	// 3. End-to-end CI shell runner with matrix runs-on + declarative packages: block.
	e.startRunner(t, "tier-a")
	e.startRunner(t, "tier-b")

	work := t.TempDir()
	git(t, work, "init", "-b", "main")
	pipeline := `name: release
on:
  push:
    tags: ["v*"]
jobs:
  publish:
    image: alpine
    matrix:
      tier: [tier-a, tier-b]
    runs-on: [shell, "${{ matrix.tier }}"]
    steps:
      - mkdir -p dist
      - echo "payload-${MATRIX_TIER}" > "dist/nib-${MATRIX_TIER}.txt"
    packages:
      - type: generic
        files: ["dist/nib-${{ matrix.tier }}.txt"]
        replace: true
`
	if err := os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(pipeline), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".frg.yml")
	git(t, work, "commit", "-m", "add pipeline")
	remoteURL := strings.Replace(e.srv.URL, "http://", "http://admin:"+e.token+"@", 1) + "/admin/nib.git"
	git(t, work, "remote", "add", "origin", remoteURL)
	git(t, work, "push", "-u", "origin", "main")
	git(t, work, "tag", "v0.2.0")
	git(t, work, "push", "origin", "v0.2.0")

	// Wait for the tag run to finish.
	repo, _ := f.Store.RepoByName(ctx, "admin", "nib")
	deadline := time.Now().Add(20 * time.Second)
	var run *store.Run
	for time.Now().Before(deadline) {
		runs, _ := f.Store.Runs(ctx, repo.ID, 5)
		if len(runs) > 0 && (runs[0].Status == store.StatusSuccess || runs[0].Status == store.StatusFailure) {
			run = runs[0]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if run == nil || run.Status != store.StatusSuccess {
		t.Fatalf("CI package publish run = %+v, want success", run)
	}
	for _, tier := range []string{"tier-a", "tier-b"} {
		resp, body := admin.do("GET", "/api/packages/admin/generic/nib/0.2.0/nib-"+tier+".txt", nil, nil)
		if resp.StatusCode != 200 || strings.TrimSpace(string(body)) != "payload-"+tier {
			t.Fatalf("generic %s = %d %q", tier, resp.StatusCode, body)
		}
	}
}
