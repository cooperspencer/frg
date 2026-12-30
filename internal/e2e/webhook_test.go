package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

type hookDelivery struct {
	Event     string
	Delivery  string
	Signature string
	Body      []byte
}

type hookSink struct {
	*httptest.Server
	mu   sync.Mutex
	fail bool
	got  []hookDelivery
}

func newHookSink(t *testing.T) *hookSink {
	t.Helper()
	s := &hookSink{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		fail := s.fail
		if !fail {
			s.got = append(s.got, hookDelivery{
				Event:     r.Header.Get("X-Frg-Event"),
				Delivery:  r.Header.Get("X-Frg-Delivery"),
				Signature: r.Header.Get("X-Frg-Signature-256"),
				Body:      b,
			})
		}
		s.mu.Unlock()
		if fail {
			http.Error(w, "temporarily down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("accepted"))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *hookSink) items() []hookDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]hookDelivery(nil), s.got...)
}

func startWebhookLoop(t *testing.T, f *forge.Forge) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.WebhookLoop(ctx)
		close(done)
	}()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return stop
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// TestWebhooksAPIAndCLI verifies repository and owner webhooks across the REST
// API, SSH CLI, authorization rules, git pushes, pipelines, and manual
// redelivery.
func TestWebhooksAPIAndCLI(t *testing.T) {
	t.Parallel()

	e := setup(t)
	e.f.Cfg.Mirror.AllowLoopback = true
	ctx := context.Background()

	bob, err := e.f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	bobTok, err := e.f.Store.CreateAccessToken(ctx, bob.ID, "bob")
	if err != nil {
		t.Fatal(err)
	}
	roGrant, err := store.ParseScopes("code:read")
	if err != nil {
		t.Fatal(err)
	}
	readOnlyTok, err := e.f.Store.CreateToken(ctx, e.admin.ID, store.NewToken{Name: "ro", Grant: roGrant})
	if err != nil {
		t.Fatal(err)
	}

	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetCollaborator(ctx, e.admin, r, "bob", "write"); err != nil {
		t.Fatal(err)
	}

	sink := newHookSink(t)
	startWebhookLoop(t, e.f)

	// Authorization checks: writer (non-admin) and token lacking admin scope are denied.
	bobClient := &httpClient{e.srv, bobTok}
	if code, _ := bobClient.do("GET", "/api/v1/repos/admin/app/hooks", nil); code != 403 {
		t.Fatalf("writer list hooks: got %d, want 403", code)
	}
	if code, _ := bobClient.do("POST", "/api/v1/repos/admin/app/hooks", []byte(`{"url":"`+sink.URL+`"}`)); code != 403 {
		t.Fatalf("writer create hook: got %d, want 403", code)
	}
	roClient := &httpClient{e.srv, readOnlyTok}
	if code, _ := roClient.do("GET", "/api/v1/repos/admin/app/hooks", nil); code != 403 {
		t.Fatalf("token without admin scope: got %d, want 403", code)
	}

	// REST API: create webhook (secret generated and returned only once, created timestamp set)
	var created struct {
		ID      int64     `json:"id"`
		URL     string    `json:"url"`
		Events  []string  `json:"events"`
		Active  bool      `json:"active"`
		Secret  string    `json:"secret"`
		Created time.Time `json:"created"`
	}
	if code := e.api("POST", "/api/v1/repos/admin/app/hooks", map[string]any{
		"url":    sink.URL + "/api",
		"events": []string{"push", "issue", "pipeline"},
	}, &created); code != 201 {
		t.Fatalf("create hook: %d", code)
	}
	if created.ID == 0 || created.Secret == "" || !created.Active || created.Created.IsZero() {
		t.Fatalf("unexpected created hook: %+v", created)
	}

	// List must not expose secret
	var listed []map[string]any
	if code := e.api("GET", "/api/v1/repos/admin/app/hooks", nil, &listed); code != 200 || len(listed) != 1 {
		t.Fatalf("list hooks: %d %v", code, listed)
	}
	if _, leaked := listed[0]["secret"]; leaked {
		t.Fatalf("list hooks leaked secret: %v", listed[0])
	}

	// Ping via REST API -> signed delivery received
	var pingResp struct {
		Delivery int64 `json:"delivery"`
	}
	if code := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/hooks/%d/ping", created.ID), nil, &pingResp); code != 202 || pingResp.Delivery == 0 {
		t.Fatalf("ping: %d %+v", code, pingResp)
	}
	waitUntil(t, "ping delivered", func() bool { return len(sink.items()) >= 1 })
	d0 := sink.items()[0]
	if d0.Event != "ping" || d0.Signature != forge.SignWebhook(created.Secret, d0.Body) {
		t.Fatalf("bad ping delivery: %+v", d0)
	}

	// Delivery detail via API
	waitUntil(t, "ping delivery recorded as ok", func() bool {
		var d map[string]any
		return e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/hooks/%d/deliveries/%d", created.ID, pingResp.Delivery), nil, &d) == 200 && d["status"] == "ok"
	})
	var detail struct {
		ID         int64           `json:"id"`
		Event      string          `json:"event"`
		Status     string          `json:"status"`
		Code       int             `json:"code"`
		Response   string          `json:"response"`
		Attempts   int             `json:"attempts"`
		DurationMS int64           `json:"duration_ms"`
		Payload    json.RawMessage `json:"payload"`
	}
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/hooks/%d/deliveries/%d", created.ID, pingResp.Delivery), nil, &detail); code != 200 {
		t.Fatalf("get delivery: %d", code)
	}
	if detail.Code != 200 || detail.Response != "accepted" || detail.Attempts != 1 || len(detail.Payload) == 0 {
		t.Fatalf("unexpected delivery detail: %+v", detail)
	}

	// Real git push with a pipeline -> triggers both push and pipeline webhooks!
	e.startRunner(t, "shell")
	dir := t.TempDir()
	remote := strings.Replace(e.srv.URL, "://", "://admin:"+e.token+"@", 1) + "/admin/app.git"
	git(t, dir, "init", "-b", "main")
	os.WriteFile(filepath.Join(dir, ".frg.yml"), []byte("name: ci\njobs:\n  ok:\n    runs-on: [shell]\n    steps:\n      - echo hi\n"), 0o644)
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "add ci")
	git(t, dir, "push", "-q", remote, "main")

	waitUntil(t, "push and pipeline webhooks delivered", func() bool {
		seen := map[string]bool{}
		for _, it := range sink.items() {
			seen[it.Event] = true
		}
		return seen["push"] && seen["pipeline"]
	})
	for _, it := range sink.items() {
		if it.Signature != forge.SignWebhook(created.Secret, it.Body) {
			t.Fatalf("invalid signature on %s delivery", it.Event)
		}
	}

	// Redeliver via API
	var redeliverResp struct {
		Delivery int64 `json:"delivery"`
	}
	beforeCount := len(sink.items())
	if code := e.api("POST", fmt.Sprintf("/api/v1/repos/admin/app/hooks/%d/deliveries/%d/redeliver", created.ID, pingResp.Delivery), nil, &redeliverResp); code != 202 || redeliverResp.Delivery == 0 {
		t.Fatalf("redeliver: %d %+v", code, redeliverResp)
	}
	waitUntil(t, "redelivery arrived", func() bool { return len(sink.items()) > beforeCount })

	// PATCH to disable, then DELETE
	if code := e.api("PATCH", fmt.Sprintf("/api/v1/repos/admin/app/hooks/%d", created.ID), map[string]any{"active": false}, nil); code != 200 {
		t.Fatalf("patch hook: %d", code)
	}
	if code := e.api("DELETE", fmt.Sprintf("/api/v1/repos/admin/app/hooks/%d", created.ID), nil, nil); code != 204 {
		t.Fatalf("delete hook: %d", code)
	}

	// SSH CLI: add, list, edit, ping, deliveries, redeliver, rm (also exercises owner scope!)
	runCLI := func(u *store.User, args ...string) (string, string, int) {
		var out, errb bytes.Buffer
		c := &sshd.CLI{F: e.f, User: u, In: strings.NewReader(""), Out: &out, Err: &errb, Ctx: ctx}
		code := c.Run(args)
		return out.String(), errb.String(), code
	}
	if _, _, code := runCLI(bob, "webhook", "list", "admin/app"); code == 0 {
		t.Fatal("writer CLI webhook list succeeded")
	}
	out, errb, code := runCLI(e.admin, "webhook", "add", "--events", "push,issue", "admin", sink.URL+"/owner")
	if code != 0 || !strings.Contains(out, "secret (shown only now):") {
		t.Fatalf("cli webhook add: code=%d out=%q err=%q", code, out, errb)
	}
	out, errb, code = runCLI(e.admin, "webhook", "list", "admin")
	if code != 0 || !strings.Contains(out, sink.URL+"/owner") {
		t.Fatalf("cli webhook list: code=%d out=%q err=%q", code, out, errb)
	}
	hs, _ := e.f.Webhooks(ctx, e.admin, forge.WebhookScope{Owner: e.admin})
	if len(hs) != 1 {
		t.Fatalf("expected 1 owner webhook, got %d", len(hs))
	}
	hid := fmt.Sprint(hs[0].ID)
	if out, errb, code = runCLI(e.admin, "webhook", "edit", "--events", "all", "admin", hid); code != 0 {
		t.Fatalf("cli webhook edit: code=%d out=%q err=%q", code, out, errb)
	}
	if out, errb, code = runCLI(e.admin, "webhook", "ping", "admin", hid); code != 0 || !strings.Contains(out, "ping queued") {
		t.Fatalf("cli webhook ping: code=%d out=%q err=%q", code, out, errb)
	}
	if out, errb, code = runCLI(e.admin, "webhook", "deliveries", "admin", hid); code != 0 || !strings.Contains(out, "ping") {
		t.Fatalf("cli webhook deliveries: code=%d out=%q err=%q", code, out, errb)
	}
	if out, errb, code = runCLI(e.admin, "webhook", "rm", "admin", hid); code != 0 {
		t.Fatalf("cli webhook rm: code=%d out=%q err=%q", code, out, errb)
	}
}

