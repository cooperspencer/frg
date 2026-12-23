package forge

import (
	"context"
	"database/sql"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func newTestMirrorForge(t *testing.T) *Forge {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestCheckMirrorIP(t *testing.T) {
	f := newTestMirrorForge(t)

	alwaysBlocked := []string{
		"0.0.0.0",
		"0.1.2.3",
		"169.254.169.254",
		"169.254.0.1",
		"fe80::1",
		"::",
		"224.0.0.1",
		"ff02::1",
		"240.0.0.1",
		"255.255.255.255",
		"64:ff9b::127.0.0.1",
		"64:ff9b:1::10.0.0.1",
		"100::1",
		"::ffff:169.254.169.254",
		"::ffff:0.0.0.1",
	}
	loopbacks := []string{
		"127.0.0.1",
		"127.0.0.2",
		"::1",
		"::ffff:127.0.0.1",
	}
	privates := []string{
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.1",
		"100.64.0.1",
		"100.127.255.254",
		"fc00::1",
		"fd12:3456::1",
		"::ffff:10.0.0.1",
		"::ffff:192.168.1.1",
	}
	publics := []string{
		"93.184.216.34",
		"1.1.1.1",
		"2606:2800:220:1:248:1893:25c8:1946",
	}

	// Default: loopback and private are both blocked.
	for _, s := range append(append(append([]string{}, alwaysBlocked...), loopbacks...), privates...) {
		if _, err := f.checkMirrorIP("host", net.ParseIP(s)); err == nil {
			t.Errorf("default config accepted %s", s)
		}
	}
	for _, s := range publics {
		if _, err := f.checkMirrorIP("host", net.ParseIP(s)); err != nil {
			t.Errorf("default config rejected public IP %s: %v", s, err)
		}
	}

	// AllowLoopback only permits loopback, not private or alwaysBlocked.
	f.Cfg.Mirror.AllowLoopback = true
	f.Cfg.Mirror.AllowPrivate = false
	for _, s := range loopbacks {
		if _, err := f.checkMirrorIP("host", net.ParseIP(s)); err != nil {
			t.Errorf("AllowLoopback rejected %s: %v", s, err)
		}
	}
	for _, s := range append(append([]string{}, alwaysBlocked...), privates...) {
		if _, err := f.checkMirrorIP("host", net.ParseIP(s)); err == nil {
			t.Errorf("AllowLoopback unexpectedly accepted %s", s)
		}
	}

	// AllowPrivate only permits RFC 1918 / ULA / CGNAT, not loopback or alwaysBlocked.
	f.Cfg.Mirror.AllowLoopback = false
	f.Cfg.Mirror.AllowPrivate = true
	for _, s := range privates {
		if _, err := f.checkMirrorIP("host", net.ParseIP(s)); err != nil {
			t.Errorf("AllowPrivate rejected %s: %v", s, err)
		}
	}
	for _, s := range append(append([]string{}, alwaysBlocked...), loopbacks...) {
		if _, err := f.checkMirrorIP("host", net.ParseIP(s)); err == nil {
			t.Errorf("AllowPrivate unexpectedly accepted %s", s)
		}
	}

	// Multi-IP answer containing any disallowed IP must be rejected.
	f.Cfg.Mirror.AllowLoopback = false
	f.Cfg.Mirror.AllowPrivate = false
	f.mirrors.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{
			{IP: net.ParseIP("93.184.216.34")},
			{IP: net.ParseIP("10.0.0.5")},
		}, nil
	}
	if _, err := f.ParseMirrorURL(context.Background(), "https://mixed.example/org/repo.git"); err == nil {
		t.Error("ParseMirrorURL accepted host resolving to both public and private IPs")
	}
}

func TestMirrorGitEnvHardening(t *testing.T) {
	f := newTestMirrorForge(t)
	ctx := context.Background()
	f.mirrors.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	}

	t.Setenv("FRG_SECRET_KEY", "super-secret-master-key")
	t.Setenv("NO_PROXY", "*")
	t.Setenv("HTTP_PROXY", "http://evil.invalid:8080")

	parseEnv := func(env []string) (map[string]string, map[string]string) {
		vars := map[string]string{}
		for _, kv := range env {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				vars[k] = v
			}
		}
		cfg := map[string]string{}
		for i := 0; ; i++ {
			k, ok := vars["GIT_CONFIG_KEY_"+string(rune('0'+i))]
			if !ok {
				break
			}
			cfg[k] = vars["GIT_CONFIG_VALUE_"+string(rune('0'+i))]
		}
		return vars, cfg
	}

	t.Run("https remote scopes auth and disables redirects", func(t *testing.T) {
		rem, err := f.ParseMirrorURL(ctx, "https://example.com/org/repo.git?ref=main")
		if err != nil {
			t.Fatal(err)
		}
		m := &store.Mirror{ID: 7, URL: rem.URL, Username: "alice"}
		m.Secret = f.box.Seal("tok123", secretAD(m, "secret"))

		env, remoteURL, cleanup, err := f.mirrorGitEnv(ctx, m, rem)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()

		if remoteURL != rem.URL {
			t.Errorf("remoteURL = %q, want %q", remoteURL, rem.URL)
		}
		vars, cfg := parseEnv(env)
		for _, stripped := range []string{"FRG_SECRET_KEY", "NO_PROXY", "HTTP_PROXY"} {
			if _, ok := vars[stripped]; ok {
				t.Errorf("mirror env leaked %s", stripped)
			}
		}
		if vars["GIT_ALLOW_PROTOCOL"] != "https" {
			t.Errorf("GIT_ALLOW_PROTOCOL = %q, want https", vars["GIT_ALLOW_PROTOCOL"])
		}
		if cfg["http.followRedirects"] != "false" {
			t.Errorf("http.followRedirects = %q, want false", cfg["http.followRedirects"])
		}
		if cfg["protocol.file.allow"] != "never" {
			t.Errorf("protocol.file.allow = %q, want never", cfg["protocol.file.allow"])
		}
		if cfg["core.hooksPath"] != os.DevNull {
			t.Errorf("core.hooksPath = %q, want %q", cfg["core.hooksPath"], os.DevNull)
		}
		if _, hasGlobal := cfg["http.extraHeader"]; hasGlobal {
			t.Error("unexpected unscoped http.extraHeader")
		}
		wantKey := "http." + rem.URL + ".extraHeader"
		if !strings.HasPrefix(cfg[wantKey], "Authorization: Basic ") {
			t.Errorf("missing URL-scoped auth header under %q: %v", wantKey, cfg)
		}
		if !strings.HasPrefix(cfg["http.proxy"], "http://frg:") {
			t.Errorf("expected authenticated localhost proxy, got %q", cfg["http.proxy"])
		}
	})

	t.Run("ssh remote pins resolved IP and disables user ssh config", func(t *testing.T) {
		rem, err := f.ParseMirrorURL(ctx, "git@example.com:org/repo.git")
		if err != nil {
			t.Fatal(err)
		}
		m := &store.Mirror{ID: 8, URL: rem.URL}
		if err := f.newDeployKey(m); err != nil {
			t.Fatal(err)
		}

		env, _, cleanup, err := f.mirrorGitEnv(ctx, m, rem)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()

		vars, _ := parseEnv(env)
		if vars["GIT_ALLOW_PROTOCOL"] != "ssh" {
			t.Errorf("GIT_ALLOW_PROTOCOL = %q, want ssh", vars["GIT_ALLOW_PROTOCOL"])
		}
		sshCmd := vars["GIT_SSH_COMMAND"]
		for _, want := range []string{"-F /dev/null", "HostName='93.184.216.34'", "HostKeyAlias='example.com'", "ProxyCommand=none"} {
			if !strings.Contains(sshCmd, want) {
				t.Errorf("GIT_SSH_COMMAND missing %q: %s", want, sshCmd)
			}
		}
	})

	t.Run("git remote pins resolved IP in URL", func(t *testing.T) {
		rem, err := f.ParseMirrorURL(ctx, "git://example.com:9418/org/repo.git")
		if err != nil {
			t.Fatal(err)
		}
		m := &store.Mirror{ID: 9, URL: rem.URL}
		env, remoteURL, cleanup, err := f.mirrorGitEnv(ctx, m, rem)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()

		vars, _ := parseEnv(env)
		if vars["GIT_ALLOW_PROTOCOL"] != "git" {
			t.Errorf("GIT_ALLOW_PROTOCOL = %q, want git", vars["GIT_ALLOW_PROTOCOL"])
		}
		if remoteURL != "git://93.184.216.34:9418/org/repo.git" {
			t.Errorf("git remoteURL = %q, want pinned IP", remoteURL)
		}
	})
}

