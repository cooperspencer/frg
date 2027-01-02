package forge

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cooperspencer/frg/internal/logging"
	"github.com/cooperspencer/frg/internal/store"
)

// ErrRateLimited is returned when an authentication or sensitive endpoint
// exceeds its configured request budget.
var ErrRateLimited = errors.New("too many requests; please wait and try again")

// ErrAccountSuspended is returned when a suspended user attempts to sign in or
// access resources.
var ErrAccountSuspended = store.ErrAccountSuspended

// ------------------------------------------------------------------ security metrics counters

// SecurityMetricsSnapshot reports process-wide security event counters for
// Prometheus /metrics (strictly bounded low-cardinality labels).
type SecurityMetricsSnapshot struct {
	AuthEvents    map[string]uint64 // "<kind>|<outcome>" -> count
	RateLimitHits map[string]uint64 // "<scope>" -> count
	SSHActive     int64
	AuditFailures uint64
	Draining      bool
}

type securityMetrics struct {
	mu            sync.Mutex
	authEvents    map[string]uint64
	rateLimitHits map[string]uint64
	sshActive     atomic.Int64
	auditFailures atomic.Uint64
}

func (m *securityMetrics) incAuth(kind, outcome string) {
	if kind == "" || outcome == "" {
		return
	}
	key := kind + "|" + outcome
	m.mu.Lock()
	if m.authEvents == nil {
		m.authEvents = make(map[string]uint64, 16)
	}
	m.authEvents[key]++
	m.mu.Unlock()
}

func (m *securityMetrics) incRateLimit(scope string) {
	if scope == "" {
		scope = "other"
	}
	m.mu.Lock()
	if m.rateLimitHits == nil {
		m.rateLimitHits = make(map[string]uint64, 12)
	}
	m.rateLimitHits[scope]++
	m.mu.Unlock()
}

// SecurityMetrics returns a copy of security counters for /metrics.
func (f *Forge) SecurityMetrics() SecurityMetricsSnapshot {
	f.secMetrics.mu.Lock()
	auth := make(map[string]uint64, len(f.secMetrics.authEvents))
	for k, v := range f.secMetrics.authEvents {
		auth[k] = v
	}
	rl := make(map[string]uint64, len(f.secMetrics.rateLimitHits))
	for k, v := range f.secMetrics.rateLimitHits {
		rl[k] = v
	}
	f.secMetrics.mu.Unlock()
	return SecurityMetricsSnapshot{
		AuthEvents:    auth,
		RateLimitHits: rl,
		SSHActive:     f.secMetrics.sshActive.Load(),
		AuditFailures: f.secMetrics.auditFailures.Load(),
		Draining:      f.Draining(),
	}
}

// TrackSSHConnection updates the active SSH connection gauge.
func (f *Forge) TrackSSHConnection(delta int64) { f.secMetrics.sshActive.Add(delta) }

// ------------------------------------------------------------------ bounded rate limiter

const (
	maxIPRateBuckets   = 8192
	maxUserRateBuckets = 4096

	sshAuthBurst = 30 // keys an address may offer at once
)

type rateBucket struct {
	tokens   float64
	last     time.Time
	windowTo time.Time
}

// rateLimiter is a lightweight, zero-goroutine, bounded-memory token bucket
// limiter with isolated maps for IP-keyed and user-keyed scopes so an IP flood
// can never evict per-user brute-force lockouts. When full, strictly the
// oldest (earliest windowTo) entries are evicted rather than random keys.
type rateLimiter struct {
	mu          sync.Mutex
	ipBuckets   map[string]rateBucket
	userBuckets map[string]rateBucket
}

func evictOldestBuckets(m map[string]rateBucket, maxSize int, now time.Time) {
	if len(m) < maxSize {
		return
	}
	for k, b := range m {
		if now.After(b.windowTo) {
			delete(m, k)
		}
	}
	if len(m) < maxSize {
		return
	}
	// Evict strictly the oldest (earliest windowTo) 25% of entries.
	keys := slices.SortedFunc(maps.Keys(m), func(a, b string) int { return m[a].windowTo.Compare(m[b].windowTo) })
	for _, k := range keys[:len(m)-maxSize*3/4] {
		delete(m, k)
	}
}

// Allow consumes one token from the bucket for key. burst is the maximum
// accumulated tokens; refillPerSec is the steady refill rate.
func (rl *rateLimiter) Allow(key string, burst int, refillPerSec float64) bool {
	return rl.allow(key, burst, refillPerSec, false)
}

