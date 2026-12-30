package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestResourceLimitsHTTP(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	f.Cfg.Packages.MaxBlobMB = 1 // 1 MiB for fast testing

	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	// Push one commit so /raw has a file to stream.
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, "hello.txt"), []byte("streamed content\n"), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	e.pushAs(t, work, "admin", e.token, "admin/app", "main")

	// 1. /raw streams existing blobs and returns 404 JSON for missing paths.
	resp, err := http.Get(e.srv.URL + "/api/v1/repos/admin/app/raw?ref=main&path=hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	var rawBuf bytes.Buffer
	rawBuf.ReadFrom(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || rawBuf.String() != "streamed content\n" {
		t.Errorf("/raw = %d %q", resp.StatusCode, rawBuf.String())
	}
	resp, err = http.Get(e.srv.URL + "/api/v1/repos/admin/app/raw?ref=main&path=missing.txt")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/raw missing = %d, want 404", resp.StatusCode)
	}

	// 2. LFS batch rejects > 1000 objects with 413.
	objs := make([]map[string]any, 1001)
	for i := range objs {
		objs[i] = map[string]any{
			"oid":  "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			"size": 10,
		}
	}
	body, _ := json.Marshal(map[string]any{"operation": "download", "objects": objs})
	req, _ := http.NewRequest("POST", e.srv.URL+"/"+r.FullName()+".git/info/lfs/objects/batch", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/vnd.git-lfs+json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("LFS batch 1001 objects = %d, want 413", resp.StatusCode)
	}

	// 3. Generic package upload rejects blobs > MaxBlobMB with 413.
	oversize := make([]byte, (1<<20)+1)
	req, _ = http.NewRequest("PUT", e.srv.URL+"/api/packages/admin/generic/pkg/1.0/big.bin", bytes.NewReader(oversize))
	req.SetBasicAuth("admin", e.token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("generic PUT >1MiB = %d, want 413", resp.StatusCode)
	}

	// 4. OCI monolithic upload rejects blobs > MaxBlobMB with 413.
	sum := sha256.Sum256(oversize)
	dig := "sha256:" + hex.EncodeToString(sum[:])
	req, _ = http.NewRequest("POST", e.srv.URL+"/v2/admin/app/blobs/uploads/?digest="+dig, bytes.NewReader(oversize))
	req.SetBasicAuth("admin", e.token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("OCI monolithic upload >1MiB = %d, want 413", resp.StatusCode)
	}

	// 5. GET /collaborators requires repo admin (anonymous -> 401, non-admin -> 403, admin -> 200).
	resp, err = http.Get(e.srv.URL + "/api/v1/repos/admin/app/collaborators")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous GET /collaborators = %d, want 401", resp.StatusCode)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "bob")
	req, _ = http.NewRequest("GET", e.srv.URL+"/api/v1/repos/admin/app/collaborators", nil)
	req.Header.Set("Authorization", "Bearer "+bobTok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("non-admin GET /collaborators = %d, want 403", resp.StatusCode)
	}
	req, _ = http.NewRequest("GET", e.srv.URL+"/api/v1/repos/admin/app/collaborators", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("admin GET /collaborators = %d, want 200", resp.StatusCode)
	}
}