func TestDialMirrorBlocksDNSRebindingAndWrongTarget(t *testing.T) {
	f := newTestMirrorForge(t)
	ctx := context.Background()

	calls := 0
	f.mirrors.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		calls++
		if calls == 1 {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		// Rebind to loopback on the second resolution (at dial time).
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}

	rem, err := f.ParseMirrorURL(ctx, "https://rebind.example/org/repo.git")
	if err != nil {
		t.Fatalf("initial ParseMirrorURL failed: %v", err)
	}
	if _, err := f.dialMirror(ctx, rem.Host, "443", "tcp", "rebind.example:443"); err == nil || !strings.Contains(err.Error(), "this machine") {
		t.Errorf("dialMirror did not block DNS rebinding to loopback: %v", err)
	}
	if _, err := f.dialMirror(ctx, rem.Host, "443", "tcp", "other.example:443"); err == nil || !strings.Contains(err.Error(), "unexpected host") {
		t.Errorf("dialMirror did not block unexpected host: %v", err)
	}
	if _, err := f.dialMirror(ctx, rem.Host, "443", "tcp", "rebind.example:8443"); err == nil || !strings.Contains(err.Error(), "unexpected port") {
		t.Errorf("dialMirror did not block unexpected port: %v", err)
	}
}

// TestCreateMirrorSaveFails: a mirror whose settings can't be saved is an
// error and leaves no repository behind.
func TestCreateMirrorSaveFails(t *testing.T) {
	f := newTestMirrorForge(t)
	f.Cfg.Mirror.AllowLoopback = true
	ctx := context.Background()
	u, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath(f.Cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER broken BEFORE UPDATE ON mirrors BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreatePullMirror(ctx, u, "admin", "copy", "", true, MirrorOptions{URL: "http://127.0.0.1:1/a/b.git", Interval: time.Hour}); err == nil {
		t.Error("no error although the mirror's settings weren't saved")
	}
	if _, err := f.Store.RepoByName(ctx, "admin", "copy"); err == nil {
		t.Error("the repository was kept")
	}
}
