package forge

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/secretbox"
	"github.com/cooperspencer/frg/internal/store"
)

// Second factors protect signing in to the web UI. They don't apply to SSH:
// whoever holds a user's SSH key can do everything there anyway, resetting
// the second factor included.

const (
	totpPeriod    = 30 // seconds
	recoveryCodes = 10
	// maxTries wrong codes are allowed within mfaWindow.
	maxTries  = 10
	mfaWindow = 15 * time.Minute
)

// ErrTooManyTries: codes are not even looked at for a while.
var ErrTooManyTries = errors.New("too many wrong codes: wait 15 minutes and try again")

// ErrCode: a new app isn't set up right.
var ErrCode = errors.New("that code is wrong: enter the one your app shows now, and check that your phone's clock is right")

// MFA is what a user has set up.
type MFA struct {
	App      bool // an authenticator app
	Passkeys []store.Passkey
	Recovery int // codes left
}

// On: signing in needs a second step.
func (m MFA) On() bool { return m.App || len(m.Passkeys) > 0 }

func (f *Forge) MFA(ctx context.Context, userID int64) (MFA, error) {
	var m MFA
	sealed, err := f.Store.TOTP(ctx, userID)
	if err != nil {
		return m, err
	}
	m.App = sealed != ""
	if m.Passkeys, err = f.Store.Passkeys(ctx, userID); err != nil {
		return m, err
	}
	m.Recovery, err = f.Store.CountRecoveryCodes(ctx, userID)
	return m, err
}

// ResetMFA removes a user's second factors, for when they lost them. Users
// may do it for themselves over SSH, site admins for everyone.
func (f *Forge) ResetMFA(ctx context.Context, actor, target *store.User) error {
	if actor == nil || actor.Suspended || actor.Grant != nil || target == nil {
		return ErrForbidden
	}
	if actor.ID != target.ID && !actor.SiteAdmin() {
		return ErrForbidden
	}
	if err := f.Store.ResetMFA(ctx, target.ID); err != nil {
		return err
	}
	f.AuditEvent(ctx, actor, "mfa.reset", target.Name, "ok", "", "")
	return nil
}

// ---------------------------------------------------------------- authenticator app (RFC 6238)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewTOTPSecret returns a secret as authenticator apps take it.
func NewTOTPSecret() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return b32.EncodeToString(b), nil
}

// TOTPURI is what the QR code says.
func TOTPURI(site, user, secret string) string {
	return "otpauth://totp/" + url.PathEscape(site+":"+user) + "?" + strings.ReplaceAll(url.Values{"secret": {secret}, "issuer": {site}}.Encode(), "+", "%20")
}

func totpCode(secret []byte, step int64) string {
	h := hmac.New(sha1.New, secret)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(step)))
	sum := h.Sum(nil)
	at := sum[len(sum)-1] & 15
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(sum[at:])&0x7fffffff%1_000_000)
}

// matchTOTP finds the time step of a code. Clocks may be off by one step.
func matchTOTP(secret, code string, now time.Time) (step int64, ok bool) {
	key, err := b32.DecodeString(secret)
	if err != nil || len(code) != 6 {
		return 0, false
	}
	t := now.Unix() / totpPeriod
	for _, s := range []int64{t, t - 1, t + 1} {
		if subtle.ConstantTimeCompare([]byte(totpCode(key, s)), []byte(code)) == 1 {
			return s, true
		}
	}
	return 0, false
}

func totpAD(userID int64) string { return fmt.Sprintf("totp:%d", userID) }

// IsAppCode: six digits. Recovery codes are longer.
func IsAppCode(code string) bool {
	c := digits(code)
	return len(c) == 6 && strings.Trim(c, "0123456789") == ""
}

func digits(code string) string {
	return strings.NewReplacer(" ", "", "-", "", "\u00a0", "").Replace(code)
}

func (f *Forge) takeMFATry(ctx context.Context, userID int64) error {
	if f.Store != nil {
		ok, err := f.Store.TakeMFAAttempt(ctx, userID, maxTries, mfaWindow)
		if err != nil {
			return fmt.Errorf("cannot verify MFA attempt limit: %w", err)
		}
		if !ok {
			f.AuditEvent(ctx, nil, "mfa.lockout", fmt.Sprintf("user:%d", userID), "denied", "", "too many failed MFA attempts")
			return ErrTooManyTries
		}
		return nil
	}
	return f.mfaTries.take(userID)
}

