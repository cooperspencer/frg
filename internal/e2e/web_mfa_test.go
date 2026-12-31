package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/fxamacker/cbor/v2"
)

// ---------------------------------------------------------------- a security key in software

type passkey struct {
	key    *ecdsa.PrivateKey
	id     []byte
	handle []byte
	origin string
	rp     string
	count  uint32
	flags  byte // user present 1, user verified 4
}

func newPasskey(origin string) *passkey {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	id := make([]byte, 32)
	rand.Read(id)
	return &passkey{key: k, id: id, origin: origin, rp: "localhost", flags: 5}
}

var b64u = base64.RawURLEncoding

func (p *passkey) clientData(typ, challenge string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": p.origin, "crossOrigin": false})
	return b
}

func (p *passkey) authData(extra byte) []byte {
	p.count++
	h := sha256.Sum256([]byte(p.rp))
	return binary.BigEndian.AppendUint32(append(h[:], p.flags|extra), p.count)
}

func (p *passkey) answer(response map[string]any) string {
	b, _ := json.Marshal(map[string]any{"id": b64u.EncodeToString(p.id), "rawId": b64u.EncodeToString(p.id), "type": "public-key",
		"response": response, "clientExtensionResults": map[string]any{}})
	return string(b)
}

func (p *passkey) create(t *testing.T, options map[string]any) string {
	t.Helper()
	user := options["user"].(map[string]any)
	p.handle, _ = b64u.DecodeString(user["id"].(string))
	pub, err := p.key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: pub[1:33], -3: pub[33:]})
	if err != nil {
		t.Fatal(err)
	}
	ad := append(p.authData(0x40), make([]byte, 16)...)
	ad = append(binary.BigEndian.AppendUint16(ad, uint16(len(p.id))), p.id...)
	att, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": append(ad, cose...)})
	if err != nil {
		t.Fatal(err)
	}
	return p.answer(map[string]any{"clientDataJSON": b64u.EncodeToString(p.clientData("webauthn.create", options["challenge"].(string))),
		"attestationObject": b64u.EncodeToString(att), "transports": []string{"internal"}})
}

func (p *passkey) get(t *testing.T, options map[string]any) string {
	t.Helper()
	cd, ad := p.clientData("webauthn.get", options["challenge"].(string)), p.authData(0)
	ch := sha256.Sum256(cd)
	sum := sha256.Sum256(append(bytes.Clone(ad), ch[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return p.answer(map[string]any{"clientDataJSON": b64u.EncodeToString(cd), "authenticatorData": b64u.EncodeToString(ad),
		"signature": b64u.EncodeToString(sig), "userHandle": b64u.EncodeToString(p.handle)})
}

// appCode is what an authenticator app shows, steps of 30 seconds from now.
func appCode(t *testing.T, secret string, steps int64) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(secret, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	h := hmac.New(sha1.New, key)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(time.Now().Unix()/30+steps)))
	s := h.Sum(nil)
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(s[s[19]&15:])&0x7fffffff%1000000)
}

// ---------------------------------------------------------------- helpers

func mfaEnv(t *testing.T, mutate func(*config.Config)) *env {
	e := webEnv(t, mutate)
	e.f.Cfg.HTTP.PublicURL = strings.Replace(e.srv.URL, "127.0.0.1", "localhost", 1)
	return e
}

func field(t *testing.T, body, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no field %s on the page", name)
	}
	return html.UnescapeString(m[1])
}

// options asks for a challenge.
func (b *browser) options(path string, kv ...string) (map[string]any, string) {
	b.t.Helper()
	code, body, at := b.post(path, kv...)
	var c struct {
		Options map[string]any
		Ticket  string
	}
	if err := json.Unmarshal([]byte(body), &c); code != 200 || err != nil || c.Ticket == "" {
		b.t.Fatalf("challenge: %d at %s: %s", code, at, body)
	}
	return c.Options, c.Ticket
}

const secPage = "/-/account/security"

// addPasskey returns the page after it.
func (b *browser) addPasskey(p *passkey, name string) (int, string, string) {
	b.t.Helper()
	o, tk := b.options(secPage, "do", "passkey-options")
	return b.post(secPage, "do", "passkey", "name", name, "ticket", tk, "credential", p.create(b.t, o))
}

