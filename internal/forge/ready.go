package forge

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"
)

// readyFor is how long a result of Ready counts: anybody may ask.
const readyFor = 5 * time.Second

type readiness struct {
	mu   sync.Mutex
	at   time.Time
	last error
}

// Ready reports whether the server can do its work: read the database, write
// files and run git hooks. The error doesn't say more than what is broken; the
// log does.
func (f *Forge) Ready(ctx context.Context) error {
	r := &f.readiness
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.at) < readyFor {
		return r.last
	}
	// not the caller's context: others get the result as well
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	was := r.last
	r.last = nil
	for _, c := range []struct {
		what  string
		check func() error
	}{
		{"the database can't be read", func() error { return f.Store.Ping(ctx) }},
		{"the data directory can't be written to", f.checkStorage},
		{"git hooks don't work", func() error {
			if !f.HooksReady() {
				return errors.New("the hook is missing or can't be run")
			}
			return nil
		}},
	} {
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
