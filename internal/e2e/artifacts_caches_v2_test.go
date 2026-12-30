package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/storage/s3mock"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
)

func TestStructuredArtifactsTransferWhenAndBrowseE2E(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := setup(t)
	e.f.Cfg.CI.RunnerRepos["test-build-box"] = []string{"admin/artv2"}
	e.f.Cfg.CI.RunnerRepos["test-deploy-box"] = []string{"admin/artv2"}
	if c := e.api("POST", "/api/v1/repos", map[string]any{"name": "artv2"}, nil); c != 201 {
		t.Fatalf("create repo: %d", c)
	}
	e.startRunner(t, "build-box")
	e.startRunner(t, "deploy-box")

	yml := `version: 1
name: release
jobs:
  build:
    image: alpine
    runs-on: build-box
    steps:
      - mkdir -p dist/bin dist/tmp logs
      - echo "v1-binary" > dist/bin/app && chmod +x dist/bin/app
      - echo "debug-symbols" > dist/bin/app.debug
      - echo "temp" > dist/tmp/scratch.txt
      - echo "build-ok" > logs/build.log
    artifacts:
      - name: binaries
        paths: ["dist/**"]
        exclude: ["**/*.debug", "dist/tmp/**"]
        when: on_success
        expire_in: 14d
        compression: zstd
      - name: build-logs
        paths: ["logs/**"]
        when: always
        expire_in: 7d
        compression: gzip
  failing:
    image: alpine
    runs-on: build-box
    allow_failure: true
    steps:
      - mkdir -p crash && echo "stacktrace" > crash/panic.log
      - exit 1
    artifacts:
      - name: crash-report
        paths: ["crash/**"]
        when: on_failure
        compression: zstd
      - name: never-uploaded
        paths: ["crash/**"]
        when: on_success
  verify:
    image: alpine
    runs-on: deploy-box
    needs:
      - job: build
        artifacts: true
        path: fetched
    steps:
      - test "$(cat fetched/dist/bin/app)" = "v1-binary"
      - test -x fetched/dist/bin/app
      - test ! -e fetched/dist/bin/app.debug
      - test ! -e fetched/dist/tmp/scratch.txt
      - test "$(cat fetched/logs/build.log)" = "build-ok"
`
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "structured artifacts")
	e.pushAs(t, work, "admin", e.token, "admin/artv2", "main")

	run := e.waitRun("admin/artv2", 1, store.StatusSuccess)
	_ = run

	// Verify run artifacts via REST API: binaries.tar.zst, build-logs.tar.gz, crash-report.tar.zst (no never-uploaded!).
	var arts []struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		SHA256      string `json:"sha256"`
		Compression string `json:"compression"`
		Kept        bool   `json:"kept"`
		Archive     bool   `json:"archive"`
	}
	if c := e.api("GET", "/api/v1/repos/admin/artv2/runs/1/artifacts", nil, &arts); c != 200 {
		t.Fatalf("list artifacts: %d", c)
	}
	byName := map[string]int64{}
	for _, a := range arts {
		byName[a.Name] = a.ID
		if len(a.SHA256) != 64 {
			t.Errorf("artifact %s missing sha256: %q", a.Name, a.SHA256)
		}
	}
	if byName["binaries.tar.zst"] == 0 || byName["build-logs.tar.gz"] == 0 || byName["crash-report.tar.zst"] == 0 {
		t.Fatalf("unexpected artifacts: %+v", arts)
	}
	if byName["never-uploaded.tar.gz"] != 0 || byName["never-uploaded.tar.zst"] != 0 {
		t.Fatalf("on_success artifact uploaded from failed job: %+v", arts)
	}

	binID := byName["binaries.tar.zst"]

	// Browse archive contents via REST API.
	var browse struct {
		Files []forge.ArtifactEntry `json:"files"`
	}
	if c := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/artv2/artifacts/%d/files", binID), nil, &browse); c != 200 {
		t.Fatalf("browse artifact: %d", c)
	}
	if len(browse.Files) != 1 || browse.Files[0].Path != "dist/bin/app" {
		t.Fatalf("unexpected browsed files (exclusions should filter debug/tmp): %+v", browse.Files)
	}

	// Download single file inside archive via REST API.
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/repos/admin/artv2/artifacts/%d/files/dist/bin/app", e.srv.URL, binID), nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	entryBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || strings.TrimSpace(string(entryBytes)) != "v1-binary" {
		t.Fatalf("single entry download: status=%d body=%q", resp.StatusCode, entryBytes)
	}

	// Keep (preserve) artifact via REST API.
	var keptResp struct {
		Kept bool `json:"kept"`
	}
	if c := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/artv2/artifacts/%d/keep", binID), map[string]bool{"kept": true}, &keptResp); c != 200 || !keptResp.Kept {
		t.Fatalf("keep artifact: code=%d kept=%v", c, keptResp.Kept)
	}

	// Latest artifact endpoint streams binaries.tar.zst with X-FRG-SHA256.
	req, _ = http.NewRequest("GET", e.srv.URL+"/api/v1/repos/admin/artv2/ci/artifacts/latest/build/binaries.tar.zst?ref=main", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(resp.Header.Get("X-FRG-SHA256")) != 64 {
		t.Fatalf("latest artifact: status=%d sha=%q", resp.StatusCode, resp.Header.Get("X-FRG-SHA256"))
	}

	// Delete crash-report via REST API.
	if c := e.api("DELETE", fmt.Sprintf("/api/v1/repos/admin/artv2/artifacts/%d", byName["crash-report.tar.zst"]), nil, nil); c != 204 {
		t.Fatalf("delete artifact: %d", c)
	}
}

