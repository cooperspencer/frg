package webui

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
)

// The signed-in user's own settings, and those of organizations.

type tokenScope struct{ Scope, Label string }

var tokenScopes = []tokenScope{{store.ScopeCode, "Code"}, {store.ScopeIssues, "Issues and pull requests"},
	{store.ScopeCI, "Pipelines"}, {store.ScopePackages, "Packages"}}

var tokenExpiries = []string{"7 days", "30 days", "90 days", "1 year"}

type linkedIdentity struct {
	store.ExternalIdentity
	Label     string
	CanUnlink bool
}

type accountPage struct {
	page
	Section       string
	Current       string // the theme saved for the account
	Default       string
	Themes        []string
	SMTPEnabled   bool
	Keys          []store.SSHKey
	GPG           []store.GPGKey
	Tokens        []store.AccessToken
	Identities    []linkedIdentity
	OIDCProviders []config.OIDCProvider
	Now           time.Time
	Scopes        []tokenScope
	Expiries      []string
	Secrets       []forge.SecretInfo
	Variables     []forge.VariableInfo
	NewToken      string // shown once
	NewWhat       string
	API           string
}

func (u *UI) accountPage(r *http.Request) (accountPage, error) {
	ctx := r.Context()
	d := accountPage{page: u.page(r, "Settings"), Section: r.PathValue("section"), Now: time.Now(),
		SMTPEnabled: u.F.Cfg.SMTP.Enabled,
		Scopes:      tokenScopes, Expiries: tokenExpiries, API: u.F.Cfg.HTTP.PublicURL + "/api/v1/user"}
	var err error
	switch d.Section {
	case "":
		d.Current, d.Default, d.Themes = u.F.Store.UserTheme(ctx, d.Me.ID), cmp.Or(u.F.Cfg.Theme, tui.DefaultTheme.Name), tui.ThemeNames()
		d.OIDCProviders = u.F.OIDCProviders()
		exts, lerr := u.F.ExternalIdentities(ctx, d.Me, d.Me)
		if lerr != nil {
			return d, lerr
		}
		for _, ext := range exts {
			canUnlink, uerr := u.F.HasOtherLoginMethod(ctx, d.Me.ID, ext.ID)
			if uerr != nil {
				return d, uerr
			}
			label := ext.Provider
			if ext.Provider == "ldap" {
				label = "LDAP"
			} else if name, ok := strings.CutPrefix(ext.Provider, "oidc:"); ok {
				if p, found := u.F.OIDCProviderByName(name); found {
					label = p.Label()
				} else {
					label = name
				}
			}
			d.Identities = append(d.Identities, linkedIdentity{ExternalIdentity: ext, Label: label, CanUnlink: canUnlink})
		}
	case "keys":
		if d.Keys, err = u.F.Store.SSHKeys(ctx, d.Me.ID); err == nil {
			d.GPG, err = u.F.GPGKeys(ctx, d.Me.ID)
		}
	case "tokens":
		d.Tokens, err = u.F.Store.AccessTokens(ctx, d.Me.ID)
	case "secrets":
		d.Secrets, err = u.F.OwnerSecrets(ctx, d.Me, d.Me)
	case "variables":
		d.Variables, err = u.F.OwnerVariables(ctx, d.Me, d.Me)
	default:
		err = store.ErrNotFound
	}
	return d, err
}

func (u *UI) account(w http.ResponseWriter, r *http.Request) error {
	d, err := u.accountPage(r)
	if err != nil {
		return err
	}
	return u.render(w, 200, "account", d)
}

