package webui

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"rsc.io/qr"
)

// The second step of signing in, and setting it up.

const (
	stepTTL  = 5 * time.Minute  // from the first step to the second
	setupTTL = 15 * time.Minute // to set up an authenticator app
	// freshFor: whoever changes how an account is protected must have shown
	// its second factor this recently. Otherwise a browser left open would be
	// enough to take the account over for good.
	freshFor = 15 * time.Minute
)

var (
	errWrongCode = errors.New("that code is wrong, expired or was already used")
	errStale     = errors.New("confirm that it's you, then try again")
)

// loginStep is what is known after the first step.
type loginStep struct {
	User, Key, External int64
	Method              string // "ssh" or "ldap"
}

type stepPage struct {
	page
	Verify   bool // already signed in: confirm that it's you
	Who      *store.User
	Step     string // ticket of the first step
	Next     string
	Err      string
	App      bool
	Passkeys bool
	Origin   string
}

func (u *UI) stepPage(r *http.Request, who *store.User, next string) (stepPage, error) {
	m, err := u.F.MFA(r.Context(), who.ID)
	return stepPage{page: u.page(r, "Confirm it's you"), Who: who, Next: next, App: m.App,
		Passkeys: len(m.Passkeys) > 0 && u.F.PasskeysWork(), Origin: u.F.PasskeyOrigin()}, err
}

// noStore: these pages hold secrets or steps that work once.
func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

// userMsg returns what to tell the user about a failed step, "" if it isn't
// their doing.
func userMsg(err error) string {
	for _, e := range []error{errWrongCode, forge.ErrTooManyTries, forge.ErrPasskey, forge.ErrTicket} {
		if errors.Is(err, e) {
			return sentence(e.Error())
		}
	}
	return ""
}

func sentence(s string) string { return string(s[0]-'a'+'A') + s[1:] + "." }

// signIn opens a session and goes on to where the user was heading.
func (u *UI) signIn(w http.ResponseWriter, r *http.Request, in store.WebSignIn, next string) error {
	ctx := r.Context()
	in.UserAgent = r.UserAgent()
	tok, err := u.F.Store.OpenWebSession(ctx, in)
	if errors.Is(err, store.ErrNotFound) { // the key was removed meanwhile
		return u.loginFailed(w, r, next, "Your key can't sign in anymore.")
	} else if err != nil {
		return err
	}
	if s := viewer(r); s != nil { // don't leave the old session behind
		u.F.Store.DeleteWebSession(ctx, s.ID, sessionID(r))
	}
	u.setCookie(w, tok, int(store.WebSessionMax/time.Second))
	who, _ := u.F.Store.UserByID(ctx, in.UserID)
	target := ""
	if who != nil {
		target = who.Name
	}
	u.F.AuditEvent(ctx, who, "auth.web_signin", target, "ok", u.F.RequestIP(r), "method="+in.Method)
	u.F.Log.Info().Str("remote", r.RemoteAddr).Int64("user", in.UserID).Str("with", in.Method).Msg("web ui: signed in")
	return see(w, r, next)
}

// passkeyOptions gives a script what navigator.credentials.get needs.
func (u *UI) passkeyOptions(w http.ResponseWriter, r *http.Request) error {
	if !u.F.PasskeysWork() {
		return store.ErrNotFound
	}
	if !u.F.AllowAuthRequest("passkey-options", u.F.RequestIP(r)) {
		return forge.ErrRateLimited
	}
	c, err := u.F.PasskeyChallenge()
	return challenge(w, c, err)
}

func challenge(w http.ResponseWriter, c *forge.Challenge, err error) error {
	if err != nil {
		return err
	}
	noStore(w)
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(c)
}

// secondFactor checks what the form of the second step sent.
func (u *UI) secondFactor(r *http.Request, userID int64) (method string, passkey int64, err error) {
	ctx := r.Context()
	if answer := r.PostFormValue("credential"); answer != "" {
		who, id, err := u.F.CheckPasskey(ctx, r.PostFormValue("ticket"), answer)
		if err == nil && who.ID != userID {
			err = forge.ErrPasskey // it's a passkey of another account
		}
		return "passkey", id, err
	}
	code, check := line(r, "code"), u.F.UseRecoveryCode
	method = "recovery"
	if forge.IsAppCode(code) {
		method, check = "app", u.F.CheckTOTP
	}
	ok, err := check(ctx, userID, code)
	if err == nil && !ok {
		err = errWrongCode
	}
	return method, 0, err
}

