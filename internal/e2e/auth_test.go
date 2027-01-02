package e2e

import (
	"bufio"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"

	"github.com/cooperspencer/frg/internal/config"
)

// ------------------------------------------------------------------ mock OIDC IdP

type mockOIDC struct {
	t      *testing.T
	srv    *httptest.Server
	rsaKey *rsa.PrivateKey
	ecKey  *ecdsa.PrivateKey

	mu             sync.Mutex
	alg            string // "RS256", "ES256", "none", "HS256", "bad-sig"
	kid            string
	publishKeys    bool
	sub            string
	email          string
	name           string
	prefUser       string
	groups         []string
	overrideIss    string
	overrideAud    string
	overrideNonce  string
	expOffset      time.Duration
	codes          map[string]mockAuthCode
	jwksFetches    int
	lastSecretSent string
}

type mockAuthCode struct {
	nonce         string
	codeChallenge string
	redirectURI   string
	clientID      string
}

func newMockOIDC(t *testing.T) *mockOIDC {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	m := &mockOIDC{
		t:           t,
		rsaKey:      rsaKey,
		ecKey:       ecKey,
		alg:         "RS256",
		kid:         "rsa-1",
		publishKeys: true,
		sub:         "oidc-sub-alice",
		email:       "alice@example.com",
		name:        "Alice OIDC",
		prefUser:    "alice",
		expOffset:   5 * time.Minute,
		codes:       map[string]mockAuthCode{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", m.handleDiscovery)
	mux.HandleFunc("GET /jwks", m.handleJWKS)
	mux.HandleFunc("GET /authorize", m.handleAuthorize)
	mux.HandleFunc("POST /token", m.handleToken)
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockOIDC) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"issuer":                 m.srv.URL,
		"authorization_endpoint": m.srv.URL + "/authorize",
		"token_endpoint":         m.srv.URL + "/token",
		"jwks_uri":               m.srv.URL + "/jwks",
	})
}

func (m *mockOIDC) handleJWKS(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.jwksFetches++
	publish := m.publishKeys
	m.mu.Unlock()

	var keys []map[string]any
	if publish {
		keys = append(keys, map[string]any{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": "rsa-1",
			"n":   base64.RawURLEncoding.EncodeToString(m.rsaKey.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(m.rsaKey.E)).Bytes()),
		})
		rawPub, _ := m.ecKey.PublicKey.Bytes()
		xBytes := rawPub[1 : 1+32]
		yBytes := rawPub[1+32:]
		keys = append(keys, map[string]any{
			"kty": "EC",
			"use": "sig",
			"alg": "ES256",
			"kid": "ec-1",
			"crv": "P-256",
			"x":   base64.RawURLEncoding.EncodeToString(xBytes),
			"y":   base64.RawURLEncoding.EncodeToString(yBytes),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"keys": keys})
}

func (m *mockOIDC) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "bad authorize request", http.StatusBadRequest)
		return
	}
	codeBytes := make([]byte, 16)
	rand.Read(codeBytes)
	code := base64.RawURLEncoding.EncodeToString(codeBytes)
	m.mu.Lock()
	m.codes[code] = mockAuthCode{
		nonce:         q.Get("nonce"),
		codeChallenge: q.Get("code_challenge"),
		redirectURI:   q.Get("redirect_uri"),
		clientID:      q.Get("client_id"),
	}
	m.mu.Unlock()

	cb, _ := url.Parse(q.Get("redirect_uri"))
	cbQ := cb.Query()
	cbQ.Set("code", code)
	cbQ.Set("state", q.Get("state"))
	cb.RawQuery = cbQ.Encode()
	http.Redirect(w, r, cb.String(), http.StatusFound)
}

