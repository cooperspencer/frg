package forge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// as is a reader whose account is loaded again at every check.
func (e *loopEnv) as(u *store.User) LogOptions {
	return LogOptions{User: func(ctx context.Context) (*store.User, error) { return e.f.SessionUser(ctx, u.ID, nil, nil) }}
}

func (e *loopEnv) follow(j *store.Job, opt LogOptions) *LogStream {
	e.Helper()
	st, err := e.f.FollowLog(context.Background(), e.r, j, opt)
	if err != nil {
		e.Fatal(err)
	}
	e.Cleanup(func() { st.Close() })
	return st
}

// TestFollowLogSlowly: whoever reads much slower than the job writes still gets
// all of it.
func TestFollowLogSlowly(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		_, j := e.start("build")
		fast, slow := e.follow(j, e.as(e.admin)), e.follow(j, e.as(e.admin))
		type result struct {
			out []byte
			err error
		}
		read := func(r io.Reader) chan result {
			c := make(chan result, 1)
			go func() { b, err := io.ReadAll(r); c <- result{b, err} }()
			return c
		}
		a := read(fast)
		b := read(iotest.OneByteReader(readerFunc(func(p []byte) (int, error) {
			time.Sleep(time.Millisecond)
			return slow.Read(p)
		})))
		for i := range 5000 {
			if err := e.f.Logs.Append(j.ID, fmt.Appendf(nil, "line %d\n", i)); err != nil {
				t.Fatal(err)
			}
			if i%100 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
		if err := e.f.CI.JobFinished(t.Context(), j, store.StatusSuccess, 0); err != nil {
			t.Fatal(err)
		}
		want, _ := e.f.Logs.Read(j.ID)
		for name, c := range map[string]chan result{"fast": a, "slow": b} {
			if r := <-c; r.err != nil || !bytes.Equal(r.out, want) {
				t.Errorf("%s: %d of %d bytes, %v", name, len(r.out), len(want), r.err)
			}
		}
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestFollowLogChecks: a waiting reader asks the database only now and then,
// but often enough to notice that they lost access.
func TestFollowLogChecks(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		ctx := t.Context()
		bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
		e.r.Private = true
		if err := e.f.Store.UpdateRepo(ctx, e.r); err != nil {
			t.Fatal(err)
		}
		_, j := e.start("build")
		if _, err := e.f.FollowLog(ctx, e.r, j, e.as(bob)); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("follow without access: %v", err)
		}
		if err := e.f.Store.SetCollaborator(ctx, e.r.ID, bob.ID, "read"); err != nil {
			t.Fatal(err)
		}
		var checks atomic.Int32
		opt := e.as(bob)
		user := opt.User
		opt.User = func(ctx context.Context) (*store.User, error) { checks.Add(1); return user(ctx) }

		waiting, busy := e.follow(j, opt), e.follow(j, e.as(bob))
		ends := make(chan error, 2)
		go func() { _, err := io.Copy(io.Discard, waiting); ends <- err }()
		time.Sleep(10*time.Minute + time.Second)
		if n := checks.Load(); n != 21 {
			t.Errorf("%d checks in 10 minutes", n)
		}
		// always finds more to read, so it never waits
		if err := e.f.Logs.Append(j.ID, make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
		go func() {
			b := make([]byte, 1)
			for {
				if _, err := busy.Read(b); err != nil {
					ends <- err
					return
				}
				time.Sleep(time.Second)
			}
		}()
		time.Sleep(time.Second)
		if err := e.f.Store.RemoveCollaborator(ctx, e.r.ID, bob.ID); err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		for range 2 {
			if err := <-ends; !errors.Is(err, store.ErrNotFound) {
				t.Errorf("after losing access: %v", err)
			}
		}
		if d := time.Since(t0); d > recheckLog+time.Second {
			t.Errorf("noticed after %s", d)
		}
	})
}

