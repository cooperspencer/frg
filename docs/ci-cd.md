# FRG CI/CD Execution Engine

FRG includes a lightweight, SQLite-backed CI/CD orchestrator built into the server and distributed
pull-based runners (`frg runner`; see [docs/runners.md](runners.md) for Docker, rootless Podman,
Kubernetes executors, service containers, scoping, and runner security, and
[docs/reports-and-deployments.md](reports-and-deployments.md) for integrated reports, PR annotations,
merge policies, trends, and deployment environments). It requires no Redis,
RabbitMQ, or Kubernetes cluster, remains idle at near-zero CPU when no pipelines are active, and
exposes consistent state across the TUI, Web UI, REST API, and SSH CLI.

## Pipeline Files & Versioning

Pipelines live in `.frg.yml` or `.frg/pipelines/*.yml` (legacy `.forge.yml` and
`.forge/pipelines/*.yml` remain supported).

```yaml
version: 1            # optional (default: 1); unknown versions are rejected
name: ci
timeout: 2h           # optional pipeline-level timeout (1s..24h)
```

All pipeline files are strictly validated before execution: unknown keys, invalid expressions,
missing dependencies, dependency cycles, invalid durations, and bad input types fail with
actionable, line-numbered errors. Top-level `x-*` keys remain reserved for YAML anchors.

## Capabilities Reference

### 1. DAG Execution & Stages (`stages`, `stage`, `needs`)

Jobs execute as a directed acyclic graph (DAG). You can declare dependencies explicitly with
`needs:`, organize work into `stages:`, or combine both:

- Jobs in stage *i* with **no** `needs:` key automatically depend on all jobs in the nearest
  preceding non-empty stage.
- Jobs with explicit `needs: [jobA]` depend only on `jobA`, bypassing stage barriers.
- Jobs with explicit `needs: []` start immediately regardless of their declared `stage:`.

```yaml
version: 1
stages: [build, test, deploy]

jobs:
  compile:
    stage: build
    image: golang:1.25
    steps: [go build ./...]

  lint:
    stage: build
    image: golang:1.25
    steps: [go vet ./...]

  unit:
    stage: test                 # implicitly needs: [compile, lint]
    image: golang:1.25
    steps: [go test ./...]

  docs_check:
    stage: deploy
    needs: []                   # bypasses build and test stages; starts immediately
    image: alpine:3.21
    steps: [echo checking docs]

  ship:
    stage: deploy               # implicitly needs: [unit]
    image: alpine:3.21
    steps: [echo deploying]
```

### 2. Parallel Sharding & Matrix Expansion (`parallel`, `matrix`)

- `parallel: N` (`1..128`) shards a job into `N` concurrent instances, injecting `CI_NODE_INDEX` /
  `FRG_NODE_INDEX` (`1..N`) and `CI_NODE_TOTAL` / `FRG_NODE_TOTAL` (`N`).
- `matrix:` expands the cartesian product of keys (up to 128 cells per job, 256 total jobs per
  pipeline), with `include:`, `exclude:`, and `fail-fast: true`.
- `${{ matrix.<key> }}` interpolates in `image`, `name`, `env`, `steps`, `runs-on`, `services`,
  `cache`, `download`, `reports`, `packages`, `environment`, and `trigger.inputs`.

### 3. Reusable Job Templates & Pipeline Includes (`defaults`, `templates`, `extends`, `include`)

- **`defaults:`** sets pipeline-wide defaults (`stage`, `image`, `runs-on`, `env`/`variables`,
  `timeout`, `retry`, `interruptible`, `cache`, `services`) inherited by jobs unless overridden.
- **`templates:`** (or hidden `.name:` entries under `jobs:`) define reusable job fragments
  inherited via `extends: base` or `extends: [base, mixin]` (max depth 8, cycle-checked, `env`
  merged with job keys winning).
- **`include:`** imports jobs and templates from local files in the same commit or public
  cross-repository templates pinned to a full commit SHA or protected tag (max depth 8, 32 files,
  1 MiB total).

