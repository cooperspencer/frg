package e2e

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
	gossh "golang.org/x/crypto/ssh"
)

const pushPipeline = "on: {push: {tags: ['*'], branches: ['**']}}\njobs: {t: {image: a, steps: ['true']}}\n"

// pushRepo creates admin/app with one commit on main, pushed over HTTP.
func pushRepo(t *testing.T, e *env) (r *store.Repo, work, url string) {
	t.Helper()
	r, err := e.f.CreateRepo(context.Background(), e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	work = t.TempDir()
	url = strings.Replace(e.srv.URL, "http://", "http://admin:"+e.token+"@", 1) + "/admin/app.git"
	git(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(pushPipeline), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "one")
	git(t, work, "push", "-q", url, "main")
	return r, work, url
}

// runsPerRef counts pipeline runs by ref, with the actor of each.
func runsPerRef(t *testing.T, f *forge.Forge, r *store.Repo) (n map[string]int, actor map[string]string) {
	t.Helper()
	runs, err := f.Store.Runs(context.Background(), r.ID, 1000)
	if err != nil {
		t.Fatal(err)
	}
	n, actor = map[string]int{}, map[string]string{}
	for _, x := range runs {
		n[x.Ref]++
		actor[x.Ref] = x.Actor
	}
	return n, actor
}

// TestConcurrentPushes: a push only handles its own refs, not what other
// pushes changed while it ran, and is attributed to its own user.
func TestConcurrentPushes(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	r, work, adminURL := pushRepo(t, e)
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	bobTok, _ := e.f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err := e.f.Store.SetCollaborator(ctx, r.ID, bob.ID, "write"); err != nil {
		t.Fatal(err)
	}
	urls := map[string]string{"admin": adminURL, "bob": strings.Replace(adminURL, "admin:"+e.token, "bob:"+bobTok, 1)}

	const n = 8
	var wg sync.WaitGroup
	errs := make(chan string, n+1)
	start := make(chan struct{}) // closed when all clones are ready
	who := func(i int) string { return []string{"admin", "bob"}[i%2] }
	for i := range n {
		dir := filepath.Join(t.TempDir(), "c")
		git(t, work, "clone", "-q", work, dir)
		os.WriteFile(filepath.Join(dir, "f.txt"), []byte(fmt.Sprint(i)), 0o644)
		git(t, dir, "add", ".")
		git(t, dir, "commit", "-q", "-m", "change")
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c := exec.Command("git", "push", "-q", urls[who(i)], fmt.Sprintf("HEAD:b%d", i))
			c.Dir = dir
			if out, err := c.CombinedOutput(); err != nil {
				errs <- fmt.Sprintf("push %d: %v\n%s", i, err, out)
			}
		}()
	}
	// refs changed by the server itself at the same time
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := e.f.CreateBranch(ctx, e.admin, r, "server-side", "main"); err != nil {
			errs <- err.Error()
		}
	}()
	close(start)
	wg.Wait()
	close(errs)
	for m := range errs {
		t.Error(m)
	}
	runs, actors := runsPerRef(t, e.f, r)
	for i := range n {
		ref := fmt.Sprintf("refs/heads/b%d", i)
		if runs[ref] != 1 || actors[ref] != who(i) {
			t.Errorf("%s: %d runs by %q, want 1 by %q", ref, runs[ref], actors[ref], who(i))
		}
	}
	if runs["refs/heads/server-side"] != 1 {
		t.Errorf("server-side branch: %d runs, want 1", runs["refs/heads/server-side"])
	}
}

