package forge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/linuxpkg"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"
)

func newTestPkgForge(t *testing.T) (*Forge, *store.User, *store.User) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	return f, admin, bob
}

func execPkgSQL(t *testing.T, f *Forge, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", f.Cfg.Path("frg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func sha256Digest(b []byte) string {
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

func TestPackageQuotasAndParallelUploads(t *testing.T) {
	t.Parallel()

	f, admin, bob := newTestPkgForge(t)
	ctx := context.Background()

	// Per-owner quota: 1000 bytes.
	f.Cfg.Packages.MaxOwnerBytes = 1000

	// 1. Parallel uploads race safely against the owner quota.
	const workers = 10
	var okCount, quotaErrCount atomic.Int32
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte{byte('a' + i)}, 400)
			_, _, err := f.UploadGeneric(ctx, PkgActor{User: bob}, bob, "racepkg", fmt.Sprintf("v%d", i), "bin", bytes.NewReader(payload), false)
			switch {
			case err == nil:
				okCount.Add(1)
			case errors.Is(err, ErrPackageQuotaExceeded):
				quotaErrCount.Add(1)
			default:
				t.Errorf("worker %d unexpected error: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	if got := okCount.Load(); got != 2 {
		t.Fatalf("parallel uploads succeeded = %d, want 2 (2*400 <= 1000)", got)
	}
	if got := quotaErrCount.Load(); got != workers-2 {
		t.Fatalf("parallel uploads quota rejected = %d, want %d", got, workers-2)
	}

	u, err := f.PackageUsage(ctx, bob, bob)
	if err != nil {
		t.Fatal(err)
	}
	if u.UsedBytes != 800 || u.LimitBytes != 1000 {
		t.Fatalf("bob usage = %+v, want used=800 limit=1000", u)
	}

	// 2. Authorization checks on PackageUsage and SetOwnerPackageSettings.
	if _, err := f.PackageUsage(ctx, bob, admin); !errors.Is(err, ErrForbidden) {
		t.Errorf("bob viewing admin usage: got %v, want ErrForbidden", err)
	}
	if err := f.SetOwnerPackageSettings(ctx, bob, bob, store.OwnerPackageSettings{MaxBytes: 0, KeepDays: -1, KeepVersions: -1}); !errors.Is(err, ErrForbidden) {
		t.Errorf("non-admin setting own quota: got %v, want ErrForbidden", err)
	}
	if _, err := f.AdminExpirePackages(ctx, bob); !errors.Is(err, ErrForbidden) {
		t.Errorf("non-admin expire: got %v, want ErrForbidden", err)
	}
	if _, err := f.AdminGCPackages(ctx, bob); !errors.Is(err, ErrForbidden) {
		t.Errorf("non-admin gc: got %v, want ErrForbidden", err)
	}
	if _, _, err := f.ServerPackageUsage(ctx, bob); !errors.Is(err, ErrForbidden) {
		t.Errorf("non-admin server usage: got %v, want ErrForbidden", err)
	}

	// 3. Deduplication within the same owner: uploading an identical 400-byte blob
	// that bob already owns does NOT consume extra quota.
	pkg, err := f.Store.PackageByName(ctx, bob.ID, store.PkgGeneric, "racepkg")
	if err != nil {
		t.Fatal(err)
	}
	files, err := f.Store.Files(ctx, pkg.ID)
	if err != nil || len(files) == 0 {
		t.Fatalf("bob files: %v (%d)", err, len(files))
	}
	dupPayload := bytes.Repeat([]byte{byte('a' + int(files[0].Version[1]-'0'))}, 400)
	if _, _, err := f.UploadGeneric(ctx, PkgActor{User: bob}, bob, "racepkg", "dup", "bin", bytes.NewReader(dupPayload), false); err != nil {
		t.Fatalf("deduplicated upload for same owner failed: %v", err)
	}

	// 4. ?replace=1 accounts for the replaced file's freed size.
	otherVer := files[1].Version
	bigger := bytes.Repeat([]byte("Z"), 550) // 800 - 400 + 550 = 950 <= 1000
	if _, _, err := f.UploadGeneric(ctx, PkgActor{User: bob}, bob, "racepkg", otherVer, "bin", bytes.NewReader(bigger), true); err != nil {
		t.Fatalf("replace near quota failed: %v", err)
	}
	u, _ = f.PackageUsage(ctx, admin, bob)
	if u.UsedBytes != 950 {
		t.Fatalf("after replace, bob used = %d, want 950", u.UsedBytes)
	}

	// 5. Admin per-owner override: set bob unlimited (0), verify upload succeeds.
	if err := f.SetOwnerPackageSettings(ctx, admin, bob, store.OwnerPackageSettings{MaxBytes: 0, KeepDays: -1, KeepVersions: -1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.UploadGeneric(ctx, PkgActor{User: bob}, bob, "racepkg", "big", "bin", bytes.NewReader(bytes.Repeat([]byte("Q"), 2000)), false); err != nil {
		t.Fatalf("upload with unlimited override failed: %v", err)
	}

	// 6. Server-wide quota (MaxTotalBytes) still bounds total stored blobs across all owners.
	srvUsed, _, err := f.ServerPackageUsage(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	f.Cfg.Packages.MaxTotalBytes = srvUsed + 300
	if _, _, err := f.UploadGeneric(ctx, PkgActor{User: admin}, admin, "srvtest", "v1", "bin", bytes.NewReader(bytes.Repeat([]byte("M"), 500)), false); !errors.Is(err, ErrPackageQuotaExceeded) {
		t.Fatalf("server quota exceeded: got %v, want ErrPackageQuotaExceeded", err)
	}
	// Uploading a blob that already exists in pkg_blobs adds 0 bytes to total server usage,
	// so it fits under MaxTotalBytes (as long as admin's owner quota allows it).
	if _, _, err := f.UploadGeneric(ctx, PkgActor{User: admin}, admin, "srvtest", "v1", "bin", bytes.NewReader(dupPayload), false); err != nil {
		t.Fatalf("cross-owner deduplicated blob under server quota failed: %v", err)
	}
}

func TestExpirePackagesRetentionAndGC(t *testing.T) {
	f, admin, bob := newTestPkgForge(t)
	ctx := context.Background()

	// Helper to push an OCI manifest + blob.
	putOCI := func(pkg *store.Package, tag string, layer []byte, refs []string, subject, artifactType string) string {
		t.Helper()
		tmp, _, err := f.StageBlob(bytes.NewReader(layer))
		if err != nil {
			t.Fatal(err)
		}
		ldig, _, err := f.CommitOCIBlob(ctx, pkg.OwnerID, pkg.ID, tmp, "")
		if err != nil {
			t.Fatal(err)
		}
		allRefs := append([]string{ldig}, refs...)
		body := []byte(fmt.Sprintf(`{"schemaVersion":2,"layer":%q,"tag":%q,"subject":%q,"at":%q}`, ldig, tag, subject, artifactType))
		mdig := sha256Digest(body)
		unlock := f.LockPackageCommit()
		err = f.CommitOCIManifestLocked(ctx, pkg.OwnerID, body, &store.Manifest{
			PackageID:     pkg.ID,
			Digest:        mdig,
			MediaType:     "application/vnd.oci.image.manifest.v1+json",
			Size:          int64(len(body)),
			Refs:          allRefs,
			SubjectDigest: subject,
			ArtifactType:  artifactType,
		})
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		if tag != "" {
			if err := f.Store.SetTag(ctx, pkg.ID, tag, mdig); err != nil {
				t.Fatal(err)
			}
		}
		return mdig
	}

	// 1. Generic package with 4 versions (v1 oldest .. v4 newest), all > 30 days old.
	for i := 1; i <= 4; i++ {
		if _, _, err := f.UploadGeneric(ctx, PkgActor{User: admin}, admin, "tool", fmt.Sprintf("v%d", i), "app.bin",
			bytes.NewReader(bytes.Repeat([]byte{byte('0' + i)}, 100)), false); err != nil {
			t.Fatal(err)
		}
	}
	genPkg, _ := f.Store.PackageByName(ctx, admin.ID, store.PkgGeneric, "tool")
	base := time.Now().AddDate(0, 0, -50).Unix()
	for i := 1; i <= 4; i++ {
		execPkgSQL(t, f, `UPDATE pkg_files SET created_at=? WHERE package_id=? AND version=?`, base+int64(i*3600), genPkg.ID, fmt.Sprintf("v%d", i))
	}

	// 2. Linux (.deb) package with 3 versions, all > 30 days old.
	debPkg, _ := f.Store.EnsurePackage(ctx, admin.ID, store.PkgDebian, "mydeb")
	for i := 1; i <= 3; i++ {
		data := bytes.Repeat([]byte{byte('A' + i)}, 120)
		tmp, _, err := f.StageBlob(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		dig, sz, err := f.StoreBlob(ctx, tmp, "")
		if err != nil {
			t.Fatal(err)
		}
		meta := linuxpkg.DebMeta{Package: "mydeb", Version: fmt.Sprintf("1.0.%d", i), Architecture: "amd64"}
		if err := f.Store.AddLinuxFile(ctx, &store.LinuxPkgFile{
			PackageID: debPkg.ID, Distribution: "bookworm", Component: "main", Arch: "amd64",
			Version: meta.Version, Filename: meta.Filename(), Digest: dig, Size: sz, Metadata: `{}`,
		}); err != nil {
			t.Fatal(err)
		}
		execPkgSQL(t, f, `UPDATE pkg_linux_files SET created_at=? WHERE package_id=? AND version=?`, base+int64(i*3600), debPkg.ID, meta.Version)
	}

	// 3. Container package with 4 tags:
	//    - v1 (oldest): has attached referrer R1
	//    - v2: plain image
	//    - v3: multi-arch index referencing child manifest C1 (untagged)
	//    - v4 (newest): has attached referrer R4
	ociPkg, _ := f.Store.EnsurePackage(ctx, admin.ID, store.PkgContainer, "app")
	l1, l2, lc, l4 := []byte("layer-v1"), []byte("layer-v2"), []byte("layer-child"), []byte("layer-v4")
	r1Layer, r4Layer := []byte("sbom-v1"), []byte("sbom-v4")
	m1 := putOCI(ociPkg, "v1", l1, nil, "", "")
	r1 := putOCI(ociPkg, "", r1Layer, nil, m1, "application/vnd.example.sbom.v1")
	m2 := putOCI(ociPkg, "v2", l2, nil, "", "")
	mc := putOCI(ociPkg, "", lc, nil, "", "")
	m3 := putOCI(ociPkg, "v3", []byte("idx-stub"), []string{mc}, "", "")
	m4 := putOCI(ociPkg, "v4", l4, nil, "", "")
	r4 := putOCI(ociPkg, "", r4Layer, nil, m4, "application/vnd.example.sbom.v1")

	// Backdate all OCI manifests and tags by ~50 days in order v1 < v2 < v3 < v4.
	execPkgSQL(t, f, `UPDATE oci_manifests SET created_at=? WHERE package_id=?`, base, ociPkg.ID)
	for i, tag := range []string{"v1", "v2", "v3", "v4"} {
		execPkgSQL(t, f, `UPDATE oci_tags SET updated_at=? WHERE package_id=? AND tag=?`, base+int64((i+1)*3600), ociPkg.ID, tag)
	}

	// 4. Bob has an old generic package too, but admin overrides bob to keep_days=0 (keep forever).
	if _, _, err := f.UploadGeneric(ctx, PkgActor{User: bob}, bob, "keepme", "v1", "f", bytes.NewReader([]byte("bob-forever")), false); err != nil {
		t.Fatal(err)
	}
	bobPkg, _ := f.Store.PackageByName(ctx, bob.ID, store.PkgGeneric, "keepme")
	execPkgSQL(t, f, `UPDATE pkg_files SET created_at=? WHERE package_id=?`, base, bobPkg.ID)
	if err := f.SetOwnerPackageSettings(ctx, admin, bob, store.OwnerPackageSettings{MaxBytes: -1, KeepDays: 0, KeepVersions: -1}); err != nil {
		t.Fatal(err)
	}

	// Configure server retention: keep 30 days, preserve at least latest 2 versions.
	f.Cfg.Packages.KeepDays = 30
	f.Cfg.Packages.KeepVersions = 2

	expired, err := f.ExpirePackages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if expired < 5 {
		t.Fatalf("expired = %d, want at least 5 (2 generic + 1 deb + 2 oci tags)", expired)
	}

	// Verify generic: only v3 and v4 remain.
	genFiles, _ := f.Store.Files(ctx, genPkg.ID)
	if len(genFiles) != 2 || genFiles[0].Version != "v4" || genFiles[1].Version != "v3" {
		t.Errorf("generic remaining = %+v, want [v4, v3]", genFiles)
	}

	// Verify debian: only 1.0.3 and 1.0.2 remain.
	debFiles, _ := f.Store.LinuxFiles(ctx, debPkg.ID)
	if len(debFiles) != 2 || debFiles[0].Version != "1.0.3" || debFiles[1].Version != "1.0.2" {
		t.Errorf("deb remaining = %+v, want [1.0.3, 1.0.2]", debFiles)
	}

	// Verify OCI: v4 & v3 tags remain; v1 & v2 tags & manifests & R1 are gone;
	// v3's child manifest C1 and v4's referrer R4 are preserved!
	tags, _ := f.Store.Tags(ctx, ociPkg.ID)
	if len(tags) != 2 || tags[0].Name != "v4" || tags[1].Name != "v3" {
		t.Errorf("oci tags remaining = %+v, want [v4, v3]", tags)
	}
	if _, err := f.Store.ManifestByDigest(ctx, ociPkg.ID, m1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("expired manifest m1 still exists: %v", err)
	}
	if _, err := f.Store.ManifestByDigest(ctx, ociPkg.ID, r1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("expired referrer r1 still exists: %v", err)
	}
	if _, err := f.Store.ManifestByDigest(ctx, ociPkg.ID, m2); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("expired manifest m2 still exists: %v", err)
	}
	if _, err := f.Store.ManifestByDigest(ctx, ociPkg.ID, mc); err != nil {
		t.Errorf("child manifest mc of live index v3 was deleted: %v", err)
	}
	if _, err := f.Store.ManifestByDigest(ctx, ociPkg.ID, m3); err != nil {
		t.Errorf("live manifest m3 was deleted: %v", err)
	}
	if _, err := f.Store.ManifestByDigest(ctx, ociPkg.ID, m4); err != nil {
		t.Errorf("live manifest m4 was deleted: %v", err)
	}
	if _, err := f.Store.ManifestByDigest(ctx, ociPkg.ID, r4); err != nil {
		t.Errorf("referrer r4 of live manifest m4 was deleted: %v", err)
	}

	// Verify bob's override keep_days=0 kept his old file.
	bobFiles, _ := f.Store.Files(ctx, bobPkg.ID)
	if len(bobFiles) != 1 {
		t.Errorf("bob's keep_days=0 file was deleted")
	}

	// Run GC with expired grace period: blobs of v1, v2, r1 should be reclaimed,
	// while blobs of mc, m4, r4 stay!
	oldGrace := PackageGCGrace
	PackageGCGrace = -2 * time.Second
	defer func() { PackageGCGrace = oldGrace }()

	beforeTotal, _ := f.Store.TotalPackageBytes(ctx)
	st, err := f.GCPackages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	afterTotal, _ := f.Store.TotalPackageBytes(ctx)
	if st.Blobs == 0 || afterTotal >= beforeTotal {
		t.Errorf("GC did not reclaim blobs: stats=%+v before=%d after=%d", st, beforeTotal, afterTotal)
	}
	if _, ok := f.BlobAvailable(ctx, sha256Digest(l1)); ok {
		t.Error("GC kept expired blob l1")
	}
	if _, ok := f.BlobAvailable(ctx, sha256Digest(r1Layer)); ok {
		t.Error("GC kept expired referrer blob r1Layer")
	}
	if _, ok := f.BlobAvailable(ctx, sha256Digest(lc)); !ok {
		t.Error("GC deleted child manifest blob lc of live index")
	}
	if _, ok := f.BlobAvailable(ctx, sha256Digest(r4Layer)); !ok {
		t.Error("GC deleted referrer blob r4Layer of live manifest")
	}

	// Now delete m4 explicitly -> r4 becomes an orphaned referrer -> GC cleans up r4 and r4Layer!
	if err := f.Store.DeleteManifest(ctx, ociPkg.ID, m4); err != nil {
		t.Fatal(err)
	}
	st2, err := f.GCPackages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Referrers != 1 {
		t.Errorf("GC orphaned referrers removed = %d, want 1", st2.Referrers)
	}
	if _, err := f.Store.ManifestByDigest(ctx, ociPkg.ID, r4); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("orphaned referrer r4 survived GC: %v", err)
	}
	if _, ok := f.BlobAvailable(ctx, sha256Digest(r4Layer)); ok {
		t.Error("GC kept orphaned referrer blob r4Layer")
	}
}