func (rl *rateLimiter) allow(key string, burst int, refillPerSec float64, perUser bool) bool {
	if burst <= 0 || refillPerSec <= 0 {
		return true
	}
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	var m map[string]rateBucket
	if perUser {
		if rl.userBuckets == nil {
			rl.userBuckets = make(map[string]rateBucket, 64)
		}
		evictOldestBuckets(rl.userBuckets, maxUserRateBuckets, now)
		m = rl.userBuckets
	} else {
		if rl.ipBuckets == nil {
			rl.ipBuckets = make(map[string]rateBucket, 64)
		}
		evictOldestBuckets(rl.ipBuckets, maxIPRateBuckets, now)
		m = rl.ipBuckets
	}
	b, ok := m[key]
	if !ok {
		b = rateBucket{tokens: float64(burst), last: now}
	} else {
		elapsed := now.Sub(b.last).Seconds()
		if elapsed > 0 {
			b.tokens += elapsed * refillPerSec
			if b.tokens > float64(burst) {
				b.tokens = float64(burst)
			}
			b.last = now
		}
	}
	ttl := time.Duration(float64(burst)/refillPerSec*float64(time.Second)) + time.Minute
	b.windowTo = now.Add(ttl)
	if b.tokens < 1.0 {
		m[key] = b
		return false
	}
	b.tokens -= 1.0
	m[key] = b
	return true
}

// refund puts n tokens back into the bucket of an IP-keyed scope.
func (rl *rateLimiter) refund(key string, burst, n int) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if b, ok := rl.ipBuckets[key]; ok {
		b.tokens = min(b.tokens+float64(n), float64(burst))
		rl.ipBuckets[key] = b
	}
}

// ClientIP extracts a normalized host IP from RemoteAddr (host:port or bare IP).
func ClientIP(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if remoteAddr == "" {
		return ""
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return host
}

// RequestIP returns the client IP for an HTTP request. It uses the rightmost
// untrusted IP from X-Forwarded-For ONLY when r.RemoteAddr matches an entry in
// http.trusted_proxies; otherwise it ignores forwarding headers and returns
// ClientIP(r.RemoteAddr).
func (f *Forge) RequestIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	peer := ClientIP(r.RemoteAddr)
	if f == nil || f.Cfg == nil || !f.Cfg.IsTrustedProxy(peer) {
		return peer
	}
	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		return peer
	}
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		cand := ClientIP(parts[i])
		if cand == "" {
			continue
		}
		if _, err := netip.ParseAddr(cand); err != nil {
			continue
		}
		if !f.Cfg.IsTrustedProxy(cand) {
			return cand
		}
	}
	return peer
}

// rateLimitIPKey canonicalizes IPv4 addresses and buckets IPv6 clients by /64
// prefix so rotating the lower 64 bits of an IPv6 allocation cannot bypass
// IP-keyed rate limits.
func rateLimitIPKey(raw string) string {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" {
		return "unknown"
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return raw
	}
	addr = addr.Unmap()
	if addr.Is6() {
		if pfx, err := addr.Prefix(64); err == nil {
			return pfx.Masked().String()
		}
	}
	return addr.String()
}

// AllowAuthRequest enforces per-scope rate limits on authentication, MFA, OIDC,
// passkey challenge, token auth failures, runner registration, and SSH auth.
func (f *Forge) AllowAuthRequest(scope, key string) bool {
	if f.DisableRateLimit {
		return true
	}
	perUser := scope == "login-user" || scope == "ldap-user"
	if perUser {
		if len(key) > 256 {
			f.secMetrics.incRateLimit(scope)
			return false
		}
		key = strings.TrimSpace(strings.ToLower(key))
		if key == "" {
			key = "unknown"
		}
	} else {
		key = rateLimitIPKey(key)
	}
	bucketKey := scope + ":" + key
	var ok bool
	switch scope {
	case "login-ip", "ldap-ip", "mfa-verify":
		ok = f.rateLimit.allow(bucketKey, 20, 0.25, false) // 20 burst, 15/min sustained
	case "login-user", "ldap-user":
		ok = f.rateLimit.allow(bucketKey, 10, 0.1, true) // 10 burst, 6/min sustained
	case "oidc-start", "passkey-options":
		ok = f.rateLimit.allow(bucketKey, 20, 0.5, false) // 20 burst, 30/min sustained
	case "runner-register":
		ok = f.rateLimit.allow(bucketKey, 10, 0.1, false)
	case "ssh-auth", "ssh-kbd":
		ok = f.rateLimit.allow(bucketKey, sshAuthBurst, 0.5, false)
	case "token-fail":
		ok = f.rateLimit.allow(bucketKey, 30, 0.25, false)
	case "search":
		ok = f.rateLimit.allow(bucketKey, 20, 0.5, false)
	default:
		ok = f.rateLimit.allow(bucketKey, 20, 0.5, false)
	}
	if !ok {
		f.secMetrics.incRateLimit(scope)
	}
	return ok
}