func (m *mockOIDC) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	code := r.PostFormValue("code")
	verifier := r.PostFormValue("code_verifier")
	m.mu.Lock()
	entry, ok := m.codes[code]
	delete(m.codes, code)
	m.lastSecretSent = r.PostFormValue("client_secret")
	alg := m.alg
	kid := m.kid
	sub := m.sub
	email := m.email
	name := m.name
	pref := m.prefUser
	groups := append([]string(nil), m.groups...)
	iss := m.overrideIss
	aud := m.overrideAud
	nonce := m.overrideNonce
	expOff := m.expOffset
	m.mu.Unlock()

	if !ok {
		http.Error(w, "unknown code", http.StatusBadRequest)
		return
	}
	// Verify PKCE S256 challenge
	sum := sha256.Sum256([]byte(verifier))
	if got := base64.RawURLEncoding.EncodeToString(sum[:]); got != entry.codeChallenge {
		http.Error(w, "pkce mismatch", http.StatusBadRequest)
		return
	}
	if iss == "" {
		iss = m.srv.URL
	}
	if aud == "" {
		aud = entry.clientID
	}
	if nonce == "" {
		nonce = entry.nonce
	}
	now := time.Now()
	claims := map[string]any{
		"iss":                iss,
		"sub":                sub,
		"aud":                aud,
		"exp":                now.Add(expOff).Unix(),
		"iat":                now.Unix(),
		"nonce":              nonce,
		"email":              email,
		"email_verified":     true,
		"name":               name,
		"preferred_username": pref,
	}
	if groups != nil {
		claims["groups"] = groups
	}

	idToken := m.signJWT(alg, kid, claims)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"access_token": "mock-access-token",
		"token_type":   "Bearer",
		"id_token":     idToken,
	})
}