func (u *UI) saveAccount(w http.ResponseWriter, r *http.Request) error {
	ctx, me, section := r.Context(), viewer(r), r.PathValue("section")
	at := "/-/account"
	if section != "" {
		at += "/" + section
	}
	what := section + ":" + r.PostFormValue("do")
	if what == "keys:add" || what == "keys:access" || what == "keys:remove" || what == "keys:gpg" || what == "keys:gpg-remove" ||
		what == "tokens:create" || what == "tokens:rotate" || what == ":unlink" || what == ":rename" || section == "secrets" || section == "variables" { // sensitive account controls
		if err := u.fresh(r); err != nil {
			return err
		}
	}
	var err error
	switch what {
	case ":profile":
		on := ticked(r, "email_notifications")
		err = u.F.UpdateAccount(ctx, me, me, line(r, "full_name"), line(r, "email"), &on)
	case ":rename":
		err = u.F.RenameUser(ctx, me, me, line(r, "name"))
	case ":unlink":
		var id int64
		if id, err = formID(r); err == nil {
			err = u.F.UnlinkExternalIdentity(ctx, me, me, id)
		}
	case ":theme":
		name := r.PostFormValue("theme")
		if name != "" {
			t, ok := tui.ThemeByName(name)
			if !ok {
				return fmt.Errorf("there is no theme %q", name)
			}
			name = t.Name
		}
		err = u.F.Store.SetUserTheme(ctx, me.ID, name)
	case "keys:add":
		err = u.F.AddKeyWithAccess(ctx, me, me, line(r, "key"), r.PostFormValue("access"))
	case "keys:access":
		var id int64
		if id, err = formID(r); err == nil {
			err = u.F.SetKeyAccess(ctx, me, id, r.PostFormValue("access"))
		}
	case "keys:remove":
		var id int64
		if id, err = formID(r); err == nil {
			err = u.F.DeleteKey(ctx, me, id)
		}
	case "keys:gpg":
		_, err = u.F.AddGPGKey(ctx, me, me, text(r, "key"))
	case "keys:gpg-remove":
		var id int64
		if id, err = formID(r); err == nil {
			err = u.F.DeleteGPGKey(ctx, me, id)
		}
	case "tokens:create":
		return u.newToken(w, r)
	case "tokens:rotate":
		id, rerr := formID(r)
		if rerr != nil {
			return rerr
		}
		tok, rerr := u.F.RotateAccessToken(ctx, me, id)
		if rerr != nil {
			return rerr
		}
		d, derr := u.accountPage(r)
		if derr != nil {
			return derr
		}
		d.NewToken, d.NewWhat = tok, "rotated token (previous secret revoked immediately)"
		noStore(w)
		return u.render(w, 200, "account", d)
	case "tokens:revoke":
		var id int64
		if id, err = formID(r); err == nil {
			err = u.F.RevokeAccessToken(ctx, me, me, id)
		}
	default:
		err = store.ErrNotFound
		if section == "secrets" || section == "variables" {
			err = u.ownerSecret(r, me)
		}
	}
	if err != nil {
		return err
	}
	return saved(w, r, at)
}

// ownerSecret handles what accounts and organizations have in common: CI
// secrets and variables for all their repositories, and keys that sign their
// packages.
func (u *UI) ownerSecret(r *http.Request, owner *store.User) error {
	ctx, me := r.Context(), viewer(r)
	switch do := r.PostFormValue("do"); do {
	case "set":
		return u.F.SetOwnerSecret(ctx, me, owner, line(r, "name"), text(r, "value"), keepOr(ticked(r, "protected")))
	case "protect", "unprotect":
		return u.F.ProtectOwnerSecret(ctx, me, owner, r.PostFormValue("id"), do == "protect")
	case "remove":
		return u.F.DeleteOwnerSecret(ctx, me, owner, r.PostFormValue("id"))
	case "var-set":
		return u.F.SetOwnerVariable(ctx, me, owner, line(r, "name"), text(r, "value"))
	case "var-remove":
		return u.F.DeleteOwnerVariable(ctx, me, owner, r.PostFormValue("id"))
	case "rotate":
		_, err := u.F.RotateSigningKey(ctx, me, owner, r.PostFormValue("id"))
		return err
	}
	return store.ErrNotFound
}

// newToken shows the new token on the page that creates it, the only time it
// can be seen.
func (u *UI) newToken(w http.ResponseWriter, r *http.Request) error {
	scopes := "*"
	if !ticked(r, "full") {
		var parts []string
		for _, s := range tokenScopes {
			if lvl := r.PostFormValue(s.Scope); lvl == "read" || lvl == "write" {
				parts = append(parts, s.Scope+":"+lvl)
			}
		}
		for _, s := range []string{store.ScopeAdmin, store.ScopeSite} {
			if ticked(r, s) {
				parts = append(parts, s)
			}
		}
		if len(parts) == 0 {
			return fmt.Errorf("choose what the token may do")
		}
		scopes = strings.Join(parts, " ")
	}
	g, err := forge.GrantFrom(scopes, line(r, "repos"))
	if err != nil {
		return err
	}
	exp, err := forge.ParseExpiry(cmp.Or(line(r, "until"), line(r, "expires")), time.Now())
	if err != nil {
		return err
	}
	tok, err := u.F.CreateToken(r.Context(), viewer(r), forge.TokenSpec{Name: line(r, "name"), Grant: g, Expires: exp})
	if err != nil {
		return err
	}
	d, err := u.accountPage(r)
	if err != nil {
		return err
	}
	d.NewToken, d.NewWhat = tok, g.Summary()
	w.Header().Set("Cache-Control", "no-store")
	return u.render(w, 200, "account", d)
}

