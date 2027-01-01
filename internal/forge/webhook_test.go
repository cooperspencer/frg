package forge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// receiver is a webhook receiver that fails until it is told to recover.
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	fail   atomic.Bool
	got    []received
	notify chan struct{}
}

type received struct {
	event, delivery, signature string
	body                       []byte
}

func newReceiver(t *testing.T) *receiver {
	rc := &receiver{notify: make(chan struct{}, 100)}
	rc.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if rc.fail.Load() {
			http.Error(w, "down for maintenance", http.StatusServiceUnavailable)
			rc.notify <- struct{}{}
			return
		}
		rc.mu.Lock()
		rc.got = append(rc.got, received{r.Header.Get("X-Frg-Event"), r.Header.Get("X-Frg-Delivery"), r.Header.Get("X-Frg-Signature-256"), b})
		rc.mu.Unlock()
		w.Write([]byte("thanks"))
		rc.notify <- struct{}{}
	}))
	t.Cleanup(rc.Close)
	return rc
}

func (rc *receiver) received() []received {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]received(nil), rc.got...)
}

// fakeLookup resolves IP literals and localhost as they are, anything else to
// a public address.
func fakeLookup(_ context.Context, host string) ([]net.IPAddr, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IPAddr{{IP: ip}}, nil
	}
	if host == "localhost" {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
}