func (m *mockOIDC) signJWT(alg, kid string, claims map[string]any) string {
	hdrAlg := alg
	if alg == "bad-sig" {
		hdrAlg = "RS256"
	}
	hdr := map[string]any{"typ": "JWT", "alg": hdrAlg}
	if kid != "" {
		hdr["kid"] = kid
	}
	hb, _ := json.Marshal(hdr)
	pb, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(pb)

	var sig []byte
	switch alg {
	case "RS256":
		h := sha256.Sum256([]byte(signingInput))
		sig, _ = rsa.SignPKCS1v15(rand.Reader, m.rsaKey, crypto.SHA256, h[:])
	case "ES256":
		h := sha256.Sum256([]byte(signingInput))
		r, s, _ := ecdsa.Sign(rand.Reader, m.ecKey, h[:])
		sig = make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
	case "none":
		sig = nil
	case "HS256":
		mac := hmac.New(sha256.New, []byte("client-secret"))
		mac.Write([]byte(signingInput))
		sig = mac.Sum(nil)
	case "bad-sig":
		otherKey, _ := rsa.GenerateKey(rand.Reader, 2048)
		h := sha256.Sum256([]byte(signingInput))
		sig, _ = rsa.SignPKCS1v15(rand.Reader, otherKey, crypto.SHA256, h[:])
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestWebOIDCLogin(t *testing.T) {
	t.Parallel()

	idp := newMockOIDC(t)
	e := webEnv(t, func(c *config.Config) {
		c.AnonymousRead = false
		c.Auth.OIDC = []config.OIDCProvider{{
			Name:         "sso",
			DisplayName:  "Company SSO",
			Issuer:       idp.srv.URL,
			AutoRegister: new(true),
			ClientID:     "frg-client",
			ClientSecret: "client-secret",
			AdminGroup:   "frg-admins",
		}}
	})
	ctx := context.Background()

	// Login page displays the OIDC sign-in button
	b := e.browser(t)
	code, body, _ := b.get("/-/login")
	if code != 200 || !strings.Contains(body, "Sign in with Company SSO") || !strings.Contains(body, "/-/auth/oidc/sso") {
		t.Fatalf("login page missing OIDC button: %d\n%s", code, body)
	}
	// Unknown provider returns 404
	if code, _, _ := b.get("/-/auth/oidc/unknown"); code != 404 {
		t.Errorf("unknown provider: %d, want 404", code)
	}

	// Full RS256 OIDC login with JIT provisioning + PKCE verification
	code, body, at := b.get("/-/auth/oidc/sso?next=/alice")
	if code != 200 || at != "/alice" {
		t.Fatalf("OIDC RS256 login: status=%d at=%s\n%s", code, at, body)
	}
	idp.mu.Lock()
	gotSecret := idp.lastSecretSent
	idp.mu.Unlock()
	if gotSecret != "client-secret" {
		t.Errorf("client_secret sent to token endpoint = %q, want client-secret", gotSecret)
	}
	alice, err := e.f.Store.UserByName(ctx, "alice")
	if err != nil || alice.Email != "alice@example.com" || alice.FullName != "Alice OIDC" || alice.IsAdmin {
		t.Fatalf("provisioned alice = %+v, err=%v", alice, err)
	}
	// Sessions page displays OIDC method
	if code, body, _ := b.get("/-/sessions"); code != 200 || !strings.Contains(body, "OIDC (sso)") {
		t.Errorf("sessions page: %d", code)
	}
	// Account page lists linked identity and refuses unlinking the only sign-in method
	if code, body, _ := b.get("/-/account"); code != 200 || !strings.Contains(body, "Company SSO") || !strings.Contains(body, "Only sign-in method") {
		t.Errorf("account page missing linked identity guard: %d", code)
	}
	exts, _ := e.f.Store.ExternalIdentities(ctx, alice.ID)
	if len(exts) != 1 || exts[0].Provider != "oidc:sso" || exts[0].Subject != "oidc-sub-alice" {
		t.Fatalf("external identities = %+v", exts)
	}
	if err := e.f.UnlinkExternalIdentity(ctx, alice, alice, exts[0].ID); err == nil {
		t.Error("expected error unlinking only sign-in method")
	}

	// Admin group sync: promote alice when in frg-admins, demote when removed
	idp.mu.Lock()
	idp.groups = []string{"frg-admins"}
	idp.mu.Unlock()
	if code, _, _ := e.browser(t).get("/-/auth/oidc/sso"); code != 200 {
		t.Fatalf("admin group login: %d", code)
	}
	if u, _ := e.f.Store.UserByID(ctx, alice.ID); !u.IsAdmin {
		t.Error("alice was not promoted to site admin via admin_group")
	}
	idp.mu.Lock()
	idp.groups = []string{"developers"}
	idp.mu.Unlock()
	if code, _, _ := e.browser(t).get("/-/auth/oidc/sso"); code != 200 {
		t.Fatalf("non-admin group login: %d", code)
	}
	if u, _ := e.f.Store.UserByID(ctx, alice.ID); u.IsAdmin {
		t.Error("alice was not demoted when removed from admin_group")
	}

	// ECDSA ES256 login + username collision handling ("alice" already exists -> "alice-2")
	idp.mu.Lock()
	idp.alg = "ES256"
	idp.kid = "ec-1"
	idp.sub = "oidc-sub-alice-2"
	idp.email = "alice2@example.com"
	idp.prefUser = "alice"
	idp.groups = nil
	idp.mu.Unlock()
	b2 := e.browser(t)
	if code, _, at := b2.get("/-/auth/oidc/sso"); code != 200 || at != "/" {
		t.Fatalf("OIDC ES256 login: %d at %s", code, at)
	}
	if u2, err := e.f.Store.UserByName(ctx, "alice-2"); err != nil || u2.Email != "alice2@example.com" {
		t.Fatalf("collision username: %+v, %v", u2, err)
	}

	// Security rejections: bad signature, alg: none, HS256, wrong iss, wrong aud, wrong nonce, expired exp
	for _, tc := range []struct {
		name  string
		setup func()
	}{
		{"bad signature", func() { idp.alg = "bad-sig"; idp.kid = "rsa-1" }},
		{"alg none", func() { idp.alg = "none"; idp.kid = "" }},
		{"HS256 symmetric", func() { idp.alg = "HS256"; idp.kid = "" }},
		{"wrong iss", func() { idp.alg = "RS256"; idp.kid = "rsa-1"; idp.overrideIss = "https://evil.example" }},
		{"wrong aud", func() { idp.alg = "RS256"; idp.kid = "rsa-1"; idp.overrideAud = "other-client" }},
		{"wrong nonce", func() { idp.alg = "RS256"; idp.kid = "rsa-1"; idp.overrideNonce = "tampered-nonce" }},
		{"expired token", func() { idp.alg = "RS256"; idp.kid = "rsa-1"; idp.expOffset = -5 * time.Minute }},
	} {
		idp.mu.Lock()
		idp.alg, idp.kid, idp.overrideIss, idp.overrideAud, idp.overrideNonce, idp.expOffset = "RS256", "rsa-1", "", "", "", 5*time.Minute
		idp.sub = "oidc-sub-evil-" + tc.name
		tc.setup()
		idp.mu.Unlock()

		code, body, _ := e.browser(t).get("/-/auth/oidc/sso")
		if code != 403 || !strings.Contains(body, "Sign in") {
			t.Errorf("%s: got status %d, want 403 on login page", tc.name, code)
		}
	}

	// Reset valid IdP settings
	idp.mu.Lock()
	idp.alg, idp.kid, idp.overrideIss, idp.overrideAud, idp.overrideNonce, idp.expOffset = "RS256", "rsa-1", "", "", "", 5*time.Minute
	idp.mu.Unlock()

	// Replay state check + OIDC Login CSRF check:
	// 1. A victim browser without the initiating state cookie MUST be rejected (Login CSRF blocked).
	// 2. The initiating browser with the state cookie succeeds once; replay fails.
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r1, err := noRedir.Get(e.srv.URL + "/-/auth/oidc/sso")
	if err != nil {
		t.Fatal(err)
	}
	stateCookies := r1.Cookies()
	r1.Body.Close()
	r2, err := noRedir.Get(r1.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	cbURL := r2.Header.Get("Location")
	idp.mu.Lock()
	idp.sub = "oidc-sub-replay"
	idp.prefUser = "replay"
	idp.mu.Unlock()
	// Cross-browser Login CSRF attempt (no state cookie) MUST return 403 and NOT consume state.
	rCSRF, err := noRedir.Get(cbURL)
	if err != nil {
		t.Fatal(err)
	}
	rCSRF.Body.Close()
	if rCSRF.StatusCode != http.StatusForbidden {
		t.Errorf("OIDC login CSRF without state cookie = %d, want 403", rCSRF.StatusCode)
	}
	req3, _ := http.NewRequest("GET", cbURL, nil)
	for _, ck := range stateCookies {
		req3.AddCookie(ck)
	}
	r3, err := noRedir.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	r3.Body.Close()
	if r3.StatusCode != http.StatusSeeOther {
		t.Fatalf("first callback = %d, want 303", r3.StatusCode)
	}
	req4, _ := http.NewRequest("GET", cbURL, nil)
	for _, ck := range stateCookies {
		req4.AddCookie(ck)
	}
	r4, err := noRedir.Do(req4)
	if err != nil {
		t.Fatal(err)
	}
	r4.Body.Close()
	if r4.StatusCode != http.StatusForbidden {
		t.Errorf("replayed callback = %d, want 403", r4.StatusCode)
	}

	// Account linking: admin links via POST /link (GET ?link=1 is refused), bob cannot hijack it, unlinking ends its session
	idp.mu.Lock()
	idp.sub = "oidc-sub-admin-link"
	idp.groups = []string{"frg-admins"}
	idp.email = "admin@corp.example"
	idp.prefUser = "admin-sso"
	idp.mu.Unlock()
	adminBrowser := e.signIn(t, e.admin)
	if code, _, _ := adminBrowser.get("/-/auth/oidc/sso?link=1"); code != http.StatusForbidden {
		t.Errorf("GET ?link=1 = %d, want 403", code)
	}
	if code, body, at := adminBrowser.post("/-/auth/oidc/sso/link"); code != 200 || at != "/-/account?saved" || !strings.Contains(body, "oidc-sub-admin-link") {
		t.Fatalf("account link: status=%d at=%s", code, at)
	}
	// Another user (bob) cannot link the same OIDC subject
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	bobBrowser := e.signIn(t, bob)
	if code, _, _ := bobBrowser.post("/-/auth/oidc/sso/link"); code != http.StatusConflict {
		t.Errorf("duplicate link by bob: status=%d, want 409", code)
	}
	// Signing in via OIDC lands in admin's account
	oidcAdminBrowser := e.browser(t)
	if code, body, _ := oidcAdminBrowser.get("/-/auth/oidc/sso?next=/-/account"); code != 200 || !strings.Contains(body, `value="admin"`) {
		t.Fatalf("linked OIDC sign-in: status=%d", code)
	}
	// Unlinking admin's OIDC identity succeeds (admin has SSH key) and invalidates oidcAdminBrowser's session!
	adminExts, _ := e.f.Store.ExternalIdentities(ctx, e.admin.ID)
	if len(adminExts) != 1 {
		t.Fatalf("admin identities = %+v", adminExts)
	}
	if code, _, _ := adminBrowser.post("/-/account", "do", "unlink", "id", fmt.Sprint(adminExts[0].ID)); code != 200 {
		t.Fatalf("unlink: %d", code)
	}
	if _, _, at := oidcAdminBrowser.get("/-/account"); !strings.HasPrefix(at, "/-/login") {
		t.Errorf("session survived unlinking its external identity: at %s", at)
	}

	// auto_register: false rejects unknown OIDC user
	noAuto := false
	e.f.Cfg.Auth.OIDC[0].AutoRegister = &noAuto
	idp.mu.Lock()
	idp.sub = "oidc-sub-stranger"
	idp.prefUser = "stranger"
	idp.mu.Unlock()
	if code, body, _ := e.browser(t).get("/-/auth/oidc/sso"); code != 403 || !strings.Contains(body, "disabled") {
		t.Errorf("auto_register=false: status=%d", code)
	}

	// Never strip the last site admin via admin_group sync
	idp.mu.Lock()
	idp.sub = "oidc-sub-last-admin"
	idp.groups = []string{"developers"} // not in frg-admins
	idp.mu.Unlock()
	if _, err := e.f.Store.LinkExternalIdentity(ctx, e.admin.ID, "oidc:sso", "oidc-sub-last-admin", "admin@example.com"); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := e.browser(t).get("/-/auth/oidc/sso"); code != 403 {
		t.Fatalf("login with stale admin privileges: %d", code)
	}
	if u, _ := e.f.Store.UserByID(ctx, e.admin.ID); !u.IsAdmin {
		t.Error("admin_group sync stripped the last site admin!")
	}
}

// ------------------------------------------------------------------ mock LDAPv3 server

type mockLDAPUser struct {
	DN       string
	UID      string
	Mail     string
	CN       string
	Password string
	MemberOf []string
}

type mockLDAPServer struct {
	t                  *testing.T
	ln                 net.Listener
	mu                 sync.Mutex
	serviceDN          string
	servicePW          string
	users              []mockLDAPUser
	sawEmptyUserBind   bool
	lastSearchValue    string
	lastRules          []string
	forceMultipleMatch bool
	failGroupSearch    bool
}

func newMockLDAPServer(t *testing.T, serviceDN, servicePW string, users []mockLDAPUser) *mockLDAPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &mockLDAPServer{
		t:         t,
		ln:        ln,
		serviceDN: serviceDN,
		servicePW: servicePW,
		users:     users,
	}
	go s.serve()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *mockLDAPServer) url() string { return "ldap://" + s.ln.Addr().String() }

func (s *mockLDAPServer) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(c)
	}
}

