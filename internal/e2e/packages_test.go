package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// reg is a minimal OCI distribution client.
type reg struct {
	t          *testing.T
	base       string
	user, pass string
}

func (c *reg) do(method, path string, body []byte, hdr map[string]string) (*http.Response, []byte) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if c.pass != "" {
		req.SetBasicAuth(c.user, c.pass)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, b
}

func digestOf(b []byte) string {
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

// pushBlob uploads in two chunks (POST, PATCH, PATCH, PUT) and returns the status of the final PUT.
func (c *reg) pushBlob(name string, data []byte) int {
	resp, _ := c.do("POST", "/v2/"+name+"/blobs/uploads/", nil, nil)
	if resp.StatusCode != 202 {
		return resp.StatusCode
	}
	loc := resp.Header.Get("Location")
	half := len(data) / 2
	resp, _ = c.do("PATCH", loc, data[:half], map[string]string{"Content-Range": fmt.Sprintf("0-%d", half-1)})
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return resp.StatusCode
	}
	if resp.StatusCode != 202 || resp.Header.Get("Range") != fmt.Sprintf("0-%d", half-1) {
		c.t.Fatalf("PATCH 1: %d range %q", resp.StatusCode, resp.Header.Get("Range"))
	}
	resp, _ = c.do("PATCH", resp.Header.Get("Location"), data[half:], map[string]string{"Content-Range": fmt.Sprintf("%d-%d", half, len(data)-1)})
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return resp.StatusCode
	}
	if resp.StatusCode != 202 {
		c.t.Fatalf("PATCH 2: %d", resp.StatusCode)
	}
	resp, _ = c.do("PUT", resp.Header.Get("Location")+"?digest="+digestOf(data), nil, nil)
	return resp.StatusCode
}

func manifestFor(config, layer []byte) []byte {
	m := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": digestOf(config), "size": len(config)},
		"layers":        []any{map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": digestOf(layer), "size": len(layer)}},
	}
	b, _ := json.Marshal(m)
	return b
}

func (c *reg) pushImage(name, tag string, config, layer []byte) int {
	c.t.Helper()
	for _, b := range [][]byte{config, layer} {
		if code := c.pushBlob(name, b); code != 201 {
			return code
		}
	}
	resp, _ := c.do("PUT", "/v2/"+name+"/manifests/"+tag, manifestFor(config, layer),
		map[string]string{"Content-Type": "application/vnd.oci.image.manifest.v1+json"})
	return resp.StatusCode
}

