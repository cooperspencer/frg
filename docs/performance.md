# Performance & Benchmarks

This document describes how to measure FRG's startup time, idle resource consumption,
simultaneous Git clone behavior, and core control-plane operations, and records
reproducible reference measurements.

## Running measurements

All commands run against disposable temporary directories on loopback ports and do not
touch any existing data directory.

### Startup time, idle memory, and idle CPU (Linux)

```sh
make measure                                       # 3 runs, 60s idle, minimal server
RUNS=2 IDLE=60 WEB=true METRICS=true make measure  # with web UI and /metrics enabled
RUNS=1 IDLE=65 REPOS=300 make measure              # with 300 repositories (crosses 1-minute scheduler tick)
```

`scripts/measure-idle.sh` builds a stripped static binary (`CGO_ENABLED=0`), starts `frg serve`,
waits for `GET /healthz` to return 200, then waits `IDLE` seconds and reads resident memory
(`VmRSS` / `VmHWM` from `/proc/<pid>/status`) and cumulative CPU time including reaped child
processes (fields 14–17 of `/proc/<pid>/stat`).

### Simultaneous HTTP clones (Linux)

```sh
scripts/measure-clones.sh                 # 1, 10, and 50 simultaneous bare clones of this repo
CLONES="1 8 25" scripts/measure-clones.sh # custom concurrency levels
```

`scripts/measure-clones.sh` pushes a repository into a fresh server and launches `CLONES`
concurrent `git clone --bare` processes over HTTP, sampling every 50 ms for the maximum
combined RSS of the server and all descendant `git` processes and the peak concurrent
`git` process count. (Summing per-process RSS double-counts shared pages and is an upper
bound on physical memory usage.)

### Go benchmarks

```sh
go test ./internal/forge -run '^$' -bench . -benchtime 3x -benchmem
go test ./internal/store -run '^$' -bench BenchmarkReads -benchtime 1s -benchmem
```

- `internal/forge/bench_test.go`:
  - `BenchmarkClaimNoMatch`: runner claim scan when queued jobs do not match runner labels.
  - `BenchmarkClaimRunners`: concurrent runners claiming and finishing queued jobs.
  - `BenchmarkOrchestratorAdvance`: concurrent `Orchestrator.Advance` calls across independent runs.
  - `BenchmarkRunSchedules`: cold and warm passes of `RunSchedules` over repositories with `.frg.yml`.
  - `BenchmarkPRStatus`: `PRStatus` (diff, merge-tree conflict check, commit verification) on small and large pull requests.
- `internal/store/concurrent_test.go`:
  - `BenchmarkReads`: concurrent database reads across 1, 8, and 32 callers.

## Reference measurements

Collected on a shared host: **Intel(R) N150** (4 threads), 15,221 MB RAM, Linux 7.0.0-56-generic,
Go 1.27.5 (`linux/amd64`), Git 2.53.0. Numbers vary with hardware and host load; treat them as
a reproducible baseline rather than capacity guarantees.

### Startup time, idle memory, and idle CPU

| Configuration | Startup (ms) | Idle RSS (MB) | Peak RSS (MB) | Idle CPU (s) |
|---|---:|---:|---:|---:|
| Minimal (`REPOS=0`, `WEB=false`, `METRICS=false`, 60s × 3 runs) | 52–94 | 32.0–34.0 | 32.0–34.0 | 0.00–0.01 |
| Web UI + Metrics (`REPOS=0`, `WEB=true`, `METRICS=true`, 60s × 2 runs) | 91–349 | 43.8–44.4 | 43.8–44.4 | 0.00–0.01 |
| 300 empty repos (`REPOS=300`, `WEB=false`, `METRICS=false`, 65s × 1 run) | 229 | 34.4 | 34.4 | 0.68 |

