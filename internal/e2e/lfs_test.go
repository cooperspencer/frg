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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/sshd"
	gossh "golang.org/x/crypto/ssh"
)

type lfsBatchResp struct {
	Message string
	Objects []struct {
		OID     string
		Size    int64
		Actions map[string]struct {
			Href   string
			Header map[string]string
		}
		Error *struct {
			Code    int
			Message string
		}
	}
}

func oidOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func pointer(content []byte) string {
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oidOf(content), len(content))
}

// TestLFS speaks the Git LFS protocol the way git-lfs does: batch API,
// uploads and downloads, SSH authentication, permissions, forks, merged pull
// requests and cleanup.
func TestLFS(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := setup(t)
	ctx := context.Background()
	f := e.f

	// req sends an LFS request with the given Authorization header ("" = none)
	req := func(method, url, auth string, body []byte, hdr ...string) (int, []byte) {
		t.Helper()
		r, _ := http.NewRequest(method, url, bytes.NewReader(body))
		r.Header.Set("Accept", "application/vnd.git-lfs+json")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	admin := "Bearer " + e.token
	batch := func(repo, auth, op string, content ...[]byte) (int, lfsBatchResp) {
		t.Helper()
		var objs []map[string]any
		for _, c := range content {
			objs = append(objs, map[string]any{"oid": oidOf(c), "size": len(c)})
		}
		b, _ := json.Marshal(map[string]any{"operation": op, "transfers": []string{"basic"}, "objects": objs})
		code, body := req("POST", e.srv.URL+"/"+repo+".git/info/lfs/objects/batch", auth, b)
		var out lfsBatchResp
		json.Unmarshal(body, &out)
		return code, out
	}
	upload := func(repo, auth string, content []byte) {
		t.Helper()
		code, res := batch(repo, auth, "upload", content)
		if code != 200 || len(res.Objects) != 1 {
			t.Fatalf("upload batch for %s: %d %+v", repo, code, res)
		}
		a, ok := res.Objects[0].Actions["upload"]
		if !ok {
			return // already there
		}
		if code, b := req("PUT", a.Href, a.Header["Authorization"], content); code != 200 {
			t.Fatalf("PUT %s: %d %s", a.Href, code, b)
		}
	}
	download := func(repo, auth string, content []byte) (int, []byte) {
		t.Helper()
		code, res := batch(repo, auth, "download", content)
		if code != 200 {
			return code, nil
		}
		o := res.Objects[0]
		if o.Error != nil {
			return o.Error.Code, nil
		}
		a := o.Actions["download"]
		return req("GET", a.Href, a.Header["Authorization"], nil)
	}

	big := bytes.Repeat([]byte("frg lfs test data\n"), 5000)
	if e.api("POST", "/api/v1/repos", map[string]any{"name": "assets"}, nil) != 201 {
		t.Fatal("create repo")
	}

	// LFS off: uploads are refused with a hint, downloads find nothing
	if code, res := batch("admin/assets", admin, "upload", big); code != 403 || !strings.Contains(res.Message, "not enabled") {
		t.Errorf("upload with LFS off: %d %q", code, res.Message)
	}
	var repo struct{ LFS bool }
	if e.api("PATCH", "/api/v1/repos/admin/assets", map[string]any{"lfs": true}, &repo); !repo.LFS {
		t.Fatal("enable LFS via API")
	}

	// upload: wrong content is rejected, right content stored
	code, res := batch("admin/assets", admin, "upload", big)
	a := res.Objects[0].Actions["upload"]
	if code != 200 || !strings.HasPrefix(a.Href, e.srv.URL+"/admin/assets.git/info/lfs/objects/") || a.Header["Authorization"] != admin {
		t.Fatalf("upload batch: %d %+v", code, res)
	}
	if code, _ := req("PUT", a.Href, admin, []byte("not the content")); code != 422 {
		t.Errorf("mismatched upload: %d", code)
	}
	if code, b := req("PUT", a.Href, admin, big); code != 200 {
		t.Fatalf("upload: %d %s", code, b)
	}
	if _, res := batch("admin/assets", admin, "upload", big); len(res.Objects[0].Actions) != 0 {
		t.Errorf("stored object asked for again: %+v", res)
	}
	if code, b := download("admin/assets", admin, big); code != 200 || !bytes.Equal(b, big) {
		t.Errorf("download: %d, %d bytes", code, len(b))
	}
	// resumed downloads (Range)
	if code, b := req("GET", e.srv.URL+"/admin/assets.git/info/lfs/objects/"+oidOf(big), admin, nil, "Range", "bytes=10-19"); code != 206 || string(b) != string(big[10:20]) {
		t.Errorf("range download: %d %q", code, b)
	}
	// the remote URL without .git works too
	if code, _ := req("POST", e.srv.URL+"/admin/assets/info/lfs/locks/verify", admin, []byte(`{}`)); code != 200 {
		t.Errorf("locks/verify: %d", code)
	}
	if code, _ := download("admin/assets", admin, []byte("never uploaded")); code != 404 {
		t.Errorf("missing object: %d", code)
	}

	// anonymous: may read a public repo, must authenticate to write
	if code, b := download("admin/assets", "", big); code != 200 || !bytes.Equal(b, big) {
		t.Errorf("anonymous download: %d", code)
	}
	if code, _ := batch("admin/assets", "", "upload", []byte("x")); code != 401 {
		t.Errorf("anonymous upload: %d", code)
	}
	// a reader can't upload
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if code, _ := batch("admin/assets", "Bearer "+bobTok, "upload", []byte("x")); code != 403 {
		t.Errorf("reader upload: %d", code)
	}
	if code, _ := req("PUT", e.srv.URL+"/admin/assets.git/info/lfs/objects/"+oidOf([]byte("x")), "Bearer "+bobTok, []byte("x")); code != 403 {
		t.Errorf("reader PUT: %d", code)
	}

	// knowing a hash grants nothing: another repo can't serve the object
	// until it was uploaded there
	e.api("POST", "/api/v1/repos", map[string]any{"name": "other", "lfs": true}, nil)
	if code, _ := download("admin/other", admin, big); code != 404 {
		t.Errorf("object leaked into another repo: %d", code)
	}
	if _, res := batch("admin/other", admin, "upload", big); res.Objects[0].Actions["upload"].Href == "" {
		t.Error("other repo must prove it has the content")
	}

	// a private repo is hidden from others
	e.api("POST", "/api/v1/repos", map[string]any{"name": "secret", "private": true, "lfs": true}, nil)
	upload("admin/secret", admin, big)
	if code, _ := batch("admin/secret", "Bearer "+bobTok, "download", big); code != 404 {
		t.Errorf("private repo LFS visible to a stranger: %d", code)
	}

	// SSH: git-lfs-authenticate hands out a token for that repo only
	f.Cfg.SSH.Listen = freePort(t)
	srv, err := sshd.New(f)
	if err != nil {
		t.Fatal(err)
	}
	go srv.ListenAndServe()
	t.Cleanup(func() { srv.Shutdown(context.Background()) })
	signer, _ := newKey(t, t.TempDir(), "id")
	if err := f.AddKey(ctx, e.admin, string(gossh.MarshalAuthorizedKey(signer.PublicKey()))); err != nil {
		t.Fatal(err)
	}
	var out string
	for i := 0; i < 50; i++ {
		if out, err = sshRun(f.Cfg.SSH.Listen, "git-lfs-authenticate admin/assets.git download", signer); err == nil || !strings.Contains(err.Error(), "connect") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("git-lfs-authenticate over SSH: %v", err)
	}
	var auth struct {
		Href   string
		Header map[string]string
	}
	if err := json.Unmarshal([]byte(out), &auth); err != nil || auth.Href != e.srv.URL+"/admin/assets.git/info/lfs" || !strings.HasPrefix(auth.Header["Authorization"], "Bearer lfs.") {
		t.Fatalf("git-lfs-authenticate: %v %q", err, out)
	}
	sshTok := auth.Header["Authorization"]
	if code, b := download("admin/assets", sshTok, big); code != 200 || !bytes.Equal(b, big) {
		t.Errorf("download with SSH token: %d", code)
	}
	if code, _ := batch("admin/assets", sshTok, "upload", []byte("y")); code != 403 {
		t.Errorf("download token used for upload: %d", code)
	}
	if code, _ := batch("admin/other", sshTok, "download", big); code != 404 {
		t.Errorf("token for another repo: %d", code)
	}
	if code := func() int { c, _ := req("GET", e.srv.URL+"/api/v1/user", sshTok, nil); return c }(); code != 401 {
		t.Errorf("LFS token accepted by the REST API: %d", code)
	}
	out, _ = sshRun(f.Cfg.SSH.Listen, "git-lfs-authenticate admin/assets upload", signer)
	json.Unmarshal([]byte(out), &auth)
	upTok := auth.Header["Authorization"]
	upload("admin/assets", upTok, []byte("uploaded over ssh auth"))
	e.api("PATCH", "/api/v1/repos/admin/other", map[string]any{"lfs": false}, nil)
	if out, err := sshRun(f.Cfg.SSH.Listen, "git-lfs-authenticate admin/other upload", signer); err == nil || !strings.Contains(out, "not enabled") {
		t.Errorf("upload auth with LFS off: %v %q", err, out)
	}

	// git history with a pointer, then a fork and a pull request from it
	work := t.TempDir()
	write := func(name, body string) { os.WriteFile(filepath.Join(work, name), []byte(body), 0o644) }
	git(t, work, "init", "-q", "-b", "main")
	write(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	write("big.bin", pointer(big))
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "add big file")
	e.pushAs(t, work, "admin", e.token, "admin/assets", "main")

	base, _ := f.Store.RepoByName(ctx, "admin", "assets")
	fork, err := f.Fork(ctx, bob, base, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if !fork.LFS {
		t.Error("fork should inherit the LFS setting")
	}
	if code, b := download("bob/assets", "Bearer "+bobTok, big); code != 200 || !bytes.Equal(b, big) {
		t.Errorf("fork serves the parent's objects: %d", code)
	}
	more := []byte("added in the fork")
	upload("bob/assets", "Bearer "+bobTok, more)
	git(t, work, "checkout", "-q", "-b", "feature")
	write("more.bin", pointer(more))
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "more")
	e.pushAs(t, work, "bob", bobTok, "bob/assets", "feature")
	if code, _ := download("admin/assets", admin, more); code != 404 {
		t.Errorf("fork's object visible in the parent before merging: %d", code)
	}
	pr, err := f.OpenPR(ctx, bob, base, "main", fork, "feature", "more", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.MergePR(ctx, e.admin, base, pr, "merge"); err != nil {
		t.Fatal(err)
	}
	if code, b := download("admin/assets", admin, more); code != 200 || !bytes.Equal(b, more) {
		t.Errorf("merged pull request's LFS object: %d", code)
	}

	// deleting repositories removes objects nobody references any more
	path := func(c []byte) string {
		o := oidOf(c)
		return filepath.Join(f.Cfg.DataDir, "lfs", "objects", o[:2], o[2:4], o)
	}
	if _, err := os.Stat(path(big)); err != nil {
		t.Fatalf("object file: %v", err)
	}
	for _, name := range []string{"admin/assets", "admin/secret"} {
		if e.api("DELETE", "/api/v1/repos/"+name, nil, nil) != 204 {
			t.Fatalf("delete %s", name)
		}
	}
	if _, err := os.Stat(path(big)); err != nil {
		t.Error("object still used by the fork was deleted")
	}
	if err := f.DeleteRepo(ctx, e.admin, fork); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path(big)); !os.IsNotExist(err) {
		t.Errorf("unreferenced object kept: %v", err)
	}
	if _, err := os.Stat(path(more)); !os.IsNotExist(err) {
		t.Errorf("unreferenced object kept: %v", err)
	}
}

// TestLFSLocks verifies Git LFS file locking across the standard Git LFS HTTP
// Locking API, SSH git-lfs-authenticate tokens, REST API, SSH CLI and Web UI.
func TestLFSLocks(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	f.Cfg.Web.Enabled = true
	// Rebuild web handler with Web UI enabled so we can test settings rendering too.
	e.srv.Config.Handler = newWebHandler(t, f)

	req := func(method, url, auth string, body []byte) (int, string, []byte) {
		t.Helper()
		r, _ := http.NewRequest(method, url, bytes.NewReader(body))
		r.Header.Set("Accept", "application/vnd.git-lfs+json")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), b
	}

	if e.api("POST", "/api/v1/repos", map[string]any{"name": "locked"}, nil) != 201 {
		t.Fatal("create repo")
	}
	adminAuth := "Bearer " + e.token
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "bob")
	bobAuth := "Bearer " + bobTok
	carol, _ := f.Store.CreateUser(ctx, "carol", false, false)
	carolTok, _ := f.Store.CreateAccessToken(ctx, carol.ID, "carol")
	carolAuth := "Bearer " + carolTok

	rp, _ := f.Store.RepoByName(ctx, "admin", "locked")
	if err := f.SetCollaborator(ctx, e.admin, rp, bob.Name, "write"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, e.admin, rp, carol.Name, "read"); err != nil {
		t.Fatal(err)
	}

	base := e.srv.URL + "/admin/locked.git/info/lfs"

	// LFS disabled -> 403
	if code, ct, _ := req("POST", base+"/locks", adminAuth, []byte(`{"path":"textures/sky.png"}`)); code != 403 || !strings.Contains(ct, "application/vnd.git-lfs+json") {
		t.Fatalf("create lock with LFS disabled: code=%d ct=%q", code, ct)
	}

	// Enable LFS
	if e.api("PATCH", "/api/v1/repos/admin/locked", map[string]any{"lfs": true}, nil) != 200 {
		t.Fatal("enable lfs")
	}

	// Anonymous and reader cannot lock
	if code, _, _ := req("POST", base+"/locks", "", []byte(`{"path":"textures/sky.png"}`)); code != 401 {
		t.Errorf("anonymous lock = %d, want 401", code)
	}
	if code, _, _ := req("POST", base+"/locks", carolAuth, []byte(`{"path":"textures/sky.png"}`)); code != 403 {
		t.Errorf("reader lock = %d, want 403", code)
	}

	// Bob creates lock -> 201
	code, ct, body := req("POST", base+"/locks", bobAuth, []byte(`{"path":"textures/sky.png","ref":{"name":"refs/heads/main"}}`))
	if code != 201 || !strings.Contains(ct, "application/vnd.git-lfs+json") {
		t.Fatalf("create lock: code=%d ct=%q body=%s", code, ct, body)
	}
	var created struct {
		Lock struct {
			ID       string `json:"id"`
			Path     string `json:"path"`
			LockedAt string `json:"locked_at"`
			Owner    struct {
				Name string `json:"name"`
			} `json:"owner"`
		} `json:"lock"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.Lock.ID == "" || created.Lock.Path != "textures/sky.png" || created.Lock.Owner.Name != "bob" {
		t.Fatalf("unexpected lock response: %s", body)
	}

	// Admin tries to lock same path -> 409 Conflict with existing lock
	code, _, body = req("POST", base+"/locks", adminAuth, []byte(`{"path":"textures/sky.png"}`))
	if code != 409 || !strings.Contains(string(body), `"already created lock"`) || !strings.Contains(string(body), created.Lock.ID) {
		t.Fatalf("conflict response: code=%d body=%s", code, body)
	}

	// Admin locks a second path
	code, _, body = req("POST", base+"/locks", adminAuth, []byte(`{"path":"models/ship.glb"}`))
	if code != 201 {
		t.Fatalf("admin create lock: code=%d body=%s", code, body)
	}
	var adminLock struct {
		Lock struct {
			ID string `json:"id"`
		} `json:"lock"`
	}
	json.Unmarshal(body, &adminLock)

	// GET /locks with cursor pagination & path filter (reader allowed)
	code, _, body = req("GET", base+"/locks?limit=1", carolAuth, nil)
	if code != 200 {
		t.Fatalf("list locks page 1: %d %s", code, body)
	}
	var listResp struct {
		Locks      []struct{ ID, Path string } `json:"locks"`
		NextCursor string                      `json:"next_cursor"`
	}
	json.Unmarshal(body, &listResp)
	if len(listResp.Locks) != 1 || listResp.NextCursor == "" {
		t.Fatalf("page 1: %+v", listResp)
	}
	code, _, body = req("GET", base+"/locks?limit=1&cursor="+listResp.NextCursor, carolAuth, nil)
	listResp.Locks, listResp.NextCursor = nil, ""
	json.Unmarshal(body, &listResp)
	if code != 200 || len(listResp.Locks) != 1 || listResp.NextCursor != "" {
		t.Fatalf("page 2: %d %+v", code, listResp)
	}
	code, _, body = req("GET", base+"/locks?path=textures/sky.png", carolAuth, nil)
	if code != 200 || !strings.Contains(string(body), "textures/sky.png") || strings.Contains(string(body), "models/ship.glb") {
		t.Fatalf("path filter: %d %s", code, body)
	}

	// POST /locks/verify partitions ours vs theirs
	code, _, body = req("POST", base+"/locks/verify", bobAuth, []byte(`{}`))
	if code != 200 {
		t.Fatalf("verify: %d %s", code, body)
	}
	var verResp struct {
		Ours   []struct{ ID, Path string } `json:"ours"`
		Theirs []struct{ ID, Path string } `json:"theirs"`
	}
	json.Unmarshal(body, &verResp)
	if len(verResp.Ours) != 1 || verResp.Ours[0].Path != "textures/sky.png" || len(verResp.Theirs) != 1 || verResp.Theirs[0].Path != "models/ship.glb" {
		t.Fatalf("verify response: %+v", verResp)
	}

	// Unlock permissions:
	// - bob cannot unlock admin's lock even with force
	if code, _, _ := req("POST", base+"/locks/"+adminLock.Lock.ID+"/unlock", bobAuth, []byte(`{"force":true}`)); code != 403 {
		t.Errorf("bob force unlock admin's lock = %d, want 403", code)
	}
	// - admin cannot unlock bob's lock without force
	if code, _, _ := req("POST", base+"/locks/"+created.Lock.ID+"/unlock", adminAuth, []byte(`{"force":false}`)); code != 403 {
		t.Errorf("admin non-force unlock bob's lock = %d, want 403", code)
	}
	// - missing lock -> 404
	if code, _, _ := req("POST", base+"/locks/999999/unlock", adminAuth, []byte(`{}`)); code != 404 {
		t.Errorf("unlock missing lock = %d, want 404", code)
	}
	// - admin unlocks bob's lock with force=true -> 200
	if code, _, body := req("POST", base+"/locks/"+created.Lock.ID+"/unlock", adminAuth, []byte(`{"force":true}`)); code != 200 || !strings.Contains(string(body), "textures/sky.png") {
		t.Fatalf("admin force unlock: %d %s", code, body)
	}

	// REST API: list, create, delete
	var restList struct {
		Locks []struct{ ID, Path string } `json:"locks"`
	}
	if code := e.api("GET", "/api/v1/repos/admin/locked/lfs/locks", nil, &restList); code != 200 || len(restList.Locks) != 1 {
		t.Fatalf("REST list locks: code=%d %+v", code, restList)
	}
	var restCreated struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	if code := e.api("POST", "/api/v1/repos/admin/locked/lfs/locks", map[string]any{"path": "rest/file.bin"}, &restCreated); code != 201 || restCreated.Path != "rest/file.bin" {
		t.Fatalf("REST create lock: code=%d %+v", code, restCreated)
	}
	if code := e.api("DELETE", "/api/v1/repos/admin/locked/lfs/locks/"+restCreated.ID, nil, nil); code != 204 {
		t.Fatalf("REST delete lock: code=%d", code)
	}

	// SSH CLI: repo lfs locks / lock / unlock
	var cliOut bytes.Buffer
	cli := &sshd.CLI{F: f, User: e.admin, Out: &cliOut, Err: &cliOut, Ctx: ctx}
	if code := cli.Run([]string{"repo", "lfs", "locks", "admin/locked"}); code != 0 || !strings.Contains(cliOut.String(), "models/ship.glb") {
		t.Fatalf("cli repo lfs locks: code=%d out=%q", code, cliOut.String())
	}
	cliOut.Reset()
	if code := cli.Run([]string{"repo", "lfs", "unlock", "admin/locked", adminLock.Lock.ID}); code != 0 || !strings.Contains(cliOut.String(), "unlocked models/ship.glb") {
		t.Fatalf("cli repo lfs unlock: code=%d out=%q", code, cliOut.String())
	}
	cliOut.Reset()
	if code := cli.Run([]string{"repo", "lfs", "lock", "admin/locked", "ui/banner.psd"}); code != 0 || !strings.Contains(cliOut.String(), "locked ui/banner.psd") {
		t.Fatalf("cli repo lfs lock: code=%d out=%q", code, cliOut.String())
	}

	// Web UI repo settings shows active LFS locks
	signer, _ := newKey(t, t.TempDir(), "web")
	if err := f.AddKey(ctx, e.admin, string(gossh.MarshalAuthorizedKey(signer.PublicKey()))); err != nil {
		t.Fatal(err)
	}
	keys, _ := f.Store.SSHKeys(ctx, e.admin.ID)
	sessTok, err := f.Store.OpenWebSession(ctx, storeWebSignIn(e.admin.ID, keys[0].ID))
	if err != nil {
		t.Fatal(err)
	}
	wreq, _ := http.NewRequest("GET", e.srv.URL+"/admin/locked/settings", nil)
	wreq.AddCookie(&http.Cookie{Name: "frg_session", Value: sessTok})
	wresp, err := http.DefaultClient.Do(wreq)
	if err != nil {
		t.Fatal(err)
	}
	wb, _ := io.ReadAll(wresp.Body)
	wresp.Body.Close()
	if wresp.StatusCode != 200 || !strings.Contains(string(wb), "ui/banner.psd") {
		t.Errorf("web settings missing LFS lock: status=%d", wresp.StatusCode)
	}
}
