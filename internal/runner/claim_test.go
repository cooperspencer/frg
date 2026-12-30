package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// TestClaimPause: a server that says "no work" without waiting, as older ones
// do to a disabled runner, isn't asked again right away.
func TestClaimPause(t *testing.T) {
	t.Parallel()

	var claims atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		claims.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	r, err := New(Config{Server: srv.URL, Token: "t", Executor: "shell", WorkDir: t.TempDir()}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	r.Run(ctx)
	if n := claims.Load(); n != 1 {
		t.Errorf("%d claims in half a second, want 1", n)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("stopping took %v", d)
	}
}