// TestWebhooksWebUI exercises repository webhook management in the Web UI.
func TestWebhooksWebUI(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.Mirror.AllowLoopback = true })
	ctx := context.Background()
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.SetCollaborator(ctx, e.admin, r, "bob", "write"); err != nil {
		t.Fatal(err)
	}

	sink := newHookSink(t)
	startWebhookLoop(t, e.f)

	const at = "/admin/app/settings/hooks"
	// Non-admin writer cannot view or modify webhooks
	bb := e.signIn(t, bob)
	bb.ok("writer GET denied", 404, "")(bb.get(at))
	bb.ok("writer POST denied", 403, "")(bb.post(at, "do", "add", "url", sink.URL+"/ui"))

	b := e.signIn(t, e.admin)
	has(t, "empty hooks", b.ok("list", 200, "")(b.get(at)), "No webhooks.")
	body := b.ok("add hook", 200, "")(b.post(at, "do", "add", "url", sink.URL+"/ui", "events", "push", "events", "issue", "active", "1"))
	has(t, "secret shown once", body, "Webhook added.", "X-Frg-Signature-256", sink.URL+"/ui")

	hs, err := e.f.Webhooks(ctx, e.admin, forge.WebhookScope{Repo: r})
	if err != nil || len(hs) != 1 {
		t.Fatalf("hooks after web add: %v %v", hs, err)
	}
	hid := fmt.Sprint(hs[0].ID)

	// Ping and inspect delivery
	b.ok("ping", 200, "")(b.post(at, "do", "ping", "id", hid))
	waitUntil(t, "ui ping delivered", func() bool { return len(sink.items()) >= 1 })
	ds, _ := e.f.WebhookDeliveries(ctx, e.admin, forge.WebhookScope{Repo: r}, hs[0].ID)
	if len(ds) == 0 {
		t.Fatal("no deliveries after ping")
	}
	has(t, "delivery detail", b.ok("inspect", 200, "")(b.get(fmt.Sprintf("%s?hook=%s&delivery=%d", at, hid, ds[0].ID))), "Payload", "ping")

	// Redeliver via Web UI
	before := len(sink.items())
	b.ok("redeliver", 200, "")(b.post(at, "do", "redeliver", "id", hid, "delivery", fmt.Sprint(ds[0].ID)))
	waitUntil(t, "ui redelivery arrived", func() bool { return len(sink.items()) > before })

	// Edit & remove via Web UI
	b.ok("save", 200, at)(b.post(at, "do", "save", "id", hid, "url", sink.URL+"/ui2", "events", "pipeline"))
	h, _ := e.f.Webhook(ctx, e.admin, forge.WebhookScope{Repo: r}, hs[0].ID)
	if h.Active || h.URL != sink.URL+"/ui2" {
		t.Fatalf("after web edit: %+v", h)
	}
	b.ok("remove", 200, at)(b.post(at, "do", "remove", "id", hid))
	if hs, _ := e.f.Webhooks(ctx, e.admin, forge.WebhookScope{Repo: r}); len(hs) != 0 {
		t.Fatalf("hooks after remove: %v", hs)
	}
}

