package runner

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

// TestArtifactUploadTimeoutAndResult: a slow upload isn't cut off by the
// timeout for other requests, and a failed one is reported.
func TestArtifactUploadTimeoutAndResult(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		io.Copy(io.Discard, q.Body)
		time.Sleep(300 * time.Millisecond)
		if q.URL.Query().Get("name") == "bad" {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	ws := t.TempDir()
	for _, n := range []string{"good", "bad"} {
		os.WriteFile(filepath.Join(ws, n), []byte(n), 0o644)
	}
	os.Mkdir(filepath.Join(ws, "dir"), 0o755)
	r := &Runner{cfg: Config{Server: srv.URL}, http: &http.Client{Timeout: 50 * time.Millisecond}}
	for _, tc := range []struct {
		artifacts []string
		ok        bool
	}{{[]string{"good", "dir"}, true}, {[]string{"no-match"}, true}, {[]string{"bad", "good"}, false}} {
		var log bytes.Buffer
		if ok := r.uploadArtifacts(context.Background(), &ci.JobPayload{JobID: 1, Spec: ci.JobSpec{Artifacts: tc.artifacts}}, ws, &log); ok != tc.ok {
			t.Errorf("%v: %v, want %v\n%s", tc.artifacts, ok, tc.ok, log.String())
		}
	}
}
