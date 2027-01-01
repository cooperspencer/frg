package webui

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// Signing in: ssh host web-login prints a link with a one-time code. Opening
// it shows who it signs in, and only the button uses the code up, so link
// previews can't, and nobody ends up in another account without noticing.
//
// The session cookie is good for these pages only. The API, git and the
// registry don't look at it, so they need no protection against requests
// from other sites.

type session struct {
	user *store.User
	id   int64
}

type sessionKey struct{}

// viewer is who is signed in, nil for anonymous visitors.
func viewer(r *http.Request) *store.User {
	s, _ := r.Context().Value(sessionKey{}).(session)
	return s.user
}

func sessionID(r *http.Request) int64 {
	s, _ := r.Context().Value(sessionKey{}).(session)
	return s.id
}

func (u *UI) secure() bool { return strings.HasPrefix(u.F.Cfg.HTTP.PublicURL, "https://") }

// cookieName: browsers accept a __Host- cookie only over https and never let
// another subdomain set it.
func (u *UI) cookieName() string {
	if u.secure() {
		return "__Host-frg_session"
	}
	return "frg_session"
}

func (u *UI) withSession(r *http.Request) (*http.Request, error) {
	c, err := r.Cookie(u.cookieName())
	if err != nil || c.Value == "" {
		return r, nil
	}
	usr, id, err := u.F.Store.UserByWebSession(r.Context(), c.Value)
	if errors.Is(err, store.ErrNotFound) {
		return r, nil
	} else if err != nil {
		return r, err
	}
	return r.WithContext(context.WithValue(r.Context(), sessionKey{}, session{usr, id})), nil
}

func (u *UI) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: u.cookieName(), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: u.secure(), SameSite: http.SameSiteLaxMode})
}

// localPath keeps redirects after signing in on this server.
func localPath(p string) string {
	v, err := url.Parse(p)
	if err != nil || v.Scheme != "" || v.Host != "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n\t") {
		return "/"
	}
	return p
}

func loginURL(r *http.Request) string {
	next := "/"
	if r.URL.Path == "/-/login" { // its URL may hold a code
		return "/-/login"
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		next = r.URL.RequestURI()
	} else if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == r.Host {
		next = ref.RequestURI()
	}
	return "/-/login?next=" + url.QueryEscape(next)
}

type loginPage struct {
	page
	Code   string
	As     *store.User // who the code signs in
	Next   string
	Err    string
	Origin string // where passkeys work, "" for nowhere
	OIDC   []config.OIDCProvider
	LDAP   bool
}

func (u *UI) oidcStateCookieName() string {
	if u.secure() {
		return "__Host-frg_oidc_state"
	}
	return "frg_oidc_state"
}

func (u *UI) setOIDCStateCookie(w http.ResponseWriter, state string, maxAge int) {
	val := ""
	if state != "" {
		val = store.HashToken(state)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     u.oidcStateCookieName(),
		Value:    val,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   u.secure(),
		SameSite: http.SameSiteLaxMode,
	})
}

func (u *UI) login(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Referrer-Policy", "no-referrer") // the code is in the URL
	noStore(w)
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	next := localPath(r.URL.Query().Get("next"))
	if code == "" && viewer(r) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return nil
	}
	d := u.loginPage(r, next)
	if code != "" {
		if !u.F.AllowAuthRequest("login-code", u.F.RequestIP(r)) {
			w.Header().Set("Retry-After", "2")
			http.Error(w, "Too many sign-in attempts.", http.StatusTooManyRequests)
			return nil
		}
		as, err := u.F.Store.WebLoginUser(r.Context(), code)
		if errors.Is(err, store.ErrAccountSuspended) {
			d.Err = "This account is suspended. Contact an administrator."
		} else if errors.Is(err, store.ErrNotFound) {
			d.Err = "This link has expired or was already used. Get a new one."
		} else if err != nil {
			return err
		} else {
			d.Code, d.As = code, as
		}
	}
	return u.render(w, 200, "login", d)
}

func (u *UI) loginPage(r *http.Request, next string) loginPage {
	d := loginPage{
		page: u.page(r, "Sign in"),
		Next: next,
		OIDC: u.F.OIDCProviders(),
		LDAP: u.F.Cfg.Auth.LDAP.Enabled,
	}
	if u.F.PasskeysWork() {
		d.Origin = u.F.PasskeyOrigin()
	}
	return d
}

