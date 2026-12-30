package web

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGzipMiddleware(t *testing.T) {
	t.Parallel()

	s := &Server{}
	payload := strings.Repeat(`{"key":"value","nested":[1,2,3,4,5]}`, 50)
	h := s.compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(payload))
		case "/owner/repo.git/info/refs":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("git-ref-data"))
		case "/binary":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("raw-binary"))
		}
	}))

	// 1. JSON with Accept-Encoding: gzip -> compressed and decodes back identically.
	req := httptest.NewRequest("GET", "/api/v1/repos", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip Content-Encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	if rec.Body.Len() >= len(payload) {
		t.Fatalf("compressed len %d >= raw %d", rec.Body.Len(), len(payload))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	zr.Close()
	if err != nil || string(got) != payload {
		t.Fatalf("decompressed mismatch: err=%v len=%d", err, len(got))
	}

	// 2. Git smart-HTTP path is never gzipped.
	req = httptest.NewRequest("GET", "/owner/repo.git/info/refs", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != "git-ref-data" {
		t.Fatalf("git endpoint should not be gzipped: enc=%q body=%q", rec.Header().Get("Content-Encoding"), rec.Body.String())
	}

	// 3. Binary content-type is never gzipped.
	req = httptest.NewRequest("GET", "/binary", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != "raw-binary" {
		t.Fatalf("binary endpoint should not be gzipped: enc=%q", rec.Header().Get("Content-Encoding"))
	}
}
