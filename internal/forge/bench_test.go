package forge

// Benchmarks for job claims, orchestrator lock contention, scheduled pipeline
// passes, and pull request views. Run them with:
//
//	go test ./internal/forge -run '^$' -bench . -benchtime 3x
//
// Concurrent database reads are measured by BenchmarkReads in internal/store.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func benchForge(b *testing.B) (*Forge, *store.User) {
	b.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git not installed")
	}
	cfg := config.Default()
	cfg.DataDir = b.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	u, err := f.Store.CreateUser(context.Background(), "admin", true, false)
	if err != nil {
		b.Fatal(err)
	}
	return f, u
}

// queueJobs adds n runs with one job each that requires labels.
func queueJobs(b *testing.B, f *Forge, actor *store.User, r *store.Repo, n int, labels ...string) {
	b.Helper()
	for range n {
		run := &store.Run{RepoID: r.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main", SHA: "0123456789012345678901234567890123456789"}
		if _, err := f.Store.CreateRun(context.Background(), run, actor.ID, []store.NewJob{{Key: "j", Name: "j", Spec: "{}", Labels: labels}}); err != nil {
			b.Fatal(err)
		}
	}
}

func benchRunner(b *testing.B, f *Forge, name string, labels ...string) *store.Runner {
	b.Helper()
	tok, err := f.Store.CreateRunner(context.Background(), name, labels)
	if err != nil {
		b.Fatal(err)
	}
	rn, err := f.Store.RunnerByToken(context.Background(), tok)
	if err != nil {
		b.Fatal(err)
	}
	return rn
}

// BenchmarkClaimNoMatch measures one claim attempt by a runner that matches
// none of the queued jobs, as waiting runners do after every broker event.
func BenchmarkClaimNoMatch(b *testing.B) {
	for _, queued := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprintf("queued=%d", queued), func(b *testing.B) {
			f, u := benchForge(b)
			ctx := context.Background()
			r, err := f.CreateRepo(ctx, u, "admin", "app", "", false)
			if err != nil {
				b.Fatal(err)
			}
			queueJobs(b, f, u, r, queued, "gpu")
			rn := benchRunner(b, f, "cpu", "linux")
			for b.Loop() {
				if _, err := f.ClaimJob(ctx, rn.ID, nil); !errors.Is(err, store.ErrNotFound) {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkClaimRunners measures runners claiming and finishing queued jobs
// concurrently through the orchestrator lock and SQLite writer. A missed claim
// found no job because another runner claimed it first.
func BenchmarkClaimRunners(b *testing.B) {
	for _, runners := range []int{1, 8, 50} {
		b.Run(fmt.Sprintf("runners=%d", runners), func(b *testing.B) {
			f, u := benchForge(b)
			ctx := context.Background()
			r, err := f.CreateRepo(ctx, u, "admin", "app", "", false)
			if err != nil {
				b.Fatal(err)
			}
			rns := make([]*store.Runner, runners)
			for i := range rns {
				rns[i] = benchRunner(b, f, fmt.Sprintf("r%d", i), "linux")
			}
			queueJobs(b, f, u, r, b.N, "linux")
			var done, missed atomic.Int64
			b.ResetTimer()
			var wg sync.WaitGroup
			for _, rn := range rns {
				wg.Go(func() {
					for done.Load() < int64(b.N) {
						j, err := f.ClaimJob(ctx, rn.ID, nil)
						if errors.Is(err, store.ErrNotFound) {
							missed.Add(1)
							continue
						} else if err != nil {
							b.Error(err)
							return
						}
						if err := f.CI.JobFinished(ctx, j, store.StatusSuccess, 0); err != nil {
							b.Error(err)
							return
						}
						done.Add(1)
					}
				})
			}
			wg.Wait()
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "jobs/s")
			b.ReportMetric(float64(missed.Load())/float64(b.N), "missed/job")
		})
	}
}

// BenchmarkOrchestratorAdvance measures concurrent Advance calls across
// independent queued runs to quantify orchestrator mutex contention.
func BenchmarkOrchestratorAdvance(b *testing.B) {
	for _, callers := range []int{1, 8, 64} {
		b.Run(fmt.Sprintf("callers=%d", callers), func(b *testing.B) {
			f, u := benchForge(b)
			ctx := context.Background()
			r, err := f.CreateRepo(ctx, u, "admin", "app", "", false)
			if err != nil {
				b.Fatal(err)
			}
			runs := make([]int64, callers)
			for i := range runs {
				run, err := f.Store.CreateRun(ctx, &store.Run{
					RepoID:   r.ID,
					Pipeline: "ci",
					Trigger:  "push",
					Ref:      "refs/heads/main",
					SHA:      "0123456789012345678901234567890123456789",
				}, u.ID, []store.NewJob{{Key: "build", Name: "build", Spec: "{}"}})
				if err != nil {
					b.Fatal(err)
				}
				runs[i] = run.ID
			}
			p := runtime.GOMAXPROCS(0)
			if callers > p {
				b.SetParallelism((callers + p - 1) / p)
			} else {
				b.SetParallelism(1)
			}
			var n atomic.Uint64
			b.ResetTimer()
			if callers == 1 {
				for b.Loop() {
					if err := f.CI.Advance(ctx, runs[0]); err != nil {
						b.Fatal(err)
					}
				}
			} else {
				b.RunParallel(func(pb *testing.PB) {
					id := runs[n.Add(1)%uint64(len(runs))]
					for pb.Next() {
						if err := f.CI.Advance(ctx, id); err != nil {
							b.Error(err)
							return
						}
					}
				})
			}
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "calls/s")
		})
	}
}

// BenchmarkRunSchedules measures one pass of the scheduler over repositories
// with a pipeline file but no schedules, as it runs every minute. The cold
// first pass parses every pipeline; subsequent passes only resolve default
// branch refs against the cache.
func BenchmarkRunSchedules(b *testing.B) {
	for _, repos := range []int{30, 300} {
		b.Run(fmt.Sprintf("repos=%d", repos), func(b *testing.B) {
			f, u := benchForge(b)
			ctx := context.Background()
			pipe := []byte("jobs:\n  t:\n    image: alpine:3\n    steps: [\"true\"]\n")
			for i := range repos {
				r, err := f.CreateRepo(ctx, u, "admin", fmt.Sprintf("r%d", i), "", false)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := f.Git(r).WriteFiles(ctx, "main", map[string][]byte{".frg.yml": pipe}, "ci", gitx.Signature{Name: "a", Email: "a@x"}, ""); err != nil {
					b.Fatal(err)
				}
			}
			t := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
			start := time.Now()
			if _, err := f.RunSchedules(ctx, t); err != nil {
				b.Fatal(err)
			}
			first := time.Since(start)
			for b.Loop() {
				if n, err := f.RunSchedules(ctx, t); err != nil || n != 0 {
					b.Fatal(n, err)
				}
				t = t.Add(time.Minute)
			}
			b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/float64(repos), "µs/repo")
			b.ReportMetric(float64(first.Milliseconds()), "first-pass-ms")
		})
	}
}

// BenchmarkPRStatus measures viewing a pull request that changes many files.
// Each view computes the diff, merge conflict check, and commit verification.
func BenchmarkPRStatus(b *testing.B) {
	for _, files := range []int{10, 1000, 5000} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			f, u := benchForge(b)
			ctx := context.Background()
			r, err := f.CreateRepo(ctx, u, "admin", "app", "", false)
			if err != nil {
				b.Fatal(err)
			}
			g := f.Git(r)
			base, err := g.WriteFiles(ctx, "main", map[string][]byte{"README": []byte("x\n")}, "init", gitx.Signature{Name: "a", Email: "a@x"}, "")
			if err != nil {
				b.Fatal(err)
			}
			fastImport(b, g.Path, "refs/heads/feat", base, files)
			pr, err := f.OpenPR(ctx, u, r, "main", r, "feat", "many files", "")
			if err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				st, err := f.PRStatus(ctx, r, pr)
				if err != nil || len(st.Files) != files || !st.Mergeable {
					b.Fatal(len(st.Files), st.Mergeable, err)
				}
			}
		})
	}
}

