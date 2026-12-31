# Performance Engineering & Benchmarks

Resource efficiency is a core design goal of FRG. A single server must run comfortably on small
self-hosted hardware such as a Raspberry Pi 5 (4 cores, 4–8 GB RAM, ARM64), while scaling CI
execution horizontally via distributed runners without introducing Redis, Elasticsearch, or external
message brokers.

This document covers FRG's benchmark tooling, methodology, profiling runbook, confirmed
before-and-after optimizations, baseline measurements, CI regression testing, and known limitations.

## Reference Test Environment

Unless noted otherwise, all baseline and before/after measurements below were collected on:

| Property | Value |
|---|---|
| Architecture | `linux/amd64` (`x86_64`) |
| CPU | Intel(R) N150 (4 threads, low-power 6W SoC comparable in class to Raspberry Pi 5) |
| Memory | 15,221 MB RAM |
| OS / Kernel | Linux `7.0.0-56-generic` |
| Go Toolchain | `go1.27.5 linux/amd64` (`CGO_ENABLED=0` static build for process measurements) |
| Git | `2.53.0` |
| Storage | Local SSD, disposable temporary directories (`mktemp -d`), SQLite WAL mode |
| Config | Loopback HTTP/SSH listeners, `log.level: warn`, default SQLite pool (1 writer, 4 readers) |

## Benchmark & Measurement Tooling

All measurement scripts and Go benchmarks use disposable temporary directories on loopback ports
and never modify an existing data directory.

### Coverage Matrix

| Area | Tool / Benchmark | What It Measures |
|---|---|---|
| Cold startup time | `scripts/measure-idle.sh` (`make measure`) | Time from `frg serve` launch to `GET /healthz` 200 |
| Idle RSS & CPU (server) | `scripts/measure-idle.sh` | Server `VmRSS`, `VmHWM`, and `/proc/<pid>/stat` CPU ticks over `IDLE` seconds (0 and 300 repos, minimal and Web UI + `/metrics`) |
| Idle RSS & CPU (server vs. runner) | `scripts/measure-runner.sh` (`make measure-runner`) | Measures `frg serve` and `frg runner` processes separately via `/proc` |
| Memory under concurrent HTTP requests | `internal/web`: `BenchmarkConcurrentHTTPMemory` | Request throughput (`req/s`) and post-GC `HeapAlloc` delta (`heap-delta-KB`) at concurrency 1, 8, 32 |
| Git clone, fetch, push throughput | `internal/e2e`: `BenchmarkGitCloneFetchPush`, `scripts/measure-clones.sh` | Smart-HTTP clone/fetch/push latency and simultaneous clone wall time, peak RSS, and peak `git` process count |
| Repository browsing | `internal/webui`: `BenchmarkRepoBrowsing` | Home list, repo root (tree + README + languages), syntax-highlighted blob view, and commit log rendering |
| Code search | `internal/forge`: `BenchmarkCodeSearch` | `git grep` code search across 1 and 10 repositories |
| Pull request diff generation | `internal/forge`: `BenchmarkPRStatus` | `PRStatus` (merge-base, commits, unified diff parsing, merge-tree conflict check, verification) on 10, 1,000, and 5,000 changed files |
| Pipeline scheduling throughput | `internal/forge`: `BenchmarkClaimRunners`, `BenchmarkClaimNoMatch`, `BenchmarkOrchestratorAdvance`, `BenchmarkRunSchedules` | Runner job claiming (1, 8, 50 runners), unmatched queue scans (100–5,000 jobs), `Orchestrator.Advance` lock contention (1–64 callers), and schedule passes (30–300 repos) |
| Concurrent runner connections | `internal/web`: `BenchmarkConcurrentRunnerHTTP` | Concurrent runner HTTP heartbeats at 4, 16, and 32 runners (`heartbeats/s`) |
| CI log streaming | `internal/forge`: `BenchmarkLogStreaming` | Concurrent `FollowLog` readers streaming appended job logs (`MB/s` at 1 and 8 readers) |
| Artifact uploads & downloads | `internal/web`: `BenchmarkArtifactUploadDownload` | Streaming 4 MiB artifact upload and download throughput over HTTP (`MB/s`) |
| SQLite contention | `internal/store`: `BenchmarkReads`, `BenchmarkMixedReadWriteContention` | Concurrent WAL reads (1, 8, 32 callers) and mixed read/write contention (`4r/1w`, `16r/4w`) |
| Goroutine, FD, and memory leaks | `internal/e2e`: `TestNoResourceLeaks` | 20 full cycles of Web UI/API browsing, languages, code search, PR status, CI run/claim/log/FollowLog, and artifact upload/download; asserts bounded goroutines, Linux `/proc/self/fd` count, and post-GC `HeapAlloc` |

