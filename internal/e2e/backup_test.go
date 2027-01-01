package e2e

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
)

// backupEnv is a server with some of everything that a backup contains.
type backupEnv struct {
	*env
	app, wikiless *store.Repo
	refs          map[string]string // of app
	oid           string            // an LFS object
	job           *store.Job
	artifact      int64
	attachment    string
}

func newBackupEnv(t *testing.T) *backupEnv {
	t.Helper()
	e := &backupEnv{env: setup(t)}
	ctx := t.Context()
	f := e.f
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var err error
	e.app, err = f.CreateRepo(ctx, e.admin, "admin", "app", "", true)
	must(err)
	e.app.LFS = true
	must(f.UpdateRepo(ctx, e.admin, e.app))
	e.wikiless, err = f.CreateRepo(ctx, e.admin, "admin", "empty", "", false)
	must(err)
	g, sig := f.Git(e.app), gitx.Signature{Name: "a", Email: "a@x"}
	old := ""
	for i := range 20 {
		old, err = g.WriteFiles(ctx, "main", map[string][]byte{fmt.Sprintf("f%d.txt", i): fmt.Appendf(nil, "content %d\n", i)}, "c", sig, old)
		must(err)
	}
	must(g.UpdateRef(ctx, "refs/heads/feature/x", old, gitx.ZeroSHA))
	must(g.CreateTag(ctx, "v1", "main", "one", "a <a@x>"))
	must(g.UpdateRef(ctx, "refs/pull/7/head", old, gitx.ZeroSHA))
	git(t, g.Path, "pack-refs", "--all") // some refs in a file, some not
	must(g.UpdateRef(ctx, "refs/heads/loose", old, gitx.ZeroSHA))
	e.refs, err = g.RefMap(ctx)
	must(err)
	_, err = f.SaveWikiPage(ctx, e.admin, e.app, forge.WikiEdit{Name: "Home", Content: "the wiki"})
	must(err)

	if code := e.put("/api/packages/admin/generic/tool/1.0/tool.bin", "the package"); code != 201 {
		t.Fatalf("package: %d", code)
	}
	e.oid = e.putLFS("a large file")
	must(f.SetRepoSecret(ctx, e.admin, e.app, "TOKEN", "hunter2", nil))
	_, _, err = f.EnsureSigningKey(ctx, e.admin, "pgp")
	must(err)

	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: e.app.ID, Pipeline: "ci", Trigger: "push"}, 0, []store.NewJob{{Key: "b", Name: "b", Spec: "{}"}})
	must(err)
	_, err = f.Store.CreateRunner(ctx, "box", nil)
	must(err)
	rn, err := f.Store.RunnerByName(ctx, "box")
	must(err)
	jobs, _ := f.Store.Jobs(ctx, run.ID)
	e.job, err = f.CI.Assign(ctx, rn.ID, jobs[0].ID)
	must(err)
	must(f.Logs.Append(e.job.ID, []byte("the log\n")))
	_, err = f.SaveArtifact(ctx, e.job, "out.txt", false, strings.NewReader("the artifact"), 12)
	must(err)
	as, err := f.Store.RunArtifacts(ctx, run.ID)
	must(err)
	e.artifact = as[0].ID
	at, err := f.AddAttachment(ctx, e.admin, e.app, "shot.txt", strings.NewReader("the attachment"))
	must(err)
	e.attachment = at.UID
	_, err = f.CreateIssue(ctx, e.admin, e.app, "x", forge.AttachmentMarkdown(at))
	must(err)
	return e
}

func (e *backupEnv) put(path, body string) int {
	code, _ := (&httpClient{e.srv, e.token}).do("PUT", path, []byte(body))
	return code
}

func (e *backupEnv) putLFS(content string) string {
	sum := sha256.Sum256([]byte(content))
	oid := hex.EncodeToString(sum[:])
	if err := e.f.PutLFSObject(context.Background(), e.app, oid, int64(len(content)), strings.NewReader(content)); err != nil {
		e.t.Error(err)
	}
	return oid
}

func (e *backupEnv) backup(opt forge.BackupOptions) ([]byte, *forge.BackupResult) {
	e.t.Helper()
	var b bytes.Buffer
	res, err := forge.Backup(e.t.Context(), e.f.Cfg, zerolog.Nop(), &b, opt)
	if err != nil {
		e.t.Fatal(err)
	}
	return b.Bytes(), res
}

