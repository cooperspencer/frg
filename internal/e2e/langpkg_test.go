package e2e

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	_ "modernc.org/sqlite"
)

func makeGzipBlob(data []byte) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write(data)
	_ = gz.Close()
	return buf.Bytes()
}

func makeNPMPublishBody(name, version, desc string, distTags map[string]string, tarball []byte) []byte {
	attName := name + "-" + version + ".tgz"
	doc := map[string]any{
		"_id":         name,
		"name":        name,
		"description": desc,
		"dist-tags":   distTags,
		"versions": map[string]any{
			version: map[string]any{
				"name":        name,
				"version":     version,
				"description": desc,
				"main":        "index.js",
			},
		},
		"_attachments": map[string]any{
			attName: map[string]any{
				"content_type": "application/octet-stream",
				"data":         base64.StdEncoding.EncodeToString(tarball),
				"length":       len(tarball),
			},
		},
	}
	b, _ := json.Marshal(doc)
	return b
}

func makeGoZipBytes(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func execE2ESQL(t *testing.T, f *forge.Forge, query string, args ...any) {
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

func TestNPMRegistry(t *testing.T) {
	t.Parallel()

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
	readTok, _ := f.Store.CreateToken(ctx, e.admin.ID, store.NewToken{
		Name:  "ro",
		Grant: &store.Grant{Scopes: map[string]store.Access{store.ScopePackages: store.AccessRead}},
	})

	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	anon := &reg{t: t, base: e.srv.URL}
	asBob := &reg{t: t, base: e.srv.URL, user: "bob", pass: bobTok}

	tgz1 := makeGzipBlob([]byte("tarball-v1-content"))
	tgz2 := makeGzipBlob([]byte("tarball-v2-beta-content"))

	// 1. Scoped npm publish with URL-encoded slash (@admin%2fapp), linked to public repo admin/app.
	resp, body := admin.do("PUT", "/api/packages/admin/npm/@admin%2fapp",
		makeNPMPublishBody("@admin/app", "1.0.0", "demo pkg", map[string]string{"latest": "1.0.0"}, tgz1),
		map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 201 {
		t.Fatalf("npm scoped publish: %d %s", resp.StatusCode, body)
	}

	// Duplicate version is rejected with 409 Conflict.
	if resp, _ := admin.do("PUT", "/api/packages/admin/npm/@admin%2fapp",
		makeNPMPublishBody("@admin/app", "1.0.0", "dup", map[string]string{"latest": "1.0.0"}, tgz1),
		map[string]string{"Content-Type": "application/json"}); resp.StatusCode != 409 {
		t.Errorf("duplicate npm version = %d, want 409", resp.StatusCode)
	}

	// Publish second version (beta) and unscoped package.
	if resp, body := admin.do("PUT", "/api/packages/admin/npm/@admin%2fapp",
		makeNPMPublishBody("@admin/app", "1.1.0-beta.1", "demo pkg", map[string]string{"next": "1.1.0-beta.1"}, tgz2),
		map[string]string{"Content-Type": "application/json"}); resp.StatusCode != 201 {
		t.Fatalf("npm beta publish: %d %s", resp.StatusCode, body)
	}
	if resp, body := admin.do("PUT", "/api/packages/admin/npm/app",
		makeNPMPublishBody("app", "0.1.0", "unscoped", map[string]string{"latest": "0.1.0"}, tgz1),
		map[string]string{"Content-Type": "application/json"}); resp.StatusCode != 201 {
		t.Fatalf("npm unscoped publish: %d %s", resp.StatusCode, body)
	}

	// 2. Packument GET (anonymous allowed because @admin/app links to public admin/app).
	resp, body = anon.do("GET", "/api/packages/admin/npm/@admin%2fapp", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET packument: %d %s", resp.StatusCode, body)
	}
	var packument struct {
		Name     string            `json:"name"`
		DistTags map[string]string `json:"dist-tags"`
		Versions map[string]struct {
			Dist struct {
				Tarball   string `json:"tarball"`
				Shasum    string `json:"shasum"`
				Integrity string `json:"integrity"`
			} `json:"dist"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(body, &packument); err != nil {
		t.Fatal(err)
	}
	if packument.Name != "@admin/app" || packument.DistTags["latest"] != "1.0.0" || packument.DistTags["next"] != "1.1.0-beta.1" {
		t.Fatalf("unexpected packument: %+v", packument)
	}
	wantSha1 := sha1.Sum(tgz1)
	wantSha512 := sha512.Sum512(tgz1)
	v1 := packument.Versions["1.0.0"]
	if v1.Dist.Shasum != hex.EncodeToString(wantSha1[:]) {
		t.Errorf("shasum = %q, want %x", v1.Dist.Shasum, wantSha1)
	}
	if v1.Dist.Integrity != "sha512-"+base64.StdEncoding.EncodeToString(wantSha512[:]) {
		t.Errorf("integrity = %q", v1.Dist.Integrity)
	}

	// 3. Tarball download using URL from packument.
	tarPath := strings.TrimPrefix(v1.Dist.Tarball, e.srv.URL)
	resp, gotTgz := anon.do("GET", tarPath, nil, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/gzip" || resp.Header.Get("ETag") == "" || !bytes.Equal(gotTgz, tgz1) {
		t.Fatalf("tarball GET: %d ct=%q etag=%q len=%d", resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("ETag"), len(gotTgz))
	}

	// 4. Dist-tags CRUD.
	resp, body = admin.do("PUT", "/api/packages/admin/npm/-/package/@admin%2fapp/dist-tags/canary", []byte(`"1.1.0-beta.1"`), map[string]string{"Content-Type": "application/json"})
	var tagsOut map[string]string
	if resp.StatusCode != 200 || json.Unmarshal(body, &tagsOut) != nil || tagsOut["canary"] != "1.1.0-beta.1" {
		t.Fatalf("PUT dist-tag: %d %s", resp.StatusCode, body)
	}
	if resp, _ := admin.do("PUT", "/api/packages/admin/npm/-/package/@admin%2fapp/dist-tags/bad", []byte(`"9.9.9"`), nil); resp.StatusCode != 404 {
		t.Errorf("PUT dist-tag unknown version = %d, want 404", resp.StatusCode)
	}
	resp, body = anon.do("GET", "/api/packages/admin/npm/-/package/@admin%2fapp/dist-tags", nil, nil)
	tagsOut = nil
	if resp.StatusCode != 200 || json.Unmarshal(body, &tagsOut) != nil || tagsOut["canary"] != "1.1.0-beta.1" {
		t.Fatalf("GET dist-tags: %d %s", resp.StatusCode, body)
	}
	if resp, _ := admin.do("DELETE", "/api/packages/admin/npm/-/package/@admin%2fapp/dist-tags/canary", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("DELETE dist-tag: %d", resp.StatusCode)
	}

	// 5. Private auth + token scopes.
	if resp, body := admin.do("PUT", "/api/packages/admin/npm/@admin%2fsecret",
		makeNPMPublishBody("@admin/secret", "1.0.0", "priv", map[string]string{"latest": "1.0.0"}, tgz1), nil); resp.StatusCode != 201 {
		t.Fatalf("publish private npm: %d %s", resp.StatusCode, body)
	}
	if resp, _ := anon.do("GET", "/api/packages/admin/npm/@admin%2fsecret", nil, nil); resp.StatusCode != 401 {
		t.Errorf("anon private npm = %d, want 401", resp.StatusCode)
	}
	if resp, _ := asBob.do("GET", "/api/packages/admin/npm/@admin%2fsecret", nil, nil); resp.StatusCode != 404 {
		t.Errorf("bob private npm = %d, want 404", resp.StatusCode)
	}
	if resp, _ := asBob.do("PUT", "/api/packages/admin/npm/@admin%2fapp",
		makeNPMPublishBody("@admin/app", "2.0.0", "nope", nil, tgz1), nil); resp.StatusCode != 403 {
		t.Errorf("bob publish to admin npm = %d, want 403", resp.StatusCode)
	}
	// Read-only packages token cannot publish.
	req, _ := http.NewRequest("PUT", e.srv.URL+"/api/packages/admin/npm/app",
		bytes.NewReader(makeNPMPublishBody("app", "0.2.0", "ro", nil, tgz1)))
	req.Header.Set("Authorization", "Bearer "+readTok)
	roResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	roResp.Body.Close()
	if roResp.StatusCode != 403 {
		t.Errorf("read-only token npm publish = %d, want 403", roResp.StatusCode)
	}

	// 6. Quota enforcement.
	f.Cfg.Packages.MaxOwnerBytes = 100
	bigTgz := bytes.Repeat([]byte("X"), 500)
	if resp, _ := asBob.do("PUT", "/api/packages/bob/npm/bigpkg",
		makeNPMPublishBody("bigpkg", "1.0.0", "big", nil, bigTgz), nil); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("npm publish over quota = %d, want 413", resp.StatusCode)
	}
	f.Cfg.Packages.MaxOwnerBytes = 0

	// 7. REST API, SSH CLI, and Web UI integration.
	var apiDetail map[string]any
	if code := e.api("GET", "/api/v1/packages/admin/npm/@admin/app", nil, &apiDetail); code != 200 || apiDetail["registry"] == "" {
		t.Errorf("API detail npm: code=%d %v", code, apiDetail)
	}
	if code, out := e.cliAs(e.admin, "package", "show", "--type", "npm", "admin/@admin/app"); code != 0 || !strings.Contains(out, "npm install @admin/app") || !strings.Contains(out, "latest=1.0.0") {
		t.Errorf("CLI package show npm: code=%d out=%q", code, out)
	}
	wresp, wbody := anon.do("GET", "/-/packages/admin/npm/@admin/app", nil, nil)
	if wresp.StatusCode != 200 || !strings.Contains(string(wbody), "npm config set @admin:registry") {
		t.Errorf("Web UI npm page: status=%d", wresp.StatusCode)
	}
}

func postPyPI(t *testing.T, baseURL, user, pass, path string, fields map[string]string, filename string, content []byte) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if filename != "" {
		fw, err := mw.CreateFormFile("content", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", baseURL+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if pass != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, b
}

func TestPyPIRegistry(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f

	if _, err := f.CreateRepo(ctx, e.admin, "admin", "my-app", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "priv-py", "", true); err != nil {
		t.Fatal(err)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")

	anon := &reg{t: t, base: e.srv.URL}
	asBob := &reg{t: t, base: e.srv.URL, user: "bob", pass: bobTok}
	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}

	whl := []byte("PK\x03\x04fake-wheel-content-v1")
	sum := sha256.Sum256(whl)
	shaHex := hex.EncodeToString(sum[:])

	// 1. Bad sha256_digest rejected with 400.
	resp, _ := postPyPI(t, e.srv.URL, "__token__", e.token, "/api/packages/admin/pypi/", map[string]string{
		":action":       "file_upload",
		"name":          "My_App",
		"version":       "1.0.0",
		"sha256_digest": strings.Repeat("0", 64),
	}, "my_app-1.0.0-py3-none-any.whl", whl)
	if resp.StatusCode != 400 {
		t.Errorf("bad sha256_digest = %d, want 400", resp.StatusCode)
	}

	// 2. Valid twine upload (with non-normalized name My_App -> normalizes to my-app).
	resp, body := postPyPI(t, e.srv.URL, "__token__", e.token, "/api/packages/admin/pypi/", map[string]string{
		":action":          "file_upload",
		"name":             "My_App",
		"version":          "1.0.0",
		"sha256_digest":    shaHex,
		"requires_python":  ">=3.9,<4.0",
		"summary":          "My Python app",
		"metadata_version": "2.1",
	}, "my_app-1.0.0-py3-none-any.whl", whl)
	if resp.StatusCode != 201 {
		t.Fatalf("pypi upload: %d %s", resp.StatusCode, body)
	}

	// Duplicate filename returns 409; ?replace=1 succeeds.
	resp, _ = postPyPI(t, e.srv.URL, "admin", e.token, "/api/packages/admin/pypi", map[string]string{
		":action": "file_upload",
		"name":    "my-app",
		"version": "1.0.0",
	}, "my_app-1.0.0-py3-none-any.whl", whl)
	if resp.StatusCode != 409 {
		t.Errorf("duplicate pypi file = %d, want 409", resp.StatusCode)
	}
	whl2 := []byte("PK\x03\x04fake-wheel-content-v1-replaced")
	sum2 := sha256.Sum256(whl2)
	shaHex2 := hex.EncodeToString(sum2[:])
	resp, body = postPyPI(t, e.srv.URL, "admin", e.token, "/api/packages/admin/pypi/?replace=1", map[string]string{
		":action":         "file_upload",
		"name":            "my-app",
		"version":         "1.0.0",
		"sha256_digest":   shaHex2,
		"requires_python": ">=3.10",
	}, "my_app-1.0.0-py3-none-any.whl", whl2)
	if resp.StatusCode != 201 {
		t.Fatalf("pypi replace upload: %d %s", resp.StatusCode, body)
	}

	// 3. PEP 503 Simple Index root & project (both HTML and PEP 691 JSON).
	resp, body = anon.do("GET", "/api/packages/admin/pypi/simple/", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `<a href="my-app/">my-app</a>`) {
		t.Fatalf("simple root HTML: %d %s", resp.StatusCode, body)
	}
	resp, body = anon.do("GET", "/api/packages/admin/pypi/simple/My_App/", nil, nil)
	if resp.StatusCode != 200 ||
		!strings.Contains(string(body), "#sha256="+shaHex2) ||
		!strings.Contains(string(body), `data-requires-python="&gt;=3.10"`) {
		t.Fatalf("simple project HTML: %d %s", resp.StatusCode, body)
	}
	resp, body = anon.do("GET", "/api/packages/admin/pypi/simple/my-app/", nil, map[string]string{
		"Accept": "application/vnd.pypi.simple.v1+json",
	})
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/vnd.pypi.simple.v1+json" || !strings.Contains(string(body), shaHex2) {
		t.Fatalf("simple project PEP 691 JSON: %d ct=%q %s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}

	// 4. File download.
	resp, dl := anon.do("GET", "/api/packages/admin/pypi/files/my-app/1.0.0/my_app-1.0.0-py3-none-any.whl", nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(dl, whl2) || resp.Header.Get("X-Checksum-Sha256") != shaHex2 {
		t.Fatalf("pypi file download: %d len=%d hdr=%q", resp.StatusCode, len(dl), resp.Header.Get("X-Checksum-Sha256"))
	}

	// 5. Private repo auth.
	resp, body = postPyPI(t, e.srv.URL, "admin", e.token, "/api/packages/admin/pypi/", map[string]string{
		":action": "file_upload",
		"name":    "priv-py",
		"version": "0.1.0",
	}, "priv_py-0.1.0-py3-none-any.whl", whl)
	if resp.StatusCode != 201 {
		t.Fatalf("private pypi upload: %d %s", resp.StatusCode, body)
	}
	if resp, _ := anon.do("GET", "/api/packages/admin/pypi/simple/priv-py/", nil, nil); resp.StatusCode != 401 {
		t.Errorf("anon private pypi simple = %d, want 401", resp.StatusCode)
	}
	if resp, _ := asBob.do("GET", "/api/packages/admin/pypi/simple/priv-py/", nil, nil); resp.StatusCode != 404 {
		t.Errorf("bob private pypi simple = %d, want 404", resp.StatusCode)
	}
	if resp, body := anon.do("GET", "/api/packages/admin/pypi/simple/", nil, nil); resp.StatusCode != 200 || strings.Contains(string(body), "priv-py") {
		t.Errorf("private pypi leaked into anon simple root: %s", body)
	}
	if resp, _ := admin.do("GET", "/api/packages/admin/pypi/simple/priv-py/", nil, nil); resp.StatusCode != 200 {
		t.Errorf("admin private pypi simple = %d, want 200", resp.StatusCode)
	}

	// 6. Quota enforcement.
	f.Cfg.Packages.MaxOwnerBytes = 100
	resp, _ = postPyPI(t, e.srv.URL, "bob", bobTok, "/api/packages/bob/pypi/", map[string]string{
		":action": "file_upload",
		"name":    "big-py",
		"version": "1.0.0",
	}, "big_py-1.0.0-py3-none-any.whl", bytes.Repeat([]byte("P"), 500))
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("pypi upload over quota = %d, want 413", resp.StatusCode)
	}
	f.Cfg.Packages.MaxOwnerBytes = 0

	// 7. REST API, SSH CLI, and Web UI integration.
	var detail map[string]any
	if code := e.api("GET", "/api/v1/packages/admin/pypi/my-app", nil, &detail); code != 200 || detail["index"] == "" {
		t.Errorf("API detail pypi: code=%d %v", code, detail)
	}
	if code, out := e.cliAs(e.admin, "package", "show", "--type", "pypi", "admin/my-app"); code != 0 || !strings.Contains(out, "pip install --extra-index-url") {
		t.Errorf("CLI package show pypi: code=%d out=%q", code, out)
	}
	wresp, wbody := anon.do("GET", "/-/packages/admin/pypi/my-app", nil, nil)
	if wresp.StatusCode != 200 || !strings.Contains(string(wbody), "pip install --extra-index-url") {
		t.Errorf("Web UI pypi page: status=%d", wresp.StatusCode)
	}
}

func TestGoModuleProxy(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f

	if _, err := f.CreateRepo(ctx, e.admin, "admin", "gomod", "", false); err != nil {
		t.Fatal(err)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")

	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	anon := &reg{t: t, base: e.srv.URL}
	asBob := &reg{t: t, base: e.srv.URL, user: "bob", pass: bobTok}

	// 1. Upload case-sensitive module example.com/MyMod via /go/upload (unlinked -> private to admin).
	goMod1 := "module example.com/MyMod\n\ngo 1.22\n"
	zip1 := makeGoZipBytes(t, map[string]string{
		"example.com/MyMod@v1.0.0/go.mod":  goMod1,
		"example.com/MyMod@v1.0.0/main.go": "package mymod\n",
	})
	resp, body := admin.do("PUT", "/api/packages/admin/go/upload", zip1, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("go upload v1.0.0: %d %s", resp.StatusCode, body)
	}

	// Duplicate rejected with 409.
	if resp, _ := admin.do("PUT", "/api/packages/admin/go/upload", zip1, nil); resp.StatusCode != 409 {
		t.Errorf("duplicate go module = %d, want 409", resp.StatusCode)
	}

	// Upload v1.2.0 via explicit case-encoded URL and v1.3.0-RC.1 (case-encoded version!).
	goMod2 := "module example.com/MyMod\n\ngo 1.23\n"
	zip2 := makeGoZipBytes(t, map[string]string{
		"example.com/MyMod@v1.2.0/go.mod":  goMod2,
		"example.com/MyMod@v1.2.0/main.go": "package mymod // v1.2\n",
	})
	if resp, body := admin.do("PUT", "/api/packages/admin/go/example.com/!my!mod/@v/v1.2.0.zip", zip2, nil); resp.StatusCode != 201 {
		t.Fatalf("go explicit upload v1.2.0: %d %s", resp.StatusCode, body)
	}
	zipRC := makeGoZipBytes(t, map[string]string{
		"example.com/MyMod@v1.3.0-RC.1/go.mod":  goMod2,
		"example.com/MyMod@v1.3.0-RC.1/main.go": "package mymod // rc\n",
	})
	if resp, body := admin.do("PUT", "/api/packages/admin/go/example.com/!my!mod/@v/v1.3.0-!r!c.1.zip", zipRC, nil); resp.StatusCode != 201 {
		t.Fatalf("go explicit upload v1.3.0-RC.1: %d %s", resp.StatusCode, body)
	}

	// 2. Proxy read endpoints.
	// Unescaped uppercase rejected with 400.
	if resp, _ := admin.do("GET", "/api/packages/admin/go/example.com/MyMod/@v/list", nil, nil); resp.StatusCode != 400 {
		t.Errorf("unescaped uppercase GOPROXY path = %d, want 400", resp.StatusCode)
	}

	// @v/list sorted ascending.
	resp, body = admin.do("GET", "/api/packages/admin/go/example.com/!my!mod/@v/list", nil, nil)
	if resp.StatusCode != 200 || string(body) != "v1.0.0\nv1.2.0\nv1.3.0-RC.1\n" {
		t.Fatalf("@v/list = %d %q", resp.StatusCode, body)
	}

	// @v/{ver}.info
	resp, body = admin.do("GET", "/api/packages/admin/go/example.com/!my!mod/@v/v1.2.0.info", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"Version":"v1.2.0"`) {
		t.Fatalf("@v/v1.2.0.info = %d %s", resp.StatusCode, body)
	}

	// @v/{ver}.mod
	resp, body = admin.do("GET", "/api/packages/admin/go/example.com/!my!mod/@v/v1.2.0.mod", nil, nil)
	if resp.StatusCode != 200 || string(body) != goMod2 {
		t.Fatalf("@v/v1.2.0.mod = %d %q", resp.StatusCode, body)
	}

	// @v/{ver}.zip
	resp, gotZip := admin.do("GET", "/api/packages/admin/go/example.com/!my!mod/@v/v1.2.0.zip", nil, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/zip" || !bytes.Equal(gotZip, zip2) {
		t.Fatalf("@v/v1.2.0.zip = %d ct=%q len=%d", resp.StatusCode, resp.Header.Get("Content-Type"), len(gotZip))
	}

	// @latest prefers non-prerelease v1.2.0 over v1.3.0-RC.1.
	resp, body = admin.do("GET", "/api/packages/admin/go/example.com/!my!mod/@latest", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"Version":"v1.2.0"`) {
		t.Fatalf("@latest = %d %s, want v1.2.0", resp.StatusCode, body)
	}

	// 3. Zip traversal & go.mod mismatch rejected.
	badTrav := makeGoZipBytes(t, map[string]string{
		"example.com/Evil@v1.0.0/go.mod":  "module example.com/Evil\n",
		"example.com/Evil@v1.0.0/../x.go": "package evil\n",
	})
	if resp, _ := admin.do("PUT", "/api/packages/admin/go/upload", badTrav, nil); resp.StatusCode != 400 {
		t.Errorf("zip traversal = %d, want 400", resp.StatusCode)
	}

	// 4. Private vs public repo-linked auth.
	if resp, _ := anon.do("GET", "/api/packages/admin/go/example.com/!my!mod/@v/list", nil, nil); resp.StatusCode != 401 {
		t.Errorf("anon private go module = %d, want 401", resp.StatusCode)
	}
	if resp, _ := asBob.do("GET", "/api/packages/admin/go/example.com/!my!mod/@v/list", nil, nil); resp.StatusCode != 404 {
		t.Errorf("bob private go module = %d, want 404", resp.StatusCode)
	}
	// Module hosted under forge's own host/admin/gomod inherits public admin/gomod permissions!
	u, _ := url.Parse(e.srv.URL)
	pubMod := u.Hostname() + "/admin/gomod"
	pubZip := makeGoZipBytes(t, map[string]string{
		pubMod + "@v1.0.0/go.mod":  "module " + pubMod + "\n\ngo 1.22\n",
		pubMod + "@v1.0.0/main.go": "package gomod\n",
	})
	if resp, body := admin.do("PUT", "/api/packages/admin/go/upload", pubZip, nil); resp.StatusCode != 201 {
		t.Fatalf("upload public linked go module: %d %s", resp.StatusCode, body)
	}
	if resp, body := anon.do("GET", "/api/packages/admin/go/"+pubMod+"/@v/list", nil, nil); resp.StatusCode != 200 || string(body) != "v1.0.0\n" {
		t.Errorf("anon read public linked go module: %d %q", resp.StatusCode, body)
	}

	// 5. Quota enforcement.
	f.Cfg.Packages.MaxOwnerBytes = 100
	bigGoZip := makeGoZipBytes(t, map[string]string{
		"example.com/bobmod@v1.0.0/go.mod":  "module example.com/bobmod\n",
		"example.com/bobmod@v1.0.0/big.txt": strings.Repeat("ABCDEF0123456789", 200),
	})
	if resp, _ := asBob.do("PUT", "/api/packages/bob/go/upload", bigGoZip, nil); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("go upload over quota = %d, want 413", resp.StatusCode)
	}
	f.Cfg.Packages.MaxOwnerBytes = 0

	// 6. REST API, SSH CLI, and Web UI integration.
	var detail map[string]any
	if code := e.api("GET", "/api/v1/packages/admin/go/example.com/MyMod", nil, &detail); code != 200 || detail["goproxy"] == "" {
		t.Errorf("API detail go: code=%d %v", code, detail)
	}
	if code, out := e.cliAs(e.admin, "package", "show", "--type", "go", "admin/example.com/MyMod"); code != 0 || !strings.Contains(out, "GOPROXY=") {
		t.Errorf("CLI package show go: code=%d out=%q", code, out)
	}
	b := e.signIn(t, e.admin)
	goBody := b.ok("web go page", 200, "")(b.get("/-/packages/admin/go/example.com/MyMod"))
	if !strings.Contains(goBody, "export GOPROXY=") {
		t.Errorf("Web UI go page missing GOPROXY instructions")
	}
}

func TestLanguageRegistriesRetentionAndGC(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	f := e.f
	admin := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}

	// Publish 2 versions each across npm, PyPI, and Go.
	npmOld := makeGzipBlob([]byte("npm-old-blob"))
	npmNew := makeGzipBlob([]byte("npm-new-blob"))
	if resp, _ := admin.do("PUT", "/api/packages/admin/npm/retpkg",
		makeNPMPublishBody("retpkg", "1.0.0", "old", map[string]string{"legacy": "1.0.0", "latest": "1.0.0"}, npmOld), nil); resp.StatusCode != 201 {
		t.Fatalf("npm old: %d", resp.StatusCode)
	}
	if resp, _ := admin.do("PUT", "/api/packages/admin/npm/retpkg",
		makeNPMPublishBody("retpkg", "2.0.0", "new", map[string]string{"latest": "2.0.0"}, npmNew), nil); resp.StatusCode != 201 {
		t.Fatalf("npm new: %d", resp.StatusCode)
	}

	pyOld := []byte("pypi-old-wheel-bytes")
	pyNew := []byte("pypi-new-wheel-bytes")
	if resp, _ := postPyPI(t, e.srv.URL, "admin", e.token, "/api/packages/admin/pypi/", map[string]string{
		":action": "file_upload", "name": "retpy", "version": "1.0.0",
	}, "retpy-1.0.0-py3-none-any.whl", pyOld); resp.StatusCode != 201 {
		t.Fatalf("pypi old: %d", resp.StatusCode)
	}
	if resp, _ := postPyPI(t, e.srv.URL, "admin", e.token, "/api/packages/admin/pypi/", map[string]string{
		":action": "file_upload", "name": "retpy", "version": "2.0.0",
	}, "retpy-2.0.0-py3-none-any.whl", pyNew); resp.StatusCode != 201 {
		t.Fatalf("pypi new: %d", resp.StatusCode)
	}

	goOld := makeGoZipBytes(t, map[string]string{
		"example.com/retgo@v1.0.0/go.mod": "module example.com/retgo\n",
		"example.com/retgo@v1.0.0/a.go":   "package retgo // old\n",
	})
	goNew := makeGoZipBytes(t, map[string]string{
		"example.com/retgo@v2.0.0/go.mod": "module example.com/retgo\n",
		"example.com/retgo@v2.0.0/a.go":   "package retgo // new\n",
	})
	if resp, _ := admin.do("PUT", "/api/packages/admin/go/upload", goOld, nil); resp.StatusCode != 201 {
		t.Fatalf("go old: %d", resp.StatusCode)
	}
	if resp, _ := admin.do("PUT", "/api/packages/admin/go/upload", goNew, nil); resp.StatusCode != 201 {
		t.Fatalf("go new: %d", resp.StatusCode)
	}

	// Backdate all files > 30 days ago, keeping v1 < v2.
	oldTS := time.Now().AddDate(0, 0, -50).Unix()
	newTS := time.Now().AddDate(0, 0, -40).Unix()
	execE2ESQL(t, f, `UPDATE pkg_files SET created_at=? WHERE version IN ('1.0.0','v1.0.0')`, oldTS)
	execE2ESQL(t, f, `UPDATE pkg_files SET created_at=? WHERE version IN ('2.0.0','v2.0.0')`, newTS)

	f.Cfg.Packages.KeepDays = 30
	f.Cfg.Packages.KeepVersions = 1

	expired, err := f.ExpirePackages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if expired != 3 {
		t.Fatalf("expired = %d, want 3 (1 npm + 1 pypi + 1 go)", expired)
	}

	// Verify expired npm dist-tag ("legacy" -> 1.0.0) was cleaned up while "latest" -> 2.0.0 stays!
	resp, body := admin.do("GET", "/api/packages/admin/npm/-/package/retpkg/dist-tags", nil, nil)
	if resp.StatusCode != 200 || strings.Contains(string(body), "legacy") || !strings.Contains(string(body), `"latest":"2.0.0"`) {
		t.Errorf("npm dist-tags after retention = %d %s", resp.StatusCode, body)
	}

	// Verify GC reclaims all 3 expired blobs while keeping all 3 live blobs!
	oldGrace := forge.PackageGCGrace
	forge.PackageGCGrace = -2 * time.Second
	defer func() { forge.PackageGCGrace = oldGrace }()

	st, err := f.GCPackages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Blobs != 3 {
		t.Errorf("GC blobs removed = %d, want 3", st.Blobs)
	}
	for name, dig := range map[string]string{
		"npmOld": digestOf(npmOld),
		"pyOld":  digestOf(pyOld),
		"goOld":  digestOf(goOld),
	} {
		if _, ok := f.BlobAvailable(ctx, dig); ok {
			t.Errorf("GC kept expired blob %s", name)
		}
	}
	for name, dig := range map[string]string{
		"npmNew": digestOf(npmNew),
		"pyNew":  digestOf(pyNew),
		"goNew":  digestOf(goNew),
	} {
		if _, ok := f.BlobAvailable(ctx, dig); !ok {
			t.Errorf("GC deleted live blob %s", name)
		}
	}
}