### Running Measurements

```sh
# 1. Server cold startup, idle RSS, and idle CPU (Linux)
make measure                                       # minimal server, 0 repos
RUNS=2 IDLE=30 WEB=true METRICS=true make measure  # with Web UI and /metrics
RUNS=1 IDLE=65 REPOS=300 make measure              # 300 repositories

# 2. Server vs. runner resource consumption measured separately (Linux)
RUNNERS=2 IDLE=30 make measure-runner              # 1 server + 2 shell runners

# 3. Simultaneous smart-HTTP clones (Linux)
scripts/measure-clones.sh                          # 1, 10, and 50 concurrent clones

# 4. Full reproducible Go benchmark suite + optional leak test
make bench                                         # COUNT=3 BENCHTIME=500ms
RUN_LEAK_TEST=1 scripts/perf-bench.sh              # includes -race TestNoResourceLeaks

# 5. Compare against the recorded architecture baseline
make perf-check
```

### AMD64 and ARM64 (Raspberry Pi 5) Scenarios

All scripts and benchmarks run identically on `linux/amd64` and `linux/arm64` (no CGO or
platform-specific assembly is required). On a Raspberry Pi 5 (4-core Cortex-A76, 4 GB or 8 GB RAM):

1. Cross-compile or build natively on the Pi:
   ```sh
   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/frg-linux-arm64 ./cmd/frg
   ```
2. Run the full suite directly on the ARM64 host to record an ARM64 baseline:
   ```sh
   RUNS=3 IDLE=60 scripts/measure-idle.sh
   RUNNERS=2 IDLE=30 scripts/measure-runner.sh
   CLONES="1 8 25" scripts/measure-clones.sh
   WRITE_BASELINE=docs/perf-baselines/linux-arm64.json RUN_LEAK_TEST=1 scripts/perf-bench.sh
   ```
3. Keep the host otherwise idle (no concurrent Docker builds or desktop browsers), fix CPU governor
   scaling if comparing tight wall-clock changes, and run at least `COUNT=3` (or `COUNT=5` for
   release baselines).

## Profiling Runbook

### Enabling Opt-In HTTP `pprof`

FRG's `pprof` endpoints are **disabled by default** (`pprof.enabled: false`). When disabled,
no `/debug/pprof/` routes are registered and block/mutex profiling incurs zero runtime overhead.

To enable profiling temporarily during an investigation:

```yaml
pprof:
  enabled: true        # or FRG_PPROF_ENABLED=true
  block_rate: 0        # optional: runtime.SetBlockProfileRate (e.g. 10000 for 10us)
  mutex_fraction: 0    # optional: runtime.SetMutexProfileFraction (e.g. 5 for 1/5 events)
```

**Access control:** Every `/debug/pprof/*` route requires authentication via
`Authorization: Bearer <token>` using either:
- the configured `metrics.token` / `metrics.token_file`, or
- a site administrator's API token with the `site-admin` scope.

Unauthenticated requests receive `401 Unauthorized`, non-admin tokens receive `403 Forbidden`,
and all responses include `Cache-Control: no-store`.

