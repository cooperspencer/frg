package ldap

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

func TestEscapeFilter(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"alice", "alice"},
		{"alice.smith@example.com", "alice.smith@example.com"},
		{"*)(uid=*))(|(uid=*", `\2a\29\28uid=\2a\29\29\28|\28uid=\2a`},
		{"a\\b(c)d*e\x00f", `a\5cb\28c\29d\2ae\00f`},
		{"line\r\nbreak", `line\0d\0abreak`},
	}
	for _, tc := range cases {
		if got := EscapeFilter(tc.in); got != tc.want {
			t.Errorf("EscapeFilter(%q) = %q, want %q", tc.in, got, tc.want)
		}
		// Ensure the escaped value parses as a single equalityMatch whose decoded
		// assertion value equals the original literal input.
		flt, err := ParseFilter("(uid=" + EscapeFilter(tc.in) + ")")
		if err != nil {
			t.Fatalf("ParseFilter for %q failed: %v", tc.in, err)
		}
		if flt.Class != classContext || flt.Tag != 3 || len(flt.Children) != 2 {
			t.Fatalf("expected equalityMatch [3] for %q, got tag=%d children=%d", tc.in, flt.Tag, len(flt.Children))
		}
		if gotVal := string(flt.Children[1].Value); gotVal != tc.in {
			t.Errorf("round-trip value = %q, want %q", gotVal, tc.in)
		}
	}
}

func TestParseFilterComplex(t *testing.T) {
	for _, f := range []string{
		"(uid=alice)",
		"(&(objectClass=person)(uid=alice))",
		"(|(uid=alice)(mail=alice@example.com))",
		"(!(disabled=true))",
		"(mail=*)",
		"(cn=Alice*Smith)",
		"(uidNumber>=1000)",
		"(uidNumber<=2000)",
		"(cn~=Alis)",
	} {
		pkt, err := ParseFilter(f)
		if err != nil {
			t.Errorf("ParseFilter(%q): %v", f, err)
			continue
		}
		// Ensure BER round-trip succeeds
		got, err := ReadPacket(bytes.NewReader(pkt.Bytes()))
		if err != nil {
			t.Errorf("ReadPacket(%q): %v", f, err)
		}
		if got.Tag != pkt.Tag || got.Class != pkt.Class {
			t.Errorf("round-trip mismatch for %q", f)
		}
	}
	for _, bad := range []string{"", "uid=alice", "(uid=alice", "(uid=a(b))", "(&)", "(uid=\\zz)"} {
		if _, err := ParseFilter(bad); err == nil {
			t.Errorf("expected error for bad filter %q", bad)
		}
	}
}

func TestBERIntAndLength(t *testing.T) {
	for _, v := range []int64{0, 1, 127, 128, 255, 256, 65535, 1 << 20, -1, -128, -129} {
		b := berInt(v)
		got, err := decodeInt(b)
		if err != nil || got != v {
			t.Errorf("berInt(%d) -> %x -> %d, %v", v, b, got, err)
		}
	}
	// Long-form length (> 127 bytes)
	big := strings.Repeat("x", 300)
	pkt := pktString(big)
	got, err := ReadPacket(bytes.NewReader(pkt.Bytes()))
	if err != nil || string(got.Value) != big {
		t.Fatalf("long octet string round-trip failed: err=%v len=%d", err, len(got.Value))
	}
}

