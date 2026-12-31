package forge

import (
	"bufio"
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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
	t.Parallel()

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
		"2002:7f00:1::", // 6to4 for 127.0.0.1
		"2002:a00:1::1",
		"2001:0:4136:e378:8000:63bf:3fff:fdd2", // Teredo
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
		"192.0.0.170",
		"198.18.0.1",
		"198.19.255.255",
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
	t.Parallel()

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
	t.Parallel()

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

func sendRawConnect(t *testing.T, proxyAddr, target, proxyAuth string) (int, http.Header, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	var req strings.Builder
	fmt.Fprintf(&req, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	if proxyAuth != "" {
		fmt.Fprintf(&req, "Proxy-Authorization: %s\r\n", proxyAuth)
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, resp.Header, string(body)
}

func proxyAuthHeader(t *testing.T, proxyURL string) (addr, auth string) {
	t.Helper()
	u, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatalf("parse proxyURL: %v", err)
	}
	pw, _ := u.User.Password()
	return u.Host, "Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pw))
}

func TestMirrorProxyConnectHTTPS(t *testing.T) {
	t.Parallel()

	f := &Forge{Cfg: config.Default()}
	f.Cfg.Mirror.AllowLoopback = true
	f.mirrors.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if strings.EqualFold(host, "example.com") || host == "127.0.0.1" {
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
		return nil, fmt.Errorf("unexpected lookup %q", host)
	}

	var gotUpstreamAuth, gotProxyAuth, gotPath string
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUpstreamAuth = r.Header.Get("Authorization")
		gotProxyAuth = r.Header.Get("Proxy-Authorization")
		gotPath = r.URL.Path
		w.Header().Set("X-Upstream", "ok")
		io.WriteString(w, "https-tunnel-payload")
	}))
	defer tlsSrv.Close()

	_, port, err := net.SplitHostPort(strings.TrimPrefix(tlsSrv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, cleanup, err := f.startMirrorProxy("example.com", port)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	parsedProxy, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg := tlsSrv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(parsedProxy),
			TLSClientConfig: tlsCfg,
		},
		Timeout: 10 * time.Second,
	}

	req, err := http.NewRequest(http.MethodGet, "https://example.com:"+port+"/org/repo.git/info/refs", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTPS request through CONNECT proxy failed: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "https-tunnel-payload" || resp.Header.Get("X-Upstream") != "ok" {
		t.Fatalf("unexpected HTTPS response: status=%d body=%q header=%q", resp.StatusCode, body, resp.Header.Get("X-Upstream"))
	}
	if gotPath != "/org/repo.git/info/refs" {
		t.Errorf("upstream path = %q", gotPath)
	}
	if gotUpstreamAuth != "Basic dXNlcjpwYXNz" {
		t.Errorf("upstream Authorization = %q, want client auth", gotUpstreamAuth)
	}
	if gotProxyAuth != "" {
		t.Errorf("Proxy-Authorization leaked to upstream: %q", gotProxyAuth)
	}
}

