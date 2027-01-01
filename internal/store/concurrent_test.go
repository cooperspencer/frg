package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func tempStore(t testing.TB) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "frg.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

// TestReadersCantWrite: a statement that is sent to the wrong connection fails
// instead of competing with the writer.
func TestReadersCantWrite(t *testing.T) {
	t.Parallel()

	s, _ := tempStore(t)
	if _, err := s.read.Exec(`INSERT INTO settings(name,value) VALUES ('x',1)`); err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Errorf("a reader wrote: %v", err)
	}
}

// TestReadsDontWait: a read is answered while something is being written, with
// what was there before, and sees the change as soon as it is committed.
func TestReadsDontWait(t *testing.T) {
	t.Parallel()

	s, _ := tempStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	u, err := s.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE users SET full_name='new' WHERE id=?`, u.ID); err != nil {
		t.Fatal(err)
	}
	if u, err = s.UserByID(ctx, u.ID); err != nil || u.FullName != "" {
		t.Errorf("during the transaction: %+v, %v", u, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if u, err = s.UserByID(ctx, u.ID); err != nil || u.FullName != "new" {
		t.Errorf("after the transaction: %+v, %v", u, err)
	}
}

// TestMixedLoad: readers, writers and another process (here: a second store)
// use the database at once. Nothing fails because it is locked, a permission
// that was taken away is gone for every read that starts afterwards, and the
// write-ahead log doesn't grow without end.
func TestMixedLoad(t *testing.T) {
	t.Parallel()

	s, path := tempStore(t)
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx := t.Context()
	owner, err := s.CreateUser(ctx, "owner", false, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := s.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRepo(ctx, owner.ID, "app", "", true, 0, "main")
	if err != nil {
		t.Fatal(err)
	}
	iss, err := s.CreateIssue(ctx, r.ID, owner.ID, "x", "")
	if err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	var reads atomic.Int64
	defer func() { stop.Store(true); wg.Wait() }()
	loop := func(what string, f func() error) {
		wg.Go(func() {
			for !stop.Load() {
				if err := f(); err != nil {
					t.Errorf("%s: %v", what, err)
					return
				}
			}
		})
	}
	for range 2 * maxReaders { // more than there are connections
		loop("reading", func() error {
			if _, err := s.ListIssues(ctx, r.ID, IssueFilter{}); err != nil {
				return err
			}
			reads.Add(1)
			return nil
		})
	}
	loop("commenting", func() error {
		return s.AddComment(ctx, &Comment{IssueID: iss.ID, AuthorID: owner.ID, Body: strings.Repeat("x", 20000)})
	})
	loop("an event", func() error { return s.RecordEvent(ctx, r.ID, owner.ID, "push", "x") })
	// reads and then writes in one transaction, as the store above does too
	loop("another process", func() error {
		_, err := other.CreateIssue(ctx, r.ID, owner.ID, "y", "")
		time.Sleep(5 * time.Millisecond)
		return err
	})
	// Exercise sustained contention on fast machines, but don't turn this
	// correctness test into a throughput requirement on busy race builders.
	start := time.Now()
	n, wal := 0, int64(0)
	for ; n < 5 || reads.Load() < 5 || time.Since(start) < 2*time.Second; n++ {
		if t.Failed() {
			return
		}
		if time.Since(start) > time.Minute {
			t.Fatalf("mixed load stalled after %d reads and %d revocations", reads.Load(), n)
		}
		if fi, err := os.Stat(path + "-wal"); err == nil {
			wal = max(wal, fi.Size())
		}
		if err := s.SetCollaborator(ctx, r.ID, bob.ID, "write"); err != nil {
			t.Fatal(err)
		}
		if l := s.AccessLevel(ctx, bob, r); l != AccessWrite {
			t.Fatalf("access %v after it was given", l)
		}
		if err := s.RemoveCollaborator(ctx, r.ID, bob.ID); err != nil {
			t.Fatal(err)
		}
		for range 4 {
			if l := s.AccessLevel(ctx, bob, r); l != AccessNone {
				t.Fatalf("access %v after it was taken away", l)
			}
		}
	}
	t.Logf("%d reads, %d revocations, a WAL of up to %d KB", reads.Load(), n, wal>>10)
	if wal > 16*maxWAL { // the other process can delay it
		t.Errorf("the WAL had %d MB", wal>>20)
	}
}

// TestLongRead: while something reads for very long, writing goes on, and the
// log is emptied later.
func TestLongRead(t *testing.T) {
	t.Parallel()

	s, path := tempStore(t)
	fill := func() {
		t.Helper()
		for range 5 {
			if _, err := s.db.ExecContext(t.Context(), `INSERT OR REPLACE INTO avatars(user_id,type,version,data) SELECT id,'x','x',zeroblob(4000000) FROM users`); err != nil {
				t.Fatal(err)
			}
		}
	}
	size := func() int64 {
		t.Helper()
		fi, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	if _, err := s.CreateUser(t.Context(), "alice", false, false); err != nil {
		t.Fatal(err)
	}
	tx, err := s.read.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	fill()
	start := time.Now()
	for range 100 {
		s.TouchRepo(t.Context(), 1)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("100 writes took %s", d)
	}
	if size() < maxWAL {
		t.Fatalf("the log has only %d bytes", size())
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	s.db.retryAt = time.Time{} // some seconds later
	s.TouchRepo(t.Context(), 1)
	if size() > maxWAL/10 {
		t.Errorf("the log still has %d bytes", size())
	}
}

// TestOverlappingReads: the log is emptied although at every moment somebody
// reads, which is why SQLite can't do it by itself.
func TestOverlappingReads(t *testing.T) {
	t.Parallel()

	s, path := tempStore(t)
	if _, err := s.CreateUser(t.Context(), "alice", false, false); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	defer func() { stop.Store(true); wg.Wait() }()
	for range 3 * maxReaders {
		wg.Go(func() {
			for !stop.Load() {
				tx, err := s.read.Begin()
				if err != nil {
					t.Error(err)
					return
				}
				var n int
				if err := tx.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
					t.Error(err)
				}
				time.Sleep(3 * time.Millisecond)
				tx.Rollback()
			}
		})
	}
	var largest int64
	for range 60 { // 120 MB
		if _, err := s.db.ExecContext(t.Context(), `INSERT OR REPLACE INTO avatars(user_id,type,version,data) SELECT id,'x','x',zeroblob(2000000) FROM users`); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		largest = max(largest, fi.Size())
	}
	if largest > 2*maxWAL {
		t.Errorf("the log had %d MB", largest>>20)
	}
}

// BenchmarkReads measures a large and a small read with any number of callers.
func BenchmarkReads(b *testing.B) {
	s, _ := tempStore(b)
	ctx := context.Background()
	u, err := s.CreateUser(ctx, "owner", false, false)
	if err != nil {
		b.Fatal(err)
	}
	var r *Repo
	for i := range 300 {
		if r, err = s.CreateRepo(ctx, u.ID, fmt.Sprintf("r%d", i), "", i%2 == 0, 0, "main"); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := s.CreateIssue(ctx, r.ID, u.ID, "x", ""); err != nil {
		b.Fatal(err)
	}
	token, err := s.CreateAccessToken(ctx, u.ID, "x")
	if err != nil {
		b.Fatal(err)
	}
	for _, c := range []struct {
		name string
		read func() error
	}{
		{"300 repositories", func() error { _, err := s.VisibleRepos(ctx, u); return err }},
		{"an issue over the API", func() error {
			u, err := s.UserByToken(ctx, token)
			if err != nil {
				return err
			}
			r, err := s.RepoByName(ctx, "owner", "r299")
			if err != nil {
				return err
			}
			s.AccessLevel(ctx, u, r)
			_, err = s.IssueByNumber(ctx, r.ID, 1)
			return err
		}},
	} {
		for _, callers := range []int{1, 8, 32} {
			b.Run(fmt.Sprintf("%s/callers=%d", c.name, callers), func(b *testing.B) {
				var left atomic.Int64
				left.Store(int64(b.N))
				var wg sync.WaitGroup
				for range callers {
					wg.Go(func() {
						for left.Add(-1) >= 0 {
							if err := c.read(); err != nil {
								b.Error(err)
							}
						}
					})
				}
				wg.Wait()
				b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "calls/s")
			})
		}
	}
}

// BenchmarkMixedReadWriteContention measures concurrent SQLite WAL readers
// running alongside concurrent writers (event recording and issue lookups).
func BenchmarkMixedReadWriteContention(b *testing.B) {
	for _, tc := range []struct {
		readers int
		writers int
	}{
		{4, 1},
		{16, 4},
	} {
		b.Run(fmt.Sprintf("readers=%d_writers=%d", tc.readers, tc.writers), func(b *testing.B) {
			s, _ := tempStore(b)
			ctx := context.Background()
			u, err := s.CreateUser(ctx, "owner", false, false)
			if err != nil {
				b.Fatal(err)
			}
			r, err := s.CreateRepo(ctx, u.ID, "app", "", false, 0, "main")
			if err != nil {
				b.Fatal(err)
			}
			if _, err := s.CreateIssue(ctx, r.ID, u.ID, "seed", ""); err != nil {
				b.Fatal(err)
			}
			var left atomic.Int64
			left.Store(int64(b.N))
			var reads, writes atomic.Int64
			b.ResetTimer()
			var wg sync.WaitGroup
			for range tc.readers {
				wg.Go(func() {
					for left.Add(-1) >= 0 {
						if _, err := s.IssueByNumber(ctx, r.ID, 1); err != nil {
							b.Error(err)
							return
						}
						reads.Add(1)
					}
				})
			}
			for range tc.writers {
				wg.Go(func() {
					for left.Add(-1) >= 0 {
						if err := s.RecordEvent(ctx, r.ID, u.ID, "push", "pushed commit"); err != nil {
							b.Error(err)
							return
						}
						writes.Add(1)
					}
				})
			}
			wg.Wait()
			el := b.Elapsed().Seconds()
			b.ReportMetric(float64(reads.Load())/el, "reads/s")
			b.ReportMetric(float64(writes.Load())/el, "writes/s")
		})
	}
}

func TestIdleRunnerWrites(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s, _ := tempStore(t)
		ctx := t.Context()
		tok, err := s.CreateRunner(ctx, "worker", nil)
		if err != nil {
			t.Fatal(err)
		}
		var first time.Time
		before, err := s.Changes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 51 {
			r, err := s.RunnerByToken(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			s.RunnerSeen(ctx, r.ID, "1", []string{"arm"})
			r, err = s.RunnerByToken(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				first = r.LastSeen
			}
			if !r.Online() || r.LastSeen.Sub(first) != time.Duration(i/30)*30*time.Second {
				t.Fatalf("after %d seconds last seen at %v (online=%v)", i, r.LastSeen, r.Online())
			}
			time.Sleep(time.Second)
		}
		after, err := s.Changes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n := after - before; n != 2 {
			t.Fatalf("51 seconds of idle RunnerSeen changed %d rows, want 2", n)
		}
	})
}

// TestCancelledReads: a read that is cancelled, because somebody left a page
// for example, must not leave its connection with an old state of the database.
func TestCancelledReads(t *testing.T) {
	t.Parallel()

	s, _ := tempStore(t)
	s.read.SetMaxOpenConns(1) // the connection of the cancelled read is used again
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE n(v INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for end, want := time.Now().Add(3*time.Second), 1; time.Now().Before(end); want++ {
		c, cancel := context.WithCancel(ctx)
		timer := time.AfterFunc(time.Duration(want%60)*time.Microsecond, cancel)
		for c.Err() == nil {
			var n int
			_ = s.read.QueryRowContext(c, `SELECT COUNT(*) FROM n`).Scan(&n)
		}
		timer.Stop()
		if _, err := s.db.ExecContext(ctx, `INSERT INTO n VALUES(1)`); err != nil {
			t.Fatal(err)
		}
		var got int
		if err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM n`).Scan(&got); err != nil || got != want {
			t.Fatalf("after a cancelled read: %d rows, want %d (%v)", got, want, err)
		}
	}
}
