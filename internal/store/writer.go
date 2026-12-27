package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"time"
)

// maxWAL is the size of the write-ahead log from which it is emptied. SQLite
// writes it back to the database by itself, but only starts it over at a
// moment when nobody reads. On a busy server that moment never comes, and the
// log would fill the disk.
const maxWAL = 16 << 20

// writer is the connection that writes.
type writer struct {
	*sql.DB
	wal string // path of the write-ahead log

	mu        sync.Mutex
	retrySize int64     // after a failure: try again from this size,
	retryAt   time.Time // or at this time
}

func (w *writer) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	w.limitWAL()
	return w.DB.ExecContext(ctx, q, args...)
}

func (w *writer) BeginTx(ctx context.Context, o *sql.TxOptions) (*sql.Tx, error) {
	w.limitWAL()
	return w.DB.BeginTx(ctx, o)
}

// limitWAL empties the log if it is too large.
func (w *writer) limitWAL() {
	fi, err := os.Stat(w.wal)
	if err != nil || fi.Size() < maxWAL || !w.mu.TryLock() {
		return
	}
	defer w.mu.Unlock()
	if fi.Size() < w.retrySize && time.Now().Before(w.retryAt) {
		return
	}
	w.retrySize = 0
	if w.emptyWAL() != nil {
		// Another process is doing the same, or something reads for very
		// long, such as a backup: don't make every write wait for it.
		w.retrySize, w.retryAt = 2*fi.Size(), time.Now().Add(10*time.Second)
	}
}

func (w *writer) emptyWAL() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := w.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	// This waits for the reads in progress, and nobody can write meanwhile: not
	// for long.
	if _, err := c.ExecContext(ctx, `PRAGMA busy_timeout=500`); err != nil {
		return err
	}
	defer c.ExecContext(context.Background(), `PRAGMA busy_timeout=5000`)
	var busy, pages, done int
	if err := c.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &pages, &done); err != nil {
		return err
	}
	if busy != 0 {
		return errors.New("the log is in use")
	}
	return nil
}

// Changes is the number of rows inserted, updated or deleted on the write
// connection since the database was opened (SQLite's total_changes).
func (s *Store) Changes(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&n)
	return n, err
}