func (b *browser) passkeyLogin(p *passkey, kv ...string) (int, string, string) {
	b.t.Helper()
	o, tk := b.options("/-/login/options")
	return b.post("/-/login", append([]string{"ticket", tk, "credential", p.get(b.t, o)}, kv...)...)
}

var recoveryRe = regexp.MustCompile(`[a-z2-7]{4}-[a-z2-7]{4}-[a-z2-7]{4}-[a-z2-7]{4}`)

func recovery(body string) []string {
	return recoveryRe.FindAllString(regexp.MustCompile(`(?s)<pre class="codes">.*?</pre>`).FindString(body), -1)
}

// addApp sets up an authenticator app and returns its secret. It uses the
// code of the step before, so that the current one still works.
func (b *browser) addApp() (secret, page string) {
	b.t.Helper()
	body := b.ok("app", 200, secPage)(b.post(secPage, "do", "app"))
	m := regexp.MustCompile(`Enter this key: <code>([A-Z2-7 ]+)</code>`).FindStringSubmatch(body)
	if m == nil || !strings.Contains(body, `src="data:image/png;base64,`) {
		b.t.Fatal("no key or QR code")
	}
	step := time.Now().Unix() / 30
	code, respBody, at := b.post(secPage, "do", "app-confirm", "ticket", field(b.t, body, "ticket"), "code", appCode(b.t, m[1], -1))
	// If the 30-second TOTP step rolled over between generating step-1 and
	// server verification, the code is now two steps old; retry once in the new step.
	if code == 422 && time.Now().Unix()/30 != step {
		code, respBody, at = b.post(secPage, "do", "app-confirm", "ticket", field(b.t, respBody, "ticket"), "code", appCode(b.t, m[1], -1))
	}
	page = b.ok("confirm app", 200, secPage)(code, respBody, at)
	return m[1], page
}

func signedIn(b *browser) bool {
	_, _, at := b.get("/-/sessions")
	return at == "/-/sessions"
}

// stale makes all sessions look as if they were verified long ago.
func (e *env) stale(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", e.f.Cfg.Path("frg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if res, err := db.Exec(`UPDATE web_sessions SET verified_at=verified_at-3600`); err != nil {
		t.Fatal(err)
	} else if n, _ := res.RowsAffected(); n == 0 {
		t.Fatal("no sessions")
	}
}

// ---------------------------------------------------------------- tests