```yaml
version: 1
stages: [test, package]

defaults:
  image: golang:1.25
  timeout: 15m
  runs-on: [linux]

templates:
  go_base:
    env:
      CGO_ENABLED: "0"
    retry:
      max: 2
      when: [timeout, runner_lost]
      delay: 10s
      backoff: exponential

jobs:
  .race_flags:
    env:
      GOFLAGS: "-race"

  unit:
    stage: test
    extends: [go_base, .race_flags]
    parallel: 2
    steps:
      - name: test shard
        run: go test ./...
      - name: upload debug info on failure
        if: on_failure
        run: echo "shard ${CI_NODE_INDEX}/${CI_NODE_TOTAL} failed"
      - name: always clean temp files
        if: always
        run: rm -rf tmp-test

  build:
    stage: package
    extends: go_base
    steps:
      - go build -o bin/app ./cmd/app
    artifacts: [bin/app]
```

### 4. Typed Pipeline Inputs & Variables (`inputs`, `env`, `variables`)

Both top-level pipelines and included templates can declare typed `inputs:` (either shorthand
`name: string` or structured definitions with `type`, `options`, `default`, `description`, and
`required`). Supported types: `string`, `int`, `number`, `bool` / `boolean`, and `choice`.

Inputs are validated before a run starts, defaults are applied automatically, and values are
exposed to jobs as `INPUT_<UPPER_NAME>` environment variables (never unsafe text substitution into
shell commands). `variables:` is accepted as an alias for `env:` at pipeline, defaults, template,
and job levels (defining the same variable in both `env` and `variables` is rejected).