func (f *Forge) clearMFATry(ctx context.Context, userID int64) {
	if f.Store != nil {
		_ = f.Store.ClearMFAAttempts(ctx, userID)
	}
	f.mfaTries.clear(userID)
}

// EnableTOTP stores a new secret once a code proves that the app has it.
func (f *Forge) EnableTOTP(ctx context.Context, u *store.User, secret, code string) error {
	if err := f.takeMFATry(ctx, u.ID); err != nil {
		return err
	}
	step, ok := matchTOTP(secret, digits(code), time.Now())
	if !ok {
		return ErrCode
	}
	f.clearMFATry(ctx, u.ID)
	if err := f.Store.SetTOTP(ctx, u.ID, f.box.Seal(secret, totpAD(u.ID)), step); err != nil {
		return err
	}
	f.AuditEvent(ctx, u, "mfa.totp_enabled", u.Name, "ok", "", "")
	return nil
}

// CheckTOTP checks a code of a user's app and uses it up.
func (f *Forge) CheckTOTP(ctx context.Context, userID int64, code string) (bool, error) {
	if err := f.takeMFATry(ctx, userID); err != nil {
		return false, err
	}
	sealed, err := f.Store.TOTP(ctx, userID)
	if err != nil || sealed == "" {
		return false, err
	}
	secret, err := f.box.Open(sealed, totpAD(userID))
	if err != nil {
		return false, fmt.Errorf("reading the authenticator secret of user %d: %w", userID, err)
	}
	step, ok := matchTOTP(secret, digits(code), time.Now())
	if !ok {
		return false, nil
	}
	if ok, err = f.Store.UseTOTPStep(ctx, userID, step); ok {
		f.clearMFATry(ctx, userID)
	}
	return ok, err
}

func (f *Forge) rekeyTOTP(ctx context.Context, old *secretbox.Box) (int, error) {
	all, err := f.Store.AllTOTP(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for id, sealed := range all {
		if kid, _ := secretbox.KeyID(sealed); kid != old.ID() || kid == f.box.ID() {
			continue
		}
		secret, err := old.Open(sealed, totpAD(id))
		if err != nil {
			return n, fmt.Errorf("authenticator secret of user %d: %w", id, err)
		}
		if err := f.Store.ResealTOTP(ctx, id, f.box.Seal(secret, totpAD(id))); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// ---------------------------------------------------------------- recovery codes

// NewRecoveryCodes replaces a user's recovery codes and returns the new ones,
// which can't be read again. Each has 80 random bits.
func (f *Forge) NewRecoveryCodes(ctx context.Context, userID int64) ([]string, error) {
	codes := make([]string, recoveryCodes)
	plain := make([]string, recoveryCodes)
	for i := range codes {
		b := make([]byte, 10)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		c := strings.ToLower(b32.EncodeToString(b))
		plain[i] = c
		codes[i] = c[:4] + "-" + c[4:8] + "-" + c[8:12] + "-" + c[12:]
	}
	return codes, f.Store.SetRecoveryCodes(ctx, userID, plain)
}

// UseRecoveryCode checks a code and uses it up.
func (f *Forge) UseRecoveryCode(ctx context.Context, userID int64, code string) (bool, error) {
	if err := f.takeMFATry(ctx, userID); err != nil {
		return false, err
	}
	ok, err := f.Store.UseRecoveryCode(ctx, userID, strings.ToLower(digits(code)))
	if ok {
		f.clearMFATry(ctx, userID)
		f.AuditEvent(ctx, nil, "mfa.recovery_used", fmt.Sprintf("user:%d", userID), "ok", "", "")
	}
	return ok, err
}

// ---------------------------------------------------------------- guessing

// tries counts attempts per user. They are counted before a code is looked
// at, so that many at once don't get more.
type tries struct {
	mu sync.Mutex
	m  map[int64]tryCount
}

type tryCount struct {
	n     int
	until time.Time
}

func (t *tries) take(userID int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	c := t.m[userID]
	if now.After(c.until) {
		c = tryCount{until: now.Add(mfaWindow)}
	}
	if c.n >= maxTries {
		return ErrTooManyTries
	}
	c.n++
	if t.m == nil {
		t.m = map[int64]tryCount{}
	}
	t.m[userID] = c
	return nil
}

func (t *tries) clear(userID int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, userID)
}