### Collecting Live Profiles

Export an authorized token first (`TOK=<metrics-or-site-admin-token>`):

```sh
# 1. CPU profile (30s sample)
curl -fsS -H "Authorization: Bearer $TOK" \
  "http://127.0.0.1:23232/debug/pprof/profile?seconds=30" -o cpu.prof
go tool pprof -top -cum cpu.prof

# 2. Live heap (in-use memory) & allocation profiles
curl -fsS -H "Authorization: Bearer $TOK" \
  "http://127.0.0.1:23232/debug/pprof/heap" -o heap.prof
go tool pprof -top -inuse_space heap.prof
go tool pprof -top -alloc_space heap.prof
go tool pprof -top -alloc_objects heap.prof

# 3. Goroutine profile (debug=2 prints full stack dumps for leak diagnosis)
curl -fsS -H "Authorization: Bearer $TOK" \
  "http://127.0.0.1:23232/debug/pprof/goroutine?debug=2" -o goroutines.txt

# 4. Mutex contention profile (requires pprof.mutex_fraction > 0)
curl -fsS -H "Authorization: Bearer $TOK" \
  "http://127.0.0.1:23232/debug/pprof/mutex" -o mutex.prof
go tool pprof -top mutex.prof

# 5. Blocking profile (requires pprof.block_rate > 0)
curl -fsS -H "Authorization: Bearer $TOK" \
  "http://127.0.0.1:23232/debug/pprof/block" -o block.prof
go tool pprof -top block.prof

# 6. Execution trace (5s sample)
curl -fsS -H "Authorization: Bearer $TOK" \
  "http://127.0.0.1:23232/debug/pprof/trace?seconds=5" -o trace.out
go tool trace trace.out
```

### Offline Benchmark Profiling

To profile a specific subsystem reproducibly without a live server:

```sh
go test -run='^$' -bench=BenchmarkRepoBrowsing -benchtime=2s \
  -cpuprofile=cpu.prof -memprofile=mem.prof -mutexprofile=mutex.prof \
  -blockprofile=block.prof -trace=trace.out ./internal/webui
go tool pprof -top -cum cpu.prof
go tool pprof -top -alloc_space mem.prof
```

## Confirmed Bottlenecks & Measured Improvements

Every optimization below was identified via profiling or static/runtime inspection and validated
with before-and-after measurements on the same hardware (`Intel(R) N150`, `linux/amd64`, `COUNT=3`,
`BENCHTIME=500ms`).

### Summary of Confirmed Fixes

1. **Bounded Git pack transport concurrency (`Forge.AcquireGitSlot`):**
   Capped concurrent `git-upload-pack` and `git-receive-pack` operations across HTTP and SSH to
   `max(4, NumCPU*2)`. On 50 simultaneous smart-HTTP clones of a 10.8 MB repo (142 commits), peak
   combined RSS dropped **80.5%** (`1,276 MB → 249 MB`) and peak concurrent `git` processes dropped
   **84%** (`200 → 32`) while keeping wall time nearly unchanged (`5.22 s → 5.58 s`).
2. **Lock-free job claim reservation (`Forge.claiming`) + targeted runner wakeups (`RunnerWaits.Queued`):**
   - `RunnerWaits.Queued` now wakes at most one matching idle runner per newly queued job instead of
     broadcasting to every waiting runner.
   - An initial hypothesis to batch `limit=16` in `ClaimJob` was measured and **rejected** after
     benchmarks showed a `+65%` to `+194%` regression caused by 50 runners scanning 16 rows and
     colliding on `AssignJob` in the same order.
   - Replacing it with a lock-free `sync.Map` reservation (`f.claiming`) + `limit=1` cut missed
     claims by **82–92%**, lifted 50-runner claim throughput **2.4×** (`181 → 449 jobs/s`), and
     reduced per-job allocations by **55%**, with zero overhead at 1 runner.
