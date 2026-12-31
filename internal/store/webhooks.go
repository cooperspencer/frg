package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Webhook sends events of a repository (RepoID) or of all repositories of an
// owner (OwnerID) to a URL.
type Webhook struct {
	ID        int64
	RepoID    int64
	OwnerID   int64
	URL       string
	Secret    string // encrypted
	Events    []string
	Active    bool
	CreatedAt time.Time
	// the latest delivery, for lists
	LastStatus string
	LastCode   int
	LastError  string
	LastAt     time.Time
}

// Delivery states.
const (
	DeliveryPending = "pending"
	DeliveryOK      = "ok"
	DeliveryFailed  = "failed"
)

// Delivery is one event sent (or to be sent) to one webhook.
type Delivery struct {
	ID           int64
	HookID       int64
	RepoID       int64
	Event        string
	Payload      string
	Status       string
	Attempts     int
	NextAt       time.Time
	RedeliveryOf int64
	CreatedAt    time.Time
	LastAt       time.Time
	Code         int
	Response     string
	Error        string
	Duration     time.Duration
}

const webhookCols = `h.id, COALESCE(h.repo_id,0), COALESCE(h.owner_id,0), h.url, h.secret, h.events, h.active, h.created_at,
	COALESCE(d.status,''), COALESCE(d.code,0), COALESCE(d.error,''), COALESCE(d.last_at,0)`

const webhookFrom = ` FROM webhooks h LEFT JOIN webhook_deliveries d ON d.id=(SELECT MAX(id) FROM webhook_deliveries WHERE hook_id=h.id AND last_at>0) `

func scanWebhook(sc interface{ Scan(...any) error }) (*Webhook, error) {
	var h Webhook
	var events string
	var ca, la int64
	if err := sc.Scan(&h.ID, &h.RepoID, &h.OwnerID, &h.URL, &h.Secret, &events, &h.Active, &ca, &h.LastStatus, &h.LastCode, &h.LastError, &la); err != nil {
		return nil, notFound(err)
	}
	if events != "" {
		h.Events = strings.Split(events, ",")
	}
	h.CreatedAt, h.LastAt = time.Unix(ca, 0), unixOrZero(la)
	return &h, nil
}

func (s *Store) queryWebhooks(ctx context.Context, where string, args ...any) ([]*Webhook, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+webhookCols+webhookFrom+` WHERE `+where+` ORDER BY h.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Webhook
	for rows.Next() {
		h, err := scanWebhook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// CreateWebhook stores h; its secret is set with UpdateWebhook, since the
// encryption is bound to the ID.
func (s *Store) CreateWebhook(ctx context.Context, h *Webhook) error {
	t := now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO webhooks(repo_id,owner_id,url,secret,events,active,created_at) VALUES (?,?,?,?,?,?,?)`,
		orNull(h.RepoID), orNull(h.OwnerID), h.URL, h.Secret, strings.Join(h.Events, ","), b2i(h.Active), t)
	if err != nil {
		return err
	}
	h.ID, _ = res.LastInsertId()
	h.CreatedAt = time.Unix(t, 0)
	return nil
}

func (s *Store) UpdateWebhook(ctx context.Context, h *Webhook) error {
	_, err := s.db.ExecContext(ctx, `UPDATE webhooks SET url=?, secret=?, events=?, active=? WHERE id=?`,
		h.URL, h.Secret, strings.Join(h.Events, ","), b2i(h.Active), h.ID)
	return err
}

func (s *Store) DeleteWebhook(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM webhooks WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) WebhookByID(ctx context.Context, id int64) (*Webhook, error) {
	return scanWebhook(s.read.QueryRowContext(ctx, `SELECT `+webhookCols+webhookFrom+` WHERE h.id=?`, id))
}

func (s *Store) RepoWebhooks(ctx context.Context, repoID int64) ([]*Webhook, error) {
	return s.queryWebhooks(ctx, `h.repo_id=?`, repoID)
}

func (s *Store) OwnerWebhooks(ctx context.Context, ownerID int64) ([]*Webhook, error) {
	return s.queryWebhooks(ctx, `h.owner_id=?`, ownerID)
}

// AllWebhooks is used when re-encrypting with a new key.
func (s *Store) AllWebhooks(ctx context.Context) ([]*Webhook, error) {
	return s.queryWebhooks(ctx, `1=1`)
}