func TestClientBindAndSearch(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					msg, err := ReadPacket(r)
					if err != nil {
						return
					}
					msgID, _ := decodeInt(msg.Children[0].Value)
					op := msg.Children[1]
					switch op.Tag {
					case opBindRequest:
						dn := string(op.Children[1].Value)
						pw := string(op.Children[2].Value)
						code := int64(ResultInvalidCredentials)
						diag := "bad password"
						if (dn == "cn=bind,dc=example,dc=com" && pw == "svcpass") ||
							(dn == "uid=alice,ou=users,dc=example,dc=com" && pw == "secret") {
							code, diag = ResultSuccess, ""
						}
						resp := pktSeq(pktInt(msgID), pktApp(opBindResponse, true, pktEnum(code), pktString(""), pktString(diag)))
						c.Write(resp.Bytes())
					case opSearchRequest:
						// Extract equalityMatch value from filter
						flt := op.Children[6]
						var want string
						if flt.Class == classContext && flt.Tag == 3 && len(flt.Children) == 2 {
							want = string(flt.Children[1].Value)
						}
						if want == "alice" {
							entry := pktSeq(pktInt(msgID), pktApp(opSearchResultEntry, true,
								pktString("uid=alice,ou=users,dc=example,dc=com"),
								pktSeq(
									pktSeq(pktString("uid"), &Packet{Class: classUniversal, Constructed: true, Tag: tagSet, Children: []*Packet{pktString("alice")}}),
									pktSeq(pktString("mail"), &Packet{Class: classUniversal, Constructed: true, Tag: tagSet, Children: []*Packet{pktString("alice@example.com")}}),
									pktSeq(pktString("cn"), &Packet{Class: classUniversal, Constructed: true, Tag: tagSet, Children: []*Packet{pktString("Alice Example")}}),
								),
							))
							c.Write(entry.Bytes())
						}
						done := pktSeq(pktInt(msgID), pktApp(opSearchResultDone, true, pktEnum(ResultSuccess), pktString(""), pktString("")))
						c.Write(done.Bytes())
					case opUnbindRequest:
						return
					}
				}
			}(conn)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, err := Dial(ctx, "ldap://"+ln.Addr().String(), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if err := c.Bind("cn=bind,dc=example,dc=com", "svcpass"); err != nil {
		t.Fatalf("service bind: %v", err)
	}
	entries, err := c.Search("ou=users,dc=example,dc=com", "(uid="+EscapeFilter("alice")+")", []string{"uid", "mail", "cn"}, 2, 5)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(entries) != 1 || entries[0].DN != "uid=alice,ou=users,dc=example,dc=com" || entries[0].First("mail") != "alice@example.com" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	if err := c.Bind(entries[0].DN, "wrong"); err == nil {
		t.Fatal("expected error for wrong password")
	} else {
		var rerr *ResultError
		if !errors.As(err, &rerr) || rerr.Code != ResultInvalidCredentials {
			t.Errorf("unexpected error: %v", err)
		}
	}
	if err := c.Bind(entries[0].DN, "secret"); err != nil {
		t.Fatalf("user bind: %v", err)
	}
}

func testSelfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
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
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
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
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func TestClientStartTLSAndLDAPS(t *testing.T) {
	srvCert, pool := testSelfSignedCert(t)
	srvTLS := &tls.Config{Certificates: []tls.Certificate{srvCert}}

	// StartTLS server
	lnStart, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lnStart.Close()
	go func() {
		conn, err := lnStart.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		msg, err := ReadPacket(r)
		if err != nil {
			return
		}
		msgID, _ := decodeInt(msg.Children[0].Value)
		op := msg.Children[1]
		if op.Tag != opExtendedRequest || string(op.Children[0].Value) != startTLSOID {
			return
		}
		resp := pktSeq(pktInt(msgID), pktApp(opExtendedResponse, true, pktEnum(ResultSuccess), pktString(""), pktString("")))
		conn.Write(resp.Bytes())

		tc := tls.Server(conn, srvTLS)
		if err := tc.Handshake(); err != nil {
			return
		}
		tr := bufio.NewReader(tc)
		bindMsg, err := ReadPacket(tr)
		if err != nil {
			return
		}
		bindID, _ := decodeInt(bindMsg.Children[0].Value)
		bindResp := pktSeq(pktInt(bindID), pktApp(opBindResponse, true, pktEnum(ResultSuccess), pktString(""), pktString("")))
		tc.Write(bindResp.Bytes())
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, err := Dial(ctx, "ldap://"+lnStart.Addr().String(), true, &tls.Config{RootCAs: pool})
	if err != nil {
		t.Fatalf("StartTLS dial: %v", err)
	}
	if err := c.Bind("uid=alice,dc=example,dc=com", "pw"); err != nil {
		t.Fatalf("StartTLS bind: %v", err)
	}
	c.Close()

	// LDAPS server
	lnTLS, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer lnTLS.Close()
	go func() {
		conn, err := lnTLS.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		bindMsg, err := ReadPacket(r)
		if err != nil {
			return
		}
		bindID, _ := decodeInt(bindMsg.Children[0].Value)
		bindResp := pktSeq(pktInt(bindID), pktApp(opBindResponse, true, pktEnum(ResultSuccess), pktString(""), pktString("")))
		conn.Write(bindResp.Bytes())
	}()

	c2, err := Dial(ctx, "ldaps://"+lnTLS.Addr().String(), false, &tls.Config{RootCAs: pool})
	if err != nil {
		t.Fatalf("LDAPS dial: %v", err)
	}
	if err := c2.Bind("uid=alice,dc=example,dc=com", "pw"); err != nil {
		t.Fatalf("LDAPS bind: %v", err)
	}
	c2.Close()
}