On a minimal installation, startup stays well below 2 seconds, resident memory stays around
32–34 MB (44 MB with the web UI and `/metrics` enabled), and idle CPU is negligible. With 300
repositories, idle RSS remains flat at 34.4 MB, while idle CPU rises to 0.68 s over 65 s due
to the per-minute scheduler branch check (see [Scheduler scalability](#scheduler-scalability)).

### Simultaneous HTTP clones and idle connections

10.3 MB repository on disk (92 commits):

| Simultaneous clones | Wall time (s) | Peak combined RSS (MB) | Peak `git` processes |
|---:|---:|---:|---:|
| 1 | 0.29 | 59 | 4 |
| 10 | 1.29 | 284 | 40 |
| 50 | 5.22 | 1,276 | 200 |

- **Simultaneous clones (confirmed):** Each smart-HTTP clone spawns 4 child processes
  (`git`, `git-http-backend`, `git-upload-pack`, `git-pack-objects`) without an internal
  concurrency cap, scaling peak memory roughly linearly with simultaneous clones (~25 MB
  per clone for a 10 MB repository, returning to baseline once clones exit). On memory-limited
  hosts (such as a Raspberry Pi), operators should cap concurrent clone connections at the
  reverse proxy (e.g., Caddy or nginx) after measuring representative repository sizes.
- **HTTP idle connections (closed):** `http.Server.IdleTimeout` is set to 2 minutes (without
  setting `ReadTimeout` or `WriteTimeout`, which would interrupt long clones, pushes, or log
  streams). Kept-alive connections that send no further request are closed cleanly and removed
  from `frg_http_connections` (verified by `TestIdleConnectionsClose` in `internal/web`).

### Large pull request views

`BenchmarkPRStatus` (new files of 20 lines each):

| Changed files | Time / view | Allocated / view | Allocs / view |
|---:|---:|---:|---:|
| 10 | 30.5 ms | 1.28 MB | 1,326 |
| 1,000 | 49.6 ms | 4.49 MB | 33,022 |
| 5,000 | 136.1 ms | 24.37 MB | 165,032 |

- **Finding (confirmed):** `PRStatus` runs `git diff --patch` and parses the full unified patch
  into memory in Go (`gitx.ParsePatch`), and runs `git merge-tree --write-tree` on every open PR
  view without caching or patch size truncation. Medium PRs (1,000 files) stay around 50 ms,
  while 5,000-file PRs allocate ~24 MB per view and scale with total diff size. Caching PR status
  by `(baseSHA, headSHA)` or streaming/capping large patches would bound memory under concurrent
  viewers of very large diffs.

### Scheduler scalability

`BenchmarkRunSchedules` (repositories with `.frg.yml`, no active schedules):

| Repositories | Cold first pass | Warm pass | Warm per repo |
|---:|---:|---:|---:|
| 30 | 275 ms | 50.9 ms | 1.70 ms/repo |
| 300 | 6,395 ms | 1,504 ms | 5.01 ms/repo |

- **Finding (confirmed):** `ScheduleLoop` wakes once per minute and calls `git rev-parse`
  (`ResolveRef`) for every non-fork repository to check whether the default branch moved.
  On 300 repositories this consumes ~1.5 s per minute on a warm cache (matching the 0.68 s
  idle CPU observed over 65 s with 300 empty repos). Replacing per-minute polling with an
  event-driven schedule index invalidated on ref changes would eliminate idle CPU growth
  with repository count.

### Job claims and orchestrator contention

`BenchmarkClaimNoMatch` (waiting runner whose labels match no queued jobs):

| Queued jobs | Time / claim | Allocated / claim | Allocs / claim |
|---:|---:|---:|---:|
| 100 | 0.40 ms | 18 KB | 858 |
| 1,000 | 2.43 ms | 174 KB | 9,548 |
| 5,000 | 10.38 ms | 878 KB | 49,548 |

`BenchmarkClaimRunners` (concurrent runners claiming and finishing matching jobs):

| Runners | Throughput | Missed claims / job | Time / job |
|---:|---:|---:|---:|
| 1 | 878.0 jobs/s | 0.00 | 1.14 ms |
| 8 | 243.4 jobs/s | 14.67 | 4.11 ms |
| 50 | 53.6 jobs/s | 109.7 | 18.65 ms |

`BenchmarkOrchestratorAdvance` (concurrent `CI.Advance` calls across independent queued runs):

| Concurrent callers | Throughput | Time / call | Allocated / call |
|---:|---:|---:|---:|
| 1 | 5,200 calls/s | 192 µs | 5.7 KB |
| 8 | 4,163 calls/s | 241 µs | 6.0 KB |
| 64 | 3,377 calls/s | 297 µs | 10.1 KB |

- **Findings (confirmed):**
  - Unmatched claim scans grow linearly with queue depth (~10.4 ms at 5,000 queued jobs) and
    run for every waiting runner whenever the broker broadcasts an event.
  - Under high runner concurrency (8–50 runners claiming simultaneously), multiple runners read
    the same oldest queued job before one wins `AssignJob`, generating high missed-claim churn
    (110 missed claims/job at 50 runners) and dropping throughput from 878 to 54 jobs/s.
  - `Orchestrator.mu` serializes all `Advance` transitions across runs. For pure SQLite state
    transitions throughput remains high (~3,377 calls/s at 64 callers), but any slow filesystem
    work performed under `Orchestrator.mu` (such as removing job files on rerun) blocks
    unrelated runs.

### Concurrent database reads

`BenchmarkReads` (4-connection SQLite WAL read pool alongside 1 writer):

| Workload | 1 caller | 8 callers | 32 callers |
|---|---:|---:|---:|
| List 300 visible repositories | 777 calls/s (1.29 ms) | 2,031 calls/s (0.49 ms) | 1,923 calls/s (0.52 ms) |
| API issue lookup (token + repo + ACL + issue) | 5,131 calls/s (195 µs) | 8,640 calls/s (116 µs) | 8,707 calls/s (115 µs) |

Concurrent read throughput scales cleanly across the 4-reader pool (2.6× on repository listings,
1.7× on multi-query API lookups) without degrading single-caller latency or blocking writers.