func execSQL(t *testing.T, f *Forge, q string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath(f.Cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func webhookForge(t *testing.T, dir string) *Forge {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Mirror.AllowLoopback = true
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	f.webhooks.firstRetry = 20 * time.Millisecond
	return f
}

func startWebhooks(t *testing.T, f *Forge) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.WebhookLoop(ctx); close(done) }()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestWebhookOutageAndRestart: deliveries made while the receiver is down
// arrive when it is back, also after the server restarted in between, signed
// with the webhook's secret, each once.
func TestWebhookOutageAndRestart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	f := webhookForge(t, dir)
	ctx := context.Background()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	rc := newReceiver(t)
	rc.fail.Store(true)
	h, secret, err := f.AddWebhook(ctx, admin, WebhookScope{Repo: r}, WebhookOptions{URL: rc.URL + "/hook", Events: []string{"push,issue"}, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(secret) < 32 || strings.Contains(h.Secret, secret) {
		t.Fatalf("secret %q, stored %q", secret, h.Secret)
	}
	stop := startWebhooks(t, f)

	g := f.Git(r)
	sha, err := g.WriteFiles(ctx, "main", map[string][]byte{"a.txt": []byte("a")}, "first", gitx.Signature{Name: "a", Email: "a@x"}, "")
	if err != nil {
		t.Fatal(err)
	}
	refChanged(t, f, ctx, admin, r, "refs/heads/main", gitx.ZeroSHA, sha)
	if _, err := f.CreateIssue(ctx, admin, r, "broken", "it is"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateRepo(ctx, admin, "admin", "other", "", false); err != nil { // no event for the webhook
		t.Fatal(err)
	}
	// wait until both deliveries have attempted and recorded the 503
	waitFor(t, "failed attempts recorded", func() bool {
		ds, err := f.Store.Deliveries(ctx, h.ID, 10)
		if err != nil || len(ds) != 2 {
			return false
		}
		for _, d := range ds {
			if d.Status != store.DeliveryPending || d.Code != 503 || d.Attempts == 0 || !strings.Contains(d.Response, "maintenance") {
				return false
			}
		}
		return true
	})
	stop()
	ds, err := f.Store.Deliveries(ctx, h.ID, 10)
	if err != nil || len(ds) != 2 {
		t.Fatalf("deliveries %v %v", ds, err)
	}
	for _, d := range ds {
		if d.Status != store.DeliveryPending || d.Code != 503 || d.Attempts == 0 || !strings.Contains(d.Response, "maintenance") {
			t.Fatalf("delivery after failures: %+v", d)
		}
	}
	f.Close()

	// the server restarts while the receiver is still down, then it recovers
	f = webhookForge(t, dir)
	defer f.Close()
	rc.fail.Store(false)
	startWebhooks(t, f)
	waitFor(t, "two deliveries", func() bool { return len(rc.received()) >= 2 })
	time.Sleep(100 * time.Millisecond) // nothing else comes
	got := rc.received()
	if len(got) != 2 {
		t.Fatalf("received %d deliveries", len(got))
	}
	events := map[string]bool{}
	for _, g := range got {
		events[g.event] = true
		if g.signature != SignWebhook(secret, g.body) {
			t.Errorf("%s: signature %q", g.event, g.signature)
		}
		var p map[string]any
		if err := json.Unmarshal(g.body, &p); err != nil || p["event"] != g.event {
			t.Errorf("payload %s: %v", g.body, err)
		}
	}
	if !events["push"] || !events["issue"] {
		t.Fatalf("events %v", events)
	}
	var push map[string]any
	for _, g := range got {
		if g.event == "push" {
			json.Unmarshal(g.body, &push)
		}
	}
	if push["after"] != sha || push["ref"] != "refs/heads/main" || push["repository"].(map[string]any)["full_name"] != "admin/app" {
		t.Fatalf("push payload %v", push)
	}
	waitFor(t, "recorded results", func() bool {
		ds, _ := f.Store.Deliveries(ctx, h.ID, 10)
		return len(ds) == 2 && ds[0].Status == store.DeliveryOK && ds[1].Status == store.DeliveryOK
	})

	// by hand: the same payload as a new delivery
	ds, _ = f.Store.Deliveries(ctx, h.ID, 10)
	id, err := f.RedeliverWebhook(ctx, admin, WebhookScope{Repo: r}, h.ID, ds[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the redelivery", func() bool { return len(rc.received()) == 3 })
	again := rc.received()[2]
	if again.delivery == got[0].delivery && again.delivery == got[1].delivery || string(again.body) != func() string {
		d, _ := f.Store.DeliveryByID(ctx, ds[1].ID)
		return d.Payload
	}() {
		t.Fatalf("redelivery %+v", again)
	}
	if d, _ := f.Store.DeliveryByID(ctx, id); d.RedeliveryOf != ds[1].ID {
		t.Fatalf("redelivery of %d", d.RedeliveryOf)
	}
	// the same ref change again (as after a crash) sends nothing new
	f.applyChanges(ctx, r, []store.RefChange{{ID: 1, RepoID: r.ID, ActorID: admin.ID, Ref: "refs/heads/main", Old: gitx.ZeroSHA, New: sha}})
	time.Sleep(100 * time.Millisecond)
	if n := len(rc.received()); n != 3 {
		t.Fatalf("%d deliveries after repeating a change", n)
	}
}

// TestWebhookGivesUp: a receiver that never recovers is given up on after the
// retry window, and the history of a webhook is bounded.
func TestWebhookGivesUp(t *testing.T) {
	t.Parallel()

	f := webhookForge(t, t.TempDir())
	defer f.Close()
	ctx := context.Background()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	r, _ := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	rc := newReceiver(t)
	rc.fail.Store(true)
	h, _, err := f.AddWebhook(ctx, admin, WebhookScope{Repo: r}, WebhookOptions{URL: rc.URL, Events: []string{"issue"}, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateIssue(ctx, admin, r, "x", ""); err != nil {
		t.Fatal(err)
	}
	ds, _ := f.Store.Deliveries(ctx, h.ID, 10)
	// as if it was stored a day ago
	execSQL(t, f, `UPDATE webhook_deliveries SET created_at=? WHERE id=?`, time.Now().Add(-WebhookRetryWindow).Unix(), ds[0].ID)
	stop := startWebhooks(t, f)
	waitFor(t, "giving up", func() bool {
		d, _ := f.Store.DeliveryByID(ctx, ds[0].ID)
		return d.Status == store.DeliveryFailed
	})
	if d, _ := f.Store.DeliveryByID(ctx, ds[0].ID); d.Attempts != 1 || !strings.Contains(d.Error, "gave up") || !d.NextAt.IsZero() {
		t.Fatalf("%+v", d)
	}

	stop()
	for range webhookKeep + 5 {
		if _, err := f.Store.PingDelivery(ctx, h.ID, "{}"); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Store.PruneDeliveries(ctx, h.ID, 3); err != nil {
		t.Fatal(err)
	}
	all, _ := f.Store.Deliveries(ctx, h.ID, 1000)
	if len(all) != webhookKeep+6 { // pending ones stay
		t.Fatalf("%d deliveries", len(all))
	}
	execSQL(t, f, `UPDATE webhook_deliveries SET status='ok'`)
	f.Store.PruneDeliveries(ctx, h.ID, 3)
	if all, _ = f.Store.Deliveries(ctx, h.ID, 1000); len(all) != 3 || all[0].ID < all[2].ID {
		t.Fatalf("%d deliveries kept", len(all))
	}
}

// TestWebhookChecks: who may manage webhooks, and where they may send.
func TestWebhookChecks(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.mirrors.lookup = fakeLookup
	ctx := context.Background()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	r, _ := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err := f.SetCollaborator(ctx, admin, r, "bob", "write"); err != nil {
		t.Fatal(err)
	}
	sc := WebhookScope{Repo: r}
	ok := WebhookOptions{URL: "https://hooks.example.com/x", Active: true}
	if _, _, err := f.AddWebhook(ctx, bob, sc, ok); !errors.Is(err, ErrForbidden) {
		t.Fatalf("writer adds a webhook: %v", err)
	}
	if _, err := f.Webhooks(ctx, bob, sc); !errors.Is(err, ErrForbidden) {
		t.Fatalf("writer lists webhooks: %v", err)
	}
	if _, _, err := f.AddWebhook(ctx, bob, WebhookScope{Owner: admin}, ok); !errors.Is(err, ErrForbidden) {
		t.Fatalf("someone else adds an owner's webhook: %v", err)
	}
	for _, bad := range []string{"http://127.0.0.1:9/x", "http://localhost/x", "http://10.0.0.1/x", "http://169.254.169.254/latest", "ftp://hooks.example.com/",
		"https://user:pw@hooks.example.com/", "hooks.example.com/x", "http://[::1]/"} {
		if _, _, err := f.AddWebhook(ctx, admin, sc, WebhookOptions{URL: bad}); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	if _, _, err := f.AddWebhook(ctx, admin, sc, WebhookOptions{URL: ok.URL, Events: []string{"push,nope"}}); err == nil {
		t.Error("unknown event accepted")
	}
	if _, _, err := f.AddWebhook(ctx, admin, sc, WebhookOptions{URL: ok.URL, Secret: "short"}); err == nil {
		t.Error("short secret accepted")
	}
	h, secret, err := f.AddWebhook(ctx, admin, sc, WebhookOptions{URL: ok.URL, Secret: "0123456789abcdef!", Events: []string{"all"}})
	if err != nil || secret != "0123456789abcdef!" || len(h.Events) != len(WebhookEvents) {
		t.Fatalf("%v %q %v", h, secret, err)
	}
	// another repository's webhook can't be reached through this one
	other, _ := f.CreateRepo(ctx, admin, "admin", "other", "", false)
	if err := f.RemoveWebhook(ctx, admin, WebhookScope{Repo: other}, h.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed through another repository: %v", err)
	}
	if err := f.UpdateWebhook(ctx, admin, sc, h.ID, WebhookOptions{URL: ok.URL, Events: []string{"pipeline"}}); err != nil {
		t.Fatal(err)
	}
	h, _ = f.Store.WebhookByID(ctx, h.ID)
	if pt, err := f.box.Open(h.Secret, webhookAD(h)); err != nil || pt != "0123456789abcdef!" || h.Active || strings.Join(h.Events, ",") != "pipeline" {
		t.Fatalf("after update: %q %v %+v", pt, err, h)
	}
	// an inactive webhook gets nothing
	if n, _ := f.Store.EnqueueDeliveries(ctx, r.ID, r.OwnerID, "pipeline", "", "{}"); n != 0 {
		t.Fatalf("%d deliveries to an inactive webhook", n)
	}
	// an owner's webhook gets the events of all its repositories
	oh, _, err := f.AddWebhook(ctx, admin, WebhookScope{Owner: admin}, WebhookOptions{URL: ok.URL, Events: []string{"pipeline"}, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := f.Store.EnqueueDeliveries(ctx, other.ID, other.OwnerID, "pipeline", "k", "{}"); n != 1 {
		t.Fatalf("%d deliveries to the owner's webhook", n)
	}
	if n, _ := f.Store.EnqueueDeliveries(ctx, other.ID, other.OwnerID, "pipeline", "k", "{}"); n != 0 {
		t.Fatalf("the same event stored again: %d", n)
	}
	if hs, _ := f.Webhooks(ctx, admin, WebhookScope{Owner: admin}); len(hs) != 1 || hs[0].ID != oh.ID {
		t.Fatalf("owner webhooks %v", hs)
	}
}

func TestRetryDelay(t *testing.T) {
	t.Parallel()

	st := &webhookSender{firstRetry: webhookFirstRetry}
	want := []time.Duration{15 * time.Second, time.Minute, 4 * time.Minute, 16 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		if got := st.retryDelay(i + 1); got != w {
			t.Errorf("attempt %d: %s, want %s", i+1, got, w)
		}
	}
}

// TestWebhookSSRFRebindingAndRedirects verifies that DNS rebinding to loopback,
// private, or link-local addresses at delivery time is blocked, and HTTP
// redirects are never followed.
func TestWebhookSSRFRebindingAndRedirects(t *testing.T) {
	t.Parallel()

	// Part 1: DNS rebinding at delivery time
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.webhooks.firstRetry = 20 * time.Millisecond

	var rebindIP atomic.Value
	rebindIP.Store("93.184.216.34")
	f.mirrors.lookup = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "rebind.example.com" {
			return []net.IPAddr{{IP: net.ParseIP(rebindIP.Load().(string))}}, nil
		}
		return fakeLookup(context.Background(), host)
	}

	ctx := context.Background()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	r, _ := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	h, _, err := f.AddWebhook(ctx, admin, WebhookScope{Repo: r}, WebhookOptions{URL: "http://rebind.example.com:8080/hook", Active: true})
	if err != nil {
		t.Fatalf("add public webhook: %v", err)
	}

	// Rebind DNS to blocked addresses and verify every attempt is rejected by dialMirror.
	for _, blocked := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.1"} {
		rebindIP.Store(blocked)
		did, err := f.PingWebhook(ctx, admin, WebhookScope{Repo: r}, h.ID)
		if err != nil {
			t.Fatal(err)
		}
		d, err := f.Store.DeliveryByID(ctx, did)
		if err != nil {
			t.Fatal(err)
		}
		d.Attempts = 1
		f.deliver(ctx, d)
		got, err := f.Store.DeliveryByID(ctx, did)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == store.DeliveryOK || got.Error == "" || !strings.Contains(got.Error, blocked) {
			t.Fatalf("rebind to %s was not blocked as expected: %+v", blocked, got)
		}
	}

	// Part 2: HTTP redirects are not followed
	f2 := webhookForge(t, t.TempDir())
	defer f2.Close()
	admin2, _ := f2.Store.CreateUser(ctx, "admin", true, false)
	r2, _ := f2.CreateRepo(ctx, admin2, "admin", "app", "", false)

	var secretHit atomic.Bool
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secretHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer internal.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/secret", http.StatusFound)
	}))
	defer redirector.Close()

	h2, _, err := f2.AddWebhook(ctx, admin2, WebhookScope{Repo: r2}, WebhookOptions{URL: redirector.URL + "/hook", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	did, err := f2.PingWebhook(ctx, admin2, WebhookScope{Repo: r2}, h2.ID)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := f2.Store.DeliveryByID(ctx, did)
	d.Attempts = 1
	f2.deliver(ctx, d)
	got, _ := f2.Store.DeliveryByID(ctx, did)
	if secretHit.Load() {
		t.Fatal("webhook followed HTTP redirect to another endpoint")
	}
	if got.Code != http.StatusFound || got.Status == store.DeliveryOK {
		t.Fatalf("expected 302 non-OK delivery, got %+v", got)
	}
}

// TestWebhookBoundedSizes verifies that oversized response bodies and oversized
// payloads are bounded.
func TestWebhookBoundedSizes(t *testing.T) {
	t.Parallel()

	f := webhookForge(t, t.TempDir())
	defer f.Close()
	ctx := context.Background()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	r, _ := f.CreateRepo(ctx, admin, "admin", "app", "", false)

	bigResp := strings.Repeat("X", maxWebhookResponse*10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(bigResp))
	}))
	defer srv.Close()

	h, _, err := f.AddWebhook(ctx, admin, WebhookScope{Repo: r}, WebhookOptions{URL: srv.URL, Events: []string{"all"}, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if h.CreatedAt.IsZero() {
		t.Fatal("CreateWebhook did not populate CreatedAt")
	}
	did, err := f.PingWebhook(ctx, admin, WebhookScope{Repo: r}, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := f.Store.DeliveryByID(ctx, did)
	d.Attempts = 1
	f.deliver(ctx, d)
	got, _ := f.Store.DeliveryByID(ctx, did)
	if got.Status != store.DeliveryOK || len(got.Response) != maxWebhookResponse {
		t.Fatalf("response length %d (status %s), want %d", len(got.Response), got.Status, maxWebhookResponse)
	}

	// Oversized payload (many commits + long comment) gets trimmed below maxWebhookPayload
	var commits []webhookCommit
	for range 100 {
		commits = append(commits, webhookCommit{ID: "0123456789abcdef0123456789abcdef01234567", Message: strings.Repeat("M", 1024), Author: "a", Email: "a@x"})
	}
	if err := f.emitWebhook(ctx, r, "", webhookPayload{Event: "push", Commits: commits, CommitCount: len(commits), Comment: &webhookComment{Body: strings.Repeat("B", 10000)}}); err != nil {
		t.Fatalf("emitWebhook should trim oversized payload: %v", err)
	}
	ds, err := f.Store.Deliveries(ctx, h.ID, 10)
	if err != nil || len(ds) < 2 {
		t.Fatalf("deliveries: %v %v", ds, err)
	}
	if len(ds[0].Payload) > maxWebhookPayload {
		t.Fatalf("stored payload %d bytes exceeds %d", len(ds[0].Payload), maxWebhookPayload)
	}
}

// TestWebhookEventsAndRekey verifies tag, PR, comment, and pipeline events plus
// secret re-encryption via Rekey.
func TestWebhookEventsAndRekey(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	f := webhookForge(t, dir)
	ctx := context.Background()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	rc := newReceiver(t)
	h, secret, err := f.AddWebhook(ctx, admin, WebhookScope{Repo: r}, WebhookOptions{URL: rc.URL, Events: []string{"all"}, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	stop := startWebhooks(t, f)

	// Tag event
	g := f.Git(r)
	sha, err := g.WriteFiles(ctx, "main", map[string][]byte{"a.txt": []byte("a")}, "init", gitx.Signature{Name: "a", Email: "a@x"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, "refs/tags/v1.0.0", sha, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	refChanged(t, f, ctx, admin, r, "refs/tags/v1.0.0", gitx.ZeroSHA, sha)

	// PR opened + comment + closed
	if err := g.UpdateRef(ctx, "refs/heads/feat", sha, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteFiles(ctx, "feat", map[string][]byte{"b.txt": []byte("b")}, "feat", gitx.Signature{Name: "a", Email: "a@x"}, sha); err != nil {
		t.Fatal(err)
	}
	pr, err := f.OpenPR(ctx, admin, r, "main", r, "feat", "add b", "Closes #2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateIssue(ctx, admin, r, "no b", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.Comment(ctx, admin, r, pr, &store.Comment{Body: "looks good"}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetIssueState(ctx, admin, r, pr, "closed"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetIssueState(ctx, admin, r, pr, "open"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.MergePR(ctx, admin, r, pr, "merge"); err != nil { // closes the issue
		t.Fatal(err)
	}

	// Pipeline finished event
	f.runWebhook(ctx, &store.Run{RepoID: r.ID, Number: 1, Pipeline: "ci", Status: store.StatusSuccess, Trigger: "push", Ref: "refs/heads/main", SHA: sha, Actor: "admin"})

	waitFor(t, "all 10 events delivered", func() bool { return len(rc.received()) >= 10 })
	got := rc.received()
	seen := map[string]bool{}
	for _, ev := range got {
		if ev.signature != SignWebhook(secret, ev.body) {
			t.Fatalf("bad signature for %s", ev.event)
		}
		var p map[string]any
		if err := json.Unmarshal(ev.body, &p); err != nil {
			t.Fatal(err)
		}
		key := ev.event
		if act, _ := p["action"].(string); act != "" {
			key += ":" + act
		}
		seen[key] = true
	}
	for _, want := range []string{"tag", "pull_request:opened", "comment:created", "pull_request:closed", "pull_request:merged", "issue:opened", "issue:closed", "push", "pipeline:finished"} {
		if !seen[want] {
			t.Errorf("missing event %q in %v", want, seen)
		}
	}

	// Rekey: rotate secret encryption key and verify webhook still signs with the exact same secret
	stop()
	oldSecret := append([]byte(nil), f.secret...)
	f.Close()

	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Mirror.AllowLoopback = true
	cfg.SecretKey = "brand-new-secret-key-material-for-rekey-test"
	f2, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	f2.webhooks.firstRetry = 20 * time.Millisecond
	n, err := f2.Rekey(ctx, oldSecret)
	if err != nil || n < 1 {
		t.Fatalf("rekey: %d %v", n, err)
	}
	startWebhooks(t, f2)
	if _, err := f2.PingWebhook(ctx, admin, WebhookScope{Repo: r}, h.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "post-rekey ping", func() bool { return len(rc.received()) >= len(got)+1 })
	ping := rc.received()[len(rc.received())-1]
	if ping.event != "ping" || ping.signature != SignWebhook(secret, ping.body) {
		t.Fatalf("post-rekey signature mismatch: %+v", ping)
	}
}
