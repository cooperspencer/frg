package forge

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/auth/ldap"
	"github.com/cooperspencer/frg/internal/store"
)

const ldapTimeout = 10 * time.Second

// AuthenticateLDAP verifies username and password against the configured LDAPv3
// directory and returns the provisioned or matched FRG user and external identity.
func (f *Forge) AuthenticateLDAP(ctx context.Context, username, password string) (*store.User, *store.ExternalIdentity, error) {
	cfg := f.Cfg.Auth.LDAP
	if !cfg.Enabled {
		return nil, nil, ErrForbidden
	}
	username = strings.TrimSpace(username)
	// Never allow anonymous or unauthenticated LDAP binds.
	if username == "" || password == "" || len(username) > 256 || len(password) > 1024 ||
		strings.ContainsRune(username, 0) || strings.ContainsRune(password, 0) {
		return nil, nil, ErrInvalidCredentials
	}

	ctx, cancel := context.WithTimeout(ctx, ldapTimeout)
	defer cancel()

	var tlsCfg *tls.Config
	if cfg.InsecureSkipVerify {
		tlsCfg = &tls.Config{InsecureSkipVerify: true}
	}
	conn, err := ldap.Dial(ctx, cfg.URL, cfg.StartTLS, tlsCfg)
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()

	if cfg.BindDN != "" {
		if err := conn.Bind(cfg.BindDN, cfg.BindPassword); err != nil {
			return nil, nil, err
		}
	}

	// Strictly escape username per RFC 4515 before inserting into user_filter.
	escapedUser := ldap.EscapeFilter(username)
	filter := strings.ReplaceAll(cfg.EffectiveUserFilter(), "%s", escapedUser)

	userAttr := cfg.EffectiveUsernameAttr()
	emailAttr := cfg.EffectiveEmailAttr()
	nameAttr := cfg.EffectiveNameAttr()
	attrs := []string{userAttr, emailAttr, nameAttr}
	if cfg.AdminGroupDN != "" {
		attrs = append(attrs, "memberOf")
	}

	entries, err := conn.Search(cfg.UserBaseDN, filter, attrs, 2, int(ldapTimeout/time.Second))
	if err != nil {
		var rerr *ldap.ResultError
		if errors.As(err, &rerr) && rerr.Code == ldap.ResultSizeLimitExceeded {
			f.Log.Warn().Str("username", username).Msg("ldap: search matched multiple entries")
			return nil, nil, ErrInvalidCredentials
		}
		return nil, nil, err
	}
	if len(entries) != 1 {
		if len(entries) > 1 {
			f.Log.Warn().Str("username", username).Int("matches", len(entries)).Msg("ldap: search matched multiple entries")
		}
		return nil, nil, ErrInvalidCredentials
	}
	entry := entries[0]
	if strings.TrimSpace(entry.DN) == "" {
		return nil, nil, ErrInvalidCredentials
	}

	// Authenticate by binding as the matched user DN with the supplied password.
	if err := conn.Bind(entry.DN, password); err != nil {
		var rerr *ldap.ResultError
		if errors.As(err, &rerr) && rerr.Code == ldap.ResultInvalidCredentials {
			return nil, nil, ErrInvalidCredentials
		}
		// Treat any user bind refusal as invalid credentials rather than an internal error.
		if errors.As(err, &rerr) {
			return nil, nil, ErrInvalidCredentials
		}
		return nil, nil, err
	}

	uidVal := strings.TrimSpace(entry.First(userAttr))
	if uidVal == "" {
		uidVal = username
	}
	email := strings.TrimSpace(entry.First(emailAttr))
	fullName := strings.TrimSpace(entry.First(nameAttr))

	isAdminGroup := false
	if cfg.AdminGroupDN != "" {
		isAdminGroup = f.ldapIsAdminMember(conn, cfg.BindDN, cfg.BindPassword, cfg.AdminGroupDN, entry, uidVal)
	}

	subject := strings.TrimSpace(entry.DN)
	ext, usr, err := f.Store.UserByExternalIdentity(ctx, "ldap", subject)
	if err == nil {
		if email != "" && email != ext.Email {
			_ = f.Store.UpdateExternalIdentityEmail(ctx, ext.ID, email)
			ext.Email = email
		}
		if cfg.AdminGroupDN != "" {
			f.syncExternalAdmin(ctx, usr, "ldap", isAdminGroup)
		}
		return usr, ext, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}
	if !cfg.AutoRegisterEnabled() {
		return nil, nil, ErrRegistrationDisabled
	}

	emailLocal, _, _ := strings.Cut(email, "@")
	baseName := sanitizeUsername(uidVal, emailLocal, fullName)
	ext, usr, err = f.Store.CreateExternalUser(ctx, baseName, fullName, email, isAdminGroup, "ldap", subject)
	if err != nil {
		return nil, nil, err
	}
	f.audit(nil).Str("user", usr.Name).Str("provider", "ldap").Bool("admin", usr.IsAdmin).Msg("user provisioned via external auth")
	return usr, ext, nil
}

func (f *Forge) ldapIsAdminMember(conn *ldap.Conn, bindDN, bindPassword, adminGroupDN string, userEntry ldap.Entry, uid string) bool {
	if groups := userEntry.Values("memberOf"); len(groups) > 0 {
		for _, g := range groups {
			if sameLDAPDN(g, adminGroupDN) {
				return true
			}
		}
		return false
	}
	// Fallback when the directory does not populate memberOf: search the group entry directly.
	if bindDN != "" {
		if err := conn.Bind(bindDN, bindPassword); err != nil {
			return false
		}
	}
	flt := "(|(member=" + ldap.EscapeFilter(userEntry.DN) + ")(uniqueMember=" + ldap.EscapeFilter(userEntry.DN) + ")(memberUid=" + ldap.EscapeFilter(uid) + "))"
	entries, err := conn.Search(adminGroupDN, flt, []string{"dn"}, 1, int(ldapTimeout/time.Second))
	return err == nil && len(entries) > 0
}

func sameLDAPDN(a, b string) bool {
	return normalizeDN(a) == normalizeDN(b)
}

func normalizeDN(dn string) string {
	parts := strings.Split(dn, ",")
	for i, p := range parts {
		parts[i] = strings.ToLower(strings.TrimSpace(p))
	}
	return strings.Join(parts, ",")
}
