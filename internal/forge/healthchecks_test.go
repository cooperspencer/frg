package forge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/rs/zerolog"
)

type ping struct{ method, uri, body string }

// pingServer records pings and answers them with what answer holds, or "OK".
func pingServer(t *testing.T) (srv *httptest.Server, pings chan ping, answer *atomic.Value) {
	pings, answer = make(chan ping, 1000), &atomic.Value{}
	answer.Store("OK")
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		pings <- ping{r.Method, r.RequestURI, string(b)}
		io.WriteString(w, answer.Load().(string))
	}))
	t.Cleanup(srv.Close)
	return srv, pings, answer
}

func healthchecksForge(t *testing.T, pingURL string, log io.Writer) *Forge {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Healthchecks.PingURL = pingURL
	f, err := New(cfg, zerolog.New(log))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// startHealthchecks runs the loop with short times; stop ends it and waits.
func startHealthchecks(t *testing.T, f *Forge, interval, retry time.Duration) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.healthchecksLoop(ctx, time.Millisecond, interval, retry)
	}()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the loop doesn't end")
		}
	}
	t.Cleanup(stop)
	return stop
}

func nextPing(t *testing.T, pings chan ping) ping {
	t.Helper()
	select {
	case p := <-pings:
		return p
	case <-time.After(10 * time.Second):
		t.Fatal("no ping")
		return ping{}
	}
}

func TestHealthchecksUp(t *testing.T) {
	t.Parallel()
	srv, pings, _ := pingServer(t)
	f := healthchecksForge(t, srv.URL+"/key/frg?create=1", io.Discard)
	stop := startHealthchecks(t, f, 5*time.Millisecond, time.Hour)
	for range 3 {
		if p := nextPing(t, pings); p != (ping{"POST", "/key/frg?create=1", ""}) {
			t.Fatalf("ping: %+v", p)
		}
	}
	stop()
	for len(pings) > 0 {
		if p := <-pings; strings.Contains(p.uri, "fail") {
			t.Errorf("a shutdown was reported as a failure: %+v", p)
		}
	}
}

func TestHealthchecksNotReady(t *testing.T) {
	t.Parallel()
	srv, pings, _ := pingServer(t)
	f := healthchecksForge(t, srv.URL+"/key/frg?create=1", io.Discard)
	f.Store.Close()
	startHealthchecks(t, f, time.Hour, time.Hour)
	if p := nextPing(t, pings); p != (ping{"POST", "/key/frg/fail?create=1", "the database can't be read"}) {
		t.Fatalf("ping: %+v", p)
	}
}

func TestHealthchecksDraining(t *testing.T) {
	t.Parallel()
	srv, pings, _ := pingServer(t)
	f := healthchecksForge(t, srv.URL+"/uuid", io.Discard)
	f.MarkDraining()
	f.healthchecksLoop(context.Background(), 0, time.Hour, time.Hour) // returns by itself
	if len(pings) != 0 {
		t.Errorf("pinged while shutting down: %+v", <-pings)
	}
}

func TestHealthchecksOff(t *testing.T) {
	t.Parallel()
	healthchecksForge(t, "", io.Discard).HealthchecksLoop(context.Background()) // returns
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestHealthchecksRetries: Healthchecks.io answers pings of unknown checks
// with status 200. They are repeated soon, and logged once without the URL.
func TestHealthchecksRetries(t *testing.T) {
	t.Parallel()
	srv, pings, answer := pingServer(t)
	answer.Store("OK (not found)")
	var log syncBuffer
	f := healthchecksForge(t, srv.URL+"/secret-uuid", &log)
	stop := startHealthchecks(t, f, time.Hour, 5*time.Millisecond)
	for range 3 {
		nextPing(t, pings)
	}
	answer.Store("OK")
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(log.String(), "work again"); {
		if time.Now().After(deadline) {
			t.Fatal("no recovery: " + log.String())
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	out := log.String()
	if n := strings.Count(out, "healthchecks ping failed"); n != 1 {
		t.Errorf("%d warnings, want 1: %s", n, out)
	}
	if !strings.Contains(out, "not found") || strings.Contains(out, "secret-uuid") {
		t.Errorf("log: %s", out)
	}
}

func TestPingHealthchecksErrors(t *testing.T) {
	t.Parallel()
	var followed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/target", http.StatusFound) })
	mux.HandleFunc("/target", func(http.ResponseWriter, *http.Request) { followed.Store(true) })
	mux.HandleFunc("/limited", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "OK (rate limited)") })
	mux.HandleFunc("/created", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	gone := httptest.NewServer(nil)
	gone.Close()
	client := newHealthchecksClient()
	for target, want := range map[string]string{
		srv.URL + "/moved":       "302",
		srv.URL + "/unknown":     "404",
		srv.URL + "/limited":     "rate limited",
		srv.URL + "/created":     "",
		gone.URL + "/secret-url": "refused",
	} {
		err := pingHealthchecks(context.Background(), client, target, nil)
		if want == "" {
			if err != nil {
				t.Errorf("%s: %v", target, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret-url") {
			t.Errorf("%s: %v, want %q", target, err, want)
		}
	}
	if followed.Load() {
		t.Error("followed a redirect")
	}
	if err := pingHealthchecks(context.Background(), client, srv.URL+"/unknown/", errors.New("x")); err == nil {
		t.Error("accepted 404 for a failure")
	}
}
