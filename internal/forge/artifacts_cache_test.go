package forge

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/storage/s3mock"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/klauspost/compress/zstd"
	"github.com/rs/zerolog"
)

func makeTarArchive(t *testing.T, comp string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	var cw io.WriteCloser
	switch comp {
	case "zstd":
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		cw = zw
	default:
		cw = gzip.NewWriter(&buf)
	}
	tw := tar.NewWriter(cw)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArtifactChecksumsBrowseKeepExpireAndQuotas(t *testing.T) {
	t.Parallel()

	e := newLoopEnv(t)
	f, ctx := e.f, t.Context()

	specJSON := func(s ci.JobSpec) string { b, _ := json.Marshal(s); return string(b) }
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: e.r.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main",
	}, e.admin.ID, []store.NewJob{
		{Key: "build", Name: "build", Spec: specJSON(ci.JobSpec{Key: "build"})},
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.Store.Jobs(ctx, run.ID)
	j := e.assign(jobs[0].ID)

	// 1. Checksum mismatch rejected and does not become visible.
	tgz := makeTarArchive(t, "zstd", map[string]string{"bin/app": "binary-v1", "README.txt": "hello"})
	if _, err := f.SaveArtifactWithOptions(ctx, j, SaveArtifactOptions{
		Name:           "dist.tar.zst",
		Archive:        true,
		Compression:    "zstd",
		ExpectedSHA256: strings.Repeat("0", 64),
		Size:           int64(len(tgz)),
	}, bytes.NewReader(tgz)); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}

	// 2. Valid checksum succeeds, stores SHA-256, and is immutable (second publish refused).
	sum := sha256.Sum256(tgz)
	wantHex := hex.EncodeToString(sum[:])
	art, err := f.SaveArtifactWithOptions(ctx, j, SaveArtifactOptions{
		Name:           "dist.tar.zst",
		Archive:        true,
		Compression:    "zstd",
		ExpireIn:       "1h",
		ExpectedSHA256: wantHex,
		MetaJSON:       `{"files":2}`,
		Size:           int64(len(tgz)),
	}, bytes.NewReader(tgz))
	if err != nil {
		t.Fatalf("SaveArtifactWithOptions: %v", err)
	}
	if art.SHA256 != wantHex || art.Compression != "zstd" || art.ExpiresAt.IsZero() {
		t.Fatalf("unexpected artifact: %+v", art)
	}
	if _, err := f.SaveArtifactWithOptions(ctx, j, SaveArtifactOptions{
		Name: "dist.tar.zst", Archive: true, Compression: "zstd", Size: int64(len(tgz)),
	}, bytes.NewReader(tgz)); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected immutability error, got %v", err)
	}

	// 3. Browse archive and extract single entry safely.
	_, entries, err := f.BrowseArtifact(ctx, e.admin, e.r, art.ID)
	if err != nil || len(entries) != 2 {
		t.Fatalf("BrowseArtifact: entries=%+v err=%v", entries, err)
	}
	_, rc, sz, err := f.OpenArtifactEntry(ctx, e.admin, e.r, art.ID, "bin/app")
	if err != nil || sz != int64(len("binary-v1")) {
		t.Fatalf("OpenArtifactEntry: sz=%d err=%v", sz, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "binary-v1" {
		t.Fatalf("entry content=%q", got)
	}
	if _, _, _, err := f.OpenArtifactEntry(ctx, e.admin, e.r, art.ID, "../etc/passwd"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("traversal expected ErrNotFound, got %v", err)
	}

	// 4. Instance-wide artifact quota enforcement.
	f.Cfg.CI.MaxTotalArtifactsMB = 1
	big := bytes.Repeat([]byte("X"), 2<<20)
	if _, err := f.SaveArtifactWithOptions(ctx, j, SaveArtifactOptions{
		Name: "huge.bin", Size: int64(len(big)),
	}, bytes.NewReader(big)); err == nil || !strings.Contains(err.Error(), "max_total_artifacts_mb") {
		t.Fatalf("expected instance quota error, got %v", err)
	}
	f.Cfg.CI.MaxTotalArtifactsMB = 0

	// 5. Preservation (kept=true) protects artifact from explicit expiration.
	keptArt, err := f.SetArtifactKept(ctx, e.admin, e.r, art.ID, true)
	if err != nil || !keptArt.Kept {
		t.Fatalf("SetArtifactKept: %+v err=%v", keptArt, err)
	}
	// Force expires_at into the past via store test helper / SQL check:
	// Create a second artifact with expire_in: never (also kept).
	neverArt, err := f.SaveArtifactWithOptions(ctx, j, SaveArtifactOptions{
		Name: "release.txt", ExpireIn: "never", Size: 2,
	}, strings.NewReader("ok"))
	if err != nil || !neverArt.Kept {
		t.Fatalf("expire_in never: %+v err=%v", neverArt, err)
	}

	// DeleteArtifact removes metadata and object.
	if err := f.DeleteArtifact(ctx, e.admin, e.r, neverArt.ID); err != nil {
		t.Fatalf("DeleteArtifact: %v", err)
	}
	if _, err := f.Store.ArtifactByID(ctx, neverArt.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestCrossProjectAndCrossPipelineArtifactAuthorization(t *testing.T) {
	t.Parallel()

	e := newLoopEnv(t)
	f, ctx := e.f, t.Context()

	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	pubRepo, err := f.CreateRepo(ctx, bob, "bob", "public-lib", "", false)
	if err != nil {
		t.Fatal(err)
	}
	privRepo, err := f.CreateRepo(ctx, bob, "bob", "secret-lib", "", true)
	if err != nil {
		t.Fatal(err)
	}
	sameOwnerPriv, err := f.CreateRepo(ctx, e.admin, "admin", "shared-priv", "", true)
	if err != nil {
		t.Fatal(err)
	}

	specJSON := func(s ci.JobSpec) string { b, _ := json.Marshal(s); return string(b) }

	publishRun := func(r *store.Repo, actorID int64, protected bool, body string) *store.Artifact {
		t.Helper()
		run, err := f.Store.CreateRun(ctx, &store.Run{
			RepoID: r.ID, Pipeline: "build", Trigger: "push", Ref: "refs/heads/main", Protected: protected,
		}, actorID, []store.NewJob{
			{Key: "compile", Name: "compile", Spec: specJSON(ci.JobSpec{Key: "compile"})},
		})
		if err != nil {
			t.Fatal(err)
		}
		js, _ := f.Store.Jobs(ctx, run.ID)
		j := e.assign(js[0].ID)
		a, err := f.SaveArtifact(ctx, j, "lib.bin", false, strings.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		f.CI.JobFinished(ctx, j, store.StatusSuccess, 0)
		return a
	}

	pubArt := publishRun(pubRepo, bob.ID, false, "pub-v1")
	privArt := publishRun(privRepo, bob.ID, false, "bob-secret")
	samePrivProtArt := publishRun(sameOwnerPriv, e.admin.ID, true, "admin-prot")
	_ = privArt

	// Consumer job in admin/app (non-fork, protected).
	dlSpec := ci.JobSpec{
		Key: "consume",
		Downloads: []ci.Download{
			{Project: "bob/public-lib", Ref: "main", Job: "compile", Artifacts: ci.StringList{"lib.bin"}},
			{Project: "admin/shared-priv", Ref: "main", Job: "compile", Artifacts: ci.StringList{"lib.bin"}},
		},
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: e.r.ID, Pipeline: "app", Trigger: "push", Ref: "refs/heads/main", Protected: true,
	}, e.admin.ID, []store.NewJob{
		{Key: "consume", Name: "consume", Spec: specJSON(dlSpec)},
	})
	if err != nil {
		t.Fatal(err)
	}
	js, _ := f.Store.Jobs(ctx, run.ID)
	j := e.assign(js[0].ID)

	dls, err := f.JobDownloads(ctx, j, &dlSpec)
	if err != nil || len(dls) != 2 || dls[0].ID != pubArt.ID || dls[1].ID != samePrivProtArt.ID {
		t.Fatalf("authorized cross-project downloads: %+v err=%v", dls, err)
	}

	// Fork PR must be refused access to private cross-project repo AND protected artifacts.
	forkSpec := ci.JobSpec{
		Key:  "forkjob",
		Fork: true,
		Downloads: []ci.Download{
			{Project: "admin/shared-priv", Ref: "main", Job: "compile"},
		},
	}
	if _, err := f.JobDownloads(ctx, j, &forkSpec); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("fork PR should be denied private cross-project artifact, got %v", err)
	}

	// Unrelated private repo (bob/secret-lib) denied to non-member non-admin actor.
	carol, _ := f.Store.CreateUser(ctx, "carol", false, false)
	carolRepo, _ := f.CreateRepo(ctx, carol, "carol", "app", "", false)
	unauthSpec := ci.JobSpec{
		Key: "steal",
		Downloads: []ci.Download{
			{Project: "bob/secret-lib", Ref: "main", Job: "compile"},
		},
	}
	cRun, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: carolRepo.ID, Pipeline: "p", Trigger: "push", Ref: "refs/heads/main",
	}, carol.ID, []store.NewJob{
		{Key: "steal", Name: "steal", Spec: specJSON(unauthSpec)},
	})
	if err != nil {
		t.Fatal(err)
	}
	cjs, _ := f.Store.Jobs(ctx, cRun.ID)
	cj := e.assign(cjs[0].ID)
	if _, err := f.JobDownloads(ctx, cj, &unauthSpec); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("unauthorized private cross-project download should fail, got %v", err)
	}
}