func (u *UI) loginFailed(w http.ResponseWriter, r *http.Request, next, msg string) error {
	d := u.loginPage(r, next)
	d.Err = msg
	return u.render(w, http.StatusForbidden, "login", d)
}

func (u *UI) loginPost(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Referrer-Policy", "no-referrer")
	noStore(w)
	ctx, next := r.Context(), localPath(r.PostFormValue("next"))
	ip := u.F.RequestIP(r)
	if !u.F.AllowAuthRequest("login-ip", ip) {
		u.F.AuditEvent(ctx, nil, "auth.login", "", "denied", ip, "rate limited")
		return u.render(w, http.StatusTooManyRequests, "login", func() loginPage {
			d := u.loginPage(r, next)
			d.Err = "Too many sign-in attempts. Wait a moment and try again."
			return d
		}())
	}
	if r.PostFormValue("step") != "" {
		return u.loginStep(w, r, next)
	}
	if r.PostFormValue("do") == "ldap" {
		return u.loginLDAP(w, r, next)
	}
	if answer := r.PostFormValue("credential"); answer != "" {
		who, id, err := u.F.CheckPasskey(ctx, r.PostFormValue("ticket"), answer)
		if errors.Is(err, store.ErrAccountSuspended) {
			return u.loginFailed(w, r, next, "This account is suspended. Contact an administrator.")
		}
		if msg := userMsg(err); msg != "" {
			u.F.AuditEvent(ctx, nil, "auth.passkey", "", "failed", ip, msg)
			return u.loginFailed(w, r, next, msg)
		} else if err != nil {
			return err
		}
		return u.signIn(w, r, store.WebSignIn{UserID: who.ID, PasskeyID: id, Method: "passkey"}, next)
	}
	code := strings.TrimSpace(r.PostFormValue("code"))
	if i := strings.LastIndex(code, "code="); i >= 0 { // the whole link was pasted
		code = code[i+len("code="):]
	}
	who, key, err := u.F.Store.RedeemWebLogin(ctx, code)
	if errors.Is(err, store.ErrAccountSuspended) {
		return u.loginFailed(w, r, next, "This account is suspended. Contact an administrator.")
	} else if errors.Is(err, store.ErrNotFound) {
		u.F.AuditEvent(ctx, nil, "auth.web_login", "", "failed", ip, "invalid or expired code")
		return u.loginFailed(w, r, next, "This link has expired or was already used. Get a new one.")
	} else if err != nil {
		return err
	}
	m, err := u.F.MFA(ctx, who.ID)
	if err != nil {
		return err
	}
	if !m.On() {
		return u.signIn(w, r, store.WebSignIn{UserID: who.ID, KeyID: key, Method: "ssh"}, next)
	}
	d, err := u.stepPage(r, who, next)
	if err != nil {
		return err
	}
	if d.Step, err = u.F.Ticket("step", loginStep{User: who.ID, Key: key, Method: "ssh"}, stepTTL); err != nil {
		return err
	}
	return u.render(w, 200, "step", d)
}

func (u *UI) loginLDAP(w http.ResponseWriter, r *http.Request, next string) error {
	if !u.F.Cfg.Auth.LDAP.Enabled {
		return store.ErrNotFound
	}
	ctx := r.Context()
	ip := u.F.RequestIP(r)
	user := strings.TrimSpace(r.PostFormValue("username"))
	if !u.F.AllowAuthRequest("ldap-ip", ip) || !u.F.AllowAuthRequest("ldap-user", user) {
		u.F.AuditEvent(ctx, nil, "auth.ldap", user, "denied", ip, "rate limited")
		d := u.loginPage(r, next)
		d.Err = "Too many sign-in attempts. Wait a moment and try again."
		return u.render(w, http.StatusTooManyRequests, "login", d)
	}
	who, ext, err := u.F.AuthenticateLDAP(ctx, user, r.PostFormValue("password"))
	if errors.Is(err, store.ErrAccountSuspended) {
		return u.loginFailed(w, r, next, "This account is suspended. Contact an administrator.")
	}
	if errors.Is(err, forge.ErrInvalidCredentials) {
		u.F.AuditEvent(ctx, nil, "auth.ldap", user, "failed", ip, "invalid credentials")
		return u.loginFailed(w, r, next, "Invalid username or password.")
	}
	if errors.Is(err, forge.ErrRegistrationDisabled) {
		return u.loginFailed(w, r, next, "Automatic account creation is disabled. Ask an administrator to create your account.")
	}
	if err != nil {
		u.F.Log.Error().Err(err).Msg("web ui: ldap sign-in failed")
		return u.loginFailed(w, r, next, "Could not sign in with LDAP. Try again later.")
	}
	m, err := u.F.MFA(ctx, who.ID)
	if err != nil {
		return err
	}
	if !m.On() {
		return u.signIn(w, r, store.WebSignIn{UserID: who.ID, ExternalID: ext.ID, Method: "ldap"}, next)
	}
	d, err := u.stepPage(r, who, next)
	if err != nil {
		return err
	}
	if d.Step, err = u.F.Ticket("step", loginStep{User: who.ID, External: ext.ID, Method: "ldap"}, stepTTL); err != nil {
		return err
	}
	return u.render(w, 200, "step", d)
}