// signingKey is the public key that packages of an owner are signed with.
func (u *UI) signingKey(w http.ResponseWriter, r *http.Request) error {
	o, err := u.F.Store.UserByName(r.Context(), r.PathValue("owner"))
	if err != nil {
		return err
	}
	kind := r.PathValue("kind")
	if kind != store.SigningKeyPGP && kind != store.SigningKeyRSA {
		return store.ErrNotFound
	}
	var k *store.PkgSigningKey
	if u.F.CanManageOwnerSecrets(r.Context(), viewer(r), o) {
		k, err = u.F.SigningPublicKey(r.Context(), o, kind)
	} else {
		k, err = u.F.ExistingSigningPublicKey(r.Context(), o, kind)
	}
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, err = w.Write([]byte(k.PublicKey))
	return err
}

// ---------------------------------------------------------------- organizations

type orgRow struct {
	*store.User
	Role    string // the viewer's, "" for site admins who aren't members
	Members int
}

func (u *UI) orgs(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	if r.Method == http.MethodPost {
		o, err := u.F.CreateOrg(ctx, me, line(r, "name"))
		if err != nil {
			return err
		}
		return saved(w, r, "/-/orgs/"+o.Name)
	}
	users, err := u.F.Store.ListUsers(ctx)
	if err != nil {
		return err
	}
	d := struct {
		page
		Orgs []orgRow
	}{page: u.page(r, "Organizations")}
	for _, o := range users {
		if !o.IsOrg || !u.F.CanViewOrg(ctx, me, o) {
			continue
		}
		role, err := u.F.Store.OrgRole(ctx, o.ID, me.ID)
		if err != nil {
			return err
		}
		ms, err := u.F.Store.OrgMembers(ctx, o.ID)
		if err != nil {
			return err
		}
		d.Orgs = append(d.Orgs, orgRow{o, role, len(ms)})
	}
	return u.render(w, 200, "orgs", d)
}

// orgOf resolves the organization in the URL for its members.
func (u *UI) orgOf(r *http.Request) (*store.User, error) {
	o, err := u.F.Store.UserByName(r.Context(), r.PathValue("org"))
	if err == nil && (!o.IsOrg || !u.F.CanViewOrg(r.Context(), viewer(r), o)) {
		err = store.ErrNotFound
	}
	return o, err
}

func (u *UI) org(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	o, err := u.orgOf(r)
	if err != nil {
		return err
	}
	d := struct {
		page
		Org       *store.User
		Members   []store.OrgMember
		Manage    bool
		Secrets   []forge.SecretInfo
		Variables []forge.VariableInfo
	}{page: u.page(r, o.Name), Org: o, Manage: u.F.CanManageOrg(ctx, me, o)}
	if d.Members, err = u.F.Store.OrgMembers(ctx, o.ID); err != nil {
		return err
	}
	if d.Manage {
		if d.Secrets, err = u.F.OwnerSecrets(ctx, me, o); err != nil {
			return err
		}
		if d.Variables, err = u.F.OwnerVariables(ctx, me, o); err != nil {
			return err
		}
	}
	return u.render(w, 200, "org", d)
}

func (u *UI) saveOrg(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	if err := u.fresh(r); err != nil {
		return err
	}
	o, err := u.orgOf(r)
	if err != nil {
		return err
	}
	switch r.PostFormValue("do") {
	case "member":
		err = u.F.SetOrgMember(ctx, me, o, line(r, "user"), r.PostFormValue("role"))
	case "member-remove":
		var id int64
		if id, err = formID(r); err == nil {
			err = u.F.RemoveOrgMember(ctx, me, o, id)
		}
	case "rename":
		err = u.F.RenameUser(ctx, me, o, line(r, "name"))
	default:
		err = u.ownerSecret(r, o)
	}
	if err != nil {
		return err
	}
	if !u.F.CanViewOrg(ctx, me, o) { // left it
		return see(w, r, "/-/orgs")
	}
	return saved(w, r, "/-/orgs/"+o.Name)
}
