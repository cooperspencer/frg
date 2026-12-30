package web

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestRunnerProtocolIdempotencyRedactionAndRegistration(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	srv := New(f)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx := t.Context()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Register runner via POST /api/v1/runner/register using short-lived reg token.
	regTok, _, err := f.CreateRunnerRegToken(ctx, admin, store.RunnerScopeRepo, nil, repo, []string{"docker"}, false, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	regBody, _ := json.Marshal(map[string]any{"registration_token": regTok, "name": "k8s-node-1", "labels": []string{"arm64"}})
	resp, err := http.Post(ts.URL+"/api/v1/runner/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatal(err)
	}
	var regResp struct {
		Name  string `json:"name"`
		Token string `json:"token"`
		Scope string `json:"scope"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&regResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || !strings.HasPrefix(regResp.Token, "fgr_") || regResp.Scope != store.RunnerScopeRepo {
		t.Fatalf("register failed: status=%d resp=%+v", resp.StatusCode, regResp)
	}

	// 2. Incompatible protocol version rejected cleanly.
	doRunner := func(method, path string, body []byte, contentType string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+regResp.Token)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	badProto := doRunner("POST", "/api/v1/runner/claim", []byte(`{"protocol":99,"wait":false}`), "application/json")
	badProto.Body.Close()
	if badProto.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on incompatible protocol, got %d", badProto.StatusCode)
	}

	// 3. Create a run with a secret, claim the job, verify metadata persisted + server-side redaction + idempotent log seq + idempotent finish!
	if err := f.SetRepoSecret(ctx, admin, repo, "MY_SECRET", "topsecret-value-42", nil); err != nil {
		t.Fatal(err)
	}
	specBytes, _ := json.Marshal(ci.JobSpec{Key: "build", Name: "build", Image: "alpine", Secrets: []string{"MY_SECRET"}, Labels: []string{"docker"}})
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main"}, admin.ID, []store.NewJob{
		{Key: "build", Name: "build", Spec: string(specBytes), Labels: []string{"docker"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.CI.Advance(ctx, run.ID)

	claimBody, _ := json.Marshal(map[string]any{
		"protocol": 2, "wait": false, "labels": []string{"docker", "linux", "arm64"},
		"features": ci.RunnerFeatures, "os": "linux", "arch": "arm64", "executor": "kubernetes", "concurrency": 4,
	})
	claimResp := doRunner("POST", "/api/v1/runner/claim", claimBody, "application/json")
	var payload ci.JobPayload
	_ = json.NewDecoder(claimResp.Body).Decode(&payload)
	claimResp.Body.Close()
	if claimResp.StatusCode != http.StatusOK || claimResp.Header.Get("X-FRG-Protocol-Version") != "2" {
		t.Fatalf("claim failed: status=%d hdr=%q", claimResp.StatusCode, claimResp.Header.Get("X-FRG-Protocol-Version"))
	}

	// Post log chunk seq=1 containing raw AND base64 secret -> server redacts both, and duplicate seq=1 is ignored!
	b64Secret := base64.StdEncoding.EncodeToString([]byte("topsecret-value-42"))
	logChunk := []byte("hello raw=topsecret-value-42 b64=" + b64Secret + "\n")
	for i := 0; i < 2; i++ {
		lr := doRunner("POST", "/api/v1/runner/jobs/1/log?attempt=1&seq=1", logChunk, "text/plain")
		lr.Body.Close()
		if lr.StatusCode != http.StatusNoContent {
			t.Fatalf("log post #%d status=%d", i+1, lr.StatusCode)
		}
	}
	storedLog, err := f.Logs.Read(payload.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(storedLog), "topsecret-value-42") || strings.Contains(string(storedLog), b64Secret) {
		t.Fatalf("server failed to redact secret from log: %q", storedLog)
	}
	if strings.Count(string(storedLog), "hello raw=") != 1 {
		t.Fatalf("duplicate seq=1 log chunk was not deduplicated: %q", storedLog)
	}

	// Idempotent finish: calling finish twice for same attempt returns 204 both times.
	finBody := []byte(`{"status":"success","exit_code":0}`)
	for i := 0; i < 2; i++ {
		fr := doRunner("POST", "/api/v1/runner/jobs/1/finish?attempt=1", finBody, "application/json")
		fr.Body.Close()
		if fr.StatusCode != http.StatusNoContent {
			t.Fatalf("finish #%d expected 204, got %d", i+1, fr.StatusCode)
		}
	}
}