// TestPushUpdates: what a push reports for several refs, tags, deletions,
// no-ops and rejected pushes; a hook of the repository's own still runs.
func TestPushUpdates(t *testing.T) {
	t.Parallel()

	e := setup(t)
	r, work, url := pushRepo(t, e)
	ctx := context.Background()

	marker := filepath.Join(t.TempDir(), "marker")
	hook := filepath.Join(e.f.RepoPath(r), "hooks", "post-receive")
	os.MkdirAll(filepath.Dir(hook), 0o755)
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ncat >> '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	git(t, work, "tag", "light")
	git(t, work, "tag", "-a", "annotated", "-m", "x")
	git(t, work, "push", "-q", url, "main:one", "main:two", "light", "annotated", "main:refs/notes/x")
	git(t, work, "push", "-q", url, "main:one") // nothing to do
	git(t, work, "push", "-q", url, ":two")
	c := exec.Command("git", "push", "-q", strings.Replace(url, e.token, "wrong", 1), "main:three")
	c.Dir = work
	if out, err := c.CombinedOutput(); err == nil {
		t.Errorf("push with a bad token succeeded: %s", out)
	}
	if err := e.f.CreateTag(ctx, e.admin, r, "server-tag", "main", "msg"); err != nil {
		t.Fatal(err)
	}

	runs, _ := runsPerRef(t, e.f, r)
	want := map[string]int{"refs/heads/main": 1, "refs/heads/one": 1, "refs/heads/two": 1,
		"refs/tags/light": 1, "refs/tags/annotated": 1, "refs/tags/server-tag": 1}
	if fmt.Sprint(runs) != fmt.Sprint(want) {
		t.Errorf("runs per ref:\n got %v\nwant %v", runs, want)
	}
	evs, _ := e.f.Feed(ctx, e.admin, 50)
	deleted := 0
	for _, ev := range evs {
		if strings.Contains(fmt.Sprintf("%+v", ev), "deleted two") {
			deleted++
		}
	}
	if deleted != 1 {
		t.Errorf("deletion recorded %d times, want 1", deleted)
	}
	b, _ := os.ReadFile(marker)
	if got := strings.Count(string(b), "\n"); got != 6 { // five created refs, one deletion
		t.Errorf("the repository's own hook saw %d updates, want 6:\n%s", got, b)
	}
}

// TestPushHangup: a client that disconnects as soon as it has the result,
// before the post-receive hook has run, still starts its pipelines.
func TestPushHangup(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.SSH.Listen = freePort(t)
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	srv, err := sshd.New(f)
	if err != nil {
		t.Fatal(err)
	}
	go srv.ListenAndServe()
	defer srv.Shutdown(context.Background())
	ctx := context.Background()
	signer, _ := newKey(t, t.TempDir(), "id")
	alice, _ := f.Store.CreateUser(ctx, "alice", true, false)
	f.AddKey(ctx, alice, string(gossh.MarshalAuthorizedKey(signer.PublicKey())))
	r, err := f.CreateRepo(ctx, alice, "alice", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	// a slow hook of the repository's own keeps git busy after the result
	hook := filepath.Join(f.RepoPath(r), "hooks", "post-receive")
	os.MkdirAll(filepath.Dir(hook), 0o755)
	os.WriteFile(hook, []byte("#!/bin/sh\nsleep 1\n"), 0o755)

	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(pushPipeline), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "one")
	sha := git(t, work, "rev-parse", "HEAD")
	pack := exec.Command("git", "pack-objects", "--stdout", "--revs", "-q")
	pack.Dir, pack.Stdin = work, strings.NewReader(sha+"\n")
	data, err := pack.Output()
	if err != nil {
		t.Fatal(err)
	}

	var conn *gossh.Client
	for range 100 {
		if c, err := net.Dial("tcp", cfg.SSH.Listen); err == nil {
			c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	conn, err = gossh.Dial("tcp", cfg.SSH.Listen, &gossh.ClientConfig{User: "git", Auth: []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := conn.NewSession()
	in, _ := s.StdinPipe()
	out, _ := s.StdoutPipe()
	if err := s.Start("git-receive-pack 'alice/app.git'"); err != nil {
		t.Fatal(err)
	}
	// the protocol by hand, with report-status but no side band
	line := strings.Repeat("0", 40) + " " + sha + " refs/heads/main\x00report-status"
	fmt.Fprintf(in, "%04x%s0000", len(line)+4, line)
	in.Write(data)
	var got strings.Builder
	buf := make([]byte, 4096)
	for !strings.Contains(got.String(), "ok refs/heads/main") {
		n, err := out.Read(buf)
		got.Write(buf[:n])
		if err != nil {
			t.Fatalf("no result: %v\n%q", err, got.String())
		}
	}
	conn.Close()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if runs, _ := runsPerRef(t, f, r); runs["refs/heads/main"] == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("the push started no pipeline after the client hung up")
}