// MaxPendingDeliveries bounds what waits for one webhook. Events beyond it are
// recorded as failed right away, so they can still be sent by hand.
const MaxPendingDeliveries = 1000

// EnqueueDeliveries stores a delivery of event for every active webhook of
// the repository and of its owner that wants it. With a key, the same event
// is stored once per webhook, however often this is called. It reports how
// many deliveries are due.
func (s *Store) EnqueueDeliveries(ctx context.Context, repoID, ownerID int64, event, key, payload string) (int, error) {
	t := time.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO webhook_deliveries(hook_id,repo_id,event,event_key,payload,status,next_at,created_at,error)
		SELECT q.id, ?, ?, ?, ?,
			CASE WHEN q.n < ? THEN 'pending' ELSE 'failed' END,
			CASE WHEN q.n < ? THEN ? ELSE 0 END, ?,
			CASE WHEN q.n < ? THEN '' ELSE 'too many deliveries are waiting for this webhook' END
		FROM (SELECT h.id AS id, (SELECT COUNT(*) FROM webhook_deliveries WHERE hook_id=h.id AND status='pending') AS n FROM webhooks h
			WHERE (h.repo_id=? OR h.owner_id=?) AND h.active=1 AND instr(','||h.events||',', ','||?||',') > 0) q
		WHERE true
		ON CONFLICT(hook_id, event_key) WHERE event_key <> '' DO NOTHING`,
		orNull(repoID), event, key, payload, MaxPendingDeliveries, MaxPendingDeliveries, t.UnixMilli(), t.Unix(), MaxPendingDeliveries,
		repoID, ownerID, event)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

const deliveryCols = `id, hook_id, COALESCE(repo_id,0), event, payload, status, attempts, next_at, redelivery_of, created_at, last_at, code, response, error, duration_ms`

func scanDelivery(sc interface{ Scan(...any) error }) (*Delivery, error) {
	var d Delivery
	var next, ca, la, ms int64
	if err := sc.Scan(&d.ID, &d.HookID, &d.RepoID, &d.Event, &d.Payload, &d.Status, &d.Attempts, &next, &d.RedeliveryOf, &ca, &la, &d.Code, &d.Response, &d.Error, &ms); err != nil {
		return nil, notFound(err)
	}
	if next > 0 {
		d.NextAt = time.UnixMilli(next)
	}
	d.CreatedAt, d.LastAt, d.Duration = time.Unix(ca, 0), unixOrZero(la), time.Duration(ms)*time.Millisecond
	return &d, nil
}

func (s *Store) queryDeliveries(ctx context.Context, q string, args ...any) ([]*Delivery, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+deliveryCols+` FROM webhook_deliveries WHERE `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) DeliveryByID(ctx context.Context, id int64) (*Delivery, error) {
	return scanDelivery(s.read.QueryRowContext(ctx, `SELECT `+deliveryCols+` FROM webhook_deliveries WHERE id=?`, id))
}

// Deliveries lists a webhook's deliveries, newest first.
func (s *Store) Deliveries(ctx context.Context, hookID int64, limit int) ([]*Delivery, error) {
	return s.queryDeliveries(ctx, `hook_id=? ORDER BY id DESC LIMIT ?`, hookID, limit)
}

// DueDeliveries lists pending deliveries whose time has come, oldest first.
func (s *Store) DueDeliveries(ctx context.Context, t time.Time, limit int) ([]*Delivery, error) {
	return s.queryDeliveries(ctx, `status='pending' AND next_at<=? ORDER BY next_at, id LIMIT ?`, t.UnixMilli(), limit)
}

// NextDeliveryAt is when the next pending delivery is due (zero: none).
func (s *Store) NextDeliveryAt(ctx context.Context) (time.Time, error) {
	var at sql.NullInt64
	if err := s.read.QueryRowContext(ctx, `SELECT MIN(next_at) FROM webhook_deliveries WHERE status='pending'`).Scan(&at); err != nil || !at.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(at.Int64), nil
}

// ClaimDelivery starts an attempt of a due delivery: if the server stops
// during it, it is tried again at retry. It reports false if another attempt
// took it, or it isn't due any more.
func (s *Store) ClaimDelivery(ctx context.Context, id int64, t, retry time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE webhook_deliveries SET attempts=attempts+1, next_at=? WHERE id=? AND status='pending' AND next_at<=?`,
		retry.UnixMilli(), id, t.UnixMilli())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ReleaseDelivery shortens an in-flight lease when an attempt is aborted by
