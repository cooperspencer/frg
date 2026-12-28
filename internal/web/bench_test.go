package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func benchWebServer(b *testing.B, mutate func(*config.Config)) (*Server, *forge.Forge, *store.User, string) {
	b.Helper()
	cfg := config.Default()
	cfg.DataDir = b.TempDir()
	cfg.Web.Enabled = true
	if mutate != nil {
		mutate(cfg)
	}
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	ctx := context.Background()
	u, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		b.Fatal(err)
	}
	tok, err := f.Store.CreateAccessToken(ctx, u.ID, "bench")
	if err != nil {
		b.Fatal(err)
	}
	srv := New(f)
	return srv, f, u, tok
}

// BenchmarkConcurrentHTTPMemory measures throughput and heap footprint under
// concurrent API + Web UI HTTP requests.
func BenchmarkConcurrentHTTPMemory(b *testing.B) {
	srv, f, u, tok := benchWebServer(b, nil)
	ctx := context.Background()
	for i := range 60 {
		r, err := f.CreateRepo(ctx, u, "admin", fmt.Sprintf("repo-%02d", i), "sample project", false)
		if err != nil {
			b.Fatal(err)
		}
		if i == 0 {
			if _, err := f.Git(r).WriteFiles(ctx, "main", map[string][]byte{
				"main.go":   []byte("package main\n\nfunc main() { println(\"hello\") }\n"),
				"README.md": []byte("# Sample\n\nSome documentation.\n"),
			}, "init", gitx.Signature{Name: "admin", Email: "a@x"}, ""); err != nil {
				b.Fatal(err)
			}
			if _, err := f.CreateIssue(ctx, u, r, "issue one", "details"); err != nil {
				b.Fatal(err)
			}
		}
	}
	ts := httptest.NewServer(srv.Handler())
	b.Cleanup(ts.Close)

	paths := []string{
		"/api/v1/repos?limit=25",
		"/api/v1/repos/admin/repo-00",
		"/api/v1/repos/admin/repo-00/issues",
		"/",
		"/admin/repo-00",
	}

	for _, conc := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("concurrency=%d", conc), func(b *testing.B) {
			client := &http.Client{
				Transport: &http.Transport{MaxIdleConns: conc * 2, MaxIdleConnsPerHost: conc * 2},
			}
			b.Cleanup(client.CloseIdleConnections)

			runtime.GC()
			var mBefore, mAfter runtime.MemStats
			runtime.ReadMemStats(&mBefore)

			var left atomic.Int64
			left.Store(int64(b.N))
			var seq atomic.Uint64
			b.ResetTimer()
			var wg sync.WaitGroup
			for range conc {
				wg.Go(func() {
					for left.Add(-1) >= 0 {
						p := paths[seq.Add(1)%uint64(len(paths))]
						req, err := http.NewRequest("GET", ts.URL+p, nil)
						if err != nil {
							b.Error(err)
							return
						}
						req.Header.Set("Authorization", "Bearer "+tok)
						resp, err := client.Do(req)
						if err != nil {
							b.Error(err)
							return
						}
						_, _ = io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
						if resp.StatusCode != 200 {
							b.Errorf("GET %s = %d", p, resp.StatusCode)
							return
						}
					}
				})
			}
			wg.Wait()
			b.StopTimer()
			runtime.GC()
			runtime.ReadMemStats(&mAfter)
			deltaKB := float64(int64(mAfter.HeapAlloc)-int64(mBefore.HeapAlloc)) / 1024
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
			b.ReportMetric(deltaKB, "heap-delta-KB")
		})
	}
}