// TestFollowLogEnds: how a stream ends.
func TestFollowLogEnds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		ctx := t.Context()
		all := func(st *LogStream) chan string {
			c := make(chan string, 1)
			go func() {
				b, err := io.ReadAll(st)
				c <- fmt.Sprintf("%s|%v", b, err)
			}()
			synctest.Wait()
			return c
		}
		// the last line comes after the status
		_, j := e.start("build")
		c := all(e.follow(j, e.as(e.admin)))
		e.f.CI.StaleAfter = time.Second
		time.Sleep(5 * time.Second)
		e.f.CI.Reap(ctx)
		if s := <-c; !strings.Contains(s, "stopped responding") || !strings.HasSuffix(s, "|<nil>") {
			t.Errorf("stale job: %q", s)
		}
		// cancelled before it started
		run, err := e.f.Store.CreateRun(ctx, &store.Run{RepoID: e.r.ID, Pipeline: "p"}, 0, []store.NewJob{{Key: "a", Name: "a", Spec: "{}"}})
		if err != nil {
			t.Fatal(err)
		}
		jobs, _ := e.f.Store.Jobs(ctx, run.ID)
		c = all(e.follow(jobs[0], e.as(e.admin)))
		if err := e.f.CancelRun(ctx, e.admin, e.r, run); err != nil {
			t.Fatal(err)
		}
		if s := <-c; s != "|<nil>" {
			t.Errorf("cancelled job: %q", s)
		}
		// another attempt's output isn't mixed in
		run, j = e.start("build")
		e.f.Logs.Append(j.ID, []byte("first"))
		st := e.follow(j, e.as(e.admin))
		b := make([]byte, 2)
		if n, err := st.Read(b); n != 2 || err != nil {
			t.Fatal(n, err)
		}
		if err := e.f.CI.JobFinished(ctx, j, store.StatusFailure, 1); err != nil {
			t.Fatal(err)
		}
		if err := e.f.RerunRun(ctx, e.admin, e.r, run, false); err != nil {
			t.Fatal(err)
		}
		jobs, err = e.f.Store.Jobs(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		e.f.Logs.Append(jobs[0].ID, []byte("second attempt"))
		if rest, err := io.ReadAll(st); err != nil || string(rest) != "rst" {
			t.Errorf("after a rerun: %q, %v", rest, err)
		}
		if s := <-all(e.follow(j, e.as(e.admin))); s != "first|<nil>" {
			t.Errorf("old attempt: %q", s)
		}
		// deleted before the reader had all of it
		_, j = e.start("build")
		e.f.Logs.Append(j.ID, []byte("output"))
		if err := e.f.CI.JobFinished(ctx, j, store.StatusSuccess, 0); err != nil {
			t.Fatal(err)
		}
		st = e.follow(j, e.as(e.admin))
		if n, err := st.Read(b); n != 2 || err != nil {
			t.Fatal(n, err)
		}
		e.f.CI.RemoveJobFiles(j.ID)
		if n, err := st.Read(b); n != 0 || !errors.Is(err, ErrLogRemoved) {
			t.Errorf("after deleting the log: %q, %v", b[:n], err)
		}
		// closed while it waits
		_, j = e.start("build")
		st = e.follow(j, e.as(e.admin))
		c = all(st)
		st.Close()
		if s := <-c; s != "|context canceled" {
			t.Errorf("closed: %q", s)
		}
		// a job of another repository
		other, err := e.f.CreateRepo(ctx, e.admin, "admin", "other", "", false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.f.FollowLog(ctx, other, j, e.as(e.admin)); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("another repository's job: %v", err)
		}
	})
}

// TestFollowLogLastLine: a reader who comes when the job has its final status,
// but not yet its last line, waits for that line.
func TestFollowLogLastLine(t *testing.T) {
	t.Parallel()

	e := newLoopEnv(t)
	ctx := t.Context()
	_, j := e.start("build")
	c := make(chan string, 1)
	err := e.f.CI.PublishJobFile(ctx, j, func() error { // as finish does, under the same lock
		if err := e.f.Store.FinishJob(ctx, j, store.StatusError, -1, false); err != nil {
			return err
		}
		go func() {
			st, err := e.f.FollowLog(ctx, e.r, j, e.as(e.admin))
			if err != nil {
				c <- err.Error()
				return
			}
			defer st.Close()
			b, _ := io.ReadAll(st)
			c <- string(b)
		}()
		time.Sleep(100 * time.Millisecond)
		return e.f.Logs.Append(j.ID, []byte("last line"))
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := <-c; s != "last line" {
		t.Errorf("read %q", s)
	}
}

// TestFollowLogPolls: frg admin isn't told what the server writes.
func TestFollowLogPolls(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := newLoopEnv(t)
		_, j := e.start("build")
		opt := e.as(e.admin)
		opt.Poll, opt.Last = time.Second, 4
		st := e.follow(j, opt)
		c := make(chan string, 1)
		go func() { b, err := io.ReadAll(st); c <- fmt.Sprintf("%s|%v", b, err) }()
		synctest.Wait()
		p := filepath.Join(e.f.Cfg.DataDir, "logs", fmt.Sprintf("%d.log", j.ID))
		if err := os.WriteFile(p, []byte("output"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		if err := e.f.Store.FinishJob(t.Context(), j, store.StatusSuccess, 0, false); err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		if s := <-c; s != "output|<nil>" || time.Since(t0) > time.Second {
			t.Errorf("%q after %s", s, time.Since(t0))
		}
		if st := e.follow(j, opt); !st.Skipped() {
			t.Error("the start wasn't skipped")
		} else if b, err := io.ReadAll(st); string(b) != "tput" || err != nil {
			t.Errorf("the end: %q, %v", b, err)
		}
	})
}