// fastImport commits n new files of 20 lines each on top of parent in one git
// process.
func fastImport(b *testing.B, repo, ref, parent string, n int) {
	b.Helper()
	var in bytes.Buffer
	fmt.Fprintf(&in, "commit %s\ncommitter a <a@x> 1766836800 +0000\ndata 5\nmany\nfrom %s\n", ref, parent)
	var content bytes.Buffer
	for i := range n {
		content.Reset()
		for l := range 20 {
			fmt.Fprintf(&content, "file %d line %d\n", i, l)
		}
		fmt.Fprintf(&in, "M 100644 inline dir%d/file%d.txt\ndata %d\n%s\n", i%50, i, content.Len(), content.Bytes())
	}
	cmd := exec.Command("git", "--git-dir", repo, "fast-import", "--quiet")
	cmd.Stdin = &in
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("fast-import: %v: %s", err, out)
	}
}

// BenchmarkCodeSearch measures SearchCode across repositories of varying count.
func BenchmarkCodeSearch(b *testing.B) {
	for _, repos := range []int{1, 10} {
		b.Run(fmt.Sprintf("repos=%d", repos), func(b *testing.B) {
			f, u := benchForge(b)
			ctx := context.Background()
			for i := range repos {
				r, err := f.CreateRepo(ctx, u, "admin", fmt.Sprintf("s%d", i), "", false)
				if err != nil {
					b.Fatal(err)
				}
				files := map[string][]byte{
					"main.go":  []byte("package main\n\nfunc HandleRequest() string { return \"needle_token_42\" }\n"),
					"util.go":  []byte("package main\n\nfunc helper(x int) int { return x + 1 }\n"),
					"README.m": []byte("documentation without match\n"),
				}
				if _, err := f.Git(r).WriteFiles(ctx, "main", files, "init", gitx.Signature{Name: "a", Email: "a@x"}, ""); err != nil {
					b.Fatal(err)
				}
			}
			for b.Loop() {
				res, err := f.SearchCode(ctx, u, nil, CodeQuery{Text: "needle_token_42", Limit: 50})
				if err != nil || len(res.Matches) != repos {
					b.Fatalf("matches=%d err=%v", len(res.Matches), err)
				}
			}
		})
	}
}