// RefundSSHAuth gives back the n attempts that a connection from ip took until
// it logged in. SSH clients offer their keys one after the other, so that
// without it a few quick git commands lock out somebody who has several.
func (f *Forge) RefundSSHAuth(ip string, n int) {
	f.rateLimit.refund("ssh-auth:"+rateLimitIPKey(ip), sshAuthBurst, n)
}

// ------------------------------------------------------------------ structured persistent audit logs

type remoteKey struct{}

// WithRemote returns a context whose audit events name the client's address.
// ip is only called when there is something to record.
func WithRemote(ctx context.Context, ip func() string) context.Context {
	return context.WithValue(ctx, remoteKey{}, ip)
}

// audited is AuditEvent for a change that succeeded.
func (f *Forge) audited(ctx context.Context, actor *store.User, action, target, format string, a ...any) {
	f.AuditEvent(ctx, actor, action, target, "ok", "", fmt.Sprintf(format, a...))
}

// AuditEvent logs a structured security audit event (always emitted regardless
// of application log level) and persists it in the SQLite audit_logs table.
// Without a remoteIP it takes the one of the context (see WithRemote).
func (f *Forge) AuditEvent(ctx context.Context, actor *store.User, action, target, outcome, remoteIP, detail string) {
	if ip, ok := ctx.Value(remoteKey{}).(func() string); ok && remoteIP == "" {
		remoteIP = ip()
	}
	if outcome == "" {
		outcome = "ok"
	}
	by := "system"
	if actor != nil {
		by = actor.Name
	}
	target, remoteIP, detail = logging.SafeField(target), logging.SafeField(remoteIP), logging.SafeField(detail)
	ev := f.auditLog.Info().
		Str("by", by).
		Str("action", action).
		Str("outcome", outcome)
	if target != "" {
		ev = ev.Str("target", target)
	}
	if remoteIP != "" {
		ev = ev.Str("remote_ip", remoteIP)
	}
	if detail != "" {
		ev = ev.Str("detail", detail)
	}
	ev.Msg("audit")
	if strings.HasPrefix(action, "auth.") {
		f.secMetrics.incAuth(strings.TrimPrefix(action, "auth."), outcome)
	}
	// A rejected flood must not turn into one SQLite transaction per request.
	// Keep every structured log and metric, and one identical denial per
	// source and action per minute in the database.
	if outcome == "denied" && detail == "rate limited" && !f.auditLimit.Allow(action+":"+rateLimitIPKey(remoteIP), 1, 1.0/60) {
		return
	}
	f.recordAuditDB(ctx, actor, action, target, outcome, remoteIP, detail)
}

func (f *Forge) recordAuditDB(ctx context.Context, actor *store.User, action, target, outcome, remoteIP, detail string) {
	if f.Store == nil {
		return
	}
	by := "system"
	var actorID int64
	if actor != nil {
		by = actor.Name
		actorID = actor.ID
	}
	err := f.Store.RecordAuditLog(context.WithoutCancel(ctx), store.AuditEntry{
		ActorID:  actorID,
		Actor:    by,
		Action:   action,
		Target:   target,
		Outcome:  outcome,
		RemoteIP: remoteIP,
		Detail:   detail,
	})
	if err != nil { // the event is in the log, at least
		f.secMetrics.auditFailures.Add(1)
		f.Log.Error().Err(err).Str("action", action).Msg("the audit event couldn't be stored")
	}
}

// ListAuditLogs returns recent security audit entries (site admin only).
func (f *Forge) ListAuditLogs(ctx context.Context, actor *store.User, limit int) ([]store.AuditEntry, error) {
	if err := requireAdmin(actor); err != nil {
		return nil, err
	}
	return f.Store.ListAuditLogs(ctx, limit)
}

// ------------------------------------------------------------------ account deactivation & credential revocation

// SuspendUser deactivates or reactivates a user account (site admin only).
// Deactivation immediately revokes all active web sessions, web login codes,
// personal access tokens, and pending OIDC state records, and blocks future
// SSH, HTTP, API, Git, LFS, LDAP, OIDC, and passkey authentication.
func (f *Forge) SuspendUser(ctx context.Context, actor, target *store.User, suspended bool) error {
	if err := requireAdmin(actor); err != nil {
		return err
	}
	if target == nil {
		return ErrNotFound
	}
	if target.ID == actor.ID {
		return errors.New("you cannot suspend your own account")
	}
	if target.IsOrg {
		return errors.New("organizations cannot be suspended")
	}
	if err := f.Store.SetUserSuspended(ctx, target.ID, suspended); err != nil {
		return err
	}
	target.Suspended = suspended
	if suspended {
		target.SuspendedAt = time.Now()
		f.CloseUserDebugSessions(target.ID)
		f.revokeUserSessions(target.ID)
		f.AuditEvent(ctx, actor, "user.suspend", target.Name, "ok", "", "sessions and tokens revoked")
	} else {
		target.SuspendedAt = time.Time{}
		f.AuditEvent(ctx, actor, "user.unsuspend", target.Name, "ok", "", "")
	}
	return nil
}