// loginStep is the second step after a sign-in link.
func (u *UI) loginStep(w http.ResponseWriter, r *http.Request, next string) error {
	ctx, t := r.Context(), r.PostFormValue("step")
	var st loginStep
	use, err := u.F.OpenTicket("step", t, &st)
	if err != nil {
		return u.loginFailed(w, r, next, "That took too long. Get a new link.")
	}
	method, passkey, err := u.secondFactor(r, st.User)
	if err != nil {
		msg := userMsg(err)
		if msg == "" {
			return err
		}
		who, err := u.F.Store.UserByID(ctx, st.User)
		if err != nil {
			return err
		}
		d, err := u.stepPage(r, who, next)
		if err != nil {
			return err
		}
		d.Step, d.Err = t, msg
		return u.render(w, http.StatusForbidden, "step", d)
	}
	if !use() {
		return u.loginFailed(w, r, next, "This sign-in was already completed. Get a new link.")
	}
	if method == "recovery" { // a device is lost: this is where to replace it
		next = "/-/account/security"
	}
	base := st.Method
	if base == "" {
		base = "ssh"
	}
	return u.signIn(w, r, store.WebSignIn{UserID: st.User, KeyID: st.Key, PasskeyID: passkey, ExternalID: st.External, Method: base + "+" + method}, next)
}

// fresh reports with errStale that the user must show their second factor
// again before doing this. Without one, there is nothing to ask for.
func (u *UI) fresh(r *http.Request) error {
	m, err := u.F.MFA(r.Context(), viewer(r).ID)
	if err != nil || !m.On() {
		return err
	}
	at, err := u.F.Store.WebSessionVerified(r.Context(), sessionID(r))
	if err == nil && time.Since(at) > freshFor {
		err = errStale
	}
	return err
}

func verifyURL(r *http.Request) string {
	next := "/-/account/security"
	if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == r.Host && ref.Path != "/-/verify" {
		next = localPath(ref.Path)
	}
	return "/-/verify?next=" + url.QueryEscape(next)
}

// verify asks someone signed in for their second factor again.
func (u *UI) verify(w http.ResponseWriter, r *http.Request) error {
	me, next := viewer(r), localPath(r.FormValue("next"))
	if err := u.fresh(r); err == nil {
		return see(w, r, next)
	} else if !errors.Is(err, errStale) {
		return err
	}
	d, err := u.stepPage(r, me, next)
	if err != nil {
		return err
	}
	d.Verify = true
	code := 200
	if r.Method == http.MethodPost {
		noStore(w)
		ip := u.F.RequestIP(r)
		if !u.F.AllowAuthRequest("mfa-verify", ip) {
			u.F.AuditEvent(r.Context(), me, "auth.mfa_verify", me.Name, "denied", ip, "rate limited")
			d.Err = "Too many verification attempts. Wait a moment and try again."
			return u.render(w, http.StatusTooManyRequests, "step", d)
		}
		if _, _, err = u.secondFactor(r, me.ID); err == nil {
			if err = u.F.Store.VerifyWebSession(r.Context(), sessionID(r)); err != nil {
				return err
			}
			return see(w, r, next)
		}
		if d.Err = userMsg(err); d.Err == "" {
			return err
		}
		code = http.StatusForbidden
	}
	return u.render(w, code, "step", d)
}

// ---------------------------------------------------------------- settings

type securityPage struct {
	page
	MFA    forge.MFA
	Works  bool // passkeys do
	Origin string
	SSH    string
	Setup  *appSetup
	Codes  []string // recovery codes, shown once
}

type appSetupTicket struct {
	UserID int64  `json:"u"`
	Secret string `json:"s"`
}

type appSetup struct {
	QR     template.URL
	Secret string
	Ticket string
	Err    string
}

func (u *UI) securityPage(r *http.Request) (securityPage, error) {
	m, err := u.F.MFA(r.Context(), viewer(r).ID)
	return securityPage{page: u.page(r, "Two-step sign-in"), MFA: m, Works: u.F.PasskeysWork(), Origin: u.F.PasskeyOrigin(), SSH: u.F.Cfg.SSHCommand()}, err
}

func (u *UI) security(w http.ResponseWriter, r *http.Request) error {
	d, err := u.securityPage(r)
	if err != nil {
		return err
	}
	return u.render(w, 200, "security", d)
}