func TestWebAppCodes(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.AnonymousRead = false; c.SSH.PublicAddr = "ssh-host.example:6543" })
	ctx := context.Background()
	u, _ := e.f.Store.CreateUser(ctx, "alice", false, false)
	b, elsewhere := e.signIn(t, u), e.signIn(t, u)

	body := b.ok("page", 200, secPage)(b.get(secPage))
	has(t, "page", body, "No passkeys yet", "Passkeys need this server to have an https address", ">Off<")
	if c, _, _ := b.post(secPage, "do", "codes"); c != 422 {
		t.Errorf("recovery codes without a second factor: %d", c)
	}

	// a wrong code doesn't turn it on, and shows the same key again
	body = b.ok("setup", 200, secPage)(b.post(secPage, "do", "app"))
	key := regexp.MustCompile(`<code>([A-Z2-7 ]+)</code>`).FindString(body)
	c, body, _ := b.post(secPage, "do", "app-confirm", "ticket", field(t, body, "ticket"), "code", "12345")
	if c != 422 || !strings.Contains(body, "That code is wrong") || !strings.Contains(body, key) {
		t.Errorf("wrong code: %d", c)
	}
	if m, _ := e.f.MFA(ctx, u.ID); m.On() {
		t.Fatal("on without a valid code")
	}
	secret, body := b.addApp()
	codes := recovery(body)
	if len(codes) != 10 {
		t.Fatalf("recovery codes: %v", codes)
	}
	if signedIn(elsewhere) || !signedIn(b) {
		t.Error("turning it on should sign out other browsers, and only them")
	}
	_, body, _ = b.get(secPage)
	hasNot(t, "page", body, codes[0], secret)
	has(t, "page", body, ">On<", "10 left", "mfa reset")

	// the link alone doesn't sign in anymore
	first := func() (*browser, string) {
		t.Helper()
		n := e.browser(t)
		body := n.ok("link", 200, "/-/login")(n.post("/-/login", "code", e.webCode(t, u), "next", "/-/inbox"))
		has(t, "second step", body, "Signing in as <b>alice</b>", "6-digit code")
		hasNot(t, "second step", body, "ssh-host", "6543", "Use a passkey")
		if signedIn(n) {
			t.Fatal("signed in after the first step")
		}
		return n, field(t, body, "step")
	}
	n, step := first()
	c, body, _ = n.post("/-/login", "step", step, "code", "000000", "next", "/-/inbox")
	if c != 403 || !strings.Contains(body, "That code is wrong") || strings.Contains(body, "6543") || signedIn(n) {
		t.Errorf("wrong code: %d", c)
	}
	for _, bad := range []string{"", "x", step + "x", "v1:0:AAAA"} {
		if c, _, _ := n.post("/-/login", "step", bad, "code", appCode(t, secret, 0)); c != 403 || signedIn(n) {
			t.Errorf("step %q: %d", bad, c)
		}
	}
	if c, _, _ := n.postFrom("https://evil.example", "cross-site", "/-/login", "step", step, "code", appCode(t, secret, 0)); c != 403 || signedIn(n) {
		t.Errorf("from another site: %d", c)
	}
	now := appCode(t, secret, 0)
	n.ok("code", 200, "/-/inbox")(n.post("/-/login", "step", field(t, body, "step"), "code", now[:3]+" "+now[3:], "next", "/-/inbox"))
	_, body, _ = n.get("/-/sessions")
	has(t, "sessions", body, "and an app code")
	// neither the step nor the code work again
	if c, body, _ := e.browser(t).post("/-/login", "step", step, "code", appCode(t, secret, 1)); c != 403 || !strings.Contains(body, "too long") {
		t.Errorf("a step worked twice: %d", c)
	}
	n, step = first()
	if c, _, _ := n.post("/-/login", "step", step, "code", now); c != 403 || signedIn(n) {
		t.Errorf("a code worked twice: %d", c)
	}

	// recovery codes: once each, and they lead to where things are repaired
	n.ok("recovery", 200, secPage)(n.post("/-/login", "step", step, "code", strings.ToUpper(codes[0])))
	n, step = first()
	if c, _, _ := n.post("/-/login", "step", step, "code", codes[0]); c != 403 || signedIn(n) {
		t.Errorf("a recovery code worked twice: %d", c)
	}

	// new codes replace the old ones
	fresh := recovery(b.ok("new codes", 200, secPage)(b.post(secPage, "do", "codes")))
	if len(fresh) != 10 {
		t.Fatalf("new codes: %v", fresh)
	}
	if c, _, _ := n.post("/-/login", "step", step, "code", codes[1]); c != 403 || signedIn(n) {
		t.Errorf("a replaced recovery code: %d", c)
	}

	// what gives access to the account asks for the second factor again
	e.stale(t)
	for _, f := range [][]string{{secPage, "do", "app-remove"}, {secPage, "do", "app"}, {secPage, "do", "codes"},
		{"/-/account/keys", "do", "add", "key", pubKey(t, "evil"), "access", "full"}, {"/-/account/tokens", "do", "create", "name", "evil", "full", "1", "expires", "never"}} {
		body := b.ok(f[0]+" "+f[2], 200, "/-/verify?next="+url.QueryEscape(secPage))(b.post(f[0], f[1:]...))
		has(t, "verify", body, "confirm it once more")
	}
	if ks, _ := e.f.Store.SSHKeys(ctx, u.ID); len(ks) != 1 {
		t.Errorf("a key was added: %d", len(ks))
	}
	// a push mirror sends all code of a private repository elsewhere
	r, err := e.f.CreateRepo(ctx, u, "alice", "private", "", true)
	if err != nil {
		t.Fatal(err)
	}
	b.post("/alice/private/settings/mirrors", "do", "add", "url", "https://example.com/x/y.git")
	if ms, _ := e.f.Store.RepoMirrors(ctx, r.ID); len(ms) != 0 {
		t.Error("a mirror was added without confirming")
	}
	if m, _ := e.f.MFA(ctx, u.ID); !m.App || m.Recovery != 10 {
		t.Errorf("changed without confirming: %+v", m)
	}
	b.ok("the rest works", 200, "/-/account")(b.post("/-/account", "do", "profile", "full_name", "Alice"))
	if c, _, _ := b.post("/-/verify", "code", "000000", "next", secPage); c != 403 {
		t.Errorf("wrong code: %d", c)
	}
	b.ok("verify", 200, "/-/account/keys")(b.post("/-/verify", "code", fresh[0], "next", "/-/account/keys"))
	b.ok("add key", 200, "/-/account/keys")(b.post("/-/account/keys", "do", "add", "key", pubKey(t, "mine"), "access", "full"))

	// guessing is limited, also over several links
	e.f.DisableRateLimit = true
	n, step = first()
	for range 10 {
		n.post("/-/login", "step", step, "code", "000000")
	}
	n, step = first()
	if c, body, _ := n.post("/-/login", "step", step, "code", fresh[1]); c != 403 || !strings.Contains(body, "Too many wrong codes") {
		t.Errorf("after ten wrong codes: %d", c)
	}

	// off again
	b.ok("off", 200, secPage)(b.post(secPage, "do", "app-remove"))
	n = e.browser(t)
	n.ok("link", 200, "/")(n.post("/-/login", "code", e.webCode(t, u)))
}