// server shutdown, without overwriting the previous attempt's recorded error.
func (s *Store) ReleaseDelivery(ctx context.Context, id int64, next time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE webhook_deliveries SET next_at=? WHERE id=? AND status='pending'`, next.UnixMilli(), id)
	return err
}

// DeliveryResult records how an attempt went. status pending keeps the
// retry time ClaimDelivery set, or next if it isn't zero.
func (s *Store) DeliveryResult(ctx context.Context, d *Delivery, next time.Time) error {
	nextAt := "next_at"
	args := []any{d.Status}
	switch {
	case d.Status != DeliveryPending:
		nextAt = "0"
	case !next.IsZero():
		nextAt = "?"
		args = append(args, next.UnixMilli())
	}
	args = append(args, d.LastAt.Unix(), d.Code, d.Response, d.Error, d.Duration.Milliseconds(), d.ID)
	_, err := s.db.ExecContext(ctx, `UPDATE webhook_deliveries SET status=?, next_at=`+nextAt+`, last_at=?, code=?, response=?, error=?, duration_ms=? WHERE id=?`, args...)
	return err
}

// Redeliver stores a copy of delivery id that is due now, enforcing
// MaxPendingDeliveries per webhook to prevent queue-flood DoS.
func (s *Store) Redeliver(ctx context.Context, id int64) (int64, error) {
	t := time.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO webhook_deliveries(hook_id,repo_id,event,payload,status,next_at,redelivery_of,created_at)
		SELECT d.hook_id, d.repo_id, d.event, d.payload, 'pending', ?, d.id, ?
		FROM webhook_deliveries d
		WHERE d.id=?
		AND (SELECT COUNT(*) FROM webhook_deliveries p WHERE p.hook_id=d.hook_id AND p.status='pending') < ?`,
		t.UnixMilli(), t.Unix(), id, MaxPendingDeliveries)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists int
		if s.read.QueryRowContext(ctx, `SELECT 1 FROM webhook_deliveries WHERE id=?`, id).Scan(&exists) == nil {
			return 0, fmt.Errorf("too many pending deliveries for this webhook (limit %d)", MaxPendingDeliveries)
		}
		return 0, ErrNotFound
	}
	return res.LastInsertId()
}

// PruneDeliveries keeps the keep newest finished deliveries of a webhook.
// Pending ones stay: they are bounded by MaxPendingDeliveries and the retry
// window.
func (s *Store) PruneDeliveries(ctx context.Context, hookID int64, keep int) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM webhook_deliveries WHERE hook_id=? AND status<>'pending' AND id < (
		SELECT COALESCE(MIN(id),0) FROM (SELECT id FROM webhook_deliveries WHERE hook_id=? AND status<>'pending' ORDER BY id DESC LIMIT ?))`,
		hookID, hookID, keep)
	return err
}

// HasWebhooks tells whether an active webhook of the repository or its owner
// wants event.
func (s *Store) HasWebhooks(ctx context.Context, repoID, ownerID int64, event string) (bool, error) {
	var n int
	err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM webhooks WHERE (repo_id=? OR owner_id=?) AND active=1
		AND instr(','||events||',', ','||?||',') > 0 LIMIT 1)`, repoID, ownerID, event).Scan(&n)
	return n > 0, err
}

// PingDelivery stores a delivery of a ping to one webhook, due now, enforcing
// MaxPendingDeliveries per webhook to prevent queue-flood DoS.
func (s *Store) PingDelivery(ctx context.Context, hookID int64, payload string) (int64, error) {
	t := time.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO webhook_deliveries(hook_id,repo_id,event,payload,status,next_at,created_at)
		SELECT w.id, w.repo_id, 'ping', ?, 'pending', ?, ?
		FROM webhooks w
		WHERE w.id=?
		AND (SELECT COUNT(*) FROM webhook_deliveries p WHERE p.hook_id=w.id AND p.status='pending') < ?`,
		payload, t.UnixMilli(), t.Unix(), hookID, MaxPendingDeliveries)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists int
		if s.read.QueryRowContext(ctx, `SELECT 1 FROM webhooks WHERE id=?`, hookID).Scan(&exists) == nil {
			return 0, fmt.Errorf("too many pending deliveries for this webhook (limit %d)", MaxPendingDeliveries)
		}
		return 0, ErrNotFound
	}
	return res.LastInsertId()
}
