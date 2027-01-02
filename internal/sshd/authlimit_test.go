package sshd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	gossh "golang.org/x/crypto/ssh"
)

func newSigner(t *testing.T) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// stolen offers the public key of somebody else, and can't sign with it.
type stolen struct {
	gossh.Signer
	pub gossh.PublicKey
}

func (s stolen) PublicKey() gossh.PublicKey { return s.pub }
func (s stolen) Sign(r io.Reader, data []byte) (*gossh.Signature, error) {
	return s.Signer.Sign(r, data)
}

func TestSSHAuthLimit(t *testing.T) {
	t.Parallel()
	mine := newSigner(t)
	setup := func(t *testing.T, anonymous bool) (func(...gossh.Signer) error, *forge.Forge) {
		var f *forge.Forge
		addr := startTestServer(t, func(s *Server) {
			f = s.F
			f.Cfg.AnonymousRead, f.Cfg.AllowRegistration, f.Cfg.AllowFirstAdmin = anonymous, false, true
			if _, err := f.Register(context.Background(), "alice", mine.PublicKey()); err != nil {
				t.Fatal(err)
			}
		})
		return func(keys ...gossh.Signer) error {
			c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{User: "git", Auth: []gossh.AuthMethod{gossh.PublicKeys(keys...)},
				HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
			if err == nil {
				c.Close()
			}
			return err
		}, f
	}
	// far more than the limit, which gets one back every two seconds
	const many = 60

	t.Run("logging in doesn't count", func(t *testing.T) {
		t.Parallel()
		login, _ := setup(t, false)
		other, another := newSigner(t), newSigner(t)
		for i := range many {
			if err := login(other, another, mine); err != nil {
				t.Fatalf("login %d: %v", i+1, err)
			}
		}
	})
	t.Run("unknown keys do", func(t *testing.T) {
		t.Parallel()
		login, f := setup(t, false)
		for range many {
			if login(newSigner(t)) == nil {
				t.Fatal("an unknown key got in")
			}
		}
		if n := f.SecurityMetrics().RateLimitHits["ssh-auth"]; n == 0 {
			t.Error("guessing isn't limited")
		}
		// also for registered keys: else one could find out which are. An
		// attempt can come back just in time, but not every time.
		in := 0
		for range 3 {
			for f.AllowAuthRequest("ssh-auth", "127.0.0.1") {
			}
			if login(mine) == nil {
				in++
			}
		}
		if in == 3 {
			t.Error("a registered key shows through the limit")
		}
	})
	t.Run("offering somebody's public key does", func(t *testing.T) {
		t.Parallel()
		login, f := setup(t, false)
		for range many {
			if login(stolen{newSigner(t), mine.PublicKey()}) == nil {
				t.Fatal("got in without the private key")
			}
		}
		if n := f.SecurityMetrics().RateLimitHits["ssh-auth"]; n == 0 {
			t.Error("not limited")
		}
	})
	t.Run("anonymous logins do", func(t *testing.T) {
		t.Parallel()
		login, f := setup(t, true)
		for range many {
			_ = login(newSigner(t))
		}
		if n := f.SecurityMetrics().RateLimitHits["ssh-auth"]; n == 0 {
			t.Error("not limited")
		}
	})
}
