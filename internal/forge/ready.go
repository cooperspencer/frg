package forge

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cooperspencer/frg/internal/storage"
)

// readyFor is how long a result of Ready counts: anybody may ask.
const readyFor = 5 * time.Second

type readiness struct {
	once     sync.Once
	sem      chan struct{} // 1-slot semaphore so callers honor ctx.Done() while waiting
	at       time.Time
	last     error
	draining atomic.Bool
}

func (r *readiness) lock(ctx context.Context) bool {
	r.once.Do(func() { r.sem = make(chan struct{}, 1) })
	select {
	case r.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *readiness) unlock() { <-r.sem }

// MarkDraining marks the server as shutting down so /readyz immediately
// returns 503 to load balancers before listeners stop accepting traffic.
func (f *Forge) MarkDraining() { f.readiness.draining.Store(true) }

// Draining reports whether graceful shutdown has started.
func (f *Forge) Draining() bool { return f.readiness.draining.Load() }

// CloseDebugSessions closes any active hijacked CI interactive debug sessions.
func (f *Forge) CloseDebugSessions() { f.debug.Close() }

// Ready reports whether the server can do its work: read and write the
// database, access configured storage, and run git hooks. The error returns
// only a generic category; full details are logged server-side only.
func (f *Forge) Ready(ctx context.Context) error {
	r := &f.readiness
	if r.draining.Load() {
		return errors.New("server is shutting down")
	}
	if !r.lock(ctx) {
		return errors.New("readiness check timed out")
	}
	defer r.unlock()
	if r.draining.Load() {
		return errors.New("server is shutting down")
	}
	if time.Since(r.at) < readyFor {
		return r.last
	}
	// not the caller's context: others get the result as well
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	was := r.last
	r.last = nil
	checks := []struct {
		what  string
		check func() error
	}{
		{"the database can't be read", func() error { return f.Store.Ping(ctx) }},
		{"the database can't be written to", func() error { return f.Store.PingWrite(ctx) }},
		{"the data directory can't be written to", f.checkStorage},
		{"git hooks don't work", func() error {
			if !f.HooksReady() {
				return errors.New("the hook is missing or can't be run")
			}
			return nil
		}},
	}
	if f.Objects != nil && strings.EqualFold(f.Cfg.Storage.Backend, "s3") {
		checks = append(checks, struct {
			what  string
			check func() error
		}{
			"object storage is unavailable",
			func() error { return f.checkObjectStore(ctx) },
		})
	}
	for _, c := range checks {
		if err := c.check(); err != nil {
			r.last = errors.New(c.what)
			if was == nil || was.Error() != c.what {
				f.Log.Error().Err(err).Msg("not ready: " + c.what)
			}
			break
		}
	}
	if was != nil && r.last == nil {
		f.Log.Info().Msg("ready again")
	}
	r.at = time.Now()
	if r.draining.Load() {
		return errors.New("server is shutting down")
	}
	return r.last
}

func (f *Forge) checkStorage() error {
	t, err := os.CreateTemp(f.Cfg.DataDir, ".ready-*")
	if err != nil {
		return err
	}
	_, err = t.Write(make([]byte, 4096)) // a full disk still takes empty files
	return errors.Join(err, t.Close(), os.Remove(t.Name()))
}

func (f *Forge) checkObjectStore(ctx context.Context) error {
	_, err := f.Objects.Stat(ctx, ".frg-readyz-probe")
	if err == nil || errors.Is(err, storage.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
