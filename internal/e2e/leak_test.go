package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func openFDs() (int, bool) {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0, false
	}
	return len(entries), true
}

// TestNoResourceLeaks exercises HTTP API/WebUI browsing, git clones, code
// search, PR diff views, CI log streaming, and artifact upload/download across
// repeated cycles and asserts that goroutines, file descriptors (Linux), and
// post-GC live heap memory remain bounded.
func TestNoResourceLeaks(t *testing.T) {
	e := webEnv(t, nil)
	e.f.DisableRateLimit = true
	ctx := context.Background()
	rp, err := e.f.CreateRepo(ctx, e.admin, "admin", "leaks", "leak check", false)
	if err != nil {
		t.Fatal(err)
	}
	dir := e.push(t, "admin/leaks", map[string]string{
		"main.go":   "package main\n\nfunc main() { println(\"leak_needle\") }\n",
		"README.md": "# Leak check\n",
	})
	git(t, dir, "checkout", "-q", "-b", "feat")
	if err := os.WriteFile(dir+"/extra.go", []byte("package main\nfunc extra() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "extra.go")
	git(t, dir, "commit", "-qm", "feat")
	git(t, dir, "push", "-q", "origin", "feat")
	pr, err := e.f.OpenPR(ctx, e.admin, rp, "main", rp, "feat", "feature", "")
	if err != nil {
		t.Fatal(err)
	}

	rtok, err := e.f.Store.CreateRunner(ctx, "leak-runner", []string{"linux"})
	if err != nil {
		t.Fatal(err)
	}
	rn, err := e.f.Store.RunnerByToken(ctx, rtok)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16<<10) // 256 KiB

	runCycle := func(i int) {
		for _, p := range []string{
			"/",
			"/admin/leaks",
			"/admin/leaks/blob/main/main.go",
			"/api/v1/repos",
			"/api/v1/repos/admin/leaks/languages",
			"/api/v1/search/code?q=leak_needle",
		} {
			req, _ := http.NewRequest("GET", e.srv.URL+p, nil)
			req.Header.Set("Authorization", "Bearer "+e.token)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("cycle %d GET %s: %v", i, p, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("cycle %d GET %s = %d", i, p, resp.StatusCode)
			}
		}
		if _, err := e.f.PRStatus(ctx, rp, pr); err != nil {
			t.Fatalf("cycle %d PRStatus: %v", i, err)
		}
		run, err := e.f.Store.CreateRun(ctx, &store.Run{
			RepoID: rp.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main",
			SHA: "0123456789012345678901234567890123456789",
		}, e.admin.ID, []store.NewJob{{Key: "j", Name: "j", Spec: "{}", Labels: []string{"linux"}}})
		if err != nil {
			t.Fatalf("cycle %d CreateRun: %v", i, err)
		}
		job, err := e.f.ClaimJob(ctx, rn.ID, nil)
		if err != nil {
			t.Fatalf("cycle %d ClaimJob: %v", i, err)
		}
		_ = e.f.Logs.Append(job.ID, []byte("hello log line\n"))
		upReq, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/v1/runner/jobs/%d/artifacts?attempt=1&name=a.bin", e.srv.URL, job.ID), bytes.NewReader(payload))
		upReq.Header.Set("Authorization", "Bearer "+rtok)
		upResp, err := client.Do(upReq)
		if err != nil || upResp.StatusCode != 201 {
			t.Fatalf("cycle %d artifact upload: err=%v resp=%v", i, err, upResp)
		}
		_, _ = io.Copy(io.Discard, upResp.Body)
		upResp.Body.Close()

		if err := e.f.CI.JobFinished(ctx, job, store.StatusSuccess, 0); err != nil {
			t.Fatalf("cycle %d JobFinished: %v", i, err)
		}
		stream, err := e.f.FollowLog(ctx, rp, job, forge.LogOptions{
			User: func(context.Context) (*store.User, error) { return e.admin, nil },
		})
		if err != nil {
			t.Fatalf("cycle %d FollowLog: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, stream)
		stream.Close()
		if arts, err := e.f.Store.RunArtifacts(ctx, run.ID); err == nil && len(arts) > 0 {
			dlReq, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/repos/admin/leaks/artifacts/%d", e.srv.URL, arts[0].ID), nil)
			dlReq.Header.Set("Authorization", "Bearer "+e.token)
			dlResp, err := client.Do(dlReq)
			if err != nil || dlResp.StatusCode != 200 {
				t.Fatalf("cycle %d artifact download: err=%v resp=%v", i, err, dlResp)
			}
			_, _ = io.Copy(io.Discard, dlResp.Body)
			dlResp.Body.Close()
		}
	}

	// Warm up caches, pools, and runtime structures.
	for i := range 3 {
		runCycle(i)
	}
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()
	baseFDs, hasFDs := openFDs()
	var mBase runtime.MemStats
	runtime.ReadMemStats(&mBase)

	const cycles = 20
	for i := range cycles {
		runCycle(i + 10)
	}
	runtime.GC()
	runtime.GC()
	time.Sleep(100 * time.Millisecond)

	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+6 {
		t.Errorf("goroutine leak: baseline=%d after %d cycles=%d", baseGoroutines, cycles, afterGoroutines)
	}
	if hasFDs {
		afterFDs, _ := openFDs()
		if afterFDs > baseFDs+6 {
			t.Errorf("file descriptor leak: baseline=%d after %d cycles=%d", baseFDs, cycles, afterFDs)
		}
	}
	var mAfter runtime.MemStats
	runtime.ReadMemStats(&mAfter)
	// Live heap should stay well within a bounded ceiling (24 MiB growth margin
	// accounts for SQLite page cache & race detector metadata).
	const maxGrowth = 24 << 20
	if mAfter.HeapAlloc > mBase.HeapAlloc+maxGrowth {
		t.Errorf("memory growth after %d cycles: baseline=%d MiB after=%d MiB",
			cycles, mBase.HeapAlloc>>20, mAfter.HeapAlloc>>20)
	}
}