func TestContainerRegistry(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	f := e.f
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "hidden", "", true); err != nil {
		t.Fatal(err)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")

	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	anon := &reg{t: t, base: e.srv.URL}
	asBob := &reg{t: t, base: e.srv.URL, user: "bob", pass: bobTok}

	// login handshake
	if resp, _ := anon.do("GET", "/v2/", nil, nil); resp.StatusCode != 401 || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("anonymous /v2/: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	if resp, _ := admin.do("GET", "/v2/", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("authenticated /v2/: %d", resp.StatusCode)
	}

	config, layer := []byte(`{"architecture":"amd64","os":"linux"}`), bytes.Repeat([]byte("layer-data-"), 1000)
	if code := admin.pushImage("admin/app", "v1", config, layer); code != 201 {
		t.Fatalf("push: %d", code)
	}
	resp, body := anon.do("GET", "/v2/admin/app/manifests/v1", nil, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Docker-Content-Digest") != digestOf(body) ||
		resp.Header.Get("Content-Type") != "application/vnd.oci.image.manifest.v1+json" {
		t.Fatalf("anonymous pull of public image: %d %v", resp.StatusCode, resp.Header)
	}
	mdigest := digestOf(body)
	if resp, b := anon.do("GET", "/v2/admin/app/blobs/"+digestOf(layer), nil, map[string]string{"Range": "bytes=0-9"}); resp.StatusCode != 206 || string(b) != "layer-data" {
		t.Fatalf("ranged blob GET: %d %q", resp.StatusCode, b)
	}
	if resp, b := admin.do("GET", "/v2/admin/app/tags/list", nil, nil); resp.StatusCode != 200 || !strings.Contains(string(b), `"v1"`) {
		t.Fatalf("tags: %d %s", resp.StatusCode, b)
	}

	// permissions
	if code := anon.pushImage("admin/app", "anon", config, layer); code != 401 {
		t.Errorf("anonymous push: %d", code)
	}
	if code := asBob.pushImage("admin/app", "bob", config, layer); code != 403 {
		t.Errorf("push without write access: %d", code)
	}
	if code := admin.pushImage("admin/hidden", "v1", config, layer); code != 201 {
		t.Fatalf("push private: %d", code)
	}
	if resp, _ := asBob.do("GET", "/v2/admin/hidden/manifests/v1", nil, nil); resp.StatusCode != 404 {
		t.Errorf("bob pulled a private image: %d", resp.StatusCode)
	}
	if resp, _ := anon.do("GET", "/v2/admin/hidden/manifests/v1", nil, nil); resp.StatusCode != 401 {
		t.Errorf("anonymous private pull: %d", resp.StatusCode)
	}
	// unlinked packages are private to their owner
	if code := asBob.pushImage("bob/tools", "1", config, layer); code != 201 {
		t.Fatalf("bob pushes to own namespace: %d", code)
	}
	if resp, _ := anon.do("GET", "/v2/bob/tools/manifests/1", nil, nil); resp.StatusCode != 401 {
		t.Errorf("anonymous read of unlinked package: %d", resp.StatusCode)
	}

	// Knowing a digest grants nothing: a blob from another package can't be
	// referenced or read until it is uploaded or mounted here.
	other := []byte("only in admin/hidden")
	admin.pushBlob("admin/hidden", other)
	if resp, _ := asBob.do("HEAD", "/v2/bob/tools/blobs/"+digestOf(other), nil, nil); resp.StatusCode != 404 {
		t.Errorf("blob visible through another package: %d", resp.StatusCode)
	}
	resp, _ = asBob.do("PUT", "/v2/bob/tools/manifests/stolen", manifestFor(config, other), nil)
	if resp.StatusCode != 400 {
		t.Errorf("manifest referencing a foreign blob: %d", resp.StatusCode)
	}
	resp, _ = asBob.do("POST", "/v2/bob/tools/blobs/uploads/?mount="+digestOf(other)+"&from=admin/hidden", nil, nil)
	if resp.StatusCode != 202 { // can't read the source: falls back to a normal upload
		t.Errorf("mount from unreadable package: %d", resp.StatusCode)
	}
	resp, _ = admin.do("POST", "/v2/admin/app/blobs/uploads/?mount="+digestOf(other)+"&from=admin/hidden", nil, nil)
	if resp.StatusCode != 201 {
		t.Errorf("mount from readable package: %d", resp.StatusCode)
	}

	// integrity
	resp, _ = admin.do("POST", "/v2/admin/app/blobs/uploads/?digest="+digestOf([]byte("x")), []byte("y"), nil)
	if resp.StatusCode != 400 {
		t.Errorf("digest mismatch accepted: %d", resp.StatusCode)
	}

	// delete tag, then GC removes the content once unreferenced
	if resp, _ := admin.do("DELETE", "/v2/admin/app/manifests/"+mdigest, nil, nil); resp.StatusCode != 202 {
		t.Fatalf("delete manifest: %d", resp.StatusCode)
	}
	if resp, _ := admin.do("GET", "/v2/admin/app/manifests/v1", nil, nil); resp.StatusCode != 404 {
		t.Errorf("tag survived manifest deletion: %d", resp.StatusCode)
	}
	old := forge.PackageGCGrace
	forge.PackageGCGrace = -2 * time.Second
	defer func() { forge.PackageGCGrace = old }()
	if _, err := f.GCPackages(ctx); err != nil {
		t.Fatal(err)
	}
	// The layer is still used by admin/hidden and bob/tools. `other` was only
	// ever uploaded (never referenced by a manifest), so it is collected.
	if _, ok := f.BlobAvailable(ctx, digestOf(layer)); !ok {
		t.Error("GC removed a blob still referenced by other images")
	}
	if _, ok := f.BlobAvailable(ctx, digestOf(other)); ok {
		t.Error("GC kept an unreferenced blob")
	}
	if _, ok := f.BlobAvailable(ctx, mdigest); !ok {
		// the identical manifest is still referenced by admin/hidden:v1 and bob/tools:1
		t.Error("GC removed a manifest still used elsewhere")
	}
}

func TestGenericPackages(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	c := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	anon := &reg{t: t, base: e.srv.URL}
	path := "/api/packages/admin/generic/app/1.2.0/app-linux-amd64"

	if resp, _ := c.do("PUT", path, []byte("binary!"), nil); resp.StatusCode != 201 {
		t.Fatalf("upload: %d", resp.StatusCode)
	}
	if resp, _ := c.do("PUT", path, []byte("other"), nil); resp.StatusCode != 409 {
		t.Errorf("overwrite: %d", resp.StatusCode)
	}
	if resp, b := anon.do("GET", path, nil, nil); resp.StatusCode != 200 || string(b) != "binary!" {
		t.Errorf("download: %d %q", resp.StatusCode, b)
	}
	if resp, _ := anon.do("PUT", "/api/packages/admin/generic/app/1.2.1/x", []byte("x"), nil); resp.StatusCode != 401 {
		t.Errorf("anonymous upload: %d", resp.StatusCode)
	}
	if resp, _ := c.do("PUT", "/api/packages/admin/generic/app/1.2.0/..", []byte("x"), nil); resp.StatusCode == 201 {
		t.Errorf("accepted file name ..")
	}
	var detail map[string]any
	if code := e.api("GET", "/api/v1/packages/admin/generic/app", nil, &detail); code != 200 || len(detail["files"].([]any)) != 1 {
		t.Errorf("package detail: %d %v", code, detail)
	}
	if resp, _ := c.do("DELETE", "/api/packages/admin/generic/app/1.2.0", nil, nil); resp.StatusCode != 204 {
		t.Errorf("delete version: %d", resp.StatusCode)
	}
	if resp, _ := anon.do("GET", path, nil, nil); resp.StatusCode != 404 {
		t.Errorf("deleted file still served: %d", resp.StatusCode)
	}
}

// TestJobTokenPackages: CI job tokens may push packages of their own
// repository only, never from fork PRs, and only while the job runs.
func TestJobTokenPackages(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	repo, _ := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	f.CreateRepo(ctx, e.admin, "admin", "other", "", false)
	tok, _ := f.Store.CreateRunner(ctx, "r", []string{"x"})
	rn, _ := f.Store.RunnerByToken(ctx, tok)

	start := func(fork bool) (int64, int, int64) {
		spec, _ := json.Marshal(ci.JobSpec{Key: "j", Name: "j", Image: "x", Fork: fork})
		run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "p", Trigger: "push", Ref: "refs/heads/main", SHA: "abc"}, e.admin.ID,
			[]store.NewJob{{Key: "j", Name: "j", Spec: string(spec)}})
		if err != nil {
			t.Fatal(err)
		}
		j, err := f.ClaimJob(ctx, rn.ID, []string{"x"})
		if err != nil {
			t.Fatal(err)
		}
		return j.ID, j.Attempt, run.ID
	}
	put := func(jobID int64, attempt int, path string) int {
		c := &reg{t: t, base: e.srv.URL, user: "frg-job", pass: f.JobToken(jobID, attempt)}
		resp, _ := c.do("PUT", path, []byte("data"), nil)
		return resp.StatusCode
	}

	job, attempt, runID := start(false)
	if code := put(job, attempt, "/api/packages/admin/generic/app/1/f"); code != 201 {
		t.Errorf("job push to own repo's package: %d", code)
	}
	if code := put(job, attempt, "/api/packages/admin/generic/other/1/f"); code != 403 {
		t.Errorf("job push to another repo's package: %d", code)
	}
	current, err := f.Store.JobByID(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.FinishJob(ctx, current, store.StatusFailure, 1, false); err != nil {
		t.Fatal(err)
	}
	if code := put(job, attempt, "/api/packages/admin/generic/app/2/f"); code != 401 {
		t.Errorf("job token after the job finished: %d", code)
	}
	// Retry the job: attempt increments, so the attempt-1 token must stay rejected
	// while the new attempt-2 token works.
	if err := f.Store.ResetJobsForRetry(ctx, runID, false); err != nil {
		t.Fatal(err)
	}
	retried, err := f.ClaimJob(ctx, rn.ID, []string{"x"})
	if err != nil || retried.ID == job || retried.Attempt != attempt+1 {
		t.Fatalf("retried job = %+v, %v", retried, err)
	}
	if code := put(job, attempt, "/api/packages/admin/generic/app/2/f"); code != 401 {
		t.Errorf("attempt-1 token accepted during attempt 2: %d", code)
	}
	if code := put(retried.ID, retried.Attempt, "/api/packages/admin/generic/app/2/f"); code != 201 {
		t.Errorf("attempt-2 token rejected during attempt 2: %d", code)
	}
	if err := f.Store.FinishJob(ctx, retried, store.StatusSuccess, 0, false); err != nil {
		t.Fatal(err)
	}

	forkJob, forkAttempt, _ := start(true)
	if code := put(forkJob, forkAttempt, "/api/packages/admin/generic/app/3/f"); code != 403 {
		t.Errorf("fork PR job pushed a package: %d", code)
	}
}

