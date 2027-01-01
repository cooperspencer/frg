package forge

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
)

var (
	// ErrInvalidCredentials is returned when username/password authentication fails.
	ErrInvalidCredentials = errors.New("invalid username or password")
	// ErrRegistrationDisabled is returned when JIT user provisioning is disabled.
	ErrRegistrationDisabled = errors.New("automatic account creation is disabled")
	// ErrOIDCAuth is returned when OIDC sign-in fails validation.
	ErrOIDCAuth = errors.New("OIDC authentication failed")
	// ErrIdentityTaken is returned when an external identity is already linked to another user.
	ErrIdentityTaken = store.ErrIdentityTaken
	// ErrOnlySignInMethod is returned when unlinking would leave a user with no sign-in method.
	ErrOnlySignInMethod = store.ErrOnlySignInMethod
)

const (
	oidcStateTTL       = 10 * time.Minute
	oidcDiscoveryTTL   = 1 * time.Hour
	oidcJWKSTTL        = 1 * time.Hour
	oidcJWKSMinRefresh = 30 * time.Second
	oidcHTTPTimeout    = 10 * time.Second
	oidcMaxDocBytes    = 1 << 20 // 1 MiB
	oidcMaxJWKSBytes   = 2 << 20 // 2 MiB
	oidcMaxJWKSKeys    = 100
	oidcClockSkew      = 60 // seconds
)

type oidcManager struct {
	mu        sync.Mutex
	client    *http.Client
	discovery map[string]*oidcDiscoveryCache
	jwks      map[string]*oidcJWKSCache
}

type oidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

type oidcDiscoveryCache struct {
	doc       oidcDiscovery
	expiresAt time.Time
}

type oidcJWK struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type oidcJWKSCache struct {
	keys        []oidcJWK
	expiresAt   time.Time
	lastRefresh time.Time
}

// OIDCResult is the outcome of a completed OIDC callback.
type OIDCResult struct {
	User     *store.User
	Identity *store.ExternalIdentity
	NextURL  string
	Linked   bool
}