func (u *UI) oidcStart(w http.ResponseWriter, r *http.Request) error {
	noStore(w)
	provider := r.PathValue("provider")
	next := localPath(r.URL.Query().Get("next"))
	// Account linking is a state-changing action and must be initiated via POST /-/auth/oidc/{provider}/link.
	if r.URL.Query().Get("link") == "1" {
		return errCrossSite
	}
	ip := u.F.RequestIP(r)
	if !u.F.AllowAuthRequest("oidc-start", ip) {
		u.F.AuditEvent(r.Context(), nil, "auth.oidc.start", provider, "denied", ip, "rate limited")
		d := u.loginPage(r, next)
		d.Err = "Too many sign-in attempts. Wait a moment and try again."
		return u.render(w, http.StatusTooManyRequests, "login", d)
	}
	authURL, state, err := u.F.StartOIDCWithState(r.Context(), provider, next, nil)
	if errors.Is(err, forge.ErrNotFound) {
		return store.ErrNotFound
	}
	if err != nil {
		u.F.Log.Error().Err(err).Str("provider", provider).Msg("web ui: oidc start failed")
		return u.loginFailed(w, r, next, "Could not start sign-in with that provider. Try again later.")
	}
	u.setOIDCStateCookie(w, state, 600)
	http.Redirect(w, r, authURL, http.StatusFound)
	return nil
}

func (u *UI) oidcLink(w http.ResponseWriter, r *http.Request) error {
	noStore(w)
	if err := u.fresh(r); err != nil {
		return err
	}
	provider := r.PathValue("provider")
	next := localPath(r.PostFormValue("next"))
	if r.PostFormValue("next") == "" {
		next = "/-/account"
	}
	ip := u.F.RequestIP(r)
	if !u.F.AllowAuthRequest("oidc-start", ip) {
		return forge.ErrRateLimited
	}
	authURL, state, err := u.F.StartOIDCWithState(r.Context(), provider, next, viewer(r))
	if errors.Is(err, forge.ErrNotFound) {
		return store.ErrNotFound
	}
	if err != nil {
		u.F.Log.Error().Err(err).Str("provider", provider).Msg("web ui: oidc link start failed")
		return errors.New("could not start account linking with that provider; try again later")
	}
	u.setOIDCStateCookie(w, state, 600)
	http.Redirect(w, r, authURL, http.StatusSeeOther)
	return nil
}