func TestMirrorProxyConnectGitHTTPSPull(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	// Build a minimal bare git repository served over dumb HTTPS.
	srcBare := filepath.Join(t.TempDir(), "upstream.git")
	work := filepath.Join(t.TempDir(), "work")
	run := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(t.TempDir(), "init", "--bare", "-b", "main", srcBare)
	run(t.TempDir(), "init", "-b", "main", work)
	if err := os.WriteFile(filepath.Join(work, "hello.txt"), []byte("mirror over https\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "hello.txt")
	run(work, "commit", "-m", "initial")
	run(work, "push", srcBare, "HEAD:refs/heads/main")
	run(srcBare, "update-server-info")

	var gotAuth string
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			gotAuth = auth
		}
		http.StripPrefix("/org/upstream.git", http.FileServer(http.Dir(srcBare))).ServeHTTP(w, r)
	}))
	defer tlsSrv.Close()

	// Write test TLS server cert as PEM so git trusts it via http.sslCAInfo.
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := x509.ParseCertificate(tlsSrv.Certificate().Raw); err != nil {
		t.Fatal(err)
	}

	_, port, err := net.SplitHostPort(strings.TrimPrefix(tlsSrv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	f := newTestMirrorForge(t)
	f.Cfg.Mirror.AllowLoopback = true
	f.mirrors.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if strings.EqualFold(host, "example.com") {
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
		return nil, fmt.Errorf("unexpected lookup %q", host)
	}

	ctx := context.Background()
	rem, err := f.ParseMirrorURL(ctx, "https://example.com:"+port+"/org/upstream.git")
	if err != nil {
		t.Fatal(err)
	}
	m := &store.Mirror{ID: 42, URL: rem.URL, Username: "alice"}
	m.Secret = f.box.Seal("secret-token", secretAD(m, "secret"))

	env, remoteURL, cleanup, err := f.mirrorGitEnv(ctx, m, rem)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	dstBare := filepath.Join(t.TempDir(), "dst.git")
	run(t.TempDir(), "init", "--bare", "-b", "main", dstBare)
	args := append([]string{"--git-dir", dstBare, "-c", "http.sslCAInfo=" + caFile, "fetch", "--prune", "--quiet", "--no-write-fetch-head", "--end-of-options", remoteURL}, refspecs...)
	if out, err := runGit(ctx, env, args); err != nil {
		t.Fatalf("HTTPS git fetch through CONNECT proxy failed: %v\n%s", err, out)
	}

	out, err := exec.Command("git", "--git-dir", dstBare, "rev-parse", "--verify", "refs/heads/main").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("mirrored repo missing refs/heads/main: %v (%s)", err, out)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret-token"))
	if gotAuth != wantAuth {
		t.Errorf("upstream git auth = %q, want %q", gotAuth, wantAuth)
	}
}

func TestMirrorProxyConnectBufferedData(t *testing.T) {
	t.Parallel()

	// Raw TCP echo server upstream to verify bidirectional piping and buffered bytes
	// sent immediately after the CONNECT headers in a single TCP segment.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				io.Copy(conn, conn)
			}(c)
		}
	}()

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	f := &Forge{Cfg: config.Default()}
	f.Cfg.Mirror.AllowLoopback = true

	proxyURL, cleanup, err := f.startMirrorProxy("127.0.0.1", port)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	proxyAddr, auth := proxyAuthHeader(t, proxyURL)
	conn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	target := net.JoinHostPort("127.0.0.1", port)
	// Send CONNECT request plus early tunneled payload together so bufio.Reader buffers it.
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\npipelined-one\n", target, target, auth)
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(statusLine, "HTTP/1.1 200 ") {
		t.Fatalf("status line = %q, want 200", statusLine)
	}
	// Drain response headers until blank line.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	line1, err := br.ReadString('\n')
	if err != nil || line1 != "pipelined-one\n" {
		t.Fatalf("buffered echo = %q, %v", line1, err)
	}
	if _, err := io.WriteString(conn, "second-line\n"); err != nil {
		t.Fatal(err)
	}
	line2, err := br.ReadString('\n')
	if err != nil || line2 != "second-line\n" {
		t.Fatalf("second echo = %q, %v", line2, err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		tc.CloseWrite()
	}
	if _, err := br.ReadByte(); err != io.EOF {
		t.Errorf("expected EOF after half-close, got %v", err)
	}
}

