package webui

import (
	"context"
	"errors"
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

func (u *UI) login(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Referrer-Policy", "no-referrer") // the code is in the URL
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	next := localPath(r.URL.Query().Get("next"))
	if code == "" && viewer(r) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return nil
	}
	d := u.loginPage(r, next)
	if code != "" {
		as, err := u.F.Store.WebLoginUser(r.Context(), code)
		if errors.Is(err, store.ErrNotFound) {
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
	if r.PostFormValue("step") != "" {
		return u.loginStep(w, r, next)
	}
	if r.PostFormValue("do") == "ldap" {
		return u.loginLDAP(w, r, next)
	}
	if answer := r.PostFormValue("credential"); answer != "" {
		who, id, err := u.F.CheckPasskey(ctx, r.PostFormValue("ticket"), answer)
		if msg := userMsg(err); msg != "" {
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
	if errors.Is(err, store.ErrNotFound) {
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
	who, ext, err := u.F.AuthenticateLDAP(ctx, r.PostFormValue("username"), r.PostFormValue("password"))
	if errors.Is(err, forge.ErrInvalidCredentials) {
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
	var linkUser *store.User
	if r.URL.Query().Get("link") == "1" {
		if viewer(r) == nil {
			http.Redirect(w, r, loginURL(r), http.StatusSeeOther)
			return nil
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			return errCrossSite
		}
		linkUser = viewer(r)
		if r.URL.Query().Get("next") == "" {
			next = "/-/account"
		}
	}
	authURL, err := u.F.StartOIDC(r.Context(), provider, next, linkUser)
	if errors.Is(err, forge.ErrNotFound) {
		return store.ErrNotFound
	}
	if err != nil {
		u.F.Log.Error().Err(err).Str("provider", provider).Msg("web ui: oidc start failed")
		return u.loginFailed(w, r, next, "Could not start sign-in with that provider. Try again later.")
	}
	http.Redirect(w, r, authURL, http.StatusFound)
	return nil
}

func (u *UI) oidcCallback(w http.ResponseWriter, r *http.Request) error {
	noStore(w)
	w.Header().Set("Referrer-Policy", "no-referrer")
	provider := r.PathValue("provider")
	if _, ok := u.F.OIDCProviderByName(provider); !ok {
		return store.ErrNotFound
	}
	if idpErr := r.URL.Query().Get("error"); idpErr != "" {
		u.F.Log.Warn().Str("provider", provider).Str("error", idpErr).Msg("web ui: oidc provider returned error")
		return u.loginFailed(w, r, "/", "Sign-in was cancelled or refused by the identity provider.")
	}
	res, err := u.F.CompleteOIDC(r.Context(), provider, r.URL.Query().Get("state"), r.URL.Query().Get("code"), viewer(r))
	if errors.Is(err, forge.ErrNotFound) {
		return store.ErrNotFound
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
	return u.signIn(w, r, store.WebSignIn{
		UserID:     res.User.ID,
		ExternalID: res.Identity.ID,
		Method:     "oidc:" + provider,
	}, next)
}

func (u *UI) logout(w http.ResponseWriter, r *http.Request) error {
	if err := u.F.Store.DeleteWebSession(r.Context(), viewer(r).ID, sessionID(r)); err != nil {
		return err
	}
	u.setCookie(w, "", -1)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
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
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	if err := u.F.Store.DeleteWebSession(r.Context(), viewer(r).ID, id); err != nil {
		return err
	}
	http.Redirect(w, r, "/-/sessions", http.StatusSeeOther)
	return nil
}