3. **Streaming bounded `gitx.Diff`, scanner allocation fix, and bounded `PRStatus` diff cache:**
   - `gitx.Repo.Diff` streams `git diff` stdout directly into `parsePatchReader` capped at
     `MaxDiffBytes` (64 MiB), uses a 64 KiB initial scanner buffer (instead of allocating 1 MiB per
     call), and removes per-line `l + "\n"` string concatenations.
   - `Forge.PRStatus` caches immutable Git outputs (`commits`, `files`, `conflicts`, `mergeable`)
     per `(repoID, baseSHA, headSHA, open)` in a bounded FIFO cache (max 64 entries / 16 MiB) while
     keeping commit verification, reviews, checks, and reports live.
4. **Code search subprocess & worker-pool optimization (`Forge.SearchCode`):**
   Removed the redundant `git rev-parse` subprocess per repository before `git grep` and replaced
   per-repository goroutine fan-out with a fixed 4-worker pool ordered by `UpdatedAt DESC`.
   Cut latency by **36–39%** and allocations by **43–49%**.
5. **Single `git ls-tree` pipeline discovery (`ci.Orchestrator.LoadPipelines`):**
   Collapsed 4 sequential Git subprocesses (`.frg.yml`, `.forge.yml`, `.frg/pipelines`,
   `.forge/pipelines`) on every push into a single `git ls-tree` call. Reduced `push_http`
   allocations by **20.3%** bytes and **22.3%** alloc count.
6. **Web UI & HTTP efficiency:**
   - Pre-gzipped static assets (`app.css`, `app.js`, the favicons) at startup (`app.css` shrinks from
     ~61 KB to ~9 KB on the wire with zero per-request CPU) and added a `sync.Pool`-backed gzip
     middleware for compressible HTML/JSON/text responses (skipping Git smart-HTTP, binary
     downloads, streaming logs, and `pprof`).
   - Added a bounded syntax-highlight cache (`64 entries / 8 MiB`) keyed by immutable
     `(repoID, commitSHA, path)` and removed slice/concat allocations in `highlightLines` and
     `ansiHTML`. Cut `blob_highlight` latency by **52.5%** and bytes allocated by **83.6%**.
   - Passed resolved `refPath.SHA` into `RepoLanguages` (skipping `git rev-parse`), passed
     `c.Parents[0]` in `UI.commit` (skipping redundant `g.Commit`), fast-pathed `Forge.UnreadCount`
     directly to `Store.UnreadCount` when unscoped, deduplicated `VisibleRepos` in `UI.home` and
     `UI.owner`, and switched `UI.run` to `Logs.ReadTail` (reading at most 512 KiB via `ReadAt`
     instead of loading entire 16 MiB log files into RAM).
7. **SQLite indexes (migration 43), avatar & keyring caching, per-job log locks, and event-driven mirrors:**
   - Added 5 missing indexes (`users_email`, `issues_repo_open`, `collaborators_user`,
     `webhook_deliveries_hook_pending`, `oci_uploads_pkg`), verified by `TestNoTableScans`.
   - Cached `Store.AvatarVersion` (bounded 2,048 entries, invalidated on avatar/user writes) to
     eliminate 50–500 per-page SQLite queries, and cached the parsed GPG/SSH `*sigverify.Keyring`
     keyed by `Store.KeyringGen()`.
   - Replaced the global file-write mutex in `ci.LogStore.Append` with a 64-stripe per-job mutex so
     disk I/O never blocks unrelated log watchers.
   - Replaced `MirrorLoop`'s 30-second polling timer with `Store.NextMirrorAt(ctx)` so instances with
     no mirrors perform zero background mirror polling.

### Before vs. After Benchmark Comparison

Medians across 3 runs (`COUNT=3`, `BENCHTIME=500ms`, `linux/amd64`, Intel N150):