// TestRunnerLabels: labels an admin gives a runner survive it reconnecting
// with its own labels, and jobs are matched against both.
func TestRunnerLabels(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	repo, _ := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	tok, err := f.Store.CreateRunner(ctx, "r", []string{"gpu", " gpu ", ""})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.CreateRunner(ctx, "bad", []string{"a,b"}); err == nil {
		t.Error("label with a comma accepted")
	}
	rn, _ := f.Store.RunnerByToken(ctx, tok)
	if strings.Join(rn.Extra, ",") != "gpu" || len(rn.Reported) != 0 {
		t.Fatalf("after create: reported %v extra %v", rn.Reported, rn.Extra)
	}

	// the runner connects with its own labels: the admin's stay
	f.Store.RunnerSeen(ctx, rn.ID, "v1", []string{"docker", "linux"})
	rn, _ = f.Store.RunnerByName(ctx, "r")
	if got := strings.Join(rn.Labels, ","); got != "docker,linux,gpu" {
		t.Fatalf("labels after reconnect: %s", got)
	}

	// a job needing a label only the admin gave is claimed over the runner API
	spec, _ := json.Marshal(ci.JobSpec{Key: "j", Name: "j", Image: "x"})
	if _, err := f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "p", Trigger: "push", Ref: "refs/heads/main", SHA: "abc"}, e.admin.ID,
		[]store.NewJob{{Key: "j", Name: "j", Spec: string(spec), Labels: []string{"docker", "gpu"}}}); err != nil {
		t.Fatal(err)
	}
	claim := func() int {
		b, _ := json.Marshal(map[string]any{"labels": []string{"docker", "linux"}, "version": "v1", "protocol": 2})
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/runner/claim", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// without the label the job waits
	var out map[string]any
	if code := e.api("PATCH", "/api/v1/runners/r", map[string]any{"labels": []string{}}, &out); code != 200 {
		t.Fatalf("PATCH runner: %d", code)
	}
	if code := claim(); code != 204 {
		t.Errorf("claimed a gpu job without the gpu label: %d", code)
	}
	if code := e.api("PATCH", "/api/v1/runners/r", map[string]any{"labels": []string{"gpu"}}, &out); code != 200 {
		t.Fatalf("PATCH runner: %d", code)
	}
	if fmt.Sprint(out["labels"]) != "[docker linux gpu]" || fmt.Sprint(out["extra_labels"]) != "[gpu]" {
		t.Errorf("PATCH response: %v", out)
	}
	if code := claim(); code != 200 {
		t.Errorf("gpu job not claimed after adding the label: %d", code)
	}
	if code := e.api("PATCH", "/api/v1/runners/nope", map[string]any{"labels": []string{"x"}}, nil); code != 404 {
		t.Errorf("PATCH unknown runner: %d", code)
	}
	if code := e.api("PATCH", "/api/v1/runners/r", map[string]any{"labels": []string{"a b"}}, nil); code != 400 {
		t.Errorf("PATCH invalid label: %d", code)
	}
}

func TestOCIConcurrentUploadAndManifestValidation(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	c := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}

	// 1. Concurrent PATCHes to the same upload session serialize without corrupting u.Size.
	resp, _ := c.do("POST", "/v2/admin/race/blobs/uploads/", nil, nil)
	if resp.StatusCode != 202 {
		t.Fatalf("start upload: %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	id := resp.Header.Get("Docker-Upload-UUID")

	const chunks = 8
	chunk := bytes.Repeat([]byte("a"), 1024)
	var wg sync.WaitGroup
	for i := 0; i < chunks; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _ := c.do("PATCH", loc, chunk, nil)
			if r.StatusCode != 202 {
				t.Errorf("concurrent PATCH: %d", r.StatusCode)
			}
		}()
	}
	wg.Wait()

	u, err := f.Store.UploadByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	wantSize := int64(chunks * len(chunk))
	if u.Size != wantSize {
		t.Errorf("upload u.Size = %d, want %d", u.Size, wantSize)
	}
	full := bytes.Repeat(chunk, chunks)
	sum := sha256.Sum256(full)
	dig := "sha256:" + hex.EncodeToString(sum[:])
	resp, _ = c.do("PUT", loc+"?digest="+dig, nil, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("finish upload: %d", resp.StatusCode)
	}

	// 2. Manifest digest mismatch is rejected BEFORE ingesting any blob.
	badManifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"` + dig + `","size":8192},"layers":[]}`)
	badSum := sha256.Sum256(badManifest)
	actualDig := "sha256:" + hex.EncodeToString(badSum[:])
	wrongDig := "sha256:" + strings.Repeat("0", 64)
	resp, _ = c.do("PUT", "/v2/admin/race/manifests/"+wrongDig, badManifest, map[string]string{
		"Content-Type": "application/vnd.oci.image.manifest.v1+json",
	})
	if resp.StatusCode != 400 {
		t.Errorf("mismatched manifest digest = %d, want 400", resp.StatusCode)
	}
	if _, ok := f.BlobAvailable(ctx, actualDig); ok {
		t.Error("mismatched manifest still ingested blob to store")
	}

	// 3. Invalid subject digest in manifest is rejected with 400.
	badSubject := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"` + dig + `","size":8192},"layers":[],"subject":{"digest":"not-a-valid-digest"}}`)
	resp, _ = c.do("PUT", "/v2/admin/race/manifests/v1", badSubject, map[string]string{
		"Content-Type": "application/vnd.oci.image.manifest.v1+json",
	})
	if resp.StatusCode != 400 {
		t.Errorf("invalid subject digest = %d, want 400", resp.StatusCode)
	}
	if resp.Header.Get("OCI-Subject") != "" {
		t.Errorf("unexpected OCI-Subject header: %q", resp.Header.Get("OCI-Subject"))
	}
}