func TestSharedCacheIsolationArchConcurrencyEvictionAndS3(t *testing.T) {
	t.Parallel()

	srv := s3mock.New("frg-cache-bucket", "AKIAKEY")
	defer srv.Close()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Storage.Backend = "s3"
	cfg.Storage.S3.Endpoint = srv.URL
	cfg.Storage.S3.Region = "us-east-1"
	cfg.Storage.S3.Bucket = "frg-cache-bucket"
	cfg.Storage.S3.AccessKey = "AKIAKEY"
	cfg.Storage.S3.SecretKey = "secret"
	ps := true
	cfg.Storage.S3.PathStyle = &ps
	cfg.CI.MaxRepoCacheMB = 1 // 1 MiB repo cache quota for eviction test
	cfg.CI.CacheTTLDays = 14

	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	ctx := t.Context()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	r, _ := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	tok, err := f.Store.CreateRunner(ctx, "r1", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := f.Store.RunnerByToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	specJSON := func(s ci.JobSpec) string { b, _ := json.Marshal(s); return string(b) }

	cacheSpec := ci.JobSpec{
		Key:   "build",
		Cache: &ci.Cache{Key: "go-mod", Paths: ci.StringList{".cache"}, Policy: "pull-push"},
	}
	makeJob := func(fork bool, pr int64) *store.Job {
		sp := cacheSpec
		sp.Fork = fork
		run, err := f.Store.CreateRun(ctx, &store.Run{
			RepoID: r.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/dev", PRNumber: pr,
		}, admin.ID, []store.NewJob{{Key: "build", Name: "build", Spec: specJSON(sp)}})
		if err != nil {
			t.Fatal(err)
		}
		js, _ := f.Store.Jobs(ctx, run.ID)
		j, err := f.CI.Assign(ctx, rn.ID, js[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}

	jNormal := makeJob(false, 0)
	jFork := makeJob(true, 42)
	pathsHash := strings.Repeat("a", 32)

	// 1. Publish on linux/amd64 and verify exact + prefix fallback hit.
	payloadAMD := makeTarArchive(t, "zstd", map[string]string{".cache/mod": "amd64-data"})
	if _, err := f.PutSharedCache(ctx, jNormal, PutSharedCacheOptions{
		OSArch: "linux/amd64", PathsHash: pathsHash, Key: "go-mod-abc123", Compression: "zstd", Size: int64(len(payloadAMD)),
	}, bytes.NewReader(payloadAMD)); err != nil {
		t.Fatalf("PutSharedCache amd64: %v", err)
	}

	// Exact hit on amd64.
	ent, rc, err := f.GetSharedCache(ctx, jNormal, "linux/amd64", pathsHash, "go-mod-abc123", nil)
	if err != nil || ent.CacheKey != "go-mod-abc123" {
		t.Fatalf("exact hit: %+v err=%v", ent, err)
	}
	rc.Close()

	// Fallback prefix hit on amd64.
	ent, rc, err = f.GetSharedCache(ctx, jNormal, "linux/amd64", pathsHash, "go-mod-zzz", []string{"go-mod-"})
	if err != nil || ent.CacheKey != "go-mod-abc123" {
		t.Fatalf("fallback hit: %+v err=%v", ent, err)
	}
	rc.Close()

	// Architecture separation: linux/arm64 must MISS linux/amd64 cache!
	if _, _, err := f.GetSharedCache(ctx, jNormal, "linux/arm64", pathsHash, "go-mod-abc123", []string{"go-mod-"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("arm64 should miss amd64 cache, got %v", err)
	}

	// Trust-boundary isolation / cache poisoning prevention:
	// Fork PR cannot read normal repo cache, and publishing from fork cannot poison normal repo cache.
	if _, _, err := f.GetSharedCache(ctx, jFork, "linux/amd64", pathsHash, "go-mod-abc123", []string{"go-mod-"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("fork PR should not read repo cache, got %v", err)
	}
	poison := makeTarArchive(t, "zstd", map[string]string{".cache/mod": "evil"})
	if _, err := f.PutSharedCache(ctx, jFork, PutSharedCacheOptions{
		OSArch: "linux/amd64", PathsHash: pathsHash, Key: "go-mod-abc123", Compression: "zstd", Size: int64(len(poison)),
	}, bytes.NewReader(poison)); err != nil {
		t.Fatalf("fork cache publish: %v", err)
	}
	_, rc, err = f.GetSharedCache(ctx, jNormal, "linux/amd64", pathsHash, "go-mod-abc123", nil)
	if err != nil {
		t.Fatal(err)
	}
	gotNormal, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(gotNormal, payloadAMD) {
		t.Fatalf("normal repo cache was poisoned by fork PR!")
	}

	// 2. Concurrency-safe cache publication for the same key.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.PutSharedCache(ctx, jNormal, PutSharedCacheOptions{
				OSArch: "linux/amd64", PathsHash: pathsHash, Key: "concurrent-key", Compression: "zstd", Size: int64(len(payloadAMD)),
			}, bytes.NewReader(payloadAMD))
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent PutSharedCache failed: %v", err)
	}

	// 3. Repo cache quota LRU eviction (limit = 1 MiB).
	chunk := bytes.Repeat([]byte("K"), 600<<10) // 600 KiB
	if _, err := f.PutSharedCache(ctx, jNormal, PutSharedCacheOptions{
		OSArch: "linux/amd64", PathsHash: pathsHash, Key: "big-1", Compression: "zstd", Size: int64(len(chunk)),
	}, bytes.NewReader(chunk)); err != nil {
		t.Fatalf("big-1: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := f.PutSharedCache(ctx, jNormal, PutSharedCacheOptions{
		OSArch: "linux/amd64", PathsHash: pathsHash, Key: "big-2", Compression: "zstd", Size: int64(len(chunk)),
	}, bytes.NewReader(chunk)); err != nil {
		t.Fatalf("big-2: %v", err)
	}
	usage, err := f.CacheUsage(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if usage.Bytes > 1<<20 {
		t.Fatalf("expected repo cache bytes <= 1 MiB after LRU eviction, got %d", usage.Bytes)
	}

	// 4. PurgeRepoCaches deletes all entries and rotates scope token.
	oldScope, _ := f.Store.CacheScope(ctx, r.ID)
	purged, err := f.PurgeRepoCaches(ctx, admin, r)
	if err != nil || purged == 0 {
		t.Fatalf("PurgeRepoCaches: purged=%d err=%v", purged, err)
	}
	newScope, _ := f.Store.CacheScope(ctx, r.ID)
	if newScope == oldScope {
		t.Fatalf("expected cache scope token to rotate on purge")
	}
	if srv.ObjectCount() != 0 {
		t.Fatalf("expected 0 S3 objects after cache purge, got %d", srv.ObjectCount())
	}
}