func mockSeq(children ...*ber.Packet) *ber.Packet {
	return mockGroup(ber.ClassUniversal, ber.TagSequence, children)
}

func mockSet(children ...*ber.Packet) *ber.Packet {
	return mockGroup(ber.ClassUniversal, ber.TagSet, children)
}

func mockApp(tag ber.Tag, children ...*ber.Packet) *ber.Packet {
	return mockGroup(ber.ClassApplication, tag, children)
}

func mockGroup(class ber.Class, tag ber.Tag, children []*ber.Packet) *ber.Packet {
	p := ber.Encode(class, ber.TypeConstructed, tag, nil, "")
	for _, c := range children {
		p.AppendChild(c)
	}
	return p
}

func mockStr(s string) *ber.Packet {
	return ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, s, "")
}

func mockInt(v int64) *ber.Packet {
	return ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, v, "")
}

func mockEnum(v int64) *ber.Packet {
	return ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, v, "")
}

func (s *mockLDAPServer) handleConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		msg, err := ber.ReadPacket(r)
		if err != nil {
			return
		}
		if len(msg.Children) < 2 {
			return
		}
		msgID, _ := msg.Children[0].Value.(int64)
		op := msg.Children[1]
		switch op.Tag {
		case 0: // BindRequest
			dn := op.Children[1].Data.String()
			pw := op.Children[2].Data.String()
			s.mu.Lock()
			if dn != s.serviceDN && pw == "" {
				s.sawEmptyUserBind = true
			}
			ok := (dn == s.serviceDN && pw == s.servicePW)
			if !ok {
				for _, u := range s.users {
					if u.DN == dn && u.Password == pw && pw != "" {
						ok = true
						break
					}
				}
			}
			s.mu.Unlock()
			code := int64(49)
			diag := "invalid credentials"
			if ok {
				code, diag = 0, ""
			}
			resp := mockSeq(mockInt(msgID), mockApp(1, mockEnum(code), mockStr(""), mockStr(diag)))
			c.Write(resp.Bytes())

		case 3: // SearchRequest
			flt := op.Children[6]
			// Expect equalityMatch [3] (or inside AND [0])
			uidVal := extractEqFilter(flt, "uid")
			s.mu.Lock()
			if s.failGroupSearch && uidVal == "" {
				s.mu.Unlock()
				return
			}
			s.lastSearchValue, s.lastRules = uidVal, matchingRules(flt)
			multi := s.forceMultipleMatch
			var matched []mockLDAPUser
			for _, u := range s.users {
				if multi || u.UID == uidVal {
					matched = append(matched, u)
				}
			}
			s.mu.Unlock()
			for _, u := range matched {
				attrs := []*ber.Packet{
					mockSeq(mockStr("uid"), mockSet(mockStr(u.UID))),
					mockSeq(mockStr("mail"), mockSet(mockStr(u.Mail))),
					mockSeq(mockStr("cn"), mockSet(mockStr(u.CN))),
				}
				if len(u.MemberOf) > 0 {
					var mvals []*ber.Packet
					for _, g := range u.MemberOf {
						mvals = append(mvals, mockStr(g))
					}
					attrs = append(attrs, mockSeq(mockStr("memberOf"), mockSet(mvals...)))
				}
				entry := mockSeq(mockInt(msgID), mockApp(4, mockStr(u.DN), mockSeq(attrs...)))
				c.Write(entry.Bytes())
			}
			done := mockSeq(mockInt(msgID), mockApp(5, mockEnum(0), mockStr(""), mockStr("")))
			c.Write(done.Bytes())

		case 2: // UnbindRequest
			return
		}
	}
}

