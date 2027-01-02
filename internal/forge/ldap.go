package forge

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"

	"github.com/cooperspencer/frg/internal/store"
)

const (
	ldapTimeout  = 10 * time.Second // for a whole login
	ldapMaxBytes = 1 << 20          // that a directory may send for one
)

// ldapConn ends a connection that sends more than a login needs.
type ldapConn struct {
	net.Conn
	left int
}

func (c *ldapConn) Read(b []byte) (int, error) {
	if c.left <= 0 {
		return 0, errors.New("ldap: the directory sent too much data")
	}
	n, err := c.Conn.Read(b[:min(len(b), c.left)])
	c.left -= n
	return n, err
}

// dialLDAP connects to an ldap:// or ldaps:// URL. Everything on the connection
// has to be done by the deadline of ctx.
func dialLDAP(ctx context.Context, rawURL string, startTLS bool, tlsCfg *tls.Config) (*ldap.Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = ldap.DefaultLdapPort
		if u.Scheme == "ldaps" {
			port = ldap.DefaultLdapsPort
		}
	}
	tlsCfg = tlsCfg.Clone()
	tlsCfg.ServerName, tlsCfg.MinVersion = u.Hostname(), tls.VersionTLS12

	nc, err := new(net.Dialer).DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return nil, err
	}
	if d, ok := ctx.Deadline(); ok {
		nc.SetDeadline(d)
	}
	nc = &ldapConn{nc, ldapMaxBytes}
	if u.Scheme == "ldaps" {
		tc := tls.Client(nc, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			nc.Close()
			return nil, fmt.Errorf("ldaps: %w", err)
		}
		nc = tc
	}
	conn := ldap.NewConn(nc, u.Scheme == "ldaps")
	conn.Start()
	if startTLS {
		if err := conn.StartTLS(tlsCfg); err != nil {
			conn.Close()
			return nil, fmt.Errorf("ldap starttls: %w", err)
		}
	}
	return conn, nil
}

// ldapSearch asks for at most limit entries at or below base.
func ldapSearch(conn *ldap.Conn, base string, scope, limit int, filter string, attrs ...string) ([]*ldap.Entry, error) {
	req := ldap.NewSearchRequest(base, scope, ldap.NeverDerefAliases, limit, int(ldapTimeout/time.Second), false, filter, attrs, nil)
	req.EnforceSizeLimit = true
	res, err := conn.Search(req)
	if err != nil {
		return nil, err
	}
	return res.Entries, nil
}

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

	conn, err := dialLDAP(ctx, cfg.URL, cfg.StartTLS, &tls.Config{InsecureSkipVerify: cfg.InsecureSkipVerify})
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

	entries, err := ldapSearch(conn, cfg.UserBaseDN, ldap.ScopeWholeSubtree, 2, filter, attrs...)
	if err != nil {
		if errors.Is(err, ldap.ErrSizeLimitExceeded) || ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) {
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
		// Treat any user bind refusal as invalid credentials rather than an internal error.
		// The library's own errors, such as a lost connection, start at ErrorNetwork.
		var lerr *ldap.Error
		if errors.As(err, &lerr) && lerr.ResultCode < ldap.ErrorNetwork {
			return nil, nil, ErrInvalidCredentials
		}
		return nil, nil, err
	}

	uidVal := strings.TrimSpace(entry.GetEqualFoldAttributeValue(userAttr))
	if uidVal == "" {
		uidVal = username
	}
	email := strings.TrimSpace(entry.GetEqualFoldAttributeValue(emailAttr))
	fullName := strings.TrimSpace(entry.GetEqualFoldAttributeValue(nameAttr))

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

func (f *Forge) ldapIsAdminMember(conn *ldap.Conn, bindDN, bindPassword, adminGroupDN string, userEntry *ldap.Entry, uid string) (isMember bool, ok bool) {
	if groups := userEntry.GetEqualFoldAttributeValues("memberOf"); len(groups) > 0 {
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
	entries, err := ldapSearch(conn, adminGroupDN, ldap.ScopeBaseObject, 1, flt, "dn")
	if err != nil {
		f.Log.Warn().Err(err).Msg("ldap: admin group base search failed; preserving existing admin role")
		return false, false
	}
	return len(entries) > 0, true
}

// sameLDAPDN compares two names. Case and spaces around the parts don't matter,
// nor does how a character is escaped: a comma can be \, or \2C.
func sameLDAPDN(a, b string) bool {
	x, err := ldap.ParseDN(a)
	y, err2 := ldap.ParseDN(b)
	if err != nil || err2 != nil {
		return strings.EqualFold(a, b)
	}
	return x.EqualFold(y)
}
