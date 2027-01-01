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
	adminKnown := false
	if cfg.AdminGroupDN != "" {
		isAdminGroup, adminKnown = f.ldapIsAdminMember(conn, cfg.BindDN, cfg.BindPassword, cfg.AdminGroupDN, entry, uidVal)
	}

	subject := strings.TrimSpace(entry.DN)
	ext, usr, err := f.Store.UserByExternalIdentity(ctx, "ldap", subject)
	if err == nil {
		if usr.Suspended {
			f.AuditEvent(ctx, usr, "auth.ldap", usr.Name, "denied", "", "account suspended")
			return nil, nil, store.ErrAccountSuspended
		}
		if email != "" && email != ext.Email {
			_ = f.Store.UpdateExternalIdentityEmail(ctx, ext.ID, email)
			ext.Email = email
		}
		if cfg.AdminGroupDN != "" {
			if !adminKnown {
				f.AuditEvent(ctx, usr, "auth.role_sync", "ldap", "denied", "", "group membership unavailable")
				return nil, nil, ErrInvalidCredentials
			}
			if err := f.syncExternalAdmin(ctx, usr, "ldap", isAdminGroup); err != nil {
				return nil, nil, ErrInvalidCredentials
			}
		}
		return usr, ext, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}
	if cfg.AdminGroupDN != "" && !adminKnown {
		return nil, nil, ErrInvalidCredentials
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
	f.AuditEvent(ctx, nil, "user.provision", usr.Name, "ok", "", "provider=ldap")
	return usr, ext, nil
}

func (f *Forge) ldapIsAdminMember(conn *ldap.Conn, bindDN, bindPassword, adminGroupDN string, userEntry ldap.Entry, uid string) (isMember bool, ok bool) {
	if groups := userEntry.Values("memberOf"); len(groups) > 0 {
		for _, g := range groups {
			if sameLDAPDN(g, adminGroupDN) {
				return true, true
			}
		}
		return false, true
	}
	// Fallback when the directory does not populate memberOf: inspect ONLY the
	// exact adminGroupDN object (baseObject scope = 0), never descendants.
	if bindDN != "" {
		if err := conn.Bind(bindDN, bindPassword); err != nil {
			f.Log.Warn().Err(err).Msg("ldap: service bind failed during admin group check; preserving existing admin role")
			return false, false
		}
	}
	flt := "(|(member=" + ldap.EscapeFilter(userEntry.DN) + ")(uniqueMember=" + ldap.EscapeFilter(userEntry.DN) + ")(memberUid=" + ldap.EscapeFilter(uid) + "))"
	entries, err := conn.SearchBase(adminGroupDN, flt, []string{"dn"}, 1, int(ldapTimeout/time.Second))
	if err != nil {
		f.Log.Warn().Err(err).Msg("ldap: admin group base search failed; preserving existing admin role")
		return false, false
	}
	return len(entries) > 0, true
}

func sameLDAPDN(a, b string) bool {
	return normalizeDN(a) == normalizeDN(b)
}

// normalizeDN normalizes an RFC 4514 Distinguished Name while respecting
// backslash-escaped commas (\,) and trimming whitespace around RDN separators.
func normalizeDN(dn string) string {
	var parts []string
	var cur strings.Builder
	escaped := false
	for i := 0; i < len(dn); i++ {
		c := dn[i]
		if escaped {
			cur.WriteByte('\\')
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == ',' {
			parts = append(parts, normalizeRDN(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if escaped {
		cur.WriteByte('\\')
	}
	if cur.Len() > 0 {
		parts = append(parts, normalizeRDN(cur.String()))
	}
	return strings.Join(parts, ",")
}

func normalizeRDN(rdn string) string {
	rdn = strings.TrimSpace(rdn)
	if k, v, ok := strings.Cut(rdn, "="); ok {
		return strings.ToLower(strings.TrimSpace(k)) + "=" + strings.ToLower(strings.TrimSpace(v))
	}
	return strings.ToLower(rdn)
}
