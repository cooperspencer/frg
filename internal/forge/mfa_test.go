package forge

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/secretbox"
	"github.com/rs/zerolog"
)

// The test vectors of RFC 6238, appendix B, cut to six digits.
func TestTOTPVectors(t *testing.T) {
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037", 20000000000: "353130"} {
		if got := totpCode([]byte("12345678901234567890"), at/30); got != want {
			t.Errorf("at %d: %s, want %s", at, got, want)
		}
	}
	secret := b32.EncodeToString([]byte("12345678901234567890"))
	now := time.Unix(1111111109, 0)
	for off, want := range map[int]bool{-90: false, -30: true, 0: true, 30: true, 90: false} {
		if _, ok := matchTOTP(secret, "081804", now.Add(time.Duration(off)*time.Second)); ok != want {
			t.Errorf("%d seconds off: %v", off, ok)
		}
	}
	if u := TOTPURI("My forge", "al/ice", "ABC"); u != "otpauth://totp/My%20forge:al%2Fice?issuer=My%20forge&secret=ABC" {
		t.Error(u)
	}
}

func TestSecondFactor(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	u, _ := f.Store.CreateUser(ctx, "alice", false, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	secret, _ := NewTOTPSecret()
	key, _ := b32.DecodeString(secret)
	step := func(off int64) string { return totpCode(key, time.Now().Unix()/totpPeriod+off) }
	check := func(id int64, code string) bool {
		t.Helper()
		ok, err := f.CheckTOTP(ctx, id, code)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	if err := f.EnableTOTP(ctx, u, secret, "000000x"); err == nil {
		t.Error("turned on without a valid code")
	}
	if m, _ := f.MFA(ctx, u.ID); m.On() {
		t.Errorf("before: %+v", m)
	}
	if check(u.ID, step(0)) {
		t.Error("a code without an app")
	}
	first := step(-1)
	if err := f.EnableTOTP(ctx, u, secret, first[:3]+" "+first[3:]); err != nil {
		t.Fatal(err)
	}
	if sealed, _ := f.Store.TOTP(ctx, u.ID); strings.Contains(sealed, secret) || sealed == "" {
		t.Error("the secret isn't encrypted")
	}
	if check(u.ID, first) {
		t.Error("the code used for setting up worked again")
	}
	if check(bob.ID, step(0)) {
		t.Error("the code works for someone else")
	}

	// many at once: a code works for one of them
	now := step(0)
	var n atomic.Int32
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if ok, _ := f.CheckTOTP(ctx, u.ID, now); ok {
				n.Add(1)
			}
		})
	}
	wg.Wait()
	if n.Load() != 1 {
		t.Errorf("a code worked %d times", n.Load())
	}

	// recovery codes
	codes, err := f.NewRecoveryCodes(ctx, u.ID)
	if err != nil || len(codes) != recoveryCodes {
		t.Fatalf("codes: %v %v", codes, err)
	}
	use := func(id int64, c string) bool {
		t.Helper()
		ok, err := f.UseRecoveryCode(ctx, id, c)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	f.mfaTries.clear(u.ID)
	if use(bob.ID, codes[0]) || !use(u.ID, " "+strings.ToUpper(codes[0])) || use(u.ID, codes[0]) || !use(u.ID, strings.ReplaceAll(codes[1], "-", "")) || use(u.ID, "") {
		t.Error("recovery codes: wrong user, first use, second use, without dashes, or empty")
	}
	if m, _ := f.MFA(ctx, u.ID); m.Recovery != recoveryCodes-2 {
		t.Errorf("left: %d", m.Recovery)
	}

	// guessing ends soon, for good codes too, and only for this user
	f.mfaTries.clear(u.ID)
	for range maxTries {
		if check(u.ID, "nonsense") {
			t.Fatal("nonsense was accepted")
		}
	}
	if _, err := f.CheckTOTP(ctx, u.ID, step(1)); !errors.Is(err, ErrTooManyTries) {
		t.Errorf("after many tries: %v", err)
	}
	if _, err := f.UseRecoveryCode(ctx, u.ID, codes[2]); !errors.Is(err, ErrTooManyTries) {
		t.Errorf("recovery code after many tries: %v", err)
	}
	if _, err := f.CheckTOTP(ctx, bob.ID, "1"); err != nil {
		t.Errorf("someone else: %v", err)
	}
	f.mfaTries.m[u.ID] = tryCount{maxTries, time.Now().Add(-time.Second)}
	if !check(u.ID, step(1)) {
		t.Error("the wait doesn't end")
	}

	// the server's key changes
	oldKey := []byte("the old key, which is long enough to be one")
	oldBox, err := secretbox.New(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	f.Store.SetTOTP(ctx, u.ID, oldBox.Seal(secret, totpAD(u.ID)), 0)
	if _, err := f.CheckTOTP(ctx, u.ID, step(0)); err == nil {
		t.Error("read a secret sealed with another key")
	}
	if n, err := f.Rekey(ctx, oldKey); err != nil || n != 1 {
		t.Errorf("rekey: %d %v", n, err)
	}
	f.mfaTries.clear(u.ID)
	if !check(u.ID, step(0)) {
		t.Error("the app doesn't work after rekeying")
	}

	if err := f.ResetMFA(ctx, bob, u); !errors.Is(err, ErrForbidden) {
		t.Errorf("reset by someone else: %v", err)
	}
	if err := f.ResetMFA(ctx, u, u); err != nil {
		t.Fatal(err)
	}
	if m, _ := f.MFA(ctx, u.ID); m.On() || m.Recovery != 0 {
		t.Errorf("after the reset: %+v", m)
	}

	// without a second factor there are no codes either
	f.EnableTOTP(ctx, u, secret, step(0))
	f.NewRecoveryCodes(ctx, u.ID)
	f.Store.DeleteTOTP(ctx, u.ID)
	if m, _ := f.MFA(ctx, u.ID); m.On() || m.Recovery != 0 {
		t.Errorf("after removing the app: %+v", m)
	}
}
