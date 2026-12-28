package forge

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

// ErrLogRemoved ends a stream before the end of the log.
var ErrLogRemoved = errors.New("the log was deleted, or the job runs again")

// recheckLog is how often a stream checks that its reader may still read it.
const recheckLog = 30 * time.Second

// LogOptions say who reads a log, and how.
type LogOptions struct {
	// User loads the reader's account again, as it is now: nil for an anonymous
	// reader, an error if the session or token isn't valid any more.
	User func(context.Context) (*store.User, error)
	// Last skips all but about so many bytes at the end (0 = read all).
	Last int64
	// Poll looks for more output at this interval. For another process than the
	// server, which isn't told about it.
	Poll time.Duration
}

// LogStream reads the log of a job while it is written. Read waits for more
// output, and returns io.EOF when the job has ended and everything was read.
// It reads the file at the pace of its caller and keeps nothing in memory.
type LogStream struct {
	f      *Forge
	opt    LogOptions
	repoID int64
	job    *store.Job
	off    int64
	ended  bool

	ctx    context.Context
	cancel context.CancelFunc
	watch  *ci.LogWatch
	tick   *time.Ticker
}

// FollowLog opens the log of a job of r. Close the stream when done.
func (f *Forge) FollowLog(ctx context.Context, r *store.Repo, j *store.Job, opt LogOptions) (*LogStream, error) {
	run, err := f.Store.RunByID(ctx, j.RunID)
	if err != nil {
		return nil, err
	}
	if run.RepoID != r.ID {
		return nil, store.ErrNotFound
	}
	every := recheckLog
	if opt.Poll > 0 {
		every = opt.Poll
	}
	s := &LogStream{f: f, opt: opt, repoID: r.ID, job: j, watch: f.Logs.Watch(j.ID), tick: time.NewTicker(every)}
	s.ctx, s.cancel = context.WithCancel(ctx)
	if err := s.check(); err != nil {
		s.Close()
		return nil, err
	}
	if opt.Last > 0 {
		s.off = max(0, f.Logs.Size(j.ID)-opt.Last)
	}
	return s, nil
}

// Close may be called while another goroutine reads, which ends its Read.
func (s *LogStream) Close() error {
	s.cancel()
	s.tick.Stop()
	s.watch.Stop()
	return nil
}

// Skipped: the stream didn't start at the beginning of the log.
func (s *LogStream) Skipped() bool { return s.opt.Last > 0 && s.off > 0 }

// check reads the job's status, and whether the reader may still see it.
func (s *LogStream) check() error {
	u, err := s.opt.User(s.ctx)
	if err != nil {
		return err
	}
	r, err := s.f.Store.RepoByID(s.ctx, s.repoID)
	if err != nil {
		return err
	}
	if s.f.AccessLevel(s.ctx, u, r) < store.AccessRead {
		return store.ErrNotFound
	}
	j, err := s.f.Store.JobByID(s.ctx, s.job.ID)
	if err != nil {
		return err
	}
	if j.Attempt != s.job.Attempt {
		return ErrLogRemoved
	}
	if s.ended = store.IsTerminal(j.Status); s.ended {
		s.f.CI.LogComplete(j.RunID)
	}
	return nil
}

func (s *LogStream) Read(p []byte) (int, error) {
	for {
		n, err := s.ReadNow(p)
		if n > 0 || err != nil || len(p) == 0 {
			return n, err
		}
		select {
		case <-s.watch.Grown:
			continue
		case <-s.watch.Changed:
		case <-s.tick.C:
		case <-s.ctx.Done():
			return 0, s.ctx.Err()
		}
		if err := s.check(); err != nil {
			return 0, err
		}
	}
}

// ReadNow is Read without waiting: it returns 0 and no error if there is no
// more output yet.
func (s *LogStream) ReadNow(p []byte) (int, error) {
	// a reader that always finds more output never waits in Read
	select {
	case <-s.watch.Changed:
		if err := s.check(); err != nil {
			return 0, err
		}
	case <-s.tick.C:
		if err := s.check(); err != nil {
			return 0, err
		}
	default:
	}
	ended := s.ended // known before reading, so that nothing can follow
	n, err := s.f.Logs.ReadAt(s.job.ID, p, s.off)
	if s.watch.Removed() {
		return 0, ErrLogRemoved
	}
	s.off += int64(n)
	switch {
	case n > 0:
		return n, nil
	case !errors.Is(err, io.EOF):
		return 0, err
	case ended:
		return 0, io.EOF
	}
	return 0, nil
}

// SessionUser loads the account of an open SSH session again. It is
// store.ErrNotFound if the account or the key is gone, or if the key isn't
// allowed to do this any more. Sessions of the server's operator have no key.
func (f *Forge) SessionUser(ctx context.Context, id int64, pk gossh.PublicKey, allowed func(*store.SSHKey) bool) (*store.User, error) {
	if pk == nil {
		return f.Store.UserByID(ctx, id)
	}
	u, k, err := f.AuthKey(ctx, pk)
	if err != nil {
		return nil, err
	}
	if u.ID != id || k == nil || !allowed(k) {
		return nil, store.ErrNotFound
	}
	return u, nil
}
