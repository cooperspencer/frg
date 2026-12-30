package forge

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

type capturedEmail struct {
	From     string
	To       []string
	Data     string
	AuthUser string
	AuthPass string
	UsedTLS  bool
}

type mockSMTPServer struct {
	ln       net.Listener
	tlsCfg   *tls.Config
	startTLS bool
	implicit bool
	require  bool // require AUTH PLAIN
	wantUser string
	wantPass string

	mu   sync.Mutex
	msgs []capturedEmail
	wg   sync.WaitGroup
}

func selfSignedTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	srvCfg := &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS12,
	}
	cliCfg := &tls.Config{
		RootCAs:    pool,
		ServerName: "127.0.0.1",
		MinVersion: tls.VersionTLS12,
	}
	return srvCfg, cliCfg
}

func startMockSMTP(t *testing.T, startTLS, implicit bool, tlsCfg *tls.Config, user, pass string) (*mockSMTPServer, string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if implicit {
		ln = tls.NewListener(ln, tlsCfg)
	}
	srv := &mockSMTPServer{
		ln:       ln,
		tlsCfg:   tlsCfg,
		startTLS: startTLS,
		implicit: implicit,
		require:  user != "",
		wantUser: user,
		wantPass: pass,
	}
	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			srv.wg.Add(1)
			go func(conn net.Conn) {
				defer srv.wg.Done()
				srv.handleConn(conn)
			}(c)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		srv.wg.Wait()
	})
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return srv, host, port
}

func (s *mockSMTPServer) handleConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	writeLine := func(line string) {
		w.WriteString(line + "\r\n")
		w.Flush()
	}
	writeLine("220 mock.local ESMTP")
	usedTLS := s.implicit
	var cur capturedEmail
	cur.UsedTLS = usedTLS
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO ") || upper == "EHLO" || strings.HasPrefix(upper, "HELO "):
			writeLine("250-mock.local")
			if s.startTLS && !usedTLS {
				writeLine("250-STARTTLS")
			}
			writeLine("250 AUTH PLAIN")
		case upper == "STARTTLS":
			if !s.startTLS {
				writeLine("502 not supported")
				continue
			}
			writeLine("220 Ready to start TLS")
			tlsConn := tls.Server(conn, s.tlsCfg)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(conn)
			w = bufio.NewWriter(conn)
			usedTLS = true
			cur.UsedTLS = true
		case strings.HasPrefix(upper, "AUTH PLAIN "):
			raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(line[len("AUTH PLAIN "):]))
			if err != nil {
				writeLine("535 bad base64")
				continue
			}
			parts := strings.Split(string(raw), "\x00")
			if len(parts) != 3 {
				writeLine("535 bad PLAIN payload")
				continue
			}
			cur.AuthUser, cur.AuthPass = parts[1], parts[2]
			if s.require && (cur.AuthUser != s.wantUser || cur.AuthPass != s.wantPass) {
				writeLine("535 invalid credentials")
				continue
			}
			writeLine("235 Authentication successful")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			cur.From = strings.Trim(strings.TrimSpace(line[len("MAIL FROM:"):]), "<>")
			writeLine("250 OK")
		case strings.HasPrefix(upper, "RCPT TO:"):
			rcpt := strings.Trim(strings.TrimSpace(line[len("RCPT TO:"):]), "<>")
			cur.To = append(cur.To, rcpt)
			writeLine("250 OK")
		case upper == "DATA":
			writeLine("354 End data with <CR><LF>.<CR><LF>")
			var data strings.Builder
			for {
				dl, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if dl == ".\r\n" || dl == ".\n" {
					break
				}
				if strings.HasPrefix(dl, "..") {
					dl = dl[1:]
				}
				data.WriteString(dl)
			}
			cur.Data = data.String()
			s.mu.Lock()
			s.msgs = append(s.msgs, cur)
			s.mu.Unlock()
			cur = capturedEmail{UsedTLS: usedTLS}
			writeLine("250 Queued")
		case upper == "QUIT":
			writeLine("221 Bye")
			return
		case upper == "RSET":
			cur = capturedEmail{UsedTLS: usedTLS}
			writeLine("250 OK")
		default:
			writeLine("500 unknown command")
		}
	}
}

