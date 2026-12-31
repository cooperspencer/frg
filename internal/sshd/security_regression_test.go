package sshd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/rs/zerolog"
	gossh "golang.org/x/crypto/ssh"
)

func startTestServer(t *testing.T, tweak func(*Server)) string {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AnonymousRead = true
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	s, err := New(f)
	if err != nil {
		t.Fatal(err)
	}
	if tweak != nil {
		tweak(s)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go s.srv.Serve(ln)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if s.Shutdown(ctx) != nil {
			s.srv.Close()
		}
	})
	return ln.Addr().String()
}

// One connection, which needs no account where anonymous reading is allowed,
// could open any number of terminal UIs.
func TestSecuritySessionsPerConnectionAreLimited(t *testing.T) {
	t.Parallel()
	addr := startTestServer(t, nil)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{User: "x", Auth: []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var open []*gossh.Session
	for i := range maxSSHSessions {
		s, err := c.NewSession()
		if err != nil {
			t.Fatalf("session %d: %v", i+1, err)
		}
		open = append(open, s)
	}
	var refused *gossh.OpenChannelError
	if _, err := c.NewSession(); !errors.As(err, &refused) || refused.Reason != gossh.ResourceShortage {
		t.Fatalf("session %d: %v, want it to be refused", maxSSHSessions+1, err)
	}
	// a closed session makes room for another
	open[0].Close()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if s, err := c.NewSession(); err == nil {
			s.Close()
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("no room after closing a session: %v", err)
		}
	}
}

// Connections that never authenticate count towards the limits, and so kept
// others out until the idle timeout, or forever without one.
func TestSecurityHandshakeHasDeadline(t *testing.T) {
	t.Parallel()
	addr := startTestServer(t, func(s *Server) {
		if s.srv.HandshakeTimeout != sshHandshakeTimeout {
			t.Errorf("handshake timeout: %v", s.srv.HandshakeTimeout)
		}
		s.srv.HandshakeTimeout = 200 * time.Millisecond
	})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.Copy(io.Discard, c); err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("the server keeps a connection that never authenticates")
		}
	}
}