// TestWebhooksBackupRestore verifies that webhook definitions, encrypted
// secrets, and delivery logs survive backup and restore and can still sign
// deliveries afterwards.
func TestWebhooksBackupRestore(t *testing.T) {
	t.Parallel()

	e := setup(t)
	e.f.Cfg.Mirror.AllowLoopback = true
	ctx := context.Background()
	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	sink := newHookSink(t)
	h, secret, err := e.f.AddWebhook(ctx, e.admin, forge.WebhookScope{Repo: r}, forge.WebhookOptions{
		URL:    sink.URL + "/backup",
		Events: []string{"push", "issue"},
		Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.PingWebhook(ctx, e.admin, forge.WebhookScope{Repo: r}, h.ID); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	res, err := forge.Backup(ctx, e.f.Cfg, zerolog.Nop(), &buf, forge.BackupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Info.SecretKeys) == 0 {
		t.Fatalf("backup did not record secret key for webhook: %+v", res.Info)
	}

	keyBytes, err := os.ReadFile(filepath.Join(e.f.Cfg.DataDir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	dest := elsewhere(t)
	dest.Mirror.AllowLoopback = true
	restore(t, dest, buf.Bytes(), forge.RestoreOptions{Key: keyBytes})

	vres, err := forge.VerifyData(ctx, dest, zerolog.Nop())
	if err != nil || len(vres.Problems) > 0 || vres.Secrets != 1 {
		t.Fatalf("verify restored data: res=%+v err=%v", vres, err)
	}

	f2, err := forge.New(dest, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	startWebhookLoop(t, f2)
	// The pending ping delivery from before backup is delivered by the restored
	// server with the exact original HMAC secret!
	waitUntil(t, "restored server delivers pending webhook", func() bool { return len(sink.items()) >= 1 })
	got := sink.items()[0]
	if got.Event != "ping" || got.Signature != forge.SignWebhook(secret, got.Body) {
		t.Fatalf("restored delivery signature mismatch: %+v", got)
	}
}