| Benchmark | Before Time | After Time | Time Δ | Before B/op | After B/op | B/op Δ | Before Allocs | After Allocs | Allocs Δ |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `BenchmarkClaimRunners/runners=8` | 2.84 ms | 1.98 ms | **-30.4%** | 46.4 KB | 33.3 KB | **-28.3%** | 963 | 702 | **-27.1%** |
| `BenchmarkClaimRunners/runners=50` | 5.52 ms | 2.23 ms | **-59.6%** | 88.4 KB | 39.7 KB | **-55.1%** | 1,828 | 888 | **-51.4%** |
| `BenchmarkCodeSearch/repos=1` | 5.09 ms | 3.27 ms | **-35.8%** | 107.3 KB | 87.3 KB | **-18.6%** | 307 | 176 | **-42.7%** |
| `BenchmarkCodeSearch/repos=10` | 13.36 ms | 8.09 ms | **-39.4%** | 1.03 MB | 851.2 KB | **-19.1%** | 2,683 | 1,368 | **-49.0%** |
| `BenchmarkPRStatus/files=10` | 16.14 ms | 4.17 ms | **-74.2%** | 1.22 MB | 51.0 KB | **-95.9%** | 1,366 | 397 | **-70.9%** |
| `BenchmarkPRStatus/files=1000` | 27.97 ms | 4.19 ms | **-85.0%** | 4.28 MB | 65.7 KB | **-98.5%** | 33,061 | 649 | **-98.0%** |
| `BenchmarkPRStatus/files=5000` | 82.43 ms | 4.37 ms | **-94.7%** | 23.24 MB | 139.3 KB | **-99.4%** | 165,069 | 1,794 | **-98.9%** |
| `BenchmarkRepoBrowsing/blob_highlight` | 12.80 ms | 6.08 ms | **-52.5%** | 2.06 MB | 346.8 KB | **-83.6%** | 38,339 | 6,814 | **-82.2%** |
| `BenchmarkRepoBrowsing/repo_root` | 13.38 ms | 11.92 ms | **-10.9%** | 300.8 KB | 282.4 KB | **-6.1%** | 4,229 | 4,092 | **-3.2%** |
| `BenchmarkGitCloneFetchPush/push_http` | 102.13 ms | 98.74 ms | **-3.3%** | 625.2 KB | 498.3 KB | **-20.3%** | 3,347 | 2,602 | **-22.3%** |
| `BenchmarkConcurrentHTTPMemory/concurrency=8` | 941.2 us | 869.7 us | **-7.6%** | 124.6 KB | 130.8 KB | +5.0% | 2,138 | 2,130 | -0.4% |
| `BenchmarkConcurrentHTTPMemory/concurrency=32` | 920.3 us | 854.6 us | **-7.1%** | 126.2 KB | 135.9 KB | +7.7% | 2,151 | 2,139 | -0.6% |

> **Note on `BenchmarkConcurrentHTTPMemory` B/op:** Go's `http.Client` automatically requests
> `Accept-Encoding: gzip`, so the +5–7% B/op reflects pooled gzip response compression in exchange
> for smaller network payloads and ~7% faster end-to-end request throughput.

### Simultaneous HTTP Clones (Before vs. After)

10.8 MB repository on disk (142 commits; before column was 10.3 MB / 92 commits):

| Simultaneous clones | Before Peak RSS | After Peak RSS | Peak RSS Δ | Before Peak `git` Procs | After Peak `git` Procs | Wall Time (After) |
|---:|---:|---:|---:|---:|---:|---:|
| 1 | 59 MB | 63 MB | +6.8% | 4 | 4 | 0.33 s |
| 10 | 284 MB | 248 MB | **-12.7%** | 40 | 32 | 1.16 s |
| 50 | 1,276 MB | 249 MB | **-80.5%** | 200 | 32 | 5.58 s |

## Baseline Measurements

Machine-readable Go benchmark medians are stored in
[`docs/perf-baselines/linux-amd64.json`](perf-baselines/linux-amd64.json).