func (s *mockSMTPServer) messages() []capturedEmail {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]capturedEmail, len(s.msgs))
	copy(out, s.msgs)
	return out
}

func TestEmailDisabledZeroActivity(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.email != nil {
		t.Fatal("email notifier should be nil when smtp.enabled is false")
	}
	if f.Store.OnNotify != nil {
		t.Fatal("store.OnNotify should be nil when smtp.enabled is false")
	}
}

func TestEmailNotificationsDeliveryOptOutAndShutdown(t *testing.T) {
	t.Parallel()

	srv, host, port := startMockSMTP(t, false, false, nil, "", "")

	cfg := config.Default()
	cfg.Name = "myforge"
	cfg.DataDir = t.TempDir()
	cfg.HTTP.PublicURL = "https://git.example.com"
	cfg.SMTP.Enabled = true
	cfg.SMTP.Host = host
	cfg.SMTP.Port = port
	cfg.SMTP.From = "MyForge <noreply@example.com>"
	cfg.SMTP.TLS = "none"

	f, err := New(cfg, zerolog.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	alice, err := f.Store.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	carol, err := f.Store.CreateUser(ctx, "carol", false, false)
	if err != nil {
		t.Fatal(err)
	}
	dave, err := f.Store.CreateUser(ctx, "dave", false, false)
	if err != nil {
		t.Fatal(err)
	}
	org, err := f.CreateOrg(ctx, alice, "acme")
	if err != nil {
		t.Fatal(err)
	}

	// Enabling without email or on an org is refused; another user cannot toggle bob's preference.
	if err := f.SetEmailNotifications(ctx, dave, dave, true); err == nil {
		t.Error("expected error enabling email notifications without an email address")
	}
	if err := f.SetEmailNotifications(ctx, alice, org, true); err == nil {
		t.Error("expected error enabling email notifications on an org")
	}
	if err := f.SetEmailNotifications(ctx, carol, bob, true); !errors.Is(err, ErrForbidden) {
		t.Errorf("carol changing bob's preference = %v, want ErrForbidden", err)
	}

	// Bob opts in with an email; Carol sets email but stays opted out; Dave has no email.
	on := true
	if err := f.UpdateAccount(ctx, bob, bob, "Bob", "bob@example.com", &on); err != nil {
		t.Fatalf("bob UpdateAccount: %v", err)
	}
	if err := f.UpdateProfile(ctx, carol, carol, "Carol", "carol@example.com"); err != nil {
		t.Fatalf("carol UpdateProfile: %v", err)
	}

	r, err := f.CreateRepo(ctx, alice, "alice", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []*store.User{bob, carol, dave} {
		if err := f.WatchRepo(ctx, u, r, true); err != nil {
			t.Fatal(err)
		}
	}

	// Alice opens an issue -> Bob gets an email, Carol (opted out) and Dave (no email) do not, Alice (actor) does not.
	if _, err := f.CreateIssue(ctx, alice, r, "Fix login bug", "details"); err != nil {
		t.Fatal(err)
	}
	// Bob's own issue does NOT email Bob.
	if _, err := f.CreateIssue(ctx, bob, r, "Bob's own issue", "self"); err != nil {
		t.Fatal(err)
	}
	// Graceful shutdown drains all queued messages before Close returns.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Enqueue after close must be a safe no-op.
	f.email.enqueue(emailMessage{to: "bob@example.com", subject: "after close", body: "ignored"})

	msgs := srv.messages()
	if len(msgs) != 1 {
		t.Fatalf("got %d emails, want 1: %+v", len(msgs), msgs)
	}
	m := msgs[0]
	if m.From != "noreply@example.com" {
		t.Errorf("From = %q, want noreply@example.com", m.From)
	}
	if len(m.To) != 1 || m.To[0] != "bob@example.com" {
		t.Errorf("To = %v, want [bob@example.com]", m.To)
	}
	if !strings.Contains(m.Data, "Subject: [myforge] alice/app: alice opened issue #1: Fix login bug\r\n") {
		t.Errorf("unexpected subject in:\n%s", m.Data)
	}
	if !strings.Contains(m.Data, "View: https://git.example.com/alice/app/issues/1\r\n") {
		t.Errorf("missing direct web link in:\n%s", m.Data)
	}
}

func TestEmailHeaderInjectionSafety(t *testing.T) {
	t.Parallel()

	srv, host, port := startMockSMTP(t, false, false, nil, "", "")

	cfg := config.Default()
	cfg.Name = "frg\r\nX-Injected: bad"
	cfg.DataDir = t.TempDir()
	cfg.SMTP.Enabled = true
	cfg.SMTP.Host = host
	cfg.SMTP.Port = port
	cfg.SMTP.From = "noreply@example.com"
	cfg.SMTP.TLS = "none"

	f, err := New(cfg, zerolog.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	alice, _ := f.Store.CreateUser(ctx, "alice", true, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	on := true
	if err := f.UpdateAccount(ctx, bob, bob, "Bob", "bob@example.com", &on); err != nil {
		t.Fatal(err)
	}
	r, _ := f.CreateRepo(ctx, alice, "alice", "app", "", false)
	f.WatchRepo(ctx, bob, r, true)

	// Record an event whose summary attempts CRLF header injection.
	if err := f.Store.RecordEvent(ctx, r.ID, alice.ID, "issue", "evil\r\nBcc: attacker@evil.test\r\nSubject: spoof"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	msgs := srv.messages()
	if len(msgs) != 1 {
		t.Fatalf("got %d emails, want 1", len(msgs))
	}
	headers, _, _ := strings.Cut(msgs[0].Data, "\r\n\r\n")
	for _, line := range strings.Split(headers, "\r\n") {
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "bcc:") || strings.HasPrefix(lower, "x-injected:") {
			t.Errorf("header injection succeeded: %q", line)
		}
	}
}

func TestEmailTLSModesAndAuth(t *testing.T) {
	t.Parallel()

	srvTLS, cliTLS := selfSignedTLS(t)

	for _, tc := range []struct {
		name     string
		mode     string
		startTLS bool
		implicit bool
		wantErr  bool
	}{
		{"starttls+auth", "starttls", true, false, false},
		{"implicit-tls+auth", "tls", false, true, false},
		{"starttls-unsupported-fails-closed", "starttls", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, host, port := startMockSMTP(t, tc.startTLS, tc.implicit, srvTLS, "smtpuser", "smtppass")
			cfg := config.Default()
			cfg.SMTP.Enabled = true
			cfg.SMTP.Host = host
			cfg.SMTP.Port = port
			cfg.SMTP.Username = "smtpuser"
			cfg.SMTP.Password = "smtppass"
			cfg.SMTP.From = "noreply@example.com"
			cfg.SMTP.TLS = tc.mode

			n := &emailNotifier{
				cfg:         cfg,
				log:         zerolog.New(io.Discard),
				sendTimeout: 5 * time.Second,
				tlsConfig:   cliTLS,
			}
			err := n.send(emailMessage{
				to:      "bob@example.com",
				subject: "[frg] alice/app: test " + tc.name,
				body:    "hello\n",
			})
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error when STARTTLS is unsupported, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("send(%s): %v", tc.mode, err)
			}
			msgs := srv.messages()
			if len(msgs) != 1 {
				t.Fatalf("got %d messages, want 1", len(msgs))
			}
			if !msgs[0].UsedTLS {
				t.Error("expected TLS connection")
			}
			if msgs[0].AuthUser != "smtpuser" || msgs[0].AuthPass != "smtppass" {
				t.Errorf("unexpected auth: user=%q pass=%q", msgs[0].AuthUser, msgs[0].AuthPass)
			}
		})
	}
}
