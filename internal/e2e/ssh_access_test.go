package e2e

import (
	"bytes"
	"context"
	"fmt"
	"github.com/rs/zerolog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

func startSSH(t *testing.T, mutate func(*config.Config)) (*forge.Forge, string) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.SSH.Listen = freePort(t)
	mutate(cfg)
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := sshd.New(f)
	if err != nil {
		t.Fatal(err)
	}
	go srv.ListenAndServe()
	t.Cleanup(func() { srv.Shutdown(context.Background()); f.Close() })
	for i := 0; i < 50; i++ {
		if c, err := net.Dial("tcp", cfg.SSH.Listen); err == nil {
			c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return f, cfg.SSH.Listen
}

// sshRun connects offering the given keys in order and runs cmd.
func sshRun(addr, cmd string, keys ...gossh.Signer) (string, error) {
	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User: "git", Auth: []gossh.AuthMethod{gossh.PublicKeys(keys...)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
	})
	if err != nil {
		return "", err
	}
	defer c.Close()
	s, err := c.NewSession()
	if err != nil {
		return "", err
	}
	out, err := s.CombinedOutput(cmd)
	return string(out), err
}

func TestSSHUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	known, _ := newKey(t, dir, "known")
	unknown, _ := newKey(t, dir, "unknown")
	addUser := func(f *forge.Forge) {
		u, _ := f.Store.CreateUser(context.Background(), "alice", true, false)
		f.AddKey(context.Background(), u, string(gossh.MarshalAuthorizedKey(known.PublicKey())))
	}

	t.Run("closed instance rejects unknown keys at login", func(t *testing.T) {
		f, addr := startSSH(t, func(c *config.Config) { c.AnonymousRead, c.AllowRegistration = false, false })
		addUser(f)
		if _, err := sshRun(addr, "whoami", unknown); err == nil || !strings.Contains(err.Error(), "unable to authenticate") {
			t.Fatalf("unknown key: %v", err)
		}
		out, err := sshRun(addr, "whoami", known)
		if err != nil || !strings.Contains(out, "alice") {
			t.Fatalf("known key: %q %v", out, err)
		}
		// an agent offering an unregistered key first still logs in with the next one
		out, err = sshRun(addr, "whoami", unknown, known)
		if err != nil || !strings.Contains(out, "alice") {
			t.Fatalf("unknown then known key: %q %v", out, err)
		}
	})

	t.Run("fresh install accepts the first key so an admin can register", func(t *testing.T) {
		_, addr := startSSH(t, func(c *config.Config) { c.AnonymousRead, c.AllowRegistration = false, false })
		if _, err := sshRun(addr, "version", unknown); err != nil {
			t.Fatalf("fresh install rejected the first key: %v", err)
		}
	})

	t.Run("open registration accepts unknown keys", func(t *testing.T) {
		f, addr := startSSH(t, func(c *config.Config) { c.AnonymousRead, c.AllowRegistration = false, true })
		addUser(f)
		alice := mustUser(t, f, "alice")
		if _, err := sshRun(addr, "version", unknown); err != nil {
			t.Fatalf("unknown key with registration open: %v", err)
		}
		// but it can't read anything
		r, err := f.CreateRepo(context.Background(), alice, "alice", "pub", "public repo", false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.CreateIssue(context.Background(), alice, r, "hello", "world"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.CreateOrg(context.Background(), alice, "acme"); err != nil {
			t.Fatal(err)
		}
		if out, _ := sshRun(addr, "repo info alice/pub", unknown); !strings.Contains(out, "not found") {
			t.Errorf("unknown key read a repo with anonymous_read off: %q", out)
		}
		for _, tc := range []struct {
			cmd    string
			forbid string
		}{
			{"repo list", "alice/pub"},
			{"search code hello", "alice/pub"},
			{"activity alice", "alice:"},
			{"org members acme", "alice"},
			{"package list alice", "no user or organization"},
			{"secret list alice", "no user or organization"},
			{"user rename alice bob", "not found"},
		} {
			out, err := sshRun(addr, tc.cmd, unknown)
			if err == nil {
				t.Errorf("%q unexpectedly succeeded for unknown key: %q", tc.cmd, out)
			}
			if !strings.Contains(out, "requires a registered SSH key") {
				t.Errorf("%q error should require a registered key, got: %q", tc.cmd, out)
			}
			if strings.Contains(out, tc.forbid) {
				t.Errorf("%q leaked %q: %q", tc.cmd, tc.forbid, out)
			}
		}

		// authenticated non-members still cannot list org members
		bobSigner, _ := newKey(t, dir, "bob")
		bob, err := f.Store.CreateUser(context.Background(), "bob", false, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.AddKey(context.Background(), bob, string(gossh.MarshalAuthorizedKey(bobSigner.PublicKey()))); err != nil {
			t.Fatal(err)
		}
		if out, err := sshRun(addr, "org members acme", bobSigner); err == nil || !strings.Contains(out, "permission denied") || strings.Contains(out, "alice") {
			t.Errorf("non-member listed org members: %v %q", err, out)
		}
		if out, err := sshRun(addr, "org members acme", known); err != nil || !strings.Contains(out, "alice\towner") {
			t.Errorf("org owner could not list org members: %v %q", err, out)
		}
	})

	t.Run("anonymous_read keeps public browsing", func(t *testing.T) {
		f, addr := startSSH(t, func(c *config.Config) { c.AnonymousRead = true })
		addUser(f)
		if _, err := sshRun(addr, "version", unknown); err != nil {
			t.Fatalf("anonymous_read on: %v", err)
		}
	})
}

func mustUser(t *testing.T, f *forge.Forge, name string) *store.User {
	u, err := f.Store.UserByName(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// TestNoAnonymousHTTP: with anonymous_read off, nothing is served over HTTP
// without credentials — git, API, container registry, generic packages.
func TestNoAnonymousHTTP(t *testing.T) {
	e := setup(t)
	e.f.Cfg.AnonymousRead = false
	ctx := context.Background()
	e.f.CreateRepo(ctx, e.admin, "admin", "pub", "", false)
	c := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	c.do("PUT", "/api/packages/admin/generic/pub/1/f", []byte("x"), nil)
	anon := &reg{t: t, base: e.srv.URL}
	for _, p := range []string{
		"/api/v1/repos", "/api/v1/repos/admin/pub", "/api/v1/users/admin", "/api/v1/packages",
		"/admin/pub.git/info/refs?service=git-upload-pack",
		"/v2/", "/v2/admin/pub/tags/list", "/v2/_catalog",
		"/api/packages/admin/generic/pub/1/f",
	} {
		if resp, _ := anon.do("GET", p, nil, nil); resp.StatusCode != 401 {
			t.Errorf("anonymous GET %s: %d, want 401", p, resp.StatusCode)
		}
	}
	if resp, _ := c.do("GET", "/api/v1/repos/admin/pub", nil, nil); resp.StatusCode != 200 {
		t.Errorf("authenticated request: %d", resp.StatusCode)
	}
}

// sshShell connects with a PTY and tries to open the interactive TUI shell.
func sshShell(addr string, keys ...gossh.Signer) (string, error) {
	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User: "git", Auth: []gossh.AuthMethod{gossh.PublicKeys(keys...)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
	})
	if err != nil {
		return "", err
	}
	defer c.Close()
	s, err := c.NewSession()
	if err != nil {
		return "", err
	}
	defer s.Close()
	var buf bytes.Buffer
	s.Stdout = &buf
	s.Stderr = &buf
	if err := s.RequestPty("xterm-256color", 40, 120, gossh.TerminalModes{}); err != nil {
		return "", err
	}
	if err := s.Shell(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- s.Wait() }()
	select {
	case err := <-done:
		return buf.String(), err
	case <-time.After(3 * time.Second):
		s.Close()
		return buf.String(), fmt.Errorf("shell did not exit (TUI stayed open)")
	}
}

func TestSSHKeyAccess(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh client not installed")
	}
	f, addr := startSSH(t, func(c *config.Config) {
		c.AnonymousRead = false
		c.AllowRegistration = false
	})
	ctx := context.Background()
	dir := t.TempDir()

	aliceFull, aliceFullPath := newKey(t, dir, "alice_full")
	aliceRO, aliceROPath := newKey(t, dir, "alice_ro")
	aliceGit, aliceGitPath := newKey(t, dir, "alice_git")
	deployRO, deployROPath := newKey(t, dir, "deploy_ro")

	alice, err := f.Store.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.AddKey(ctx, alice, string(gossh.MarshalAuthorizedKey(aliceFull.PublicKey()))); err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}

	// Create private repos: alice/app (LFS enabled) and bob/secret (alice has no access to bob/secret via git? Wait: alice is site admin, so create charlie/app for non-admin deploy test).
	appRepo, err := f.CreateRepoWith(ctx, alice, "alice", "app", "private app", forge.RepoOptions{Private: true, LFS: true})
	if err != nil {
		t.Fatal(err)
	}
	bobSecret, err := f.CreateRepo(ctx, bob, "bob", "secret", "bob private", true)
	if err != nil {
		t.Fatal(err)
	}
	_ = bobSecret

	// Seed alice/app with a commit using alice's full key.
	host, port, _ := net.SplitHostPort(addr)
	gitEnv := func(keyPath string) []string {
		sshCmd := fmt.Sprintf("ssh -i %s -p %s -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o IdentitiesOnly=yes -o LogLevel=ERROR", keyPath, port)
		return append(os.Environ(), "GIT_SSH_COMMAND="+sshCmd)
	}
	appURL := fmt.Sprintf("ssh://git@%s:%s/alice/app.git", host, port)
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, "hello.txt"), []byte("v1\n"), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	cmd := exec.Command("git", "push", "-q", appURL, "main")
	cmd.Dir = work
	cmd.Env = gitEnv(aliceFullPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed push: %v\n%s", err, out)
	}

	// Add alice's git-read and git keys via CLI, and create a read-only deploy user via CLI.
	roPub := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(aliceRO.PublicKey())))
	gitPub := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(aliceGit.PublicKey())))
	deployPub := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(deployRO.PublicKey())))

	if out, err := sshRun(addr, "key add --read-only "+roPub, aliceFull); err != nil || !strings.Contains(out, "git-read") {
		t.Fatalf("key add --read-only: %v %q", err, out)
	}
	if out, err := sshRun(addr, "key add --access git "+gitPub, aliceFull); err != nil || !strings.Contains(out, "(git)") {
		t.Fatalf("key add --access git: %v %q", err, out)
	}
	if out, err := sshRun(addr, "key list", aliceFull); err != nil || !strings.Contains(out, "ACCESS") || !strings.Contains(out, " git-read ") || !strings.Contains(out, " git ") || !strings.Contains(out, " full ") {
		t.Fatalf("key list missing access column: %v %q", err, out)
	}
	// Cannot restrict or delete your last full-access key.
	ks, _ := f.Store.SSHKeys(ctx, alice.ID)
	var fullID int64
	for _, k := range ks {
		if k.Access == store.KeyAccessFull {
			fullID = k.ID
		}
	}
	if out, err := sshRun(addr, fmt.Sprintf("key access %d git-read", fullID), aliceFull); err == nil || !strings.Contains(out, "last full-access key") {
		t.Fatalf("downgrading last full key should fail: %v %q", err, out)
	}
	if out, err := sshRun(addr, fmt.Sprintf("key rm %d", fullID), aliceFull); err == nil || !strings.Contains(out, "last full-access key") {
		t.Fatalf("removing last full key should fail: %v %q", err, out)
	}

	// Create a non-admin deploy user with a single read-only key and grant read access to alice/app only.
	if out, err := sshRun(addr, "user create --read-only deploy "+deployPub, aliceFull); err != nil || !strings.Contains(out, "created user deploy") {
		t.Fatalf("user create --read-only: %v %q", err, out)
	}
	deploy := mustUser(t, f, "deploy")
	if err := f.Store.SetCollaborator(ctx, appRepo.ID, deploy.ID, "read"); err != nil {
		t.Fatal(err)
	}

	t.Run("git-read key can clone allowed private repos, cannot push, CLI, or TUI", func(t *testing.T) {
		// Clone alice/app with aliceRO and deployRO succeeds.
		for name, kp := range map[string]string{"aliceRO": aliceROPath, "deployRO": deployROPath} {
			cl := t.TempDir()
			c := exec.Command("git", "clone", "-q", appURL, cl)
			c.Env = gitEnv(kp)
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("%s clone alice/app failed: %v\n%s", name, err, out)
			}
			if b, _ := os.ReadFile(filepath.Join(cl, "hello.txt")); string(b) != "v1\n" {
				t.Fatalf("%s cloned content = %q", name, b)
			}
		}

		// deployRO cannot clone bob/secret (no read permission).
		bobURL := fmt.Sprintf("ssh://git@%s:%s/bob/secret.git", host, port)
		cl := t.TempDir()
		c := exec.Command("git", "clone", "-q", bobURL, cl)
		c.Env = gitEnv(deployROPath)
		if out, err := c.CombinedOutput(); err == nil {
			t.Fatalf("deployRO cloned unauthorized repo: %s", out)
		}

		// aliceRO cannot push to alice/app even though alice owns it.
		os.WriteFile(filepath.Join(work, "hello.txt"), []byte("v2\n"), 0o644)
		git(t, work, "commit", "-q", "-am", "v2")
		p := exec.Command("git", "push", "-q", appURL, "main")
		p.Dir = work
		p.Env = gitEnv(aliceROPath)
		if out, err := p.CombinedOutput(); err == nil || !strings.Contains(string(out), "read-only") {
			t.Fatalf("aliceRO push should be denied as read-only: %v\n%s", err, out)
		}

		// aliceRO cannot push-to-create a new repo.
		newURL := fmt.Sprintf("ssh://git@%s:%s/alice/should-not-exist.git", host, port)
		p2 := exec.Command("git", "push", "-q", newURL, "main")
		p2.Dir = work
		p2.Env = gitEnv(aliceROPath)
		if out, err := p2.CombinedOutput(); err == nil || !strings.Contains(string(out), "read-only") {
			t.Fatalf("aliceRO push-to-create should be denied: %v\n%s", err, out)
		}
		if _, err := f.Store.RepoByName(ctx, "alice", "should-not-exist"); err == nil {
			t.Fatal("push-to-create created a repo for a git-read key")
		}

		// LFS download allowed, LFS upload denied.
		if out, err := sshRun(addr, "git-lfs-authenticate alice/app.git download", aliceRO); err != nil || !strings.Contains(out, "Authorization") {
			t.Fatalf("aliceRO LFS download should work: %v %q", err, out)
		}
		if out, err := sshRun(addr, "git-lfs-authenticate alice/app.git upload", aliceRO); err == nil || !strings.Contains(out, "read-only") {
			t.Fatalf("aliceRO LFS upload should be denied: %v %q", err, out)
		}

		// CLI commands denied.
		for _, cliCmd := range []string{"whoami", "repo list", "key list", "help"} {
			if out, err := sshRun(addr, cliCmd, aliceRO); err == nil || !strings.Contains(out, "CLI commands are not allowed") {
				t.Fatalf("aliceRO CLI %q should be denied: %v %q", cliCmd, err, out)
			}
		}

		// Interactive TUI denied.
		if out, err := sshShell(addr, aliceRO); err == nil || !strings.Contains(out, "interactive TUI is disabled") {
			t.Fatalf("aliceRO TUI should be denied: %v %q", err, out)
		}
		if out, err := sshShell(addr, deployRO); err == nil || !strings.Contains(out, "interactive TUI is disabled") {
			t.Fatalf("deployRO TUI should be denied: %v %q", err, out)
		}
	})

	t.Run("git key can clone and push, cannot use CLI or TUI", func(t *testing.T) {
		p := exec.Command("git", "push", "-q", appURL, "main")
		p.Dir = work
		p.Env = gitEnv(aliceGitPath)
		if out, err := p.CombinedOutput(); err != nil {
			t.Fatalf("aliceGit push failed: %v\n%s", err, out)
		}
		if out, err := sshRun(addr, "git-lfs-authenticate alice/app.git upload", aliceGit); err != nil || !strings.Contains(out, "Authorization") {
			t.Fatalf("aliceGit LFS upload should work: %v %q", err, out)
		}
		if out, err := sshRun(addr, "whoami", aliceGit); err == nil || !strings.Contains(out, "CLI commands are not allowed") {
			t.Fatalf("aliceGit CLI should be denied: %v %q", err, out)
		}
		if out, err := sshShell(addr, aliceGit); err == nil || !strings.Contains(out, "interactive TUI is disabled") {
			t.Fatalf("aliceGit TUI should be denied: %v %q", err, out)
		}
	})
}