### Process Resource Baselines (Server vs. Runner)

#### Server Startup, Idle RSS, and Idle CPU (`scripts/measure-idle.sh`)

| Configuration | Startup (ms) | Idle RSS (MB) | Peak RSS (MB) | Idle CPU (s) |
|---|---:|---:|---:|---:|
| Minimal (`REPOS=0`, `WEB=false`, `METRICS=false`, 15s × 2) | 60–144 | 36.4–37.3 | 36.4–37.3 | 0.00 |
| 300 empty repos (`REPOS=300`, `WEB=false`, `METRICS=false`, 20s) | 45 | 36.4 | 36.4 | 0.00 |
| Web UI + Metrics (`REPOS=0`, `WEB=true`, `METRICS=true`, 15s × 2) | 99–172 | 48.2–49.8 | 48.2–49.8 | 0.01 |

#### Server vs. Runner Measured Separately (`scripts/measure-runner.sh`)

`RUNNERS=2 IDLE=15 EXECUTOR=shell`:

| Component | Idle RSS (MB) | Peak RSS (MB) | Idle CPU (s over 15s) |
|---|---:|---:|---:|
| `frg serve` (server) | 36.0 | 36.0 | 0.02 |
| `frg runner` #1 | 29.3 | 29.3 | 0.00 |
| `frg runner` #2 | 29.5 | 29.5 | 0.02 |

### Core Subsystem Throughput Baselines (`linux/amd64`, Intel N150)

| Subsystem | Benchmark | Median Result |
|---|---|---|
| Artifact upload (4 MiB HTTP) | `BenchmarkArtifactUploadDownload/upload_4MiB` | 4.66 ms/op (~899 MB/s), 119.7 KB/op |
| Artifact download (4 MiB HTTP) | `BenchmarkArtifactUploadDownload/download_4MiB` | 2.74 ms/op (~1,529 MB/s), 53.3 KB/op |
| CI log streaming (1 reader) | `BenchmarkLogStreaming/readers=1` | 4.60 ms/op (~38.6 MB/s), 75.4 KB/op |
| CI log streaming (8 readers) | `BenchmarkLogStreaming/readers=8` | 7.65 ms/op (~185.8 MB/s), 233.5 KB/op |
| Concurrent runner heartbeats (32 runners) | `BenchmarkConcurrentRunnerHTTP/runners=32` | 356.6 µs/op (~2,804 heartbeats/s) |
| Concurrent HTTP memory (32 clients) | `BenchmarkConcurrentHTTPMemory/concurrency=32` | 854.6 µs/op (~1,170 req/s), <1 MB post-GC heap delta |
| Git smart-HTTP clone / fetch / push | `BenchmarkGitCloneFetchPush` | clone 40.0 ms, fetch 29.8 ms, push 98.7 ms |
| SQLite concurrent reads (300 repos, 8 callers) | `BenchmarkReads/300_repositories/callers=8` | 474.9 µs/op (~2,106 calls/s) |
| SQLite mixed contention (`16r/4w`) | `BenchmarkMixedReadWriteContention/readers=16_writers=4` | 83.8 µs/op (~8,500+ reads/s, ~3,100+ writes/s) |
| Orchestrator advance (64 callers) | `BenchmarkOrchestratorAdvance/callers=64` | 629.1 µs/op (~1,589 calls/s) |
| Schedule pass (300 repos, warm event-driven cache) | `BenchmarkRunSchedules/repos=300` | 35.8 ns/op, 0 B/op, 0 allocs/op |
| Resource leak suite (20 full workload cycles) | `TestNoResourceLeaks` (`-race`) | PASS (bounded goroutines, `/proc/self/fd`, and post-GC heap) |

## Performance Regression Testing (FRG CI/CD)

FRG includes a repeatable performance regression suite that runs under FRG's own CI/CD engine via
[`.frg/pipelines/perf.yml`](../.frg/pipelines/perf.yml) (scheduled weekly and triggerable manually).