func (u *UI) oidcCallback(w http.ResponseWriter, r *http.Request) error {
	noStore(w)
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !u.F.AllowAuthRequest("oidc-callback", u.F.RequestIP(r)) {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "Too many sign-in attempts.", http.StatusTooManyRequests)
		return nil
	}
	provider := r.PathValue("provider")
	if _, ok := u.F.OIDCProviderByName(provider); !ok {
		return store.ErrNotFound
	}
	state := r.URL.Query().Get("state")
	// Verify browser-bound state cookie in constant time to stop OIDC Login CSRF.
	stateCookie, cerr := r.Cookie(u.oidcStateCookieName())
	u.setOIDCStateCookie(w, "", -1)
	if cerr != nil || state == "" || subtle.ConstantTimeCompare([]byte(stateCookie.Value), []byte(store.HashToken(state))) != 1 {
		u.F.AuditEvent(r.Context(), viewer(r), "auth.oidc.callback", provider, "denied", u.F.RequestIP(r), "missing or mismatched state cookie")
		return u.loginFailed(w, r, "/", "Sign-in could not be verified or has expired. Please try again.")
	}
	if idpErr := r.URL.Query().Get("error"); idpErr != "" {
		u.F.Log.Warn().Str("provider", provider).Str("error", idpErr).Msg("web ui: oidc provider returned error")
		return u.loginFailed(w, r, "/", "Sign-in was cancelled or refused by the identity provider.")
	}
	res, err := u.F.CompleteOIDC(r.Context(), provider, state, r.URL.Query().Get("code"), viewer(r))
	if errors.Is(err, forge.ErrNotFound) {
		return store.ErrNotFound
	}
	if errors.Is(err, store.ErrAccountSuspended) {
		return u.loginFailed(w, r, "/", "This account is suspended. Contact an administrator.")
	}
	if errors.Is(err, forge.ErrRegistrationDisabled) {
		return u.loginFailed(w, r, "/", "Automatic account creation is disabled. Ask an administrator or link your account from settings.")
	}
	if errors.Is(err, forge.ErrIdentityTaken) {
		return u.render(w, http.StatusConflict, "error", errorPage{
			page: u.page(r, "Cannot link account"),
			Code: http.StatusConflict,
			Msg:  "That external identity is already linked to another account.",
			Back: "/-/account",
		})
	}
	if errors.Is(err, forge.ErrOIDCAuth) {
		u.F.Log.Warn().Err(err).Str("provider", provider).Msg("web ui: oidc callback rejected")
		return u.loginFailed(w, r, "/", "Sign-in could not be verified or has expired. Please try again.")
	}
	if err != nil {
		u.F.Log.Error().Err(err).Str("provider", provider).Msg("web ui: oidc callback failed")
		return u.loginFailed(w, r, "/", "Sign-in failed. Try again later.")
	}
	next := localPath(res.NextURL)
	if res.Linked {
		return saved(w, r, next)
	}
	// Enforce FRG's second factor if the user has MFA enabled (do not allow OIDC
	// to silently bypass FRG MFA or mint a "fresh" MFA-verified session).
	m, err := u.F.MFA(r.Context(), res.User.ID)
	if err != nil {
		return err
	}
	if m.On() {
		d, err := u.stepPage(r, res.User, next)
		if err != nil {
			return err
		}
		if d.Step, err = u.F.Ticket("step", loginStep{User: res.User.ID, External: res.Identity.ID, Method: "oidc:" + provider}, stepTTL); err != nil {
			return err
		}
		return u.render(w, 200, "step", d)
	}
	return u.signIn(w, r, store.WebSignIn{
		UserID:     res.User.ID,
		ExternalID: res.Identity.ID,
		Method:     "oidc:" + provider,
	}, next)
}

func (u *UI) logout(w http.ResponseWriter, r *http.Request) error {
	me := viewer(r)
	if err := u.F.Store.DeleteWebSession(r.Context(), me.ID, sessionID(r)); err != nil {
		return err
	}
	u.F.AuditEvent(r.Context(), me, "session.logout", me.Name, "ok", u.F.RequestIP(r), "")
	u.setCookie(w, "", -1)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

func (u *UI) endOtherSessions(w http.ResponseWriter, r *http.Request) error {
	if err := u.F.RevokeOtherSessions(r.Context(), viewer(r), sessionID(r)); err != nil {
		return err
	}
	return saved(w, r, "/-/sessions")
}

func (u *UI) sessions(w http.ResponseWriter, r *http.Request) error {
	list, err := u.F.Store.WebSessions(r.Context(), viewer(r).ID)
	if err != nil {
		return err
	}
	return u.render(w, 200, "sessions", struct {
		page
		List    []store.WebSession
		Current int64
	}{u.page(r, "Sessions"), list, sessionID(r)})
}

func (u *UI) endSession(w http.ResponseWriter, r *http.Request) error {
	me := viewer(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	if err := u.F.Store.DeleteWebSession(r.Context(), me.ID, id); err != nil {
		return err
	}
	u.F.AuditEvent(r.Context(), me, "session.revoke", me.Name, "ok", u.F.RequestIP(r), fmt.Sprintf("session_id=%d", id))
	http.Redirect(w, r, "/-/sessions", http.StatusSeeOther)
	return nil
}