func extractEqFilter(flt *ber.Packet, wantAttr string) string {
	if flt.ClassType != ber.ClassContext {
		return ""
	}
	switch flt.Tag {
	case 3: // equalityMatch
		if len(flt.Children) == 2 && strings.EqualFold(flt.Children[0].Data.String(), wantAttr) {
			return flt.Children[1].Data.String()
		}
	case 0, 1: // and, or
		for _, c := range flt.Children {
			if v := extractEqFilter(c, wantAttr); v != "" {
				return v
			}
		}
	}
	return ""
}

// matchingRules lists the extensibleMatch parts of a filter as attribute:rule:=value.
func matchingRules(flt *ber.Packet) (rules []string) {
	if flt.ClassType != ber.ClassContext {
		return nil
	}
	switch flt.Tag {
	case 9:
		part := map[ber.Tag]string{}
		for _, c := range flt.Children {
			part[c.Tag] = c.Data.String()
		}
		return []string{part[2] + ":" + part[1] + ":=" + part[3]}
	case 0, 1, 2: // and, or, not
		for _, c := range flt.Children {
			rules = append(rules, matchingRules(c)...)
		}
	}
	return rules
}

// TestWebLDAPActiveDirectory: filters with matching rules, as Active Directory
// needs for nested groups and disabled accounts, and names with a comma, which
// servers escape in different ways.
func TestWebLDAPActiveDirectory(t *testing.T) {
	t.Parallel()
	dir := newMockLDAPServer(t, "cn=bind,dc=example,dc=com", "bind-secret", []mockLDAPUser{{
		DN: `CN=Doe\2C Jane,OU=People,DC=example,DC=com`, UID: "jane", Mail: "jane@example.com", CN: "Doe, Jane", Password: "jane-password",
		MemberOf: []string{"CN=devs,DC=example,DC=com", `CN=Admins\2C frg,OU=Groups,DC=example,DC=com`},
	}})
	e := webEnv(t, func(c *config.Config) {
		c.Auth.LDAP = config.LDAPConfig{
			Enabled: true, URL: dir.url(), AutoRegister: new(true), BindDN: "cn=bind,dc=example,dc=com", BindPassword: "bind-secret",
			UserBaseDN:   "dc=example,dc=com",
			UserFilter:   "(&(uid=%s)(memberOf:1.2.840.113556.1.4.1941:=cn=devs,dc=example,dc=com)(!(userAccountControl:1.2.840.113556.1.4.803:=2)))",
			AdminGroupDN: `cn=admins\, frg, ou=groups, dc=example, dc=com`,
		}
	})
	if code, _, _ := e.browser(t).post("/-/login", "do", "ldap", "username", "jane", "password", "jane-password"); code != 200 {
		t.Fatalf("login: %d", code)
	}
	dir.mu.Lock()
	rules := dir.lastRules
	dir.mu.Unlock()
	if want := []string{"memberOf:1.2.840.113556.1.4.1941:=cn=devs,dc=example,dc=com", "userAccountControl:1.2.840.113556.1.4.803:=2"}; !slices.Equal(rules, want) {
		t.Errorf("the directory got the rules %q, want %q", rules, want)
	}
	jane, err := e.f.Store.UserByName(context.Background(), "jane")
	if err != nil || !jane.IsAdmin {
		t.Fatalf("jane isn't an admin: %+v %v", jane, err)
	}
	// the name of the account in the directory is kept as the server wrote it
	if ids, _ := e.f.Store.ExternalIdentities(context.Background(), jane.ID); len(ids) != 1 || ids[0].Subject != `CN=Doe\2C Jane,OU=People,DC=example,DC=com` {
		t.Errorf("identity: %+v", ids)
	}
}

