package forge

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
)

// ldapMsg is a short LDAPMessage: the operation with its content.
func ldapMsg(id, op byte, content string) string {
	body := string([]byte{2, 1, id, op, byte(len(content))}) + content
	return string([]byte{0x30, byte(len(body))}) + body
}

const ldapOK = "\x0a\x01\x00\x04\x00\x04\x00" // success, no DN, no message

// ldapListen gives the connections of a listener to serve, one at a time.
func ldapListen(t *testing.T, serve func(net.Conn)) (addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			serve(c)
			c.Close()
		}
	}()
	return ln.Addr().String()
}

// readLDAP reads one short message and returns its id.
func readLDAP(r *bufio.Reader) (id byte, err error) {
	h := make([]byte, 2)
	if _, err := io.ReadFull(r, h); err != nil {
		return 0, err
	}
	b := make([]byte, h[1])
	if _, err := io.ReadFull(r, b); err != nil {
		return 0, err
	}
	return b[2], nil
}

// TestLDAPTLS: over ldaps and StartTLS, the certificate is checked before a
// password is sent, and nothing goes on without encryption.
func TestLDAPTLS(t *testing.T) {
	web := httptest.NewTLSServer(nil) // for its certificate, for 127.0.0.1
	defer web.Close()
	roots := x509.NewCertPool()
	roots.AddCert(web.Certificate())
	serverTLS := &tls.Config{Certificates: web.TLS.Certificates}

	bind := func(c net.Conn) {
		r := bufio.NewReader(c)
		if id, err := readLDAP(r); err == nil {
			io.WriteString(c, ldapMsg(id, 0x61, ldapOK))
		}
	}
	ldaps := ldapListen(t, func(c net.Conn) { bind(tls.Server(c, serverTLS)) })
	starttls := ldapListen(t, func(c net.Conn) {
		if id, err := readLDAP(bufio.NewReader(c)); err == nil {
			io.WriteString(c, ldapMsg(id, 0x78, ldapOK))
			bind(tls.Server(c, serverTLS))
		}
	})
	refuses := ldapListen(t, func(c net.Conn) {
		if id, err := readLDAP(bufio.NewReader(c)); err == nil {
			io.WriteString(c, ldapMsg(id, 0x78, "\x0a\x01\x02\x04\x00\x04\x00"))
		}
	})
	for _, c := range []struct {
		name, url string
		startTLS  bool
		cfg       *tls.Config
		ok        bool
	}{
		{"ldaps", "ldaps://" + ldaps, false, &tls.Config{RootCAs: roots}, true},
		{"ldaps, unknown certificate", "ldaps://" + ldaps, false, &tls.Config{}, false},
		{"ldaps, check off", "ldaps://" + ldaps, false, &tls.Config{InsecureSkipVerify: true}, true},
		{"starttls", "ldap://" + starttls, true, &tls.Config{RootCAs: roots}, true},
		{"starttls, unknown certificate", "ldap://" + starttls, true, &tls.Config{}, false},
		{"starttls refused", "ldap://" + refuses, true, &tls.Config{RootCAs: roots}, false},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		conn, err := dialLDAP(ctx, c.url, c.startTLS, c.cfg)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
		if err == nil {
			if _, on := conn.TLSConnectionState(); !on {
				t.Errorf("%s: not encrypted", c.name)
			}
			if err := conn.Bind("cn=a", "secret"); err != nil {
				t.Errorf("%s: bind: %v", c.name, err)
			}
			conn.Close()
		}
		cancel()
	}
}

// TestLDAPLimits: a directory can neither keep a login waiting nor fill the memory.
func TestLDAPLimits(t *testing.T) {
	search := func(addr string, timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		conn, err := dialLDAP(ctx, "ldap://"+addr, false, &tls.Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, err = ldapSearch(conn, "dc=x", ldap.ScopeWholeSubtree, 2, "(uid=a)")
		return err
	}
	silent := ldapListen(t, func(c net.Conn) { io.Copy(io.Discard, c) })
	start := time.Now()
	if err := search(silent, 300*time.Millisecond); err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("silent: %v after %s", err, time.Since(start))
	}

	sent := make(chan int, 1)
	flood := ldapListen(t, func(c net.Conn) {
		id, _ := readLDAP(bufio.NewReader(c))
		msg, n := strings.Repeat(ldapMsg(id, 0x73, "\x04\x06ldap:/"), 1000), 0 // references: they aren't entries
		for n < 100<<20 {
			m, err := io.WriteString(c, msg)
			if n += m; err != nil {
				break
			}
		}
		sent <- n
	})
	if err := search(flood, 20*time.Second); err == nil {
		t.Error("flood: no error")
	}
	if n := <-sent; n >= 100<<20 {
		t.Errorf("the directory could send %d MB", n>>20)
	}

	many := ldapListen(t, func(c net.Conn) {
		id, _ := readLDAP(bufio.NewReader(c))
		io.WriteString(c, strings.Repeat(ldapMsg(id, 0x64, "\x04\x04cn=a\x30\x00"), 3)+ldapMsg(id, 0x65, ldapOK))
		io.Copy(io.Discard, c)
	})
	if err := search(many, 5*time.Second); err != ldap.ErrSizeLimitExceeded {
		t.Errorf("3 entries for a limit of 2: %v", err)
	}
}

func TestSameLDAPDN(t *testing.T) {
	const group = `cn=Admins\, frg,ou=Groups,dc=example,dc=com`
	for dn, want := range map[string]bool{
		group: true,
		`CN=admins\2C FRG, OU=groups, DC=example, DC=com`:    true,
		`cn=Admins,cn=frg,ou=Groups,dc=example,dc=com`:       false,
		`cn=Admins\, frg,dc=example,dc=com`:                  false,
		`cn=x,cn=Admins\, frg,ou=Groups,dc=example,dc=com`:   false,
		`cn=Admins\, frg,ou=Groups,dc=example,dc=com,dc=org`: false,
		"": false, "no name": false,
	} {
		if got := sameLDAPDN(dn, group); got != want {
			t.Errorf("%q: %v, want %v", dn, got, want)
		}
	}
	if !sameLDAPDN("No name", "no name") {
		t.Error("the same text isn't the same name")
	}
}