func TestMirrorProxyConnectAuthAndSSRF(t *testing.T) {
	t.Parallel()

	f := &Forge{Cfg: config.Default()}

	// Open and immediately close a listener to get a guaranteed unreachable port.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, closedPort, err := net.SplitHostPort(closedLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	closedLn.Close()

	var resolvedIP string
	f.mirrors.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP(resolvedIP)}}, nil
	}

	proxyURL, cleanup, err := f.startMirrorProxy("target.example", closedPort)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	proxyAddr, auth := proxyAuthHeader(t, proxyURL)

	t.Run("missing proxy auth", func(t *testing.T) {
		code, hdr, _ := sendRawConnect(t, proxyAddr, "target.example:"+closedPort, "")
		if code != http.StatusProxyAuthRequired {
			t.Fatalf("status = %d, want 407", code)
		}
		if got := hdr.Get("Proxy-Authenticate"); !strings.Contains(got, `Basic realm="frg-mirror"`) {
			t.Errorf("Proxy-Authenticate = %q", got)
		}
	})

	t.Run("wrong proxy auth", func(t *testing.T) {
		badAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("frg:wrong-token"))
		code, _, _ := sendRawConnect(t, proxyAddr, "target.example:"+closedPort, badAuth)
		if code != http.StatusProxyAuthRequired {
			t.Fatalf("status = %d, want 407", code)
		}
	})

	t.Run("unexpected host blocked", func(t *testing.T) {
		resolvedIP = "93.184.216.34"
		code, _, body := sendRawConnect(t, proxyAddr, "evil.example:"+closedPort, auth)
		if code != http.StatusForbidden || !strings.Contains(body, "unexpected host") {
			t.Fatalf("status=%d body=%q, want 403 unexpected host", code, body)
		}
	})

	t.Run("unexpected port blocked", func(t *testing.T) {
		resolvedIP = "93.184.216.34"
		code, _, body := sendRawConnect(t, proxyAddr, "target.example:443", auth)
		if code != http.StatusForbidden || !strings.Contains(body, "unexpected port") {
			t.Fatalf("status=%d body=%q, want 403 unexpected port", code, body)
		}
	})

	t.Run("missing port blocked", func(t *testing.T) {
		resolvedIP = "93.184.216.34"
		code, _, body := sendRawConnect(t, proxyAddr, "target.example", auth)
		if code != http.StatusForbidden || !strings.Contains(body, "invalid mirror address") {
			t.Fatalf("status=%d body=%q, want 403 invalid mirror address", code, body)
		}
	})

	t.Run("dns rebinding to loopback blocked", func(t *testing.T) {
		f.Cfg.Mirror.AllowLoopback = false
		f.Cfg.Mirror.AllowPrivate = false
		resolvedIP = "127.0.0.1"
		code, _, body := sendRawConnect(t, proxyAddr, "target.example:"+closedPort, auth)
		if code != http.StatusForbidden || !strings.Contains(body, "this machine") {
			t.Fatalf("status=%d body=%q, want 403 loopback blocked", code, body)
		}
	})

	t.Run("dns rebinding to private ip blocked", func(t *testing.T) {
		f.Cfg.Mirror.AllowLoopback = false
		f.Cfg.Mirror.AllowPrivate = false
		resolvedIP = "10.0.0.5"
		code, _, body := sendRawConnect(t, proxyAddr, "target.example:"+closedPort, auth)
		if code != http.StatusForbidden || !strings.Contains(body, "private address") {
			t.Fatalf("status=%d body=%q, want 403 private blocked", code, body)
		}
	})

	t.Run("dns rebinding to link-local metadata blocked", func(t *testing.T) {
		f.Cfg.Mirror.AllowLoopback = true
		f.Cfg.Mirror.AllowPrivate = true
		resolvedIP = "169.254.169.254"
		code, _, body := sendRawConnect(t, proxyAddr, "target.example:"+closedPort, auth)
		if code != http.StatusForbidden || !strings.Contains(body, "may not use") {
			t.Fatalf("status=%d body=%q, want 403 metadata blocked", code, body)
		}
	})

	t.Run("unreachable upstream returns 403", func(t *testing.T) {
		f.Cfg.Mirror.AllowLoopback = true
		resolvedIP = "127.0.0.1"
		code, _, body := sendRawConnect(t, proxyAddr, "target.example:"+closedPort, auth)
		if code != http.StatusForbidden || strings.TrimSpace(body) == "" {
			t.Fatalf("status=%d body=%q, want 403 dial error", code, body)
		}
	})
}

func TestMirrorProxyConnectNonHijacker(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	closedUpstream := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			closedUpstream <- err
			return
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var buf [1]byte
		_, err = c.Read(buf[:])
		closedUpstream <- err
	}()

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	f := &Forge{Cfg: config.Default()}
	f.Cfg.Mirror.AllowLoopback = true

	req := httptest.NewRequest(http.MethodConnect, "http://127.0.0.1:"+port, nil)
	req.Host = "127.0.0.1:" + port
	rec := httptest.NewRecorder() // does not implement http.Hijacker
	f.proxyConnect(rec, req, "127.0.0.1", port)

	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "hijacking not supported") {
		t.Fatalf("non-hijacker response: %d %q", rec.Code, rec.Body.String())
	}
	if err := <-closedUpstream; err != io.EOF {
		t.Errorf("upstream conn after hijack failure: %v, want EOF (clean close)", err)
	}
}