func TestWebLDAPLogin(t *testing.T) {
	t.Parallel()

	// Disabled by default: login page has no LDAP form, POST do=ldap returns 404
	eOff := webEnv(t, nil)
	bOff := eOff.browser(t)
	if code, body, _ := bOff.get("/-/login"); code != 200 || strings.Contains(body, "Sign in with LDAP") {
		t.Fatalf("disabled LDAP showed on login page: %d", code)
	}
	if code, _, _ := bOff.post("/-/login", "do", "ldap", "username", "alice", "password", "secret"); code != 404 {
		t.Errorf("disabled LDAP POST: %d, want 404", code)
	}

	// Start mock LDAPv3 server
	adminGroup := "cn=frg-admins,ou=groups,dc=example,dc=com"
	dir := newMockLDAPServer(t, "cn=bind,dc=example,dc=com", "bind-secret", []mockLDAPUser{
		{
			DN:       "uid=alice,ou=people,dc=example,dc=com",
			UID:      "alice",
			Mail:     "alice@example.com",
			CN:       "Alice Directory",
			Password: "correct-horse-battery-staple",
			MemberOf: []string{"cn=devs,ou=groups,dc=example,dc=com"},
		},
		{
			DN:       "uid=carol,ou=people,dc=example,dc=com",
			UID:      "carol",
			Mail:     "carol@example.com",
			CN:       "Carol Admin",
			Password: "carol-password",
			MemberOf: []string{adminGroup},
		},
	})

	e := webEnv(t, func(c *config.Config) {
		c.AnonymousRead = false
		c.Auth.LDAP = config.LDAPConfig{
			Enabled:      true,
			URL:          dir.url(),
			AutoRegister: new(true),
			BindDN:       "cn=bind,dc=example,dc=com",
			BindPassword: "bind-secret",
			UserBaseDN:   "ou=people,dc=example,dc=com",
			UserFilter:   "(&(objectClass=person)(uid=%s))",
			AdminGroupDN: adminGroup,
		}
	})
	ctx := context.Background()

	// Login page shows LDAP form
	b := e.browser(t)
	if code, body, _ := b.get("/-/login"); code != 200 || !strings.Contains(body, "Sign in with LDAP") {
		t.Fatalf("login page missing LDAP form: %d", code)
	}

	// Empty password must be rejected BEFORE any user bind
	if code, _, _ := b.post("/-/login", "do", "ldap", "username", "alice", "password", ""); code != 403 {
		t.Errorf("empty password: %d, want 403", code)
	}
	dir.mu.Lock()
	sawEmpty := dir.sawEmptyUserBind
	dir.mu.Unlock()
	if sawEmpty {
		t.Fatal("empty password triggered an LDAP bind attempt!")
	}

	// Wrong password rejected
	if code, body, _ := b.post("/-/login", "do", "ldap", "username", "alice", "password", "wrong"); code != 403 || !strings.Contains(body, "Invalid username or password") {
		t.Errorf("wrong password: %d", code)
	}

	// LDAP filter injection payload must be escaped literally and NOT match alice
	inj := "*)(uid=*))(|(uid=*"
	if code, _, _ := b.post("/-/login", "do", "ldap", "username", inj, "password", "correct-horse-battery-staple"); code != 403 {
		t.Errorf("injection payload accepted: %d, want 403", code)
	}
	dir.mu.Lock()
	gotSearch := dir.lastSearchValue
	dir.mu.Unlock()
	if gotSearch != inj {
		t.Errorf("escaped filter did not preserve literal value: got %q, want %q", gotSearch, inj)
	}

	// Valid LDAP login provisions user + external_identities(provider="ldap", subject=dn)
	if code, _, at := b.post("/-/login", "do", "ldap", "username", "alice", "password", "correct-horse-battery-staple", "next", "/alice"); code != 200 || at != "/alice" {
		t.Fatalf("valid LDAP login: %d at %s", code, at)
	}
	alice, err := e.f.Store.UserByName(ctx, "alice")
	if err != nil || alice.Email != "alice@example.com" || alice.FullName != "Alice Directory" || alice.IsAdmin {
		t.Fatalf("provisioned LDAP alice: %+v, err=%v", alice, err)
	}
	exts, _ := e.f.Store.ExternalIdentities(ctx, alice.ID)
	if len(exts) != 1 || exts[0].Provider != "ldap" || exts[0].Subject != "uid=alice,ou=people,dc=example,dc=com" {
		t.Fatalf("LDAP external identity: %+v", exts)
	}
	if code, body, _ := b.get("/-/sessions"); code != 200 || !strings.Contains(body, "with LDAP") {
		t.Errorf("sessions page missing LDAP: %d", code)
	}

	// Admin group DN grants site admin to carol
	bc := e.browser(t)
	if code, _, _ := bc.post("/-/login", "do", "ldap", "username", "carol", "password", "carol-password"); code != 200 {
		t.Fatalf("carol LDAP login: %d", code)
	}
	if carol, err := e.f.Store.UserByName(ctx, "carol"); err != nil || !carol.IsAdmin {
		t.Fatalf("carol should be site admin: %+v, err=%v", carol, err)
	}

	// A directory error must not grant a new session with stale administrator rights.
	dir.mu.Lock()
	dir.users[1].MemberOf = nil
	dir.failGroupSearch = true
	dir.mu.Unlock()
	if code, _, _ := e.browser(t).post("/-/login", "do", "ldap", "username", "carol", "password", "carol-password"); code != 403 {
		t.Fatalf("LDAP group lookup failure: %d", code)
	}
	dir.mu.Lock()
	dir.users[1].MemberOf = []string{adminGroup}
	dir.failGroupSearch = false
	dir.mu.Unlock()

	// Multiple search matches must be rejected
	dir.mu.Lock()
	dir.forceMultipleMatch = true
	dir.mu.Unlock()
	if code, _, _ := e.browser(t).post("/-/login", "do", "ldap", "username", "alice", "password", "correct-horse-battery-staple"); code != 403 {
		t.Errorf("multiple LDAP matches accepted: %d, want 403", code)
	}
	dir.mu.Lock()
	dir.forceMultipleMatch = false
	dir.mu.Unlock()

	// HTTP Basic Auth fallback works for LDAP users when LDAP is enabled, without weakening token auth
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/user", nil)
	req.SetBasicAuth("alice", "correct-horse-battery-staple")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var who map[string]any
	json.NewDecoder(resp.Body).Decode(&who)
	resp.Body.Close()
	if resp.StatusCode != 200 || who["name"] != "alice" {
		t.Fatalf("HTTP Basic LDAP auth: %d %+v", resp.StatusCode, who)
	}

	// Wrong Basic Auth password returns 401
	reqBad, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/user", nil)
	reqBad.SetBasicAuth("alice", "wrong")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != 401 {
		t.Errorf("HTTP Basic bad LDAP password: %d, want 401", respBad.StatusCode)
	}

	// Existing Bearer token auth continues to work unchanged
	var adminInfo map[string]any
	if code := e.api("GET", "/api/v1/user", nil, &adminInfo); code != 200 || adminInfo["name"] != "admin" {
		t.Fatalf("Bearer token auth: %d %+v", code, adminInfo)
	}
}