func (u *UI) saveSecurity(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	if err := u.fresh(r); err != nil {
		return err
	}
	before, err := u.F.MFA(ctx, me.ID)
	if err != nil {
		return err
	}
	switch r.PostFormValue("do") {
	case "app":
		secret, err := forge.NewTOTPSecret()
		if err != nil {
			return err
		}
		return u.setupApp(w, r, secret, "")
	case "app-confirm":
		var st appSetupTicket
		use, err := u.F.OpenTicket("app", r.PostFormValue("ticket"), &st)
		if err != nil || st.UserID != me.ID || st.Secret == "" {
			return forge.ErrTicket
		}
		if err := u.F.EnableTOTP(ctx, me, st.Secret, line(r, "code")); errors.Is(err, forge.ErrTooManyTries) || errors.Is(err, forge.ErrCode) {
			return u.setupApp(w, r, st.Secret, sentence(err.Error()))
		} else if err != nil {
			return err
		}
		if !use() {
			return forge.ErrTicket
		}
		return u.factorAdded(w, r, before)
	case "app-remove":
		if err := u.F.Store.DeleteTOTP(ctx, me.ID); err != nil {
			return err
		}
		u.F.AuditEvent(ctx, me, "mfa.totp_removed", me.Name, "ok", forge.ClientIP(r.RemoteAddr), "")
	case "passkey-options":
		c, err := u.F.NewPasskey(ctx, me)
		return challenge(w, c, err)
	case "passkey":
		if err := u.F.AddPasskey(ctx, me, line(r, "name"), r.PostFormValue("ticket"), r.PostFormValue("credential")); err != nil {
			return err
		}
		u.F.AuditEvent(ctx, me, "mfa.passkey_added", me.Name, "ok", forge.ClientIP(r.RemoteAddr), "")
		return u.factorAdded(w, r, before)
	case "passkey-remove":
		id, err := formID(r)
		if err != nil {
			return err
		}
		if err := u.F.Store.DeletePasskey(ctx, me.ID, id); err != nil {
			return err
		}
		u.F.AuditEvent(ctx, me, "mfa.passkey_removed", me.Name, "ok", forge.ClientIP(r.RemoteAddr), "")
	case "codes":
		if !before.On() {
			return errors.New("set up a passkey or an authenticator app first")
		}
		u.F.AuditEvent(ctx, me, "mfa.recovery_codes_rotated", me.Name, "ok", forge.ClientIP(r.RemoteAddr), "")
		return u.showCodes(w, r)
	default:
		return store.ErrNotFound
	}
	return saved(w, r, "/-/account/security")
}

// factorAdded: with the first factor come the recovery codes, and browsers
// that signed in without it have to do it again.
func (u *UI) factorAdded(w http.ResponseWriter, r *http.Request, before forge.MFA) error {
	ctx, me := r.Context(), viewer(r)
	if before.On() {
		return saved(w, r, "/-/account/security")
	}
	if err := u.F.Store.DeleteOtherWebSessions(ctx, me.ID, sessionID(r)); err != nil {
		return err
	}
	if err := u.F.Store.VerifyWebSession(ctx, sessionID(r)); err != nil {
		return err
	}
	return u.showCodes(w, r)
}

func (u *UI) showCodes(w http.ResponseWriter, r *http.Request) error {
	codes, err := u.F.NewRecoveryCodes(r.Context(), viewer(r).ID)
	if err != nil {
		return err
	}
	d, err := u.securityPage(r)
	if err != nil {
		return err
	}
	d.Codes = codes
	noStore(w)
	return u.render(w, 200, "security", d)
}

func (u *UI) setupApp(w http.ResponseWriter, r *http.Request, secret, msg string) error {
	d, err := u.securityPage(r)
	if err != nil {
		return err
	}
	c, err := qr.Encode(forge.TOTPURI(d.Site, d.Me.Name, secret), qr.M)
	if err != nil {
		return err
	}
	t, err := u.F.Ticket("app", appSetupTicket{UserID: d.Me.ID, Secret: secret}, setupTTL)
	if err != nil {
		return err
	}
	spaced := ""
	for i := 0; i < len(secret); i += 4 {
		spaced += secret[i:min(i+4, len(secret))] + " "
	}
	d.Setup = &appSetup{template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(c.PNG())), spaced[:len(spaced)-1], t, msg}
	code := 200
	if msg != "" {
		code = http.StatusUnprocessableEntity
	}
	noStore(w)
	return u.render(w, code, "security", d)
}
