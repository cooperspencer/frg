package forge

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/rs/zerolog"
)

func TestSanitizeUsername(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   []string
		want string
	}{
		{[]string{"Alice.Smith"}, "alice.smith"},
		{[]string{"  Bob Jones! "}, "bob-jones"},
		{[]string{"api", "alice@example.com"}, "alice-example.com"},
		{[]string{"v2", "healthz", "readyz"}, "user"},
		{[]string{"repo.git"}, "repo"},
		{[]string{"notes.wiki"}, "notes"},
		{[]string{"---...---", "valid_user"}, "valid_user"},
		{[]string{""}, "user"},
	}
	for _, tc := range cases {
		if got := sanitizeUsername(tc.in...); got != tc.want {
			t.Errorf("sanitizeUsername(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOIDCJWKSRotationAndAlgs(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ec384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	var rotated atomic.Bool
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		var keys []map[string]any
		keys = append(keys, map[string]any{
			"kty": "RSA",
			"use": "sig",
			"kid": "rsa-old",
			"n":   base64.RawURLEncoding.EncodeToString(rsaKey.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.E)).Bytes()),
		})
		if rotated.Load() {
			rawPub, _ := ec384.PublicKey.Bytes()
			xb := rawPub[1 : 1+48]
			yb := rawPub[1+48:]
			keys = append(keys, map[string]any{
				"kty": "EC",
				"use": "sig",
				"kid": "ec-new",
				"crv": "P-384",
				"x":   base64.RawURLEncoding.EncodeToString(xb),
				"y":   base64.RawURLEncoding.EncodeToString(yb),
			})
		}
		json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	p := config.OIDCProvider{Name: "test", Issuer: srv.URL, ClientID: "cid"}
	doc := oidcDiscovery{Issuer: srv.URL, JWKSURI: srv.URL + "/jwks"}
	now := time.Now()
	claimsJSON, _ := json.Marshal(map[string]any{
		"iss":   srv.URL,
		"sub":   "sub-1",
		"aud":   []string{"cid", "other"},
		"azp":   "cid",
		"exp":   now.Add(5 * time.Minute).Unix(),
		"iat":   now.Unix(),
		"nonce": "nonce-123",
	})

	// RS512 with rsa-old populates JWKS cache
	hdr512, _ := json.Marshal(map[string]any{"alg": "RS512", "kid": "rsa-old"})
	in512 := base64.RawURLEncoding.EncodeToString(hdr512) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum512 := sha512.Sum512([]byte(in512))
	sig512, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA512, sum512[:])
	if err != nil {
		t.Fatal(err)
	}
	tok512 := in512 + "." + base64.RawURLEncoding.EncodeToString(sig512)
	if _, err := f.verifyIDToken(context.Background(), p, doc, tok512, "nonce-123"); err != nil {
		t.Fatalf("RS512 verification failed: %v", err)
	}
	if fetches.Load() != 1 {
		t.Fatalf("jwks fetches = %d, want 1", fetches.Load())
	}

	// Simulate key rotation after rate-limit window elapsed -> unknown kid triggers JWKS refresh
	rotated.Store(true)
	f.oidc.mu.Lock()
	f.oidc.jwks["test"].lastRefresh = time.Now().Add(-time.Minute)
	f.oidc.mu.Unlock()

	hdr384, _ := json.Marshal(map[string]any{"alg": "ES384", "kid": "ec-new"})
	in384 := base64.RawURLEncoding.EncodeToString(hdr384) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum384 := sha512.Sum384([]byte(in384))
	r, s, err := ecdsa.Sign(rand.Reader, ec384, sum384[:])
	if err != nil {
		t.Fatal(err)
	}
	sig384 := make([]byte, 96)
	r.FillBytes(sig384[:48])
	s.FillBytes(sig384[48:])
	tok384 := in384 + "." + base64.RawURLEncoding.EncodeToString(sig384)

	if _, err := f.verifyIDToken(context.Background(), p, doc, tok384, "nonce-123"); err != nil {
		t.Fatalf("ES384 after JWKS rotation failed: %v", err)
	}
	if fetches.Load() != 2 {
		t.Fatalf("jwks fetches after rotation = %d, want 2", fetches.Load())
	}
}
