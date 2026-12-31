package forge

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cooperspencer/frg/internal/secretbox"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// Passkeys (WebAuthn). The device must check its user, by fingerprint, face or
// PIN, so a passkey is two factors in one and signs in by itself. It also
// knows whose it is, so nobody types a user name.

const maxPasskeys = 25

// ErrPasskey: the browser's answer wasn't accepted. The log says why.
var ErrPasskey = errors.New("that passkey didn't work: try again, or use another way")

// PasskeysWork: browsers offer passkeys only over https, or on this computer,
// and tie them to the name of the site, so an IP address isn't enough.
func (f *Forge) PasskeysWork() bool {
	u, err := url.Parse(f.Cfg.HTTP.PublicURL)
	if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
		return false
	}
	return u.Scheme == "https" || u.Hostname() == "localhost" || strings.HasSuffix(u.Hostname(), ".localhost")
}

// PasskeyOrigin is the only address passkeys work at.
func (f *Forge) PasskeyOrigin() string {
	u, err := url.Parse(f.Cfg.HTTP.PublicURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func (f *Forge) webAuthn() (*webauthn.WebAuthn, error) {
	if !f.PasskeysWork() {
		return nil, errors.New("passkeys need http.public_url to be an https address with a host name")
	}
	u, _ := url.Parse(f.Cfg.HTTP.PublicURL)
	yes := true
	return webauthn.New(&webauthn.Config{
		RPID: strings.ToLower(u.Hostname()), RPDisplayName: f.Cfg.Name, RPOrigins: []string{f.PasskeyOrigin()},
		AttestationPreference: protocol.PreferNoAttestation, // which device it is is nobody's business
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey: protocol.ResidentKeyRequirementRequired, RequireResidentKey: &yes, UserVerification: protocol.VerificationRequired},
	})
}

// passkeyUser is a user as the WebAuthn library wants them.
type passkeyUser struct {
	*store.User
	handle []byte
	keys   []store.Passkey
	creds  []webauthn.Credential
}

func (u *passkeyUser) WebAuthnID() []byte                         { return u.handle }
func (u *passkeyUser) WebAuthnName() string                       { return u.Name }
func (u *passkeyUser) WebAuthnDisplayName() string                { return u.Name }
func (u *passkeyUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

func (f *Forge) passkeyUser(ctx context.Context, u *store.User) (*passkeyUser, error) {
	h, err := f.Store.MFAHandle(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	p := &passkeyUser{User: u, handle: h}
	if p.keys, err = f.Store.Passkeys(ctx, u.ID); err != nil {
		return nil, err
	}
	for _, k := range p.keys {
		var c webauthn.Credential
		if err := json.Unmarshal([]byte(k.Data), &c); err != nil {
			return nil, fmt.Errorf("passkey %d: %w", k.ID, err)
		}
		p.creds = append(p.creds, c)
	}
	return p, nil
}

// Challenge is what the browser gets, and gives back with its answer.
type Challenge struct {
	Options any    `json:"options"`
	Ticket  string `json:"ticket"`
}

const challengeTTL = 5 * time.Minute

// NewPasskey starts adding a passkey.
func (f *Forge) NewPasskey(ctx context.Context, u *store.User) (*Challenge, error) {
	w, err := f.webAuthn()
	if err != nil {
		return nil, err
	}
	p, err := f.passkeyUser(ctx, u)
	if err != nil {
		return nil, err
	}
	if len(p.keys) >= maxPasskeys {
		return nil, fmt.Errorf("you have %d passkeys: remove one first", len(p.keys))
	}
	opts, session, err := w.BeginRegistration(p, webauthn.WithExclusions(webauthn.Credentials(p.creds).CredentialDescriptors()))
	if err != nil {
		return nil, err
	}
	t, err := f.Ticket("passkey-new", session, challengeTTL)
	return &Challenge{opts.Response, t}, err
}

// AddPasskey stores the passkey a browser made.
func (f *Forge) AddPasskey(ctx context.Context, u *store.User, name, ticket, answer string) error {
	w, err := f.webAuthn()
	if err != nil {
		return err
	}
	var session webauthn.SessionData
	use, err := f.OpenTicket("passkey-new", ticket, &session)
	if err != nil {
		return err
	}
	p, err := f.passkeyUser(ctx, u)
	if err != nil {
		return err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes([]byte(answer))
	if err != nil {
		return f.passkeyErr(err)
	}
	cred, err := w.CreateCredential(p, session, parsed)
	if err != nil {
		return f.passkeyErr(err)
	}
	if !use() {
		return ErrTicket
	}
	if name == "" {
		name = fmt.Sprintf("Passkey %d", len(p.keys)+1)
	}
	if utf8.RuneCountInString(name) > 64 {
		return errors.New("that name is too long")
	}
	data, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	return f.Store.AddPasskey(ctx, u.ID, cred.ID, name, string(data))
}

// PasskeyChallenge starts signing in with a passkey. It keeps nothing on the
// server, as anyone may ask for one.
func (f *Forge) PasskeyChallenge() (*Challenge, error) {
	w, err := f.webAuthn()
	if err != nil {
		return nil, err
	}
	opts, session, err := w.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, err
	}
	t, err := f.Ticket("passkey", session, challengeTTL)
	return &Challenge{opts.Response, t}, err
}

// CheckPasskey returns whose passkey answered a challenge, and which it was.
func (f *Forge) CheckPasskey(ctx context.Context, ticket, answer string) (*store.User, int64, error) {
	w, err := f.webAuthn()
	if err != nil {
		return nil, 0, err
	}
	var session webauthn.SessionData
	use, err := f.OpenTicket("passkey", ticket, &session)
	if err != nil {
		return nil, 0, err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes([]byte(answer))
	if err != nil {
		if errors.Is(err, store.ErrAccountSuspended) {
			return nil, 0, store.ErrAccountSuspended
		}
		return nil, 0, f.passkeyErr(err)
	}
	var p *passkeyUser
	_, cred, err := w.ValidatePasskeyLogin(func(_, handle []byte) (webauthn.User, error) {
		u, err := f.Store.UserByMFAHandle(ctx, handle)
		if err != nil {
			return nil, err
		}
		if u.Suspended {
			return nil, store.ErrAccountSuspended
		}
		p, err = f.passkeyUser(ctx, u)
		return p, err
	}, session, parsed)
	if err != nil {
		if errors.Is(err, store.ErrAccountSuspended) {
			return nil, 0, store.ErrAccountSuspended
		}
		return nil, 0, f.passkeyErr(err)
	}
	if cred.Authenticator.CloneWarning {
		return nil, 0, f.passkeyErr(fmt.Errorf("the counter of a passkey of %s went back: there may be a copy of it", p.Name))
	}
	if !use() {
		return nil, 0, ErrTicket
	}
	data, err := json.Marshal(cred)
	if err != nil {
		return nil, 0, err
	}
	for i, c := range p.creds {
		if string(c.ID) == string(cred.ID) {
			return p.User, p.keys[i].ID, f.Store.PasskeyUsed(ctx, p.keys[i].ID, string(data))
		}
	}
	return nil, 0, ErrPasskey
}

func (f *Forge) passkeyErr(err error) error {
	ev := f.Log.Info().Err(err)
	var pe *protocol.Error
	if errors.As(err, &pe) {
		ev = ev.Str("details", pe.Details).Str("info", pe.DevInfo)
	}
	ev.Msg("passkey refused")
	return ErrPasskey
}

// ---------------------------------------------------------------- tickets

// A ticket holds what the server must remember between two steps of signing
// in. The browser keeps it, encrypted, so strangers can't fill the server's
// memory. It works for a few minutes, and once.

// ErrTicket: the ticket is too old, used, or not ours.
var ErrTicket = errors.New("that took too long: start again")

type ticket struct {
	ID   string
	Exp  int64
	Data json.RawMessage
}

func (f *Forge) ticketCipher() *secretbox.Box {
	if f.ticketBox != nil {
		return f.ticketBox
	}
	return f.box
}

func (f *Forge) Ticket(purpose string, v any, ttl time.Duration) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(ticket{rand.Text(), time.Now().Add(ttl).Unix(), data})
	if err != nil {
		return "", err
	}
	return f.ticketCipher().Seal(string(b), "ticket:"+purpose), nil
}

// OpenTicket reads a ticket. Call use when its step has succeeded: it reports
// false if that happened before (persisted in SQLite so server restarts cannot
// reopen a passkey or MFA step replay window).
func (f *Forge) OpenTicket(purpose, s string, v any) (use func() bool, err error) {
	var t ticket
	pt, err := f.ticketCipher().Open(s, "ticket:"+purpose)
	if err != nil || json.Unmarshal([]byte(pt), &t) != nil || time.Now().Unix() >= t.Exp || f.usedTickets.has(t.ID) {
		return nil, ErrTicket
	}
	if f.Store != nil {
		if used, derr := f.Store.IsTicketUsed(context.Background(), t.ID); derr == nil && used {
			return nil, ErrTicket
		}
	}
	if err := json.Unmarshal(t.Data, v); err != nil {
		return nil, ErrTicket
	}
	return func() bool {
		if f.Store != nil {
			ok, derr := f.Store.ConsumeTicket(context.Background(), t.ID, t.Exp)
			if derr == nil {
				if ok {
					f.usedTickets.add(t.ID, t.Exp)
				}
				return ok
			}
		}
		return f.usedTickets.add(t.ID, t.Exp)
	}, nil
}

type usedTickets struct {
	mu sync.Mutex
	m  map[string]int64 // until when to remember them
}

func (t *usedTickets) has(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.m[id]
	return ok
}

func (t *usedTickets) add(id string, exp int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.m[id]; ok {
		return false
	}
	if t.m == nil {
		t.m = map[string]int64{}
	}
	for k, e := range t.m {
		if e < time.Now().Unix() {
			delete(t.m, k)
		}
	}
	t.m[id] = exp
	return true
}