func (m *oidcManager) httpClient() *http.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client == nil {
		m.client = &http.Client{
			Timeout: oidcHTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return m.client
}

// OIDCProviders returns the configured OIDC providers.
func (f *Forge) OIDCProviders() []config.OIDCProvider {
	return f.Cfg.Auth.OIDC
}

// OIDCProviderByName finds a configured OIDC provider by its slug name.
func (f *Forge) OIDCProviderByName(name string) (config.OIDCProvider, bool) {
	for _, p := range f.Cfg.Auth.OIDC {
		if p.Name == name {
			return p, true
		}
	}
	return config.OIDCProvider{}, false
}

// OIDCRedirectURI returns the callback URL registered for an OIDC provider.
func (f *Forge) OIDCRedirectURI(providerName string) string {
	return strings.TrimRight(f.Cfg.HTTP.PublicURL, "/") + "/-/auth/oidc/" + url.PathEscape(providerName) + "/callback"
}

func (f *Forge) oidcDiscover(ctx context.Context, p config.OIDCProvider) (oidcDiscovery, error) {
	now := time.Now()
	f.oidc.mu.Lock()
	if c := f.oidc.discovery[p.Name]; c != nil && now.Before(c.expiresAt) {
		doc := c.doc
		f.oidc.mu.Unlock()
		return doc, nil
	}
	f.oidc.mu.Unlock()

	discURL := strings.TrimRight(p.Issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discURL, nil)
	if err != nil {
		return oidcDiscovery{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := f.oidc.httpClient().Do(req)
	if err != nil {
		return oidcDiscovery{}, fmt.Errorf("oidc discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return oidcDiscovery{}, fmt.Errorf("oidc discovery: unexpected HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxDocBytes+1))
	if err != nil {
		return oidcDiscovery{}, fmt.Errorf("oidc discovery read: %w", err)
	}
	if len(body) > oidcMaxDocBytes {
		return oidcDiscovery{}, errors.New("oidc discovery document too large")
	}
	var doc oidcDiscovery
	if err := json.Unmarshal(body, &doc); err != nil {
		return oidcDiscovery{}, fmt.Errorf("oidc discovery json: %w", err)
	}
	if doc.Issuer != p.Issuer {
		return oidcDiscovery{}, fmt.Errorf("oidc discovery issuer mismatch: got %q, want %q", doc.Issuer, p.Issuer)
	}
	if doc.AuthorizationEndpoint == "" || doc.TokenEndpoint == "" || doc.JWKSURI == "" {
		return oidcDiscovery{}, errors.New("oidc discovery missing required endpoints")
	}
	requireHTTPS := strings.HasPrefix(strings.ToLower(p.Issuer), "https://")
	for _, ep := range []struct{ name, raw string }{
		{"authorization_endpoint", doc.AuthorizationEndpoint},
		{"token_endpoint", doc.TokenEndpoint},
		{"jwks_uri", doc.JWKSURI},
	} {
		eu, err := url.Parse(ep.raw)
		if err != nil || eu.Hostname() == "" || eu.User != nil || eu.Fragment != "" || (eu.Scheme != "https" && eu.Scheme != "http") {
			return oidcDiscovery{}, fmt.Errorf("oidc discovery invalid %s", ep.name)
		}
		if eu.Scheme != "https" && (requireHTTPS || !net.ParseIP(eu.Hostname()).IsLoopback()) {
			return oidcDiscovery{}, fmt.Errorf("oidc discovery %s must use https", ep.name)
		}
	}

	f.oidc.mu.Lock()
	if f.oidc.discovery == nil {
		f.oidc.discovery = map[string]*oidcDiscoveryCache{}
	}
	f.oidc.discovery[p.Name] = &oidcDiscoveryCache{doc: doc, expiresAt: time.Now().Add(oidcDiscoveryTTL)}
	f.oidc.mu.Unlock()
	return doc, nil
}

func (f *Forge) oidcJWKS(ctx context.Context, providerName, jwksURI string, forceRefresh bool) ([]oidcJWK, error) {
	now := time.Now()
	f.oidc.mu.Lock()
	c := f.oidc.jwks[providerName]
	if c != nil {
		if !forceRefresh && now.Before(c.expiresAt) {
			keys := c.keys
			f.oidc.mu.Unlock()
			return keys, nil
		}
		if forceRefresh && now.Sub(c.lastRefresh) < oidcJWKSMinRefresh {
			keys := c.keys
			f.oidc.mu.Unlock()
			return keys, nil
		}
	}
	f.oidc.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURI, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := f.oidc.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc jwks: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc jwks: unexpected HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxJWKSBytes+1))
	if err != nil {
		return nil, fmt.Errorf("oidc jwks read: %w", err)
	}
	if len(body) > oidcMaxJWKSBytes {
		return nil, errors.New("oidc jwks document too large")
	}
	var set struct {
		Keys []oidcJWK `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("oidc jwks json: %w", err)
	}
	if len(set.Keys) > oidcMaxJWKSKeys {
		set.Keys = set.Keys[:oidcMaxJWKSKeys]
	}

	f.oidc.mu.Lock()
	if f.oidc.jwks == nil {
		f.oidc.jwks = map[string]*oidcJWKSCache{}
	}
	f.oidc.jwks[providerName] = &oidcJWKSCache{
		keys:        set.Keys,
		expiresAt:   time.Now().Add(oidcJWKSTTL),
		lastRefresh: time.Now(),
	}
	f.oidc.mu.Unlock()
	return set.Keys, nil
}

func randomURLToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// StartOIDC creates a single-use state/nonce/PKCE record and returns the
// provider's authorization URL to redirect the browser to.
func (f *Forge) StartOIDC(ctx context.Context, providerName, nextURL string, linkUser *store.User) (string, error) {
	u, _, err := f.StartOIDCWithState(ctx, providerName, nextURL, linkUser)
	return u, err
}

// StartOIDCWithState creates a single-use state/nonce/PKCE record and returns
// both the authorization URL and the raw state token so the caller can bind it
// to a short-lived HttpOnly browser cookie (preventing OIDC Login CSRF).
func (f *Forge) StartOIDCWithState(ctx context.Context, providerName, nextURL string, linkUser *store.User) (string, string, error) {
	p, ok := f.OIDCProviderByName(providerName)
	if !ok {
		return "", "", ErrNotFound
	}
	if linkUser != nil && (linkUser.IsOrg || linkUser.Suspended) {
		return "", "", ErrForbidden
	}
	doc, err := f.oidcDiscover(ctx, p)
	if err != nil {
		return "", "", err
	}
	state, err := randomURLToken(32)
	if err != nil {
		return "", "", err
	}
	nonce, err := randomURLToken(32)
	if err != nil {
		return "", "", err
	}
	verifier, err := randomURLToken(32)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	var linkID int64
	if linkUser != nil {
		linkID = linkUser.ID
	}
	if nextURL == "" {
		nextURL = "/"
	}
	if err := f.Store.CreateOIDCState(ctx, state, store.OIDCState{
		Provider:     p.Name,
		Nonce:        nonce,
		CodeVerifier: verifier,
		NextURL:      nextURL,
		LinkUserID:   linkID,
		ExpiresAt:    time.Now().Add(oidcStateTTL),
	}); err != nil {
		return "", "", err
	}

	u, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		return "", "", fmt.Errorf("invalid authorization_endpoint: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", p.ClientID)
	q.Set("redirect_uri", f.OIDCRedirectURI(p.Name))
	q.Set("scope", strings.Join(p.EffectiveScopes(), " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), state, nil
}

// CompleteOIDC validates the callback state, exchanges the authorization code
// with PKCE, verifies the ID token cryptographically, and signs in, provisions,
// or links the user account.
func (f *Forge) CompleteOIDC(ctx context.Context, providerName, state, code string, currentUser *store.User) (*OIDCResult, error) {
	p, ok := f.OIDCProviderByName(providerName)
	if !ok {
		return nil, ErrNotFound
	}
	if state == "" || code == "" {
		return nil, fmt.Errorf("%w: missing state or authorization code", ErrOIDCAuth)
	}
	st, err := f.Store.ConsumeOIDCState(ctx, state)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: sign-in session expired or invalid; please try again", ErrOIDCAuth)
	}
	if err != nil {
		return nil, err
	}
	if st.Provider != p.Name {
		return nil, fmt.Errorf("%w: provider mismatch", ErrOIDCAuth)
	}
	if st.LinkUserID != 0 {
		if currentUser == nil || currentUser.ID != st.LinkUserID {
			return nil, fmt.Errorf("%w: account link session does not match signed-in user", ErrOIDCAuth)
		}
	}

	doc, err := f.oidcDiscover(ctx, p)
	if err != nil {
		return nil, err
	}
	idToken, err := f.oidcExchangeCode(ctx, p, doc, code, st.CodeVerifier)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOIDCAuth, err)
	}
	claims, err := f.verifyIDToken(ctx, p, doc, idToken, st.Nonce)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOIDCAuth, err)
	}

	verifiedEmail := claims.Email

	providerKey := "oidc:" + p.Name
	if st.LinkUserID != 0 {
		ext, err := f.Store.LinkExternalIdentity(ctx, currentUser.ID, providerKey, claims.Subject, verifiedEmail)
		if err != nil {
			return nil, err
		}
		f.AuditEvent(ctx, currentUser, "auth.oidc.link", currentUser.Name, "ok", "", "provider="+providerKey)
		return &OIDCResult{User: currentUser, Identity: ext, NextURL: st.NextURL, Linked: true}, nil
	}

	ext, usr, err := f.Store.UserByExternalIdentity(ctx, providerKey, claims.Subject)
	if err == nil {
		if usr.Suspended {
			f.AuditEvent(ctx, usr, "auth.oidc", usr.Name, "denied", "", "account suspended")
			return nil, store.ErrAccountSuspended
		}
		if verifiedEmail != "" && verifiedEmail != ext.Email {
			_ = f.Store.UpdateExternalIdentityEmail(ctx, ext.ID, verifiedEmail)
			ext.Email = verifiedEmail
		}
		if p.AdminGroup != "" {
			if err := f.syncExternalAdmin(ctx, usr, providerKey, slices.Contains(claims.Groups, p.AdminGroup)); err != nil {
				return nil, ErrOIDCAuth
			}
		}
		return &OIDCResult{User: usr, Identity: ext, NextURL: st.NextURL}, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if !p.AutoRegisterEnabled() {
		return nil, ErrRegistrationDisabled
	}

	emailLocal, _, _ := strings.Cut(verifiedEmail, "@")
	baseName := sanitizeUsername(claims.PreferredUsername, emailLocal, claims.Name)
	isAdmin := p.AdminGroup != "" && slices.Contains(claims.Groups, p.AdminGroup)
	ext, usr, err = f.Store.CreateExternalUser(ctx, baseName, claims.Name, verifiedEmail, isAdmin, providerKey, claims.Sub())
	if err != nil {
		return nil, err
	}
	f.AuditEvent(ctx, nil, "user.provision", usr.Name, "ok", "", "provider="+providerKey)
	return &OIDCResult{User: usr, Identity: ext, NextURL: st.NextURL}, nil
}

func (f *Forge) oidcExchangeCode(ctx context.Context, p config.OIDCProvider, doc oidcDiscovery, code, verifier string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {f.OIDCRedirectURI(p.Name)},
		"client_id":     {p.ClientID},
		"code_verifier": {verifier},
	}
	if p.ClientSecret != "" {
		form.Set("client_secret", p.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := f.oidc.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxDocBytes+1))
	if err != nil {
		return "", fmt.Errorf("token response read: %w", err)
	}
	if len(body) > oidcMaxDocBytes {
		return "", errors.New("token response too large")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint returned HTTP %d", resp.StatusCode)
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", fmt.Errorf("token response json: %w", err)
	}
	if tok.IDToken == "" {
		return "", errors.New("token response missing id_token")
	}
	return tok.IDToken, nil
}

type oidcClaims struct {
	Issuer            string
	Subject           string
	Audience          []string
	AuthorizedParty   string
	ExpiresAt         int64
	IssuedAt          int64
	NotBefore         int64
	HasExp            bool
	HasIat            bool
	HasNbf            bool
	Nonce             string
	Email             string
	EmailVerified     bool
	HasEmailVerified  bool
	Name              string
	PreferredUsername string
	Groups            []string
}

func (c oidcClaims) Sub() string { return c.Subject }

func (f *Forge) verifyIDToken(ctx context.Context, p config.OIDCProvider, doc oidcDiscovery, rawToken, expectedNonce string) (oidcClaims, error) {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return oidcClaims{}, errors.New("malformed JWT")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return oidcClaims{}, errors.New("invalid JWT header encoding")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return oidcClaims{}, errors.New("invalid JWT header JSON")
	}
	switch hdr.Alg {
	case "RS256", "RS384", "RS512", "ES256", "ES384", "ES512":
	default:
		return oidcClaims{}, fmt.Errorf("unsupported or disallowed JWT alg %q", hdr.Alg)
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return oidcClaims{}, errors.New("invalid JWT signature encoding")
	}
	signingInput := []byte(parts[0] + "." + parts[1])

	keys, err := f.oidcJWKS(ctx, p.Name, doc.JWKSURI, false)
	if err != nil {
		return oidcClaims{}, err
	}
	verified, foundKid := verifyJWTWithKeys(keys, hdr.Alg, hdr.Kid, signingInput, sigBytes)
	if !verified && (!foundKid || hdr.Kid == "") {
		// Re-fetch JWKS once (rate-limited) in case keys rotated.
		if refreshed, rerr := f.oidcJWKS(ctx, p.Name, doc.JWKSURI, true); rerr == nil {
			verified, _ = verifyJWTWithKeys(refreshed, hdr.Alg, hdr.Kid, signingInput, sigBytes)
		}
	}
	if !verified {
		return oidcClaims{}, errors.New("JWT signature verification failed")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return oidcClaims{}, errors.New("invalid JWT payload encoding")
	}
	claims, err := parseOIDCClaims(payloadBytes, p.EffectiveGroupsClaim())
	if err != nil {
		return oidcClaims{}, err
	}

	now := time.Now().Unix()
	if claims.Issuer != doc.Issuer {
		return oidcClaims{}, fmt.Errorf("invalid iss claim %q", claims.Issuer)
	}
	if claims.Subject == "" {
		return oidcClaims{}, errors.New("missing sub claim")
	}
	if !slices.Contains(claims.Audience, p.ClientID) {
		return oidcClaims{}, errors.New("aud claim does not include client_id")
	}
	// OIDC Core 1.0 §3.1.3.7: azp MUST match client_id whenever present, and
	// MUST be present when aud contains multiple audiences.
	if claims.AuthorizedParty != "" && claims.AuthorizedParty != p.ClientID {
		return oidcClaims{}, errors.New("azp claim does not match client_id")
	}
	if len(claims.Audience) > 1 && claims.AuthorizedParty == "" {
		return oidcClaims{}, errors.New("azp claim required for multi-audience ID token")
	}
	if !claims.HasExp || now >= claims.ExpiresAt+oidcClockSkew {
		return oidcClaims{}, errors.New("ID token is expired")
	}
	if !claims.HasIat || claims.IssuedAt > now+300 {
		return oidcClaims{}, errors.New("invalid iat claim")
	}
	if claims.HasNbf && now+oidcClockSkew < claims.NotBefore {
		return oidcClaims{}, errors.New("ID token is not yet valid")
	}
	if expectedNonce == "" || subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(expectedNonce)) != 1 {
		return oidcClaims{}, errors.New("nonce mismatch")
	}
	return claims, nil
}

func verifyJWTWithKeys(keys []oidcJWK, alg, kid string, signingInput, sig []byte) (verified bool, foundKid bool) {
	wantKty := "RSA"
	if strings.HasPrefix(alg, "ES") {
		wantKty = "EC"
	}
	for _, k := range keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		if k.Kty != wantKty {
			continue
		}
		if k.Alg != "" && k.Alg != alg {
			continue
		}
		if kid != "" {
			if k.Kid != kid {
				continue
			}
			foundKid = true
		}
		if verifyWithJWK(k, alg, signingInput, sig) == nil {
			return true, true
		}
	}
	return false, foundKid
}

func verifyWithJWK(k oidcJWK, alg string, signingInput, sig []byte) error {
	switch alg {
	case "RS256", "RS384", "RS512":
		pub, err := parseRSAJWK(k)
		if err != nil {
			return err
		}
		h, digest := hashForAlg(alg, signingInput)
		return rsa.VerifyPKCS1v15(pub, h, digest, sig)

	case "ES256", "ES384", "ES512":
		pub, keySize, err := parseECJWK(k, alg)
		if err != nil {
			return err
		}
		if len(sig) != 2*keySize {
			return errors.New("invalid ECDSA signature length")
		}
		_, digest := hashForAlg(alg, signingInput)
		r := new(big.Int).SetBytes(sig[:keySize])
		s := new(big.Int).SetBytes(sig[keySize:])
		if !ecdsa.Verify(pub, digest, r, s) {
			return errors.New("invalid ECDSA signature")
		}
		return nil
	default:
		return fmt.Errorf("unsupported alg %q", alg)
	}
}

func hashForAlg(alg string, data []byte) (crypto.Hash, []byte) {
	switch alg {
	case "RS256", "ES256":
		sum := sha256.Sum256(data)
		return crypto.SHA256, sum[:]
	case "RS384", "ES384":
		sum := sha512.Sum384(data)
		return crypto.SHA384, sum[:]
	default:
		sum := sha512.Sum512(data)
		return crypto.SHA512, sum[:]
	}
}

func parseRSAJWK(k oidcJWK) (*rsa.PublicKey, error) {
	nb, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil || len(nb) == 0 {
		return nil, errors.New("invalid RSA modulus")
	}
	eb, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil || len(eb) == 0 || len(eb) > 4 {
		return nil, errors.New("invalid RSA exponent")
	}
	n := new(big.Int).SetBytes(nb)
	if n.BitLen() < 2048 {
		return nil, errors.New("RSA key too small")
	}
	var e int
	for _, b := range eb {
		e = (e << 8) | int(b)
	}
	if e < 3 {
		return nil, errors.New("invalid RSA exponent value")
	}
	return &rsa.PublicKey{N: n, E: e}, nil
}

func parseECJWK(k oidcJWK, alg string) (*ecdsa.PublicKey, int, error) {
	var curve elliptic.Curve
	var keySize int
	var wantCrv string
	switch alg {
	case "ES256":
		wantCrv, curve, keySize = "P-256", elliptic.P256(), 32
	case "ES384":
		wantCrv, curve, keySize = "P-384", elliptic.P384(), 48
	case "ES512":
		wantCrv, curve, keySize = "P-521", elliptic.P521(), 66
	default:
		return nil, 0, fmt.Errorf("unsupported EC alg %q", alg)
	}
	if k.Crv != wantCrv {
		return nil, 0, fmt.Errorf("curve %q does not match alg %q", k.Crv, alg)
	}
	xb, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil || len(xb) == 0 || len(xb) > keySize {
		return nil, 0, errors.New("invalid EC x coordinate")
	}
	yb, err := base64.RawURLEncoding.DecodeString(k.Y)
	if err != nil || len(yb) == 0 || len(yb) > keySize {
		return nil, 0, errors.New("invalid EC y coordinate")
	}
	uncompressed := make([]byte, 1+2*keySize)
	uncompressed[0] = 0x04
	copy(uncompressed[1+keySize-len(xb):1+keySize], xb)
	copy(uncompressed[1+2*keySize-len(yb):], yb)
	pub, err := ecdsa.ParseUncompressedPublicKey(curve, uncompressed)
	if err != nil {
		return nil, 0, fmt.Errorf("invalid EC public key: %w", err)
	}
	return pub, keySize, nil
}

func parseOIDCClaims(payload []byte, groupsClaim string) (oidcClaims, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		return oidcClaims{}, errors.New("invalid JWT claims JSON")
	}
	var c oidcClaims
	str := func(k string) string {
		var s string
		if v, ok := raw[k]; ok {
			_ = json.Unmarshal(v, &s)
		}
		return s
	}
	num := func(k string) (int64, bool) {
		v, ok := raw[k]
		if !ok {
			return 0, false
		}
		var f float64
		if err := json.Unmarshal(v, &f); err != nil {
			return 0, false
		}
		return int64(f), true
	}
	c.Issuer = str("iss")
	c.Subject = str("sub")
	c.AuthorizedParty = str("azp")
	c.Nonce = str("nonce")
	if evRaw, ok := raw["email_verified"]; ok {
		var b bool
		if err := json.Unmarshal(evRaw, &b); err == nil {
			c.EmailVerified = b
			c.HasEmailVerified = true
		} else {
			// Non-boolean email_verified (e.g. "false") treated conservatively as unverified.
			c.EmailVerified = false
			c.HasEmailVerified = true
		}
	}
	// Identity is bound by subject. Only import a positively verified address.
	if c.EmailVerified {
		c.Email = strings.TrimSpace(str("email"))
	}
	c.Name = strings.TrimSpace(str("name"))
	c.PreferredUsername = strings.TrimSpace(str("preferred_username"))
	c.ExpiresAt, c.HasExp = num("exp")
	c.IssuedAt, c.HasIat = num("iat")
	c.NotBefore, c.HasNbf = num("nbf")

	if audRaw, ok := raw["aud"]; ok {
		var one string
		if err := json.Unmarshal(audRaw, &one); err == nil && one != "" {
			c.Audience = []string{one}
		} else {
			var many []string
			if err := json.Unmarshal(audRaw, &many); err == nil {
				c.Audience = many
			}
		}
	}
	if groupsClaim != "" {
		if gRaw, ok := raw[groupsClaim]; ok {
			var groups []string
			if err := json.Unmarshal(gRaw, &groups); err == nil {
				c.Groups = groups
			}
		}
	}
	return c, nil
}

// ------------------------------------------------------------------ shared external identity helpers

// ExternalIdentities lists the linked external identities of target (self or site admin).
func (f *Forge) ExternalIdentities(ctx context.Context, actor, target *store.User) ([]store.ExternalIdentity, error) {
	if err := canAddKeys(actor, target); err != nil {
		return nil, err
	}
	return f.Store.ExternalIdentities(ctx, target.ID)
}

// HasOtherLoginMethod reports whether target has another sign-in method besides excludeExtID.
func (f *Forge) HasOtherLoginMethod(ctx context.Context, userID, excludeExtID int64) (bool, error) {
	return f.Store.HasOtherLoginMethod(ctx, userID, excludeExtID)
}

// UnlinkExternalIdentity removes a linked external identity from target.
// Self-service unlinking refuses to remove the user's only sign-in method.
func (f *Forge) UnlinkExternalIdentity(ctx context.Context, actor, target *store.User, id int64) error {
	if err := canAddKeys(actor, target); err != nil {
		return err
	}
	provider, err := f.Store.DeleteExternalIdentity(ctx, target.ID, id, actor.ID == target.ID)
	if err != nil {
		return err
	}
	f.audited(ctx, actor, "external_identity.unlink", target.Name, "provider=%s", provider)
	return nil
}

// syncExternalAdmin updates u's site admin flag according to external group membership,
// never stripping the last remaining site admin.
func (f *Forge) syncExternalAdmin(ctx context.Context, u *store.User, provider string, wantAdmin bool) error {
	if u == nil || u.IsOrg {
		return ErrForbidden
	}
	if u.IsAdmin == wantAdmin {
		return nil
	}
	if err := f.Store.SetAdmin(ctx, u.ID, wantAdmin); err != nil {
		f.Log.Warn().Err(err).Str("user", u.Name).Str("provider", provider).Bool("want_admin", wantAdmin).
			Msg("external auth: could not sync admin flag")
		f.AuditEvent(ctx, u, "auth.role_sync", provider, "denied", "", "could not sync site admin role")
		return err
	}
	f.revokeUserSessions(u.ID)
	f.CloseUserDebugSessions(u.ID)
	u.IsAdmin = wantAdmin
	f.audited(ctx, nil, "user.set_admin", u.Name, "admin=%v provider=%s", wantAdmin, provider)
	return nil
}

// sanitizeUsername converts candidate strings into a valid FRG username base.
func sanitizeUsername(candidates ...string) string {
	for _, raw := range candidates {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		var b strings.Builder
		prevDash := false
		for _, r := range s {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '.' {
				b.WriteRune(r)
				prevDash = false
			} else if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
		clean := strings.Trim(b.String(), ".-")
		for strings.HasSuffix(clean, ".git") || strings.HasSuffix(clean, ".wiki") {
			clean = strings.TrimSuffix(clean, ".git")
			clean = strings.TrimSuffix(clean, ".wiki")
			clean = strings.Trim(clean, ".-")
		}
		if len(clean) > 56 {
			clean = strings.TrimRight(clean[:56], ".-")
		}
		if clean != "" && store.ValidUserName(clean) == nil {
			return clean
		}
	}
	return "user"
}
