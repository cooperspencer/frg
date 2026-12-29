package forge

import (
	"context"
	"crypto/subtle"
	"errors"

	"github.com/cooperspencer/frg/internal/store"
)

// ErrMetricsOff is returned when metrics.enabled is false.
var ErrMetricsOff = errors.New("metrics are turned off (metrics.enabled)")

// ErrPprofOff is returned when pprof.enabled is false.
var ErrPprofOff = errors.New("profiling is turned off (pprof.enabled)")

// IsMetricsToken reports whether token is the configured metrics token.
func (f *Forge) IsMetricsToken(token string) bool {
	want := f.Cfg.Metrics.Token
	return want != "" && subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

// AuthorizePprof enforces access control for /debug/pprof/* endpoints.
// Profiling exposes process heap/goroutine/cmdline data and can induce CPU/
// memory load, so it MUST be enabled explicitly (pprof.enabled) and requires a
// site-admin access token with the site-admin scope (not metrics.token).
func (f *Forge) AuthorizePprof(token string, actor *store.User) error {
	if !f.Cfg.Pprof.Enabled {
		return ErrPprofOff
	}
	if err := requireAdmin(actor); err != nil {
		return err
	}
	return actor.Grant.Require(store.ScopeSite, store.AccessAdmin)
}

// Metrics returns installation-wide totals for monitoring. They may be read
// with the dedicated metrics token, or by a site admin whose token has the
// site-admin scope. They name no repository or user.
func (f *Forge) Metrics(ctx context.Context, token string, actor *store.User) (*store.Counts, error) {
	if !f.Cfg.Metrics.Enabled {
		return nil, ErrMetricsOff
	}
	if !f.IsMetricsToken(token) {
		if err := requireAdmin(actor); err != nil {
			return nil, err
		}
		if err := actor.Grant.Require(store.ScopeSite, store.AccessAdmin); err != nil {
			return nil, err
		}
	}
	return f.Store.Counts(ctx)
}