func (f *Forge) revokeUserSessions(userID int64) {
	if f.OnRevokeUser != nil {
		f.OnRevokeUser(userID)
	}
}

func (f *Forge) revokeKeySessions(keyID int64) {
	if f.OnRevokeKey != nil {
		f.OnRevokeKey(keyID)
	}
}

// VisibleForkOf returns r.ForkOfName only if the parent repository is visible
// to actor (hiding private parent repository names on public forks consistently
// across REST API, Web UI, TUI, and SSH CLI).
func (f *Forge) VisibleForkOf(ctx context.Context, actor *store.User, r *store.Repo) string {
	if r == nil || r.ForkOf == 0 || r.ForkOfName == "" {
		return ""
	}
	parent, err := f.Store.RepoByID(ctx, r.ForkOf)
	if err != nil {
		return ""
	}
	if !parent.Private {
		return r.ForkOfName
	}
	if actor == nil || f.AccessLevel(ctx, actor, parent) < store.AccessRead {
		return ""
	}
	return r.ForkOfName
}

// RevokeUserSessions terminates all active web sessions of target (self or site admin).
func (f *Forge) RevokeUserSessions(ctx context.Context, actor, target *store.User) error {
	if err := canAddKeys(actor, target); err != nil {
		return err
	}
	if err := f.Store.DeleteAllWebSessions(ctx, target.ID); err != nil {
		return err
	}
	f.AuditEvent(ctx, actor, "sessions.revoke_all", target.Name, "ok", "", "")
	return nil
}

// RevokeOtherSessions terminates every web session of actor except keepSessionID.
func (f *Forge) RevokeOtherSessions(ctx context.Context, actor *store.User, keepSessionID int64) error {
	if actor == nil || actor.IsOrg || actor.Suspended || actor.Grant != nil {
		return ErrForbidden
	}
	if err := f.Store.DeleteOtherWebSessions(ctx, actor.ID, keepSessionID); err != nil {
		return err
	}
	f.AuditEvent(ctx, actor, "sessions.revoke_others", actor.Name, "ok", "", "")
	return nil
}

// RevokeUserTokens revokes every personal access token of target (self or site admin).
func (f *Forge) RevokeUserTokens(ctx context.Context, actor, target *store.User) error {
	if err := canAddKeys(actor, target); err != nil {
		return err
	}
	if err := f.Store.DeleteAllAccessTokens(ctx, target.ID); err != nil {
		return err
	}
	f.CloseUserDebugSessions(target.ID)
	f.AuditEvent(ctx, actor, "tokens.revoke_all", target.Name, "ok", "", "")
	return nil
}

// RevokeAccessToken revokes a single access token of target (self or site admin).
func (f *Forge) RevokeAccessToken(ctx context.Context, actor, target *store.User, tokenID int64) error {
	if err := canAddKeys(actor, target); err != nil {
		return err
	}
	if err := f.Store.DeleteAccessToken(ctx, target.ID, tokenID); err != nil {
		return err
	}
	f.CloseUserDebugSessions(target.ID) // the token may have started them
	f.AuditEvent(ctx, actor, "token.revoke", target.Name, "ok", "", fmt.Sprintf("token_id=%d", tokenID))
	return nil
}

// RotateAccessToken replaces the secret of actor's own access token while
// preserving its scopes, repo filter, and expiration. The old token stops
// working immediately. Tokens cannot rotate tokens (requires web/SSH session).
func (f *Forge) RotateAccessToken(ctx context.Context, actor *store.User, tokenID int64) (string, error) {
	if actor == nil || actor.IsOrg || actor.Suspended || actor.Grant != nil {
		return "", ErrForbidden
	}
	tok, err := f.Store.RotateAccessToken(ctx, actor.ID, tokenID)
	if err != nil {
		return "", err
	}
	f.CloseUserDebugSessions(actor.ID) // the old secret may have started them
	f.AuditEvent(ctx, actor, "token.rotate", actor.Name, "ok", "", fmt.Sprintf("token_id=%d", tokenID))
	return tok, nil
}

// AdminDeleteUserKey removes an SSH key from target's account (site admin only)
// without deleting the account.
func (f *Forge) AdminDeleteUserKey(ctx context.Context, actor, target *store.User, keyID int64) error {
	if err := requireAdmin(actor); err != nil {
		return err
	}
	if target == nil || target.IsOrg {
		return ErrNotFound
	}
	if err := f.Store.DeleteSSHKey(ctx, target.ID, keyID); err != nil {
		return err
	}
	f.revokeKeySessions(keyID)
	f.AuditEvent(ctx, actor, "ssh_key.admin_delete", target.Name, "ok", "", fmt.Sprintf("key_id=%d", keyID))
	return nil
}
