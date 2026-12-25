package webui

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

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
	Code string
	As   *store.User // who the code signs in
	Next string
	Err  string
}

func (u *UI) login(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Referrer-Policy", "no-referrer") // the code is in the URL
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	next := localPath(r.URL.Query().Get("next"))
	if code == "" && viewer(r) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return nil
	}
	d := loginPage{page: u.page(r, "Sign in"), Next: next}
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

func (u *UI) loginPost(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Referrer-Policy", "no-referrer")
	code := strings.TrimSpace(r.PostFormValue("code"))
	if i := strings.LastIndex(code, "code="); i >= 0 { // the whole link was pasted
		code = code[i+len("code="):]
	}
	next := localPath(r.PostFormValue("next"))
	tok, err := u.F.Store.RedeemWebLogin(r.Context(), code, r.UserAgent())
	if errors.Is(err, store.ErrNotFound) {
		return u.render(w, http.StatusForbidden, "login", loginPage{page: u.page(r, "Sign in"), Next: next,
			Err: "This link has expired or was already used. Get a new one."})
	} else if err != nil {
		return err
	}
	if s := viewer(r); s != nil { // don't leave the old session behind
		u.F.Store.DeleteWebSession(r.Context(), s.ID, sessionID(r))
	}
	u.setCookie(w, tok, int(store.WebSessionMax/time.Second))
	u.F.Log.Info().Str("remote", r.RemoteAddr).Msg("web ui: signed in")
	http.Redirect(w, r, next, http.StatusSeeOther)
	return nil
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