Variables can also be set outside the file, in the settings of a repository or its owner (see
[Variables](../README.md#variables)). They are defaults: `env:` in the pipeline wins.

```yaml
version: 1
on:
  manual: true
inputs:
  environment:
    type: choice
    options: [staging, production]
    default: staging
    description: Target deployment environment
  dry_run:
    type: bool
    default: true
variables:
  APP_NAME: billing
jobs:
  deploy:
    image: alpine:3.21
    interruptible: false
    resource_group: deploy-lock
    if: "inputs.dry_run == 'false' || inputs.environment == 'staging'"
    steps:
      - echo "deploying ${APP_NAME} to ${INPUT_ENVIRONMENT} (dry_run=${INPUT_DRY_RUN})"
```

### 5. Conditions, `when:`, Changed Paths & Step Cleanup

- **Pipeline triggers (`on:`):** `push` (`branches`, `tags`, `paths`), `pull_request` (`branches`,
  `paths`), `manual: true`, and `schedule:` (5-field cron + `@daily`/`@hourly` + IANA `timezone`).
- **What a manual run runs on:** a branch, else a tag, else a commit of that name. Full names (`refs/heads/x`,
  `refs/tags/x`) are taken exactly. A run on a tag counts as one on this tag for protection and environments.
- **Job `paths:`:** glob list (supporting `**`); on `push` and `pull_request` events, the job is
  skipped if no changed file matches.
- **Job `when:`:** `manual`, `delayed` (with `delay: 1s..168h`), `always`, `on_failure`,
  `on_success`, or `never`. Standalone `delay: 5m` remains supported.
- **Boolean `if:` expressions** (max 512 bytes, nesting depth 16, zero shell execution):
  - Operators: `||`, `&&`, `!`, `(...)`, `==`, `!=`, `~=` (glob match via `**` / `*`).
  - Atoms: `always`, `success`, `failure`, `on_failure`.
  - Identifiers: `ref`, `branch`, `tag`, `event`, `needs.<job>.result`, `env.<NAME>`, `var.<NAME>`,
    `inputs.<name>`.
- **Step-level `if:`:** upstream/pipeline predicates are evaluated on the server before issuing
  credentials; pure lifecycle predicates (`always`, `failure`, `on_failure`, `success`) execute on
  the runner so cleanup steps run even after an earlier step in the same job fails.

### 6. Timeouts, Retries, Backoff, Allowed Failures & Cleanup

- **Timeouts:**
  - Pipeline-level `timeout:` (`1s..24h`) enforced by the server's event-driven deadline timer.
  - Job-level `timeout:` (default `1h`, max `24h`) and step-level `timeout:` enforced on the runner.
- **Retries:** `retry: 2` or `retry: {max: 2, when: [failure, error, timeout, runner_lost], delay: 10s, backoff: exponential}` (`max <= 3`, `delay <= 1h`).
  - Retry backoff schedules the successor attempt via `delayed` (`due_at`), using the server's single
    event-driven timer with zero polling.
  - Non-deployment, non-manual jobs automatically requeue once if a runner stops responding.
  - Deployment, environment, manual, and package-publishing jobs never auto-retry.
- **Allowed failures (`allow_failure: true`):** failure remains visible on the job (with an
  `allowed` indicator across all interfaces) while satisfying downstream `needs` and run success.

### 7. Concurrency Groups, Interruptible Jobs & Resource Locks

- **Pipeline concurrency groups:** `concurrency: {group: deploy, cancel-in-progress: true}`
  serializes runs per `(repo, ref, pr, protected, group)` and auto-cancels superseded older runs.
- **Interruptible jobs (`interruptible: true | false`):** defaults to `false` for deployment /
  environment jobs and `true` for normal jobs. Once a run has a running job with
  `interruptible: false`, superseded auto-cancellation will **not** abort that run (explicit manual
  cancellation still cancels it).
- **Exclusive resource locks (`resource_group: <name>`):** lightweight job-level mutex scoped to a
  repository across all branches and runs. Enforced atomically in SQLite via a unique partial index
  (`jobs_resource_lock`); queued jobs waiting on a held lock explain the lock name in `WaitingFor`
  and immediately wake runners when the lock is released.

### 8. Parent/Child & Cross-Project Triggers

Jobs with `trigger:` run server-side without consuming a runner:
- Local child pipeline: `trigger: {include: .frg/child.yml, strategy: depend, inputs: {...}}`
- Cross-project pipeline: `trigger: {project: owner/repo, branch: main, pipeline: deploy, strategy: fire|depend}`
- Bounded to `MaxTriggerDepth = 3`, `MaxTriggerFanout = 16`, cycle-checked, with `strategy: depend`
  mirroring downstream completion and cascading cancellation.

### 9. Capability-Based Runner Scheduling

Runners advertise labels (`docker`/`shell`, `linux`, `amd64`/`arm64`, custom labels) **and**
capabilities (`services`, `download`, `cache`, `debug`, `release`). Shell runners do not advertise `services`.
Both `ClaimJob` and `RunnerWaits` filter by labels, repository access, protected scope, **and**
required job capabilities so an incapable runner never claims and fails a job meant for a Docker
runner.

## State Machines & Scheduler Semantics

State transition tables and validators live in [`internal/ci/statemachine.go`](../internal/ci/statemachine.go).

### Pipeline Run State Machine

```mermaid
stateDiagram-v2
    [*] --> approval: fork PR (untrusted)
    [*] --> pending: push / PR / manual / schedule / trigger
    approval --> pending: ApproveRun
    approval --> cancelled: Cancel / superseded
    approval --> error: config / input error
    pending --> running: first job assigned or trigger started
    pending --> success: all jobs skipped / succeeded
    pending --> failure: failed job
    pending --> cancelled: Cancel / superseded / pipeline_timeout
    pending --> error: infra / config error
    running --> success: all jobs terminal & passed
    running --> failure: failed job (not allow_failure)
    running --> cancelled: Cancel / superseded / pipeline_timeout
    running --> error: job error
    success --> pending: Rerun / RetryJob
    failure --> pending: Rerun / RetryJob
    cancelled --> pending: Rerun / RetryJob
    error --> pending: Rerun / RetryJob
```

### Job Attempt State Machine

Each retry archives the finished attempt row (`archived = 1`, immutable logs/artifacts/credentials)
and inserts a new attempt row (`attempt + 1`, up to `MaxAttempts = 32`).

```mermaid
stateDiagram-v2
    [*] --> approval: held fork PR
    [*] --> blocked: has needs, condition, delay, manual, env, or trigger
    [*] --> queued: immediately runnable
    approval --> blocked: ApproveRun
    approval --> queued: ApproveRun
    approval --> cancelled: Cancel
    blocked --> queued: deps & condition satisfied
    blocked --> manual: when manual
    blocked --> delayed: delay / env wait
    blocked --> review: environment approval required
    blocked --> running: trigger job started
    blocked --> skipped: condition / paths / upstream failed
    blocked --> error: environment refused
    blocked --> cancelled: Cancel / fail-fast
    manual --> blocked: StartManual
    manual --> queued: StartManual
    manual --> cancelled: Cancel
    delayed --> blocked: due_at / StartManual
    delayed --> queued: due_at / StartManual
    delayed --> cancelled: Cancel
    review --> queued: ApproveDeployment
    review --> failure: RejectDeployment
    review --> cancelled: Cancel
    queued --> running: AssignJob (runner claim)
    queued --> cancelled: Cancel / fail-fast
    running --> success: runner finish (exit 0)
    running --> failure: runner finish (non-zero / timeout)
    running --> cancelled: cancel_req honored
    running --> error: runner error / lease expired (stale)
```

### Scheduler Guarantees

- **Event-driven timers & wakeups:** `Orchestrator.Loop` maintains a single `time.Timer` tracking
  the earliest of `NextDelayed` (delayed jobs + retry backoff + environment wait timers) and
  `NextPipelineTimeout`. Runner long-polls wait on `RunnerWaits` and wake at most one matching
  runner per queued job.
- **Duplicate execution prevention:** Combines an in-memory reservation map (`Forge.claiming`),
  per-run locks (`runLocks`), atomic SQLite `UPDATE ... WHERE status='queued'` with `RowsAffected == 1`,
  unique partial indexes for environment deployments and `resource_group` locks, and durable
  `ref_changes` deduplication across pushes and restarts.
- **Lease expiration & disconnects:** Runners heartbeat every 5 s (aborting locally after 12 failed
  heartbeats). Server `Reap` expires stale leases after `ci.stale_seconds` (default 90 s) using an
  optimistic `AND heartbeat = ?` check, records `failure_reason = "runner_lost"`, and auto-requeues
  eligible jobs. Runners retry finish/log delivery for up to 5 minutes across server restarts.
- **Restart recovery:** All state (runs, attempts, delays, pipeline timeouts, approvals, triggers,
  schedules) is persisted in SQLite. On startup, `Orchestrator.Loop` immediately reconciles any
  stranded unlinked trigger jobs and arms the next delayed/timeout deadline.

## Validation, Dry-Run Planning & Interface Parity

| Operation | SSH CLI | REST API | Web UI | TUI |
|---|---|---|---|---|
| Lint committed pipelines | `ci lint owner/repo [ref]` | `GET /api/v1/repos/{o}/{r}/ci/lint?ref=` | `/{o}/{r}/runs/lint` | — |
| Lint raw uncommitted YAML | `ci lint owner/repo - < .frg.yml` | `POST /api/v1/repos/{o}/{r}/ci/lint` | — | — |
| Dry-run execution plan | `ci plan owner/repo [ref] -E push --path a.go -i env=staging` | `POST /api/v1/repos/{o}/{r}/ci/plan` | `/{o}/{r}/runs/lint` (Simulate form) | — |
| Trigger with inputs / vars | `ci trigger owner/repo [ref] -p ci -i env=prod -e LOG=debug` | `POST /api/v1/repos/{o}/{r}/runs` (`inputs`, `env`) | `/{o}/{r}/runs` (Inputs / Vars drawer) | `t` on Pipelines tab |
| Cancel run / single job | `ci cancel owner/repo <run> [--job <id>]` | `POST .../runs/{n}/cancel`, `POST .../runs/{n}/jobs/{id}/cancel` | Run & Job header buttons | `c` (run), `X` (selected job) |
| List active schedules | `ci schedules owner/repo` | `GET /api/v1/repos/{o}/{r}/ci/schedules` | `/{o}/{r}/runs` banner | — |
| Global active/queued jobs | `ci queue [--limit 50]` | `GET /api/v1/ci/queue` | — | — |
| Pipeline analytics | `ci analytics owner/repo [--days 30] [--ref main] [--pipeline ci]` | `GET /api/v1/repos/{o}/{r}/runs/analytics?days=&ref=&pipeline=` | `/{o}/{r}/runs/analytics` | `i` on Pipelines tab |
| Run & job visibility | `ci view` (stage, needs, status/cancelling, runner, exit, reason, allowed failure) | `GET .../runs/{n}` (`runDTO` & `jobDTO` metadata + `waiting`) | `/{o}/{r}/runs/{n}` (stage, needs, lock, labels, reason, waiting banner) | `RunPage` + `StageGraph` (stage labels, cancelling, allowed failure, exit, reason, retry history) |

For structured multi-artifact rules, exclusions, archive browsing, preservation, cross-pipeline/cross-project artifact retrieval, shared dependency caching, and optional S3-compatible object storage (MinIO, AWS S3, OCI Object Storage), see [Artifacts, Dependency Caches & Object Storage](artifacts-and-caches.md).