func TestOCIReferrersAPI(t *testing.T) {
	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "secret", "", true); err != nil {
		t.Fatal(err)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")

	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	anon := &reg{t: t, base: e.srv.URL}
	asBob := &reg{t: t, base: e.srv.URL, user: "bob", pass: bobTok}

	cfg, layer := []byte(`{"architecture":"amd64","os":"linux"}`), []byte("app-layer-bytes")
	if code := admin.pushImage("admin/app", "v1", cfg, layer); code != 201 {
		t.Fatalf("push v1: %d", code)
	}
	subjectDigest := digestOf(manifestFor(cfg, layer))

	// Empty referrers list returns 200 with OCI Image Index and empty manifests array.
	resp, body := anon.do("GET", "/v2/admin/app/referrers/"+subjectDigest, nil, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/vnd.oci.image.index.v1+json" {
		t.Fatalf("empty referrers: %d ct=%q body=%s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	if !strings.Contains(string(body), `"manifests":[]`) {
		t.Fatalf("expected empty manifests array, got %s", body)
	}
	if resp.Header.Get("OCI-Filters-Applied") != "" {
		t.Errorf("unexpected OCI-Filters-Applied: %q", resp.Header.Get("OCI-Filters-Applied"))
	}

	// Invalid digest returns 400.
	if resp, _ := anon.do("GET", "/v2/admin/app/referrers/bad-digest", nil, nil); resp.StatusCode != 400 {
		t.Errorf("invalid digest = %d, want 400", resp.StatusCode)
	}

	// Push referrer #1 by digest with explicit artifactType and annotations.
	emptyCfg := []byte(`{}`)
	sbomBlob := []byte(`{"spdxVersion":"SPDX-2.3"}`)
	if code := admin.pushBlob("admin/app", emptyCfg); code != 201 {
		t.Fatalf("push empty cfg: %d", code)
	}
	if code := admin.pushBlob("admin/app", sbomBlob); code != 201 {
		t.Fatalf("push sbom blob: %d", code)
	}
	sbomManifest, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"artifactType":  "application/vnd.example.sbom.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.oci.empty.v1+json", "digest": digestOf(emptyCfg), "size": len(emptyCfg)},
		"layers":        []any{map[string]any{"mediaType": "application/spdx+json", "digest": digestOf(sbomBlob), "size": len(sbomBlob)}},
		"subject":       map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": subjectDigest, "size": len(manifestFor(cfg, layer))},
		"annotations":   map[string]string{"org.opencontainers.artifact.description": "SPDX SBOM"},
	})
	sbomDigest := digestOf(sbomManifest)
	resp, body = admin.do("PUT", "/v2/admin/app/manifests/"+sbomDigest, sbomManifest,
		map[string]string{"Content-Type": "application/vnd.oci.image.manifest.v1+json"})
	if resp.StatusCode != 201 || resp.Header.Get("OCI-Subject") != subjectDigest {
		t.Fatalf("push sbom referrer: %d OCI-Subject=%q body=%s", resp.StatusCode, resp.Header.Get("OCI-Subject"), body)
	}

	// Push referrer #2 by digest with NO top-level artifactType -> falls back to config.mediaType.
	sigBlob := []byte(`signature-bytes`)
	if code := admin.pushBlob("admin/app", sigBlob); code != 201 {
		t.Fatalf("push sig blob: %d", code)
	}
	sigManifest, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.dev.cosign.artifact.sig.v1+json", "digest": digestOf(emptyCfg), "size": len(emptyCfg)},
		"layers":        []any{map[string]any{"mediaType": "application/octet-stream", "digest": digestOf(sigBlob), "size": len(sigBlob)}},
		"subject":       map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": subjectDigest, "size": len(manifestFor(cfg, layer))},
	})
	sigDigest := digestOf(sigManifest)
	resp, body = admin.do("PUT", "/v2/admin/app/manifests/"+sigDigest, sigManifest,
		map[string]string{"Content-Type": "application/vnd.oci.image.manifest.v1+json"})
	if resp.StatusCode != 201 || resp.Header.Get("OCI-Subject") != subjectDigest {
		t.Fatalf("push sig referrer: %d OCI-Subject=%q body=%s", resp.StatusCode, resp.Header.Get("OCI-Subject"), body)
	}

	// Tags list must NOT be polluted by digest-pushed referrers.
	_, tagsBody := admin.do("GET", "/v2/admin/app/tags/list", nil, nil)
	var tagsResp struct {
		Tags []string `json:"tags"`
	}
	json.Unmarshal(tagsBody, &tagsResp)
	if len(tagsResp.Tags) != 1 || tagsResp.Tags[0] != "v1" {
		t.Errorf("tags = %v, want [v1]", tagsResp.Tags)
	}

	// List all referrers.
	resp, body = anon.do("GET", "/v2/admin/app/referrers/"+subjectDigest, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET referrers: %d %s", resp.StatusCode, body)
	}
	var idx struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
		Manifests     []struct {
			MediaType    string            `json:"mediaType"`
			Digest       string            `json:"digest"`
			Size         int64             `json:"size"`
			ArtifactType string            `json:"artifactType"`
			Annotations  map[string]string `json:"annotations"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(body, &idx); err != nil {
		t.Fatal(err)
	}
	if idx.SchemaVersion != 2 || idx.MediaType != "application/vnd.oci.image.index.v1+json" || len(idx.Manifests) != 2 {
		t.Fatalf("referrers index = %+v", idx)
	}
	byDig := map[string]struct {
		ArtifactType string
		Annotations  map[string]string
	}{}
	for _, m := range idx.Manifests {
		byDig[m.Digest] = struct {
			ArtifactType string
			Annotations  map[string]string
		}{m.ArtifactType, m.Annotations}
	}
	if got := byDig[sbomDigest]; got.ArtifactType != "application/vnd.example.sbom.v1+json" ||
		got.Annotations["org.opencontainers.artifact.description"] != "SPDX SBOM" {
		t.Errorf("sbom referrer = %+v", got)
	}
	if got := byDig[sigDigest]; got.ArtifactType != "application/vnd.dev.cosign.artifact.sig.v1+json" {
		t.Errorf("sig referrer (config.mediaType fallback) = %+v", got)
	}

	// Filter by ?artifactType=...
	resp, body = anon.do("GET", "/v2/admin/app/referrers/"+subjectDigest+"?artifactType=application/vnd.dev.cosign.artifact.sig.v1%2Bjson", nil, nil)
	if resp.StatusCode != 200 || resp.Header.Get("OCI-Filters-Applied") != "artifactType" {
		t.Fatalf("filtered referrers: %d hdr=%q body=%s", resp.StatusCode, resp.Header.Get("OCI-Filters-Applied"), body)
	}
	idx.Manifests = nil
	json.Unmarshal(body, &idx)
	if len(idx.Manifests) != 1 || idx.Manifests[0].Digest != sigDigest {
		t.Fatalf("filtered manifests = %+v", idx.Manifests)
	}

	// Private repo authorization on referrers endpoint.
	if code := admin.pushImage("admin/secret", "v1", cfg, layer); code != 201 {
		t.Fatalf("push secret: %d", code)
	}
	if resp, _ := anon.do("GET", "/v2/admin/secret/referrers/"+subjectDigest, nil, nil); resp.StatusCode != 401 {
		t.Errorf("anon private referrers = %d, want 401", resp.StatusCode)
	}
	if resp, _ := asBob.do("GET", "/v2/admin/secret/referrers/"+subjectDigest, nil, nil); resp.StatusCode != 404 {
		t.Errorf("bob private referrers = %d, want 404", resp.StatusCode)
	}
	if resp, _ := admin.do("GET", "/v2/admin/secret/referrers/"+subjectDigest, nil, nil); resp.StatusCode != 200 {
		t.Errorf("admin private referrers = %d, want 200", resp.StatusCode)
	}

	// REST API detail exposes attached referrers on tags.
	var detail struct {
		Tags []struct {
			Tag       string `json:"tag"`
			Referrers []struct {
				Digest       string `json:"digest"`
				ArtifactType string `json:"artifact_type"`
			} `json:"referrers"`
		} `json:"tags"`
	}
	if code := e.api("GET", "/api/v1/packages/admin/container/app", nil, &detail); code != 200 || len(detail.Tags) != 1 || len(detail.Tags[0].Referrers) != 2 {
		t.Errorf("API package detail referrers: code=%d detail=%+v", code, detail)
	}

	// SSH CLI displays attached referrers on package show.
	code, out := e.cliAs(e.admin, "package", "show", "admin/app")
	if code != 0 || !strings.Contains(out, "application/vnd.example.sbom.v1+json") || !strings.Contains(out, "application/vnd.dev.cosign.artifact.sig.v1+json") {
		t.Errorf("cli package show referrers: code=%d out=%q", code, out)
	}

	// Web UI package detail page displays attached referrers.
	wresp, wbody := anon.do("GET", "/-/packages/admin/container/app", nil, nil)
	if wresp.StatusCode != 200 || !strings.Contains(string(wbody), "application/vnd.example.sbom.v1") || !strings.Contains(string(wbody), "application/vnd.dev.cosign.artifact.sig.v1") {
		t.Errorf("web package page referrers: status=%d body=%s", wresp.StatusCode, wbody)
	}

	// GC preserves referrers while subject is live, and deletes orphaned referrers once subject is gone.
	oldGrace := forge.PackageGCGrace
	forge.PackageGCGrace = -2 * time.Second
	defer func() { forge.PackageGCGrace = oldGrace }()

	if _, err := f.GCPackages(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.BlobAvailable(ctx, digestOf(sbomBlob)); !ok {
		t.Error("GC removed referrer blob while subject was still live")
	}

	if resp, _ := admin.do("DELETE", "/v2/admin/app/manifests/"+subjectDigest, nil, nil); resp.StatusCode != 202 {
		t.Fatalf("delete subject: %d", resp.StatusCode)
	}
	st, err := f.GCPackages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Referrers != 2 {
		t.Errorf("GC orphaned referrers = %d, want 2", st.Referrers)
	}
	if _, ok := f.BlobAvailable(ctx, digestOf(sbomBlob)); ok {
		t.Error("GC did not reclaim orphaned referrer sbomBlob")
	}
	if _, ok := f.BlobAvailable(ctx, digestOf(sigBlob)); ok {
		t.Error("GC did not reclaim orphaned referrer sigBlob")
	}
}

func TestPackageQuotasAndUsageHTTP(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")

	f.Cfg.Packages.MaxOwnerBytes = 500
	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	asBob := &reg{t: t, base: e.srv.URL, user: "bob", pass: bobTok}

	// Generic upload within quota succeeds; next one exceeding quota gets 413.
	if resp, _ := asBob.do("PUT", "/api/packages/bob/generic/pkg/1.0/a.bin", bytes.Repeat([]byte("a"), 300), nil); resp.StatusCode != 201 {
		t.Fatalf("generic upload under quota: %d", resp.StatusCode)
	}
	if resp, _ := asBob.do("PUT", "/api/packages/bob/generic/pkg/1.1/b.bin", bytes.Repeat([]byte("b"), 300), nil); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("generic upload over quota = %d, want 413", resp.StatusCode)
	}

	// OCI monolithic blob upload exceeding quota gets 413 + DENIED.
	bigOCI := bytes.Repeat([]byte("c"), 300)
	resp, body := asBob.do("POST", "/v2/bob/img/blobs/uploads/?digest="+digestOf(bigOCI), bigOCI, nil)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(body), "DENIED") {
		t.Errorf("OCI monolithic over quota = %d %s, want 413 DENIED", resp.StatusCode, body)
	}

	// OCI chunked upload exceeding quota gets 413 + DENIED on PUT.
	if code := asBob.pushBlob("bob/img", bigOCI); code != http.StatusRequestEntityTooLarge {
		t.Errorf("OCI chunked over quota = %d, want 413", code)
	}

	// Usage API: bob can read own usage; bob cannot read admin usage; bob cannot set own quota.
	var usage forge.PackageUsage
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/packages/bob/usage", nil)
	req.Header.Set("Authorization", "Bearer "+bobTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(resp.Body).Decode(&usage)
	resp.Body.Close()
	if resp.StatusCode != 200 || usage.UsedBytes != 300 || usage.LimitBytes != 500 {
		t.Fatalf("bob usage API: code=%d usage=%+v", resp.StatusCode, usage)
	}

	req, _ = http.NewRequest("GET", e.srv.URL+"/api/v1/packages/admin/usage", nil)
	req.Header.Set("Authorization", "Bearer "+bobTok)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("bob reading admin usage = %d, want 403", resp.StatusCode)
	}

	quotaBody := []byte(`{"max_bytes":2000}`)
	req, _ = http.NewRequest("PUT", e.srv.URL+"/api/v1/packages/bob/quota", bytes.NewReader(quotaBody))
	req.Header.Set("Authorization", "Bearer "+bobTok)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("bob raising own quota = %d, want 403", resp.StatusCode)
	}

	// Site admin raises bob's quota via API -> bob's upload now succeeds.
	var updated forge.PackageUsage
	if code := e.api("PUT", "/api/v1/packages/bob/quota", map[string]any{"max_bytes": 2000, "keep_days": 14, "keep_versions": 3}, &updated); code != 200 ||
		updated.LimitBytes != 2000 || updated.KeepDays != 14 || updated.KeepVersions != 3 {
		t.Fatalf("admin set bob quota: code=%d updated=%+v", code, updated)
	}
	if resp, _ := asBob.do("PUT", "/api/packages/bob/generic/pkg/1.1/b.bin", bytes.Repeat([]byte("b"), 300), nil); resp.StatusCode != 201 {
		t.Errorf("bob upload after quota increase = %d, want 201", resp.StatusCode)
	}

	// Admin GC endpoint.
	var gcOut map[string]any
	if code := e.api("POST", "/api/v1/packages/gc", nil, &gcOut); code != 200 {
		t.Errorf("admin POST /api/v1/packages/gc = %d", code)
	}

	// SSH CLI: package usage, quota, expire, gc + admin auth enforcement.
	if code, out := e.cliAs(bob, "package", "usage"); code != 0 || !strings.Contains(out, "bob:") {
		t.Errorf("cli bob package usage: code=%d out=%q", code, out)
	}
	if code, _ := e.cliAs(bob, "package", "quota", "bob", "--max-bytes", "0"); code == 0 {
		t.Error("non-admin bob succeeded on package quota")
	}
	if code, out := e.cliAs(e.admin, "package", "quota", "bob", "--max-bytes", "4096", "--keep-days", "30", "--keep-versions", "5"); code != 0 || !strings.Contains(out, "30 days") {
		t.Errorf("cli admin package quota: code=%d out=%q", code, out)
	}
	if code, out := e.cliAs(e.admin, "package", "expire"); code != 0 || !strings.Contains(out, "expired") {
		t.Errorf("cli admin package expire: code=%d out=%q", code, out)
	}
	if code, out := e.cliAs(e.admin, "package", "gc"); code != 0 || !strings.Contains(out, "orphaned referrer") {
		t.Errorf("cli admin package gc: code=%d out=%q", code, out)
	}

	// Web UI: signed-in user sees storage usage on /-/packages and admin can save quota on /-/admin/users/bob.
	b := e.signIn(t, e.admin)
	pkgBody := b.ok("packages page", 200, "/-/packages?owner=bob")(b.get("/-/packages?owner=bob"))
	if !strings.Contains(pkgBody, "Package storage (bob)") || !strings.Contains(pkgBody, "30 days") {
		t.Errorf("web /-/packages missing usage/retention info")
	}
	b.ok("save bob pkg quota", 200, "/-/admin/users/bob")(b.post("/-/admin/users/bob", "do", "pkg-quota", "max_bytes", "8192", "keep_days", "7", "keep_versions", "2"))
	if st, err := f.Store.OwnerPackageSettings(ctx, bob.ID); err != nil || st.MaxBytes != 8192 || st.KeepDays != 7 || st.KeepVersions != 2 {
		t.Errorf("saved bob web settings = %+v, err=%v", st, err)
	}
	_ = admin
}

func TestPackageRepoLinking(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	frgRepo, err := f.CreateRepo(ctx, e.admin, "admin", "frg", "", false)
	if err != nil {
		t.Fatal(err)
	}
	secretRepo, err := f.CreateRepo(ctx, e.admin, "admin", "secret-repo", "", true)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	bobTok, err := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, bob, "bob", "bobrepo", "", false); err != nil {
		t.Fatal(err)
	}

	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	anon := &reg{t: t, base: e.srv.URL}
	asBob := &reg{t: t, base: e.srv.URL, user: "bob", pass: bobTok}
	config := []byte(`{"architecture":"amd64","os":"linux"}`)
	layer := []byte("runner-image-layer")

	// 1. Push a container whose name does NOT match any repo (admin/frg-runner).
	if code := admin.pushImage("admin/frg-runner", "v1", config, layer); code != 201 {
		t.Fatalf("push admin/frg-runner: %d", code)
	}
	// Starts unlinked: private to admin, not listed on admin/frg's Packages tab.
	if resp, _ := anon.do("GET", "/v2/admin/frg-runner/manifests/v1", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("anon pull unlinked image = %d, want 401", resp.StatusCode)
	}
	if resp, _ := asBob.do("GET", "/v2/admin/frg-runner/manifests/v1", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("bob pull unlinked image = %d, want 404", resp.StatusCode)
	}
	out := e.browser(t)
	hasNot(t, "unlinked not on repo tab", out.ok("repo tab", 200, "")(out.get("/admin/frg/packages")), "frg-runner")

	// 2. Link admin/frg-runner to admin/frg via REST API -> becomes public & listed under admin/frg.
	var linked map[string]any
	if code := e.api("PATCH", "/api/v1/packages/admin/container/frg-runner", map[string]any{"repository": "frg"}, &linked); code != 200 || linked["repository"] != "admin/frg" {
		t.Fatalf("API link: code=%d body=%v", code, linked)
	}
	if resp, _ := anon.do("GET", "/v2/admin/frg-runner/manifests/v1", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("anon pull after linking to public repo = %d, want 200", resp.StatusCode)
	}
	has(t, "linked on repo tab", out.ok("repo tab", 200, "")(out.get("/admin/frg/packages")), "/-/packages/admin/container/frg-runner")

	// Cross-owner link is rejected.
	if code := e.api("PATCH", "/api/v1/packages/admin/container/frg-runner", map[string]any{"repository": "bob/bobrepo"}, nil); code == 200 {
		t.Error("cross-owner link unexpectedly succeeded")
	}
	// Non-admin user bob cannot re-link admin's package via API or Web UI or CLI.
	req, _ := http.NewRequest("PATCH", e.srv.URL+"/api/v1/packages/admin/container/frg-runner", strings.NewReader(`{"repository":""}`))
	req.Header.Set("Authorization", "Bearer "+bobTok)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 403 {
		t.Errorf("bob API unlink: status=%v err=%v, want 403", resp.StatusCode, err)
	} else {
		resp.Body.Close()
	}
	bBob := e.signIn(t, bob)
	bBob.ok("bob web unlink", 403, "")(bBob.post("/-/packages/admin/container/frg-runner", "do", "link", "repo", ""))
	if code, _ := e.cliAs(bob, "package", "link", "--unlink", "admin/frg-runner"); code == 0 {
		t.Error("bob CLI unlink unexpectedly succeeded")
	}

	// 3. Re-link via Web UI to private repo admin/secret-repo -> becomes private and moves tabs.
	bAdmin := e.signIn(t, e.admin)
	pkgHTML := bAdmin.ok("pkg page", 200, "")(bAdmin.get("/-/packages/admin/container/frg-runner"))
	has(t, "link form", pkgHTML, `name="do" value="link"`, `name="repo"`, `value="frg"`, `value="secret-repo"`)
	bAdmin.ok("web re-link", 200, "/-/packages/admin/container/frg-runner")(bAdmin.post("/-/packages/admin/container/frg-runner", "do", "link", "repo", "secret-repo"))
	hasNot(t, "removed from frg tab", out.ok("frg tab", 200, "")(out.get("/admin/frg/packages")), "frg-runner")
	has(t, "shown on secret-repo tab", bAdmin.ok("secret tab", 200, "")(bAdmin.get("/admin/secret-repo/packages")), "/-/packages/admin/container/frg-runner")
	if resp, _ := anon.do("GET", "/v2/admin/frg-runner/manifests/v1", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("anon pull after linking to private repo = %d, want 401", resp.StatusCode)
	}

	// 4. Unlink and re-link via SSH CLI.
	if code, cliOut := e.cliAs(e.admin, "package", "link", "--unlink", "admin/frg-runner"); code != 0 || !strings.Contains(cliOut, "unlinked") {
		t.Fatalf("cli unlink: code=%d out=%q", code, cliOut)
	}
	hasNot(t, "unlinked from secret-repo", bAdmin.ok("secret tab", 200, "")(bAdmin.get("/admin/secret-repo/packages")), "frg-runner")
	if code, cliOut := e.cliAs(e.admin, "package", "link", "admin/frg-runner", "frg"); code != 0 || !strings.Contains(cliOut, "admin/frg") {
		t.Fatalf("cli link: code=%d out=%q", code, cliOut)
	}
	if code, cliOut := e.cliAs(e.admin, "package", "show", "admin/frg-runner"); code != 0 || !strings.Contains(cliOut, "linked: admin/frg") {
		t.Fatalf("cli show linked: code=%d out=%q", code, cliOut)
	}

	// 5. OCI org.opencontainers.image.source auto-linking (config label, multi-arch index, and foreign host rejection).
	labeledCfg := []byte(fmt.Sprintf(`{"architecture":"amd64","os":"linux","config":{"Labels":{"org.opencontainers.image.source":"%s/admin/frg"}}}`, e.srv.URL))
	if code := admin.pushImage("admin/my-worker", "v1", labeledCfg, layer); code != 201 {
		t.Fatalf("push labeled image: %d", code)
	}
	if resp, _ := anon.do("GET", "/v2/admin/my-worker/manifests/v1", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("labeled image should auto-link to public admin/frg: %d", resp.StatusCode)
	}
	has(t, "auto-linked on repo tab", out.ok("frg tab", 200, "")(out.get("/admin/frg/packages")), "/-/packages/admin/container/my-worker")

	// Multi-arch OCI index whose child manifest's config has org.opencontainers.image.source with .git suffix.
	childCfg := []byte(fmt.Sprintf(`{"architecture":"arm64","os":"linux","config":{"Labels":{"org.opencontainers.image.source":"%s/admin/frg.git"}}}`, e.srv.URL))
	if code := admin.pushBlob("admin/multi-worker", childCfg); code != 201 {
		t.Fatalf("push childCfg: %d", code)
	}
	if code := admin.pushBlob("admin/multi-worker", layer); code != 201 {
		t.Fatalf("push layer: %d", code)
	}
	childManifest := manifestFor(childCfg, layer)
	childDigest := digestOf(childManifest)
	if resp, _ := admin.do("PUT", "/v2/admin/multi-worker/manifests/"+childDigest, childManifest,
		map[string]string{"Content-Type": "application/vnd.oci.image.manifest.v1+json"}); resp.StatusCode != 201 {
		t.Fatalf("push child manifest: %d", resp.StatusCode)
	}
	idxBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests": []map[string]any{{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"digest":    childDigest,
			"size":      len(childManifest),
			"platform":  map[string]string{"os": "linux", "architecture": "arm64"},
		}},
	})
	if resp, _ := admin.do("PUT", "/v2/admin/multi-worker/manifests/v1", idxBytes,
		map[string]string{"Content-Type": "application/vnd.oci.image.index.v1+json"}); resp.StatusCode != 201 {
		t.Fatalf("push index manifest: %d", resp.StatusCode)
	}
	if resp, _ := anon.do("GET", "/v2/admin/multi-worker/manifests/v1", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("multi-arch labeled image should auto-link to public admin/frg: %d", resp.StatusCode)
	}

	// Foreign host in org.opencontainers.image.source must NOT auto-link.
	foreignCfg := []byte(`{"architecture":"amd64","os":"linux","config":{"Labels":{"org.opencontainers.image.source":"https://github.com/admin/frg"}}}`)
	if code := admin.pushImage("admin/foreign-img", "v1", foreignCfg, layer); code != 201 {
		t.Fatalf("push foreign-labeled image: %d", code)
	}
	if resp, _ := anon.do("GET", "/v2/admin/foreign-img/manifests/v1", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("foreign-host source label unexpectedly auto-linked: %d", resp.StatusCode)
	}

	// 6. CI job token: push a brand-new arbitrary container name (admin/frg-ci-runner) and an already-linked container (admin/frg-runner),
	// while still refusing other repos' names, other repos' linked packages, and existing unlinked packages.
	if code := admin.pushImage("admin/unlinked-private", "v1", config, layer); code != 201 {
		t.Fatalf("push unlinked-private: %d", code)
	}
	tok, _ := f.Store.CreateRunner(ctx, "link-runner", []string{"x"})
	rn, _ := f.Store.RunnerByToken(ctx, tok)
	startJob := func(r *store.Repo, fork bool) *reg {
		spec, _ := json.Marshal(ci.JobSpec{Key: "j", Name: "j", Image: "x", Fork: fork})
		if _, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "p", Trigger: "push", Ref: "refs/heads/main", SHA: "abc"}, e.admin.ID,
			[]store.NewJob{{Key: "j", Name: "j", Spec: string(spec)}}); err != nil {
			t.Fatal(err)
		}
		j, err := f.ClaimJob(ctx, rn.ID, []string{"x"})
		if err != nil {
			t.Fatal(err)
		}
		return &reg{t: t, base: e.srv.URL, user: "frg-job", pass: f.JobToken(j.ID, j.Attempt)}
	}
	frgCI := startJob(frgRepo, false)
	if code := frgCI.pushImage("admin/frg-ci-runner", "dev", config, layer); code != 201 {
		t.Fatalf("frg CI push brand-new admin/frg-ci-runner = %d, want 201", code)
	}
	if resp, _ := anon.do("GET", "/v2/admin/frg-ci-runner/manifests/dev", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("CI-created container should be auto-linked to public admin/frg: %d", resp.StatusCode)
	}
	if code := frgCI.pushImage("admin/frg-runner", "dev", config, layer); code != 201 {
		t.Fatalf("frg CI push already-linked admin/frg-runner = %d, want 201", code)
	}
	if code := frgCI.pushImage("admin/secret-repo", "dev", config, layer); code != 403 {
		t.Errorf("frg CI push to another repo's name = %d, want 403", code)
	}
	if code := frgCI.pushImage("admin/unlinked-private", "dev", config, layer); code != 403 {
		t.Errorf("frg CI push to existing unlinked package = %d, want 403", code)
	}
	if code := frgCI.pushImage("admin/unrelated-brand-new", "dev", config, layer); code != 403 {
		t.Errorf("frg CI push to unrelated brand-new container = %d, want 403", code)
	}
	// Once admin links admin/unlinked-private to admin/frg, frg's CI can push to it too.
	if code := e.api("PATCH", "/api/v1/packages/admin/container/unlinked-private", map[string]any{"repository": "frg"}, nil); code != 200 {
		t.Fatalf("link unlinked-private to frg: %d", code)
	}
	if code := frgCI.pushImage("admin/unlinked-private", "ci", config, layer); code != 201 {
		t.Errorf("frg CI push to newly linked arbitrary-name container = %d, want 201", code)
	}
	secretCI := startJob(secretRepo, false)
	if code := secretCI.pushImage("admin/frg-ci-runner", "hijack", config, layer); code != 403 {
		t.Errorf("secret-repo CI push to frg-linked container = %d, want 403", code)
	}
	forkCI := startJob(frgRepo, true)
	if code := forkCI.pushImage("admin/frg-fork-img", "pr", config, layer); code != 403 {
		t.Errorf("fork PR CI push new container = %d, want 403", code)
	}

	// 7. Deleting the linked repository unlinks its packages cleanly (ON DELETE SET NULL) instead of deleting them.
	if err := f.DeleteRepo(ctx, e.admin, frgRepo); err != nil {
		t.Fatal(err)
	}
	if resp, _ := anon.do("GET", "/v2/admin/frg-runner/manifests/v1", nil, nil); resp.StatusCode != 401 {
		t.Errorf("after deleting linked repo, package should become private (401), got %d", resp.StatusCode)
	}
	if resp, _ := admin.do("GET", "/v2/admin/frg-runner/manifests/v1", nil, nil); resp.StatusCode != 200 {
		t.Errorf("after deleting linked repo, owner should still pull package (200), got %d", resp.StatusCode)
	}
}