func elsewhere(t *testing.T) *config.Config {
	cfg := config.Default()
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	return cfg
}

func restore(t *testing.T, cfg *config.Config, b []byte, opt forge.RestoreOptions) *forge.BackupResult {
	t.Helper()
	res, err := forge.Restore(t.Context(), cfg, zerolog.Nop(), bytes.NewReader(b), opt)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// check starts a server on restored data and looks at everything that
// newBackupEnv made.
func (e *backupEnv) check(cfg *config.Config) {
	t := e.t
	t.Helper()
	ctx := t.Context()
	res, err := forge.VerifyData(ctx, cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Problems) > 0 || res.Secrets != 2 {
		t.Errorf("verify: %+v", res)
	}
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	srv := httptest.NewServer(web.New(f).Handler())
	defer srv.Close()
	r, err := f.Store.RepoByName(ctx, "admin", "app")
	if err != nil {
		t.Fatal(err)
	}
	refs, err := f.Git(r).RefMap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, sha := range e.refs {
		if refs[name] != sha {
			t.Errorf("%s: %q, want %s", name, refs[name], sha)
		}
	}
	if sha, _ := f.Git(r).ResolveRef(ctx, "refs/pull/7/head"); sha != e.refs["refs/heads/main"] {
		t.Errorf("pull request ref: %q", sha)
	}
	// clone, change and push
	dir := t.TempDir()
	url := strings.Replace(srv.URL, "http://", "http://admin:"+e.token+"@", 1) + "/admin/app.git"
	git(t, dir, "clone", "-q", url, "c")
	c := filepath.Join(dir, "c")
	if b, _ := os.ReadFile(filepath.Join(c, "f19.txt")); string(b) != "content 19\n" {
		t.Errorf("cloned file: %q", b)
	}
	git(t, c, "commit", "-q", "--allow-empty", "-m", "after")
	git(t, c, "push", "-q", "origin", "HEAD:after")
	if _, content, err := f.WikiPageContent(ctx, e.admin, r, "Home", ""); err != nil || strings.TrimSpace(content) != "the wiki" {
		t.Errorf("wiki: %q, %v", content, err)
	}
	h := &httpClient{srv, e.token}
	for path, want := range map[string]string{
		"/api/packages/admin/generic/tool/1.0/tool.bin":                 "the package",
		fmt.Sprintf("/api/v1/repos/admin/app/jobs/%d/log", e.job.ID):    "the log\n",
		fmt.Sprintf("/api/v1/repos/admin/app/artifacts/%d", e.artifact): "the artifact",
		"/api/v1/repos/admin/app/attachments/" + e.attachment:           "the attachment",
	} {
		if code, b := h.do("GET", path, nil); code != 200 || string(b) != want {
			t.Errorf("%s: %d %q", path, code, b)
		}
	}
	if b, _, err := f.ReadLFSObject(ctx, r, e.oid, 100); string(b) != "a large file" {
		t.Errorf("LFS object: %q, %v", b, err)
	}
	job, err := f.Store.JobByID(ctx, e.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Store.RunByID(ctx, job.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := f.JobSecrets(ctx, r, run, []string{"TOKEN"}); err != nil || got.Values["TOKEN"] != "hunter2" {
		t.Errorf("secret: %+v, %v", got, err)
	}
}

type httpClient struct {
	srv   *httptest.Server
	token string
}

func (h *httpClient) do(method, path string, body []byte) (int, []byte) {
	req, _ := http.NewRequest(method, h.srv.URL+path, bytes.NewReader(body))
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// TestBackupUnderLoad: a backup of a server that people work with has all that
// was there when it started, and is consistent.
func TestBackupUnderLoad(t *testing.T) {
	t.Parallel()

	e := newBackupEnv(t)
	f := e.f
	ctx := context.Background()
	var stop atomic.Bool
	var wg sync.WaitGroup
	counts := make([]atomic.Int64, 6)
	load := func(i int, fn func(n int) error) {
		wg.Go(func() {
			for n := 0; !stop.Load(); n++ {
				if err := fn(n); err != nil {
					t.Errorf("load %d: %v", i, err)
					return
				}
				counts[i].Add(1)
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
	// pushes
	work := t.TempDir()
	url := strings.Replace(e.srv.URL, "http://", "http://admin:"+e.token+"@", 1) + "/admin/app.git"
	git(t, work, "clone", "-q", url, "w")
	run := func(dir string, args ...string) error {
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@x")
		if out, err := c.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %w: %s", args, err, out)
		}
		return nil
	}
	load(0, func(n int) error {
		w := filepath.Join(work, "w")
		if err := os.WriteFile(filepath.Join(w, "new.txt"), fmt.Appendf(nil, "%d", n), 0o644); err != nil {
			return err
		}
		err := errors.Join(run(w, "add", "."), run(w, "commit", "-q", "-m", "new"), run(w, "push", "-q", "origin", fmt.Sprintf("HEAD:refs/heads/load-%d", n%5), "-f"))
		if err != nil && strings.Contains(err.Error(), "unable to migrate objects") {
			return nil // git's own: repack removed the directory that a push was about to use
		}
		return err
	})
	// git replaces its files, as its gc does now and then, and like it keeps
	// what no ref needs any more: a push may be about to use it
	load(1, func(n int) error {
		time.Sleep(50 * time.Millisecond)
		return run(f.RepoPath(e.app), "repack", "-q", "-A", "-d")
	})
	// packages and LFS objects come and go
	load(2, func(n int) error {
		p := fmt.Sprintf("/api/packages/admin/generic/load/%d/x", n)
		if code := e.put(p, fmt.Sprint("package ", n)); code != 201 {
			return fmt.Errorf("package: %d", code)
		}
		if n >= 5 {
			if code, _ := (&httpClient{e.srv, e.token}).do("DELETE", fmt.Sprintf("/api/packages/admin/generic/load/%d", n-5), nil); code != 204 {
				return fmt.Errorf("deleting a package: %d", code)
			}
		}
		if n >= 5 { // as GCPackages does a day later
			sum := sha256.Sum256(fmt.Append(nil, "package ", n-5))
			digest := "sha256:" + hex.EncodeToString(sum[:])
			return errors.Join(os.Remove(f.BlobPath(digest)), f.Store.DeleteBlobRow(ctx, digest))
		}
		return nil
	})
	load(3, func(n int) error { e.putLFS(fmt.Sprint("object ", n)); return nil })
	// repositories are created, renamed and deleted
	load(4, func(n int) error {
		r, err := f.CreateRepo(ctx, e.admin, "admin", fmt.Sprint("r", n), "", false)
		if err != nil {
			return err
		}
		if _, err := f.Git(r).WriteFiles(ctx, "main", map[string][]byte{"a": []byte("a")}, "a", gitx.Signature{Name: "a", Email: "a@x"}, ""); err != nil {
			return err
		}
		if err := f.RenameRepo(ctx, e.admin, r, fmt.Sprint("renamed", n)); err != nil {
			return err
		}
		if n%2 == 0 {
			return f.DeleteRepo(ctx, e.admin, r)
		}
		return nil
	})
	load(5, func(n int) error {
		return f.Logs.Append(e.job.ID, []byte("more\n"))
	})
	time.Sleep(300 * time.Millisecond)

	during := make([]int64, len(counts))
	for range 3 {
		before := make([]int64, len(counts))
		for i := range counts {
			before[i] = counts[i].Load()
		}
		b, res := e.backup(forge.BackupOptions{Keys: true, RateLimit: 2 << 20})
		for i := range counts {
			during[i] += counts[i].Load() - before[i]
		}
		if len(res.Problems) > 0 {
			t.Errorf("problems: %q", res.Problems)
		}
		got := restore(t, elsewhere(t), b, forge.RestoreOptions{})
		// what was deleted meanwhile is missing, and nothing else
		for _, p := range got.Problems {
			what, _, _ := strings.Cut(p, ": ")
			if !strings.Contains(strings.Join(res.Deleted, "\n")+"\n", what) {
				t.Errorf("after the restore: %s (deleted: %q)", p, res.Deleted)
			}
		}
		t.Logf("%d repositories, %d files, deleted meanwhile: %d", res.Repos, res.Files, len(res.Deleted))
	}
	if res, err := forge.VerifyData(ctx, f.Cfg, zerolog.Nop()); err != nil || len(res.Problems) > 0 {
		t.Errorf("verifying the running server: %+v, %v", res, err)
	}
	stop.Store(true)
	wg.Wait()
	for i, n := range during {
		if n == 0 {
			t.Errorf("load %d didn't go on during the backups", i)
		}
	}
	t.Logf("done during the backups: %d", during)
}

// TestBackupRestore: everything works on another machine, with and without the
// keys in the backup.
func TestBackupRestore(t *testing.T) {
	t.Parallel()

	e := newBackupEnv(t)
	key, err := os.ReadFile(e.f.Cfg.Path("secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.f.Cfg.Path("ssh_host_ed25519"), []byte("host key"), 0o600); err != nil {
		t.Fatal(err)
	}
	with, res := e.backup(forge.BackupOptions{Keys: true})
	if len(res.Problems)+len(res.Deleted) > 0 || res.Repos != 3 {
		t.Errorf("%+v", res)
	}
	without, _ := e.backup(forge.BackupOptions{})
	if bytes.Contains(without, key) || bytes.Contains(without, []byte("host key")) {
		t.Error("a key is in the backup")
	}
	if got, err := forge.CheckBackup(t.Context(), bytes.NewReader(with)); err != nil || got.Repos != 3 || got.Files != res.Files {
		t.Errorf("check: %+v, %v", got, err)
	}
	if es, _ := os.ReadDir(e.f.Cfg.Path(".backup")); len(es) > 0 {
		t.Errorf("left over: %v", es)
	}

	cfg := elsewhere(t)
	if res := restore(t, cfg, with, forge.RestoreOptions{}); len(res.Problems) > 0 {
		t.Errorf("restore: %q", res.Problems)
	}
	if b, _ := os.ReadFile(cfg.Path("ssh_host_ed25519")); string(b) != "host key" {
		t.Errorf("host key: %q", b)
	}
	e.check(cfg)

	cfg = elsewhere(t)
	try := func(opt forge.RestoreOptions) error {
		_, err := forge.Restore(t.Context(), cfg, zerolog.Nop(), bytes.NewReader(without), opt)
		return err
	}
	if err := try(forge.RestoreOptions{}); !errors.Is(err, forge.ErrKeyMissing) {
		t.Errorf("without a key: %v", err)
	}
	if err := try(forge.RestoreOptions{Key: bytes.Repeat([]byte("x"), 32)}); err == nil || !strings.Contains(err.Error(), "encrypted with key") {
		t.Errorf("with a wrong key: %v", err)
	}
	if es, _ := os.ReadDir(cfg.DataDir); len(es) > 0 {
		t.Errorf("written before the key was checked: %v", es)
	}
	if res := restore(t, cfg, without, forge.RestoreOptions{Key: key}); len(res.Problems) > 0 {
		t.Errorf("restore with a key: %q", res.Problems)
	}
	if err := try(forge.RestoreOptions{Key: key}); err == nil || !strings.Contains(err.Error(), "isn't empty") {
		t.Errorf("restore over something: %v", err)
	}
	e.check(cfg)
	if res := restore(t, elsewhere(t), without, forge.RestoreOptions{WithoutKey: true}); len(res.Problems) > 0 {
		t.Errorf("restore without the key: %q", res.Problems)
	}

	// a key outside of the data directory
	cfg = elsewhere(t)
	cfg.SecretKey = string(key)
	if res := restore(t, cfg, without, forge.RestoreOptions{}); len(res.Problems) > 0 {
		t.Errorf("restore with an external key: %q", res.Problems)
	}
	e.check(cfg)
}

// TestBackupDamaged: damage is found, and a restore that didn't finish isn't
// used by accident.
func TestBackupDamaged(t *testing.T) {
	t.Parallel()

	e := newBackupEnv(t)
	b, _ := e.backup(forge.BackupOptions{Keys: true})
	bad := bytes.Clone(b)
	bad[bytes.Index(bad, []byte("the package"))] = 'T'
	for name, b := range map[string][]byte{"changed": bad, "cut off": b[:len(b)*2/3], "at a file's end": b[:bytes.LastIndex(b, []byte("frg-backup.sha256"))]} {
		if _, err := forge.CheckBackup(t.Context(), bytes.NewReader(b)); !errors.Is(err, forge.ErrBackupDamaged) {
			t.Errorf("%s: %v", name, err)
		}
		cfg := elsewhere(t)
		if _, err := forge.Restore(t.Context(), cfg, zerolog.Nop(), bytes.NewReader(b), forge.RestoreOptions{}); !errors.Is(err, forge.ErrBackupDamaged) {
			t.Errorf("restore, %s: %v", name, err)
		}
		if _, err := forge.New(cfg, zerolog.Nop()); err == nil || !strings.Contains(err.Error(), "didn't finish") {
			t.Errorf("starting after that, %s: %v", name, err)
		}
	}
	if _, err := forge.CheckBackup(t.Context(), strings.NewReader("something else")); err == nil {
		t.Error("not a backup")
	}
	// names that lead out of the data directory
	var evil bytes.Buffer
	tw := tar.NewWriter(&evil)
	for _, h := range []struct{ name, body string }{{"frg-backup.json", `{"format":1}`}, {"../evil", "x"}} {
		tw.WriteHeader(&tar.Header{Name: h.name, Size: int64(len(h.body)), Mode: 0o600})
		io.WriteString(tw, h.body)
	}
	tw.Close()
	cfg := elsewhere(t)
	if _, err := forge.Restore(t.Context(), cfg, zerolog.Nop(), &evil, forge.RestoreOptions{}); err == nil {
		t.Error("a name with .. was accepted")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg.DataDir), "evil")); err == nil {
		t.Error("written outside of the data directory")
	}
}

// TestVerifyData finds what is missing or damaged.
func TestVerifyData(t *testing.T) {
	t.Parallel()

	e := newBackupEnv(t)
	f := e.f
	verify := func() string {
		t.Helper()
		res, err := forge.VerifyData(t.Context(), f.Cfg, zerolog.Nop())
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(res.Problems, "\n")
	}
	if p := verify(); p != "" {
		t.Fatalf("a healthy server: %s", p)
	}
	change := func(path string, b []byte) {
		t.Helper()
		os.Chmod(path, 0o600)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256([]byte("the package"))
	change(f.BlobPath("sha256:"+hex.EncodeToString(sum[:])), []byte("The package"))
	os.Remove(f.Cfg.Path("lfs", "objects", e.oid[:2], e.oid[2:4], e.oid))
	change(f.Cfg.Path("artifacts", fmt.Sprint(e.job.ID), "out.txt"), []byte("short"))
	os.RemoveAll(f.RepoPath(e.wikiless))
	blob, other := git(t, f.RepoPath(e.app), "rev-parse", "main:f3.txt"), git(t, f.RepoPath(e.app), "rev-parse", "main:f4.txt")
	object := func(sha string) string { return filepath.Join(f.RepoPath(e.app), "objects", sha[:2], sha[2:]) }
	b, err := os.ReadFile(object(other))
	if err != nil {
		t.Fatal(err)
	}
	change(object(blob), b)
	change(f.Cfg.Path("secret.key"), bytes.Repeat([]byte("x"), 32))
	want := []string{"package data sha256:" + hex.EncodeToString(sum[:]) + ": the content is damaged", "LFS object " + e.oid + ": the file is missing",
		"artifact out.txt of job 1: the file has 5 bytes instead of 12", "repository admin/empty: it isn't there", "repository admin/app: error: hash mismatch",
		"CI secret TOKEN: ", "signing key of owner"}
	got := verify()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("no %q in\n%s", w, got)
		}
	}
	if n := strings.Count(got, "\n") + 1; n != len(want) {
		t.Errorf("%d problems:\n%s", n, got)
	}
	// a backup says so, and has the rest
	bk, res := e.backup(forge.BackupOptions{Keys: true})
	if p := strings.Join(res.Problems, "\n"); len(res.Problems) != 2 || !strings.Contains(p, "admin/empty") || !strings.Contains(p, e.oid) {
		t.Errorf("backup: %s", p)
	}
	restore(t, elsewhere(t), bk, forge.RestoreOptions{})
}

// TestReady: /readyz notices when the server can't work.
func TestReady(t *testing.T) {
	t.Parallel()

	e := setup(t)
	h := &httpClient{e.srv, ""}
	if code, b := h.do("GET", "/readyz", nil); code != 200 {
		t.Fatalf("%d %s", code, b)
	}
	e.f.Store.Close()
	if code, _ := h.do("GET", "/readyz", nil); code != 200 {
		t.Error("asked again within 5 seconds")
	}
	e = setup(t)
	h = &httpClient{e.srv, ""}
	e.f.Store.Close()
	if code, b := h.do("GET", "/readyz", nil); code != 503 || !strings.Contains(string(b), "database") {
		t.Errorf("without a database: %d %s", code, b)
	}
	e = setup(t)
	h = &httpClient{e.srv, ""}
	if err := os.Chmod(e.f.Cfg.DataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(e.f.Cfg.DataDir, 0o700)
	if code, b := h.do("GET", "/readyz", nil); os.Getuid() != 0 && (code != 503 || strings.Contains(string(b), e.f.Cfg.DataDir)) {
		t.Errorf("read-only: %d %s", code, b)
	}
}