func TestWebPasskeys(t *testing.T) {
	t.Parallel()

	e := mfaEnv(t, func(c *config.Config) { c.AnonymousRead = false; c.SSH.PublicAddr = "ssh-host.example:6543" })
	ctx := context.Background()
	origin := e.f.Cfg.HTTP.PublicURL
	alice, _ := e.f.Store.CreateUser(ctx, "alice", false, false)
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	b := e.signIn(t, alice)

	// a new passkey: what the server must refuse
	for what, bad := range map[string]func(*passkey){
		"other site":  func(p *passkey) { p.origin = "https://evil.example" },
		"other name":  func(p *passkey) { p.rp = "evil.example" },
		"no user":     func(p *passkey) { p.flags = 0 },
		"no checking": func(p *passkey) { p.flags = 1 },
	} {
		p := newPasskey(origin)
		bad(p)
		if c, _, _ := b.addPasskey(p, what); c != 422 {
			t.Errorf("added a passkey, %s: %d", what, c)
		}
	}
	if m, _ := e.f.MFA(ctx, alice.ID); m.On() {
		t.Fatal("a bad passkey was stored")
	}
	p := newPasskey(origin)
	o, tk := b.options(secPage, "do", "passkey-options")
	if s := fmt.Sprint(o["authenticatorSelection"]); !strings.Contains(s, "residentKey:required") || !strings.Contains(s, "userVerification:required") {
		t.Errorf("options: %s", s)
	}
	answer := p.create(t, o)
	bb := e.signIn(t, bob)
	if c, _, _ := bb.post(secPage, "do", "passkey", "ticket", tk, "credential", answer); c != 422 {
		t.Errorf("a challenge of someone else: %d", c)
	}
	body := b.ok("add", 200, secPage)(b.post(secPage, "do", "passkey", "name", "Laptop", "ticket", tk, "credential", answer))
	codes := recovery(body)
	if len(codes) != 10 {
		t.Fatalf("recovery codes: %v", codes)
	}
	if c, _, _ := b.post(secPage, "do", "passkey", "name", "Again", "ticket", tk, "credential", answer); c != 422 {
		t.Errorf("a challenge worked twice: %d", c)
	}
	_, body, _ = b.get(secPage)
	has(t, "page", body, "Laptop", "not used yet", `data-origin="`+origin+`"`)
	if o, _ := b.options(secPage, "do", "passkey-options"); !strings.Contains(fmt.Sprint(o["excludeCredentials"]), b64u.EncodeToString(p.id)) {
		t.Error("the browser isn't told about the passkey that exists")
	}

	// signing in with nothing else
	n := e.browser(t)
	_, body, _ = n.get("/-/login")
	has(t, "sign-in page", body, "Sign in with a passkey")
	hasNot(t, "sign-in page", body, "ssh-host", "6543")
	n.ok("passkey", 200, "/-/sessions")(n.passkeyLogin(p, "next", "/-/sessions"))
	_, body, _ = n.get("/-/sessions")
	has(t, "sessions", body, "with passkey Laptop")

	refused := func(what string, p *passkey) {
		t.Helper()
		n := e.browser(t)
		if c, body, _ := n.passkeyLogin(p); c != 403 || !strings.Contains(body, "That passkey didn&#39;t work") || strings.Contains(body, "6543") || signedIn(n) {
			t.Errorf("%s: %d", what, c)
		}
	}
	bad := *p
	bad.origin = "https://evil.example"
	refused("signed for another site", &bad)
	bad = *p
	bad.rp = "evil.example"
	refused("for another name", &bad)
	bad = *p
	bad.flags = 1
	refused("without fingerprint or PIN", &bad)
	bad = *newPasskey(origin)
	bad.id, bad.handle = p.id, p.handle
	refused("another key", &bad)
	bad = *newPasskey(origin)
	bad.handle = p.handle
	refused("unknown passkey", &bad)
	bad = *p
	bad.handle = []byte("nobody")
	refused("unknown user", &bad)
	bad = *p
	bad.count = 0
	refused("a copy, whose counter is behind", &bad)

	// an answer works once, and only for the challenge it was made for
	n = e.browser(t)
	o, tk = n.options("/-/login/options")
	answer = p.get(t, o)
	_, other := n.options("/-/login/options")
	if c, _, _ := n.post("/-/login", "ticket", other, "credential", answer); c != 403 {
		t.Errorf("answer to another challenge: %d", c)
	}
	n.ok("answer", 200, "/")(n.post("/-/login", "ticket", tk, "credential", answer))
	if n := e.browser(t); func() bool { n.post("/-/login", "ticket", tk, "credential", answer); return signedIn(n) }() {
		t.Error("an answer worked twice")
	}

	// as the second step after a link, but not with someone else's
	pb := newPasskey(origin)
	bb.ok("add", 200, secPage)(bb.addPasskey(pb, ""))
	n = e.browser(t)
	body = n.ok("link", 200, "/-/login")(n.post("/-/login", "code", e.webCode(t, alice)))
	has(t, "second step", body, "Use a passkey", "Recovery code")
	step := field(t, body, "step")
	if c, _, _ := n.passkeyLogin(pb, "step", step); c != 403 || signedIn(n) {
		t.Errorf("second step with another account's passkey: %d", c)
	}
	n.ok("second step", 200, "/")(n.passkeyLogin(p, "step", step))
	_, body, _ = n.get("/-/sessions")
	has(t, "sessions", body, "and passkey Laptop")

	// confirming with it
	e.stale(t)
	b.ok("stale", 200, "/-/verify?next="+url.QueryEscape(secPage))(b.post(secPage, "do", "codes"))
	if c, _, _ := func() (int, string, string) {
		o, tk := b.options("/-/login/options")
		return b.post("/-/verify", "ticket", tk, "credential", pb.get(t, o), "next", secPage)
	}(); c != 403 {
		t.Errorf("confirming with another account's passkey: %d", c)
	}
	o, tk = b.options("/-/login/options")
	b.ok("verify", 200, secPage)(b.post("/-/verify", "ticket", tk, "credential", p.get(t, o), "next", secPage))

	// removing: only one's own, and the sessions go with it
	m, _ := e.f.MFA(ctx, alice.ID)
	id := fmt.Sprint(m.Passkeys[0].ID)
	bb.post("/-/verify", "code", "x")
	o, tk = bb.options("/-/login/options")
	bb.post("/-/verify", "ticket", tk, "credential", pb.get(t, o), "next", secPage)
	if c, _, _ := bb.post(secPage, "do", "passkey-remove", "id", id); c != 404 {
		t.Errorf("removing someone else's passkey: %d", c)
	}
	if !signedIn(n) {
		t.Fatal("the session is gone")
	}
	b.ok("remove", 200, secPage)(b.post(secPage, "do", "passkey-remove", "id", id))
	if signedIn(n) || !signedIn(b) {
		t.Error("removing a passkey should sign out the browsers that used it, and only them")
	}
	refused("removed", p)

	// a server without a proper address has none
	e.f.Cfg.HTTP.PublicURL = e.srv.URL
	_, body, _ = e.browser(t).get("/-/login")
	hasNot(t, "sign-in page", body, "passkey")
	if c, _, _ := e.browser(t).post("/-/login/options"); c != 404 {
		t.Errorf("a challenge without passkeys: %d", c)
	}
	for _, u := range []string{"http://git.example.com", "https://192.0.2.1", "https://[2001:db8::1]:8443", ""} {
		if e.f.Cfg.HTTP.PublicURL = u; e.f.PasskeysWork() {
			t.Errorf("passkeys at %q", u)
		}
	}
	if e.f.Cfg.HTTP.PublicURL = "https://git.example.com"; !e.f.PasskeysWork() {
		t.Error("no passkeys over https")
	}
}

