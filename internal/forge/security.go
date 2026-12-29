package forge

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// ErrRateLimited is returned when an authentication or sensitive endpoint
// exceeds its configured request budget.
var ErrRateLimited = errors.New("too many requests; please wait and try again")

// ErrAccountSuspended is returned when a suspended user attempts to sign in or
// access resources.
var ErrAccountSuspended = store.ErrAccountSuspended

// ------------------------------------------------------------------ bounded rate limiter

const maxRateBuckets = 8192

type rateBucket struct {
	tokens   float64
	last     time.Time
	windowTo time.Time
}

// rateLimiter is a lightweight, zero-goroutine, bounded-memory token bucket
// limiter keyed by "<scope>:<key>". Expired entries are evicted lazily when the
// map grows so memory consumption remains strictly bounded under flood traffic.
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]rateBucket
}

// Allow consumes one token from the bucket for key. burst is the maximum
// accumulated tokens; refillPerSec is the steady refill rate.
func (rl *rateLimiter) Allow(key string, burst int, refillPerSec float64) bool {
	if burst <= 0 || refillPerSec <= 0 {
		return true
	}
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.buckets == nil {
		rl.buckets = make(map[string]rateBucket, 64)
	}
	if len(rl.buckets) >= maxRateBuckets {
		for k, b := range rl.buckets {
			if now.After(b.windowTo) {
				delete(rl.buckets, k)
			}
		}
		// If still full under a massive spoofed-IP flood, shed oldest entries.
		if len(rl.buckets) >= maxRateBuckets {
			for k := range rl.buckets {
				delete(rl.buckets, k)
				if len(rl.buckets) < maxRateBuckets*3/4 {
					break
				}
			}
		}
	}
	b, ok := rl.buckets[key]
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
		rl.buckets[key] = b
		return false
	}
	b.tokens -= 1.0
	rl.buckets[key] = b
	return true
}

// ClientIP extracts a normalized host IP from RemoteAddr (host:port or bare IP).
func ClientIP(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if remoteAddr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

// AllowAuthRequest enforces per-scope rate limits on authentication, MFA, OIDC,
// passkey challenge, and runner registration endpoints.
func (f *Forge) AllowAuthRequest(scope, key string) bool {
	if f.DisableRateLimit {
		return true
	}
	key = strings.TrimSpace(strings.ToLower(key))
	if key == "" {
		key = "unknown"
	}
	bucketKey := scope + ":" + key
	switch scope {
	case "login-ip", "ldap-ip":
		return f.rateLimit.Allow(bucketKey, 20, 0.25) // 20 burst, 15/min sustained
	case "login-user", "ldap-user":
		return f.rateLimit.Allow(bucketKey, 10, 0.1) // 10 burst, 6/min sustained
	case "oidc-start":
		return f.rateLimit.Allow(bucketKey, 20, 0.5) // 20 burst, 30/min sustained
	case "passkey-options":
		return f.rateLimit.Allow(bucketKey, 20, 0.5)
	case "runner-register":
		return f.rateLimit.Allow(bucketKey, 10, 0.1)
	case "ssh-auth":
		return f.rateLimit.Allow(bucketKey, 30, 0.5)
	default:
		return f.rateLimit.Allow(bucketKey, 20, 0.5)
	}
}

// ------------------------------------------------------------------ structured persistent audit logs

// AuditEvent logs a structured security audit event (always emitted regardless
// of application log level) and persists it in the SQLite audit_logs table.
func (f *Forge) AuditEvent(ctx context.Context, actor *store.User, action, target, outcome, remoteIP, detail string) {
	if outcome == "" {
		outcome = "ok"
	}
	by := "system"
	var actorID int64
	if actor != nil {
		by = actor.Name
		actorID = actor.ID
	}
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

	if f.Store != nil {
		dbCtx := context.WithoutCancel(ctx)
		if dbCtx == nil {
			dbCtx = context.Background()
		}
		_ = f.Store.RecordAuditLog(dbCtx, store.AuditEntry{
			ActorID:  actorID,
			Actor:    by,
			Action:   action,
			Target:   target,
			Outcome:  outcome,
			RemoteIP: remoteIP,
			Detail:   detail,
		})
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
		f.AuditEvent(ctx, actor, "user.suspend", target.Name, "ok", "", "sessions and tokens revoked")
	} else {
		target.SuspendedAt = time.Time{}
		f.AuditEvent(ctx, actor, "user.unsuspend", target.Name, "ok", "", "")
	}
	return nil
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
	if actor == nil || actor.IsOrg {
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
	f.AuditEvent(ctx, actor, "token.revoke", target.Name, "ok", "", fmt.Sprintf("token_id=%d", tokenID))
	return nil
}

// RotateAccessToken replaces the secret of actor's own access token while
// preserving its scopes, repo filter, and expiration. The old token stops
// working immediately. Tokens cannot rotate tokens (requires web/SSH session).
func (f *Forge) RotateAccessToken(ctx context.Context, actor *store.User, tokenID int64) (string, error) {
	if actor == nil || actor.IsOrg || actor.Grant != nil {
		return "", ErrForbidden
	}
	tok, err := f.Store.RotateAccessToken(ctx, actor.ID, tokenID)
	if err != nil {
		return "", err
	}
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
	f.AuditEvent(ctx, actor, "ssh_key.admin_delete", target.Name, "ok", "", fmt.Sprintf("key_id=%d", keyID))
	return nil
}