### Regression Checker (`scripts/perfcheck`)

`scripts/perfcheck` parses Go benchmark output, computes medians and run-to-run spread across
repeated samples, and compares results against a JSON baseline with configurable thresholds:

| Environment Variable / Flag | Default | Purpose |
|---|---|---|
| `FRG_PERF_MODE` / `-mode` | `allocs` | `advisory` (never fails), `allocs` (fail on deterministic `B/op` / `allocs/op` regressions; warn on wall-clock time), or `strict` (fail on both timing and allocation regressions) |
| `FRG_PERF_MAX_TIME_PCT` / `-max-time-pct` | `25` | Max allowed median `ns/op` increase (%) |
| `FRG_PERF_MAX_BYTES_PCT` / `-max-bytes-pct` | `10` | Max allowed median `B/op` increase (%) |
| `FRG_PERF_MAX_ALLOCS_PCT` / `-max-allocs-pct` | `10` | Max allowed median `allocs/op` increase (%) |
| `FRG_PERF_MIN_NS` / `-min-ns` | `1000` | Ignore wall-clock regressions below 1 µs (noise floor) |

### Reproducibility & CI Gating Policy

- Allocation metrics (`B/op` and `allocs/op`) are deterministic across hardware and host load,
  making `FRG_PERF_MODE=allocs` safe as a blocking check even on shared CI runners.
- Wall-clock timings (`ns/op`) vary with host CPU frequency scaling and noisy neighbors. On the
  reference Intel N150 host, median run-to-run spread across `COUNT=3` is `< 10%` for 34 of 36
  benchmarks (10.5–14.3% on high-concurrency loopback HTTP). Only enable `FRG_PERF_MODE=strict` as
  a blocking gate on dedicated, pinned CI runners whose baseline JSON was captured on the same
  machine class.
- Updating a baseline after intentional improvements:
  ```sh
  WRITE_BASELINE=docs/perf-baselines/linux-$(go env GOARCH).json scripts/perf-bench.sh
  ```

## Known Limitations

- **Unmatched runner claim scan (`BenchmarkClaimNoMatch`):** When a runner's labels match zero
  queued jobs in a queue of 5,000 jobs, `ClaimJob` scans all queued rows (~11.1 ms, 858 KB/op).
  Targeted `RunnerWaits` prevents idle runners from re-scanning on unrelated job events, so this
  cost is paid only when a matching job or runner config change triggers a wakeup. Indexing label
  tokens in SQLite would reduce worst-case scan time if queues routinely exceed several thousand
  heterogeneous queued jobs.
- **Single SQLite writer:** SQLite serializes write transactions through a single connection
  (`MaxOpenConns=1`, WAL mode). Mixed read/write workloads sustain >8,500 reads/s alongside
  >3,100 writes/s on an Intel N150, which is well above typical small-to-medium self-hosted demand,
  but extreme write-heavy bursts (hundreds of concurrent runners finishing jobs simultaneously) are
  ultimately bounded by single-file SQLite fsync latency.
- **Cold-miss CPU cost for large diffs and syntax highlighting:** The bounded caches in `PRStatus`
  (64 entries / 16 MiB) and blob syntax highlighting (64 entries / 8 MiB) accelerate repeat views
  dramatically while keeping memory strictly bounded. The very first view of an uncached 5,000-file
  PR diff or a 500 KiB source file still invokes `git diff`/`git merge-tree` or Chroma regex
  tokenization once (capped at `MaxDiffBytes = 64 MiB` and `maxHighlight = 512 KiB`).
- **ARM64 baseline file:** The tooling, scripts, and `.frg/pipelines/perf.yml` support both
  `linux/amd64` and `linux/arm64`, but `docs/perf-baselines/linux-arm64.json` must be captured on
  physical ARM64 hardware (such as a Raspberry Pi 5) rather than emulated via QEMU user-mode.