// BenchmarkConcurrentRunnerHTTP measures concurrent HTTP runner heartbeats
// against active jobs over the runner API.
func BenchmarkConcurrentRunnerHTTP(b *testing.B) {
	for _, runners := range []int{4, 16, 32} {
		b.Run(fmt.Sprintf("runners=%d", runners), func(b *testing.B) {
			srv, f, u, _ := benchWebServer(b, nil)
			ctx := context.Background()
			r, err := f.CreateRepo(ctx, u, "admin", "app", "", false)
			if err != nil {
				b.Fatal(err)
			}
			ts := httptest.NewServer(srv.Handler())
			b.Cleanup(ts.Close)

			type worker struct {
				tok   string
				jobID int64
			}
			ws := make([]worker, runners)
			for i := range runners {
				rtok, err := f.Store.CreateRunner(ctx, fmt.Sprintf("r-%d", i), []string{"linux"})
				if err != nil {
					b.Fatal(err)
				}
				rn, err := f.Store.RunnerByToken(ctx, rtok)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := f.Store.CreateRun(ctx, &store.Run{
					RepoID: r.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main",
					SHA: "0123456789012345678901234567890123456789",
				}, u.ID, []store.NewJob{{Key: "j", Name: "j", Spec: "{}", Labels: []string{"linux"}}}); err != nil {
					b.Fatal(err)
				}
				j, err := f.ClaimJob(ctx, rn.ID, nil)
				if err != nil {
					b.Fatal(err)
				}
				ws[i] = worker{tok: rtok, jobID: j.ID}
			}

			client := &http.Client{
				Transport: &http.Transport{MaxIdleConns: runners * 2, MaxIdleConnsPerHost: runners * 2},
			}
			b.Cleanup(client.CloseIdleConnections)

			var left atomic.Int64
			left.Store(int64(b.N))
			b.ResetTimer()
			var wg sync.WaitGroup
			for _, wk := range ws {
				wg.Go(func() {
					url := fmt.Sprintf("%s/api/v1/runner/jobs/%d/heartbeat?attempt=1", ts.URL, wk.jobID)
					for left.Add(-1) >= 0 {
						req, _ := http.NewRequest("POST", url, nil)
						req.Header.Set("Authorization", "Bearer "+wk.tok)
						resp, err := client.Do(req)
						if err != nil {
							b.Error(err)
							return
						}
						_, _ = io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
						if resp.StatusCode != 200 {
							b.Errorf("heartbeat = %d", resp.StatusCode)
							return
						}
					}
				})
			}
			wg.Wait()
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "heartbeats/s")
		})
	}
}

// BenchmarkArtifactUploadDownload measures streaming artifact upload and
// download throughput over HTTP.
func BenchmarkArtifactUploadDownload(b *testing.B) {
	srv, f, u, tok := benchWebServer(b, func(cfg *config.Config) {
		cfg.CI.MaxJobArtifactsMB = 0
		cfg.CI.MaxRepoArtifactsMB = 0
	})
	ctx := context.Background()
	r, err := f.CreateRepo(ctx, u, "admin", "app", "", false)
	if err != nil {
		b.Fatal(err)
	}
	rtok, err := f.Store.CreateRunner(ctx, "r1", []string{"linux"})
	if err != nil {
		b.Fatal(err)
	}
	rn, err := f.Store.RunnerByToken(ctx, rtok)
	if err != nil {
		b.Fatal(err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main",
		SHA: "0123456789012345678901234567890123456789",
	}, u.ID, []store.NewJob{{Key: "build", Name: "build", Spec: "{}", Labels: []string{"linux"}}})
	if err != nil {
		b.Fatal(err)
	}
	job, err := f.ClaimJob(ctx, rn.ID, nil)
	if err != nil {
		b.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	b.Cleanup(ts.Close)

	payload := bytes.Repeat([]byte("artifact-payload-0123456789abcdef"), 128<<10) // 4 MiB
	client := ts.Client()

	var uploadSeq int
	b.Run("upload_4MiB", func(b *testing.B) {
		b.SetBytes(int64(len(payload)))
		for b.Loop() {
			uploadSeq++
			url := fmt.Sprintf("%s/api/v1/runner/jobs/%d/artifacts?attempt=1&name=out-%d.bin", ts.URL, job.ID, uploadSeq)
			req, _ := http.NewRequest("POST", url, bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+rtok)
			resp, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 201 {
				b.Fatalf("upload status = %d", resp.StatusCode)
			}
		}
	})

	// Seed one artifact to benchmark download.
	upReq, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/v1/runner/jobs/%d/artifacts?attempt=1&name=dl.bin", ts.URL, job.ID), bytes.NewReader(payload))
	upReq.Header.Set("Authorization", "Bearer "+rtok)
	upResp, err := client.Do(upReq)
	if err != nil || upResp.StatusCode != 201 {
		b.Fatalf("seed upload err=%v resp=%v", err, upResp)
	}
	var art struct {
		ID int64 `json:"id"`
	}
	_ = json.NewDecoder(upResp.Body).Decode(&art)
	upResp.Body.Close()
	if art.ID == 0 {
		arts, err := f.Store.RunArtifacts(ctx, run.ID)
		if err != nil || len(arts) == 0 {
			b.Fatalf("seed artifacts: %v", err)
		}
		art.ID = arts[len(arts)-1].ID
	}

	b.Run("download_4MiB", func(b *testing.B) {
		b.SetBytes(int64(len(payload)))
		url := fmt.Sprintf("%s/api/v1/repos/admin/app/artifacts/%d", ts.URL, art.ID)
		for b.Loop() {
			req, _ := http.NewRequest("GET", url, nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			n, _ := io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || n != int64(len(payload)) {
				b.Fatalf("download status=%d bytes=%d", resp.StatusCode, n)
			}
		}
	})
}