// BenchmarkLogStreaming measures FollowLog streaming a growing job log to
// concurrent readers without unbounded memory growth.
func BenchmarkLogStreaming(b *testing.B) {
	for _, readers := range []int{1, 8} {
		b.Run(fmt.Sprintf("readers=%d", readers), func(b *testing.B) {
			f, u := benchForge(b)
			ctx := context.Background()
			r, err := f.CreateRepo(ctx, u, "admin", "app", "", false)
			if err != nil {
				b.Fatal(err)
			}
			rn := benchRunner(b, f, "log-runner", "linux")
			chunk := bytes.Repeat([]byte("2026-12-28T00:00:00Z [build] compiling package github.com/cooperspencer/frg/internal/forge\n"), 64) // ~5.7 KiB
			const chunks = 32                                                                                                                 // ~182 KiB per run
			b.ResetTimer()
			for b.Loop() {
				if _, err := f.Store.CreateRun(ctx, &store.Run{
					RepoID: r.ID, Pipeline: "ci", Trigger: "push", Ref: "refs/heads/main",
					SHA: "0123456789012345678901234567890123456789",
				}, u.ID, []store.NewJob{{Key: "build", Name: "build", Spec: "{}", Labels: []string{"linux"}}}); err != nil {
					b.Fatal(err)
				}
				job, err := f.ClaimJob(ctx, rn.ID, nil)
				if err != nil {
					b.Fatal(err)
				}
				var wg sync.WaitGroup
				for range readers {
					wg.Go(func() {
						stream, err := f.FollowLog(ctx, r, job, LogOptions{
							User: func(context.Context) (*store.User, error) { return u, nil },
						})
						if err != nil {
							b.Errorf("FollowLog: %v", err)
							return
						}
						defer stream.Close()
						got, err := io.Copy(io.Discard, stream)
						if err != nil || got != int64(len(chunk)*chunks) {
							b.Errorf("FollowLog got=%d want=%d err=%v", got, len(chunk)*chunks, err)
						}
					})
				}
				for range chunks {
					if err := f.Logs.Append(job.ID, chunk); err != nil {
						b.Fatal(err)
					}
					f.Broker.Publish(fmt.Sprintf("job:%d", job.ID))
				}
				if err := f.CI.JobFinished(ctx, job, store.StatusSuccess, 0); err != nil {
					b.Fatal(err)
				}
				wg.Wait()
			}
			totalMB := float64(b.N*readers*len(chunk)*chunks) / (1 << 20)
			b.ReportMetric(totalMB/b.Elapsed().Seconds(), "MB/s")
		})
	}
}