func TestSharedCacheAcrossRunnersAndS3BackendE2E(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	s3srv := s3mock.New("frg-e2e-bucket", "AKIAE2E")
	defer s3srv.Close()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Storage.Backend = "s3"
	cfg.Storage.S3.Endpoint = s3srv.URL
	cfg.Storage.S3.Region = "us-east-1"
	cfg.Storage.S3.Bucket = "frg-e2e-bucket"
	cfg.Storage.S3.Prefix = "ci-e2e"
	cfg.Storage.S3.AccessKey = "AKIAE2E"
	cfg.Storage.S3.SecretKey = "secret-e2e"
	ps := true
	cfg.Storage.S3.PathStyle = &ps
	cfg.Storage.S3.PartSizeMB = 5
	cfg.CI.StaleSeconds = 30
	cfg.CI.RunnerRepos = map[string][]string{
		"ephemeral-a": {"admin/s3app"},
		"ephemeral-b": {"admin/s3app"},
	}

	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })

	ctx := context.Background()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := f.Store.CreateToken(ctx, admin.ID, store.NewToken{Name: "e2e", Grant: &store.Grant{Full: true}})
	if err != nil {
		t.Fatal(err)
	}
	webSrv := web.New(f)
	srv := httptest.NewServer(webSrv.Handler())
	t.Cleanup(srv.Close)
	f.Cfg.HTTP.PublicURL = srv.URL

	ciCtx, ciCancel := context.WithCancel(ctx)
	go f.CI.Loop(ciCtx)
	t.Cleanup(ciCancel)

	e := &env{t: t, f: f, srv: srv, admin: admin, token: tok}

	// Start TWO distinct runners with runner-local cache DISABLED (-1) so the
	// ONLY cache path is the shared server cache backed by S3!
	startRemoteOnlyRunner := func(name, label string) {
		t.Helper()
		rtok, err := f.Store.CreateRunner(ctx, name, []string{label})
		if err != nil {
			t.Fatal(err)
		}
		rn, err := runner.New(runner.Config{
			Server:        srv.URL,
			Token:         rtok,
			Executor:      "shell",
			Concurrency:   2,
			WorkDir:       t.TempDir(),
			CacheMaxBytes: -1, // force remote shared S3 cache
			Labels:        []string{label},
		}, zerolog.Nop())
		if err != nil {
			t.Fatal(err)
		}
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { rn.Run(rctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
	}
	startRemoteOnlyRunner("ephemeral-a", "pool-a")
	startRemoteOnlyRunner("ephemeral-b", "pool-b")

	if _, err := f.CreateRepo(ctx, admin, "admin", "s3app", "", false); err != nil {
		t.Fatal(err)
	}

	yml := `version: 1
name: s3-ci
jobs:
  warm:
    image: alpine
    runs-on: pool-a
    cache:
      key: deps-${{ runner.os }}-${{ runner.arch }}
      files: ["**/lock.txt"]
      fallback_keys: ["deps-${{ runner.os }}-${{ runner.arch }}-"]
      paths: [".deps"]
      policy: push
      compression: zstd
    artifacts:
      name: build-out
      paths: ["out/**"]
      compression: zstd
    steps:
      - mkdir -p .deps out
      - echo "shared-s3-dep" > .deps/lib.a
      - echo "s3-artifact" > out/app.bin
  consume:
    image: alpine
    runs-on: pool-b
    needs:
      - job: warm
        artifacts: true
        path: from-s3
    cache:
      - key: deps-${{ runner.os }}-${{ runner.arch }}
        files: ["**/lock.txt"]
        paths: [".deps"]
        policy: pull
      - key: nonexistent-optional-cache
        paths: [".optional"]
        policy: pull
    steps:
      - test "$(cat .deps/lib.a)" = "shared-s3-dep"
      - test "$(cat from-s3/out/app.bin)" = "s3-artifact"
`
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(work, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "sub", "lock.txt"), []byte("lock-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "s3 shared cache & artifacts")
	e.pushAs(t, work, "admin", tok, "admin/s3app", "main")

	run := e.waitRun("admin/s3app", 1, store.StatusSuccess)
	var consumeLog string
	for _, j := range run.Jobs {
		if j.Key == "consume" {
			consumeLog = e.readJobLog(t, j.ID)
		}
	}
	if !strings.Contains(consumeLog, "shared cache hit") {
		t.Fatalf("expected shared cache hit on runner pool-b:\n%s", consumeLog)
	}
	if !strings.Contains(consumeLog, "cache miss") {
		t.Fatalf("expected cache miss on optional second cache (without failing job):\n%s", consumeLog)
	}
	if s3srv.ObjectCount() < 2 {
		t.Fatalf("expected artifact + shared cache objects in S3, got %d", s3srv.ObjectCount())
	}

	// Verify REST API lists shared caches and purges them (deleting S3 cache objects).
	var cacheResp struct {
		Usage  forge.CacheUsage  `json:"usage"`
		Caches []json.RawMessage `json:"caches"`
	}
	if c := e.api("GET", "/api/v1/repos/admin/s3app/caches", nil, &cacheResp); c != 200 || len(cacheResp.Caches) != 1 || cacheResp.Usage.Count != 1 {
		t.Fatalf("list caches: code=%d resp=%+v", c, cacheResp)
	}
	var purgeResp struct {
		Deleted int `json:"deleted"`
	}
	if c := e.api("DELETE", "/api/v1/repos/admin/s3app/caches", nil, &purgeResp); c != 200 || purgeResp.Deleted != 1 {
		t.Fatalf("purge caches: code=%d resp=%+v", c, purgeResp)
	}
}