func TestMFAReset(t *testing.T) {
	t.Parallel()

	e := mfaEnv(t, nil)
	ctx := context.Background()
	alice, _ := e.f.Store.CreateUser(ctx, "alice", false, false)
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	run := func(u *store.User, key bool, line ...string) (string, int) {
		t.Helper()
		var out bytes.Buffer
		c := &sshd.CLI{F: e.f, User: u, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx}
		if key {
			s, _ := newKey(t, t.TempDir(), "k")
			c.PubKey = s.PublicKey()
		}
		code := c.Run(line)
		return out.String(), code
	}
	setUp := func() *browser {
		t.Helper()
		b := e.signIn(t, alice)
		b.ok("add", 200, secPage)(b.addPasskey(newPasskey(e.f.Cfg.HTTP.PublicURL), "Phone"))
		b.addApp()
		return b
	}
	on := func() bool { m, _ := e.f.MFA(ctx, alice.ID); return m.On() }
	clean := func(what string, b *browser) {
		t.Helper()
		if on() || signedIn(b) {
			t.Errorf("%s: still on (%v), or still signed in", what, on())
		}
		n := e.browser(t)
		n.ok(what+": the link is enough again", 200, "/")(n.post("/-/login", "code", e.webCode(t, alice)))
	}

	b := setUp()
	out, code := run(alice, true, "mfa", "status")
	if code != 0 || !strings.Contains(out, "Phone") || !strings.Contains(out, "app codes       on") || !strings.Contains(out, "10 left") {
		t.Errorf("status: %d %s", code, out)
	}
	for _, c := range [][]string{{"mfa", "reset", "alice"}, {"mfa", "status", "alice"}} {
		if out, code := run(bob, true, c...); code == 0 || !on() {
			t.Errorf("bob: %v: %s", c, out)
		}
	}
	if out, code := run(nil, true, "mfa", "reset"); code == 0 {
		t.Errorf("an unknown key: %s", out)
	}
	if out, code := run(e.admin, false, "mfa", "reset"); code == 0 || !strings.Contains(out, "say whose") {
		t.Errorf("frg admin without a name: %s", out)
	}
	if out, code := run(alice, true, "mfa", "reset"); code != 0 {
		t.Fatalf("reset: %s", out)
	}
	clean("own key", b)

	b = setUp()
	if out, code := run(e.admin, false, "mfa", "reset", "alice"); code != 0 {
		t.Fatalf("admin reset: %s", out)
	}
	clean("admin over SSH", b)

	b = setUp()
	a := e.signIn(t, e.admin)
	const page = "/-/admin/users/alice"
	_, body, _ := a.get(page)
	has(t, "admin page", body, "1 passkey", "authenticator app", "10 recovery codes left", "Reset")
	if c, _, _ := b.post(page, "do", "mfa"); c != 404 || !on() {
		t.Errorf("alice on the admin page: %d", c)
	}
	a.ok("reset", 200, page)(a.post(page, "do", "mfa"))
	clean("admin page", b)

	// an admin with a second factor must confirm it first
	a.addApp()
	setUp()
	e.stale(t)
	a.ok("stale", 200, "")(a.post(page, "do", "mfa"))
	a.post(page, "do", "key", "key", pubKey(t, "evil"), "access", "full")
	a.post("/-/admin/users", "name", "evil", "admin", "1")
	if ks, _ := e.f.Store.SSHKeys(ctx, alice.ID); !on() || len(ks) != 1 {
		t.Errorf("an admin got into an account without confirming: %v, %d keys", on(), len(ks))
	}
	if _, err := e.f.Store.UserByName(ctx, "evil"); err == nil {
		t.Error("an admin was created without confirming")
	}
}
