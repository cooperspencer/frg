# FRG Distributed CI Runners

FRG separates CI into a lightweight **control plane** (the `frg serve` forge server backed by SQLite) and an independent **execution plane** (`frg runner` agents). A single Raspberry Pi 5 or mini-PC can run both together, or you can scale out horizontally across AMD64 and ARM64 hosts, rootless Podman nodes, and Kubernetes clusters — with zero mandatory external message brokers or databases.

## Architecture Overview

- **Pull-based execution:** Runners initiate outbound HTTP/HTTPS long-polls (`POST /api/v1/runner/claim`) to the forge server. Runners do not need inbound ports or public IP addresses.
- **Event-driven wakeup:** Idle runners hold a long-poll open (~25s) and are woken immediately when a matching job is queued or their configuration changes. Idle runners perform almost zero database writes (`last_seen` is throttled).
- **Scheduler–executor decoupling:** The scheduler matches jobs using persisted runner **labels**, **scope** (instance, organization, or repository), **protection**, and **capabilities** (`services`, `download`, `cache`) without being coupled to a specific runtime.
- **AMD64 and ARM64 first-class:** Every runner automatically advertises its `os` (`linux`, `darwin`, ...), `arch` (`amd64`, `arm64`), and `executor` (`docker`, `podman`, `kubernetes`, `shell`) labels plus persisted host metadata.

---

## Executors & Capability Model

Each executor implements the same lifecycle (`Start` → `Exec` steps → `CollectServiceLogs` → `Fix` workspace sync/ownership → `Stop`), plus startup orphan-resource reaping after crashes.

| Executor | Isolation | Service Containers | Rootless / SELinux | Host Requirements | Untrusted PRs |
| --- | --- | --- | --- | --- | --- |
| `docker` | Per-job container + isolated job network | Yes (`aliases`, `healthcheck`, logs) | Standard Docker daemon | Docker Engine | Recommended (without `docker-socket`) |
| `podman` | Per-job container + isolated job network | Yes (`aliases`, `healthcheck`, logs) | Auto-detects rootless (`--userns=keep-id`); `--selinux-relabel` (`:Z`) | Podman (rootless or rootful) | Recommended |
| `kubernetes` | Ephemeral Pod + per-job `Secret` + `NetworkPolicy` | Yes (sibling containers on Pod loopback) | Hardened `securityContext` (`RuntimeDefault` seccomp, `drop: ALL`) | Pure-Go REST + WebSocket exec (no `kubectl` or `client-go`) | Strongly recommended |
| `shell` | Host process in temp workspace | No | Host user only | POSIX `sh`, `git` | **Do not use** for untrusted code |

### Podman (Rootless & SELinux)

When `--executor podman` is selected (or `--docker podman`), FRG automatically queries `podman info --format '{{.Host.Security.Rootless}}'`. On rootless hosts it:

1. Passes `--userns=keep-id` so container-created files remain owned by the runner's unprivileged UID.
2. Skips unnecessary `chown` passes during `Fix()`.
3. Avoids `--user 0` during leftover workspace cleanup.

On SELinux-enforcing hosts (Fedora, RHEL, Rocky, Alma), set `--selinux-relabel` (or `selinux_relabel: true` in YAML) to append `:Z` to the job workspace bind mount.

### Kubernetes Executor

The built-in Kubernetes executor talks directly to the Kubernetes API server over HTTPS and streams step execution and workspace archives over the standard RFC 6455 WebSocket exec subprotocol (`v5.channel.k8s.io` / `v4.channel.k8s.io`):

- **Ephemeral Job Pods:** Creates a per-job `Secret` (for job environment variables and secrets — never inlined in the Pod spec) and a `restartPolicy: Never` Pod, runs steps via Pod exec, streams artifacts/reports/caches back via `Fix()`, and deletes both Pod and Secret in `Stop()`.
- **Init Containers & Service Containers:** Supports operator-configured `init_containers` and pipeline-defined `services:` running as sibling containers inside the Pod (sharing `localhost`).
- **Scheduling & Security Controls:** Supports `node_selector`, `tolerations`, `affinity`, `service_account`, `image_pull_secrets`, `namespace`, `cpu_request`/`cpu_limit`, `memory_request`/`memory_limit`, `ephemeral_storage_request`/`ephemeral_storage_limit`, `workspace_size_limit`, `run_as_non_root`, `run_as_user`, `run_as_group`, `fs_group`, and `seccomp_profile`.
- **Secure Defaults:** `automountServiceAccountToken` defaults to `false`, `allowPrivilegeEscalation` is `false`, `capabilities.drop: ["ALL"]`, and `seccompProfile.type` defaults to `RuntimeDefault`.
- **Crash Recovery:** On startup, the runner reaps orphaned Pods and Secrets labeled with a dead runner's `frg.dev/runner` lock ID.

---

## Runner Management

### Runner Scoping & Protected Runners

Runners can be scoped at three levels, with strict isolation enforced by the server:

1. **Instance-scoped (`scope: instance`):** Managed by site admins. Can serve all repositories or an explicit repository allowlist (`repos` / `ci.runner_repos`).
2. **Organization-scoped (`scope: org`):** Managed by organization owners or site admins (`POST /api/v1/orgs/{org}/runners`, `ssh ... runner create --org acme ...`). Only ever claims jobs belonging to that organization.
3. **Project-scoped (`scope: repo`):** Managed by repository admins or site admins (`POST /api/v1/repos/{owner}/{repo}/runners`, `ssh ... runner create --repo acme/api ...`). Only ever claims jobs belonging to that single repository.

Only **protected** runners take protected runs. They refuse all pull requests and unprotected
runs. A protected job stays queued without a matching protected runner. FRG rechecks protection
before releasing the job. Review the [upgrade checklist](security/deployment-hardening.md#upgrade-checklist)
before moving existing workloads.

Fork pull requests require an unprotected Docker, Podman or Kubernetes runner. Approval
and explicit repository allowlisting do not permit shell, Docker socket or unknown executors.
The server relies on runner-reported capabilities. Restrict registration, verify the host
configuration and isolate fork workers from protected workers, the forge and private networks.

### Self-Registration Tokens & Credential Rotation

Avoid passing long-lived tokens on the command line where `ps` can read them. Issue a short-lived single-use registration token (default TTL 1 hour, max 24 hours) and register the runner into a `0600` token file:

```sh
# On the forge (SSH CLI, Web UI, TUI, or REST API)
ssh -p 23231 git.example.com runner reg-token --org acme --labels arm64 --ttl 1h

# On the runner host
frg register-runner \
  --server https://git.example.com \
  --registration-token fgrt_... \
  --name acme-arm64-1 \
  --labels podman,arm64 \
  --token-file /etc/frg/runner.token

# Start runner reading token from file
frg runner --config /etc/frg/runner.yaml
```

To rotate a runner's credential without deleting it (immediately revoking the previous token):

```sh
ssh -p 23231 git.example.com runner rotate acme-arm64-1
# or: POST /api/v1/runners/acme-arm64-1/rotate
```

### Graceful Draining & Shutdown

- **Server-side drain:** Mark a runner draining via Web UI (**Drain**), TUI (`D`), SSH CLI (`runner drain <name>`), or API (`POST /api/v1/runners/<name>/drain`). The server stops assigning new jobs immediately and sets `"draining": true` in job heartbeats while in-flight jobs finish normally.
- **Process-side drain:** `frg runner` defaults to `--drain-timeout 10m`. Sending `SIGTERM` or `SIGINT` once stops claiming new jobs and waits up to `drain-timeout` for active jobs to complete cleanly; sending a second signal aborts immediately.

---

## Service Containers

Jobs on `docker`, `podman`, and `kubernetes` runners can declare up to 8 `services:` per job. Services execute **on the runner** (never on the forge server), attached to an isolated per-job bridge network (Docker/Podman) or shared Pod loopback (Kubernetes).

Supported service fields:

- `image`: OCI image reference (supports `${{ matrix.* }}` interpolation).
- `aliases`: Extra DNS hostnames on the isolated job network (Docker/Podman).
- `entrypoint` / `command`: Override container entrypoint and arguments.
- `env`: Single-line environment variables (scoped strictly to the service container — job secrets are never injected into services).
- `healthcheck`:
  - `cmd`: Shell command executed inside the service container until exit 0.
  - `tcp`: TCP port (`1..65535`) probed inside the service container.
  - `http`: HTTP/HTTPS URL probed inside the service container.
  - `interval`: Probe interval (`100ms..30s`, default `1s`).
  - `timeout`: Startup deadline (`1s..30m`, default `2m`).
  - *(Legacy `ready:` and `ready_timeout:` remain fully supported.)*
- `memory` / `cpus`: Per-service resource limits (e.g., `512m`, `"1"`).
- `logs`: Service log capture policy — `on_failure` (default), `always`, or `never`.

### Example: Go Integration Tests with PostgreSQL & Redis

```yaml
version: 1
name: integration

jobs:
  test:
    image: golang:1.25
    runs-on: [linux]
    services:
      db:
        image: postgres:16-alpine
        aliases: [postgres, pg]
        env:
          POSTGRES_USER: app
          POSTGRES_PASSWORD: testpassword
          POSTGRES_DB: app_test
        healthcheck:
          cmd: pg_isready -U app -d app_test
          interval: 1s
          timeout: 60s
        memory: 512m
        cpus: "1"
        logs: on_failure
      redis:
        image: redis:7-alpine
        aliases: [cache]
        command: ["redis-server", "--save", "", "--appendonly", "no"]
        healthcheck:
          tcp: 6379
          interval: 500ms
          timeout: 30s
        memory: 128m
        cpus: "0.5"
        logs: on_failure
    env:
      DATABASE_URL: postgres://app:testpassword@db:5432/app_test?sslmode=disable
      REDIS_ADDR: redis:6379
    steps:
      - name: Run integration tests
        run: go test -race ./internal/integration/...
```

### Example: Multi-Architecture Build Matrix (AMD64 & ARM64)

```yaml
version: 1
name: multiarch

jobs:
  build:
    image: golang:1.25
    matrix:
      arch: [amd64, arm64]
    runs-on: [linux, "${{ matrix.arch }}"]
    steps:
      - name: Test native ${{ matrix.arch }}
        run: go test ./...
      - name: Build binary
        run: go build -o dist/app-linux-${{ matrix.arch }} ./cmd/app
    artifacts:
      - name: app-${{ matrix.arch }}
        paths: ["dist/app-linux-${{ matrix.arch }}"]
```

---

## Runner Configuration Examples

### YAML Configuration (`/etc/frg/runner.yaml`)

Pass `--config /etc/frg/runner.yaml` (CLI flags override file values):

```yaml
server: https://git.example.com
token_file: /etc/frg/runner.token
executor: podman
selinux_relabel: true
labels: [linux, arm64, fast-ssd]
concurrency: 2
workdir: /var/lib/frg-runner/work
cache_dir: /var/lib/frg-runner/cache
cache_max_mb: 2048
cache_max_entry_mb: 256   # one compressed archive
memory: 2g
cpus: "2"
pids_limit: 512
storage_limit_mb: 4096
cap_drop: [ALL]
cap_add: [CHOWN, SETUID, SETGID]
pull: missing
drain_timeout: 10m
workspace_cleanup: always
```

### Systemd Service (Rootless Podman on Fedora / Debian / Raspberry Pi OS)

```ini
[Unit]
Description=FRG CI Runner (Rootless Podman)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=frg-runner
Group=frg-runner
ExecStart=/usr/local/bin/frg runner --config /etc/frg/runner.yaml
Restart=on-failure
RestartSec=5s
TimeoutStopSec=630s
KillSignal=SIGTERM
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

### Kubernetes Deployment & Least-Privilege RBAC

Ready-to-apply manifests are provided in `deploy/kubernetes/`:

- `deploy/kubernetes/namespace.yaml` — Dedicated `frg-ci` namespace with Pod Security Standards (`restricted` audit/warn).
- `deploy/kubernetes/rbac.yaml` — Separate `frg-runner` and `frg-job` ServiceAccounts (`frg-job` has `automountServiceAccountToken: false` and zero RBAC roles).
- `deploy/kubernetes/networkpolicy.yaml` — Restricts job Pods from accessing cloud metadata (`169.254.169.254/32`) and private RFC1918/link-local ranges while allowing DNS and external HTTPS.
- `deploy/kubernetes/deployment.yaml` — Hardened runner Deployment (`readOnlyRootFilesystem: true`, `runAsNonRoot: true`, `terminationGracePeriodSeconds: 600`).

#### Exact Required Kubernetes RBAC Permissions

The runner **never requires `cluster-admin`** or cluster-scoped roles. It requires only a namespace-scoped `Role` in its execution namespace:

| API Group | Resource | Verbs | Why Required |
| --- | --- | --- | --- |
| `""` (core) | `pods` | `create`, `get`, `list`, `watch`, `delete` | Create ephemeral job Pods, poll readiness, reap orphans, delete on finish/cancel |
| `""` (core) | `pods/exec` | `create`, `get` | Stream workspace tarballs and execute job steps & service healthchecks via WebSocket |
| `""` (core) | `pods/log` | `get` | Collect tail logs from service containers (`on_failure` / `always`) |
| `""` (core) | `secrets` | `create`, `get`, `list`, `delete` | Store per-job environment variables in a short-lived `Opaque` Secret and delete on cleanup |

```sh
kubectl apply -f deploy/kubernetes/namespace.yaml
kubectl apply -f deploy/kubernetes/rbac.yaml
kubectl apply -f deploy/kubernetes/networkpolicy.yaml
kubectl -n frg-ci create secret generic frg-runner-auth \
  --from-literal=token=fgr_YOUR_RUNNER_TOKEN
kubectl apply -f deploy/kubernetes/deployment.yaml
```

---

## Runner Protocol (v2)

Runners authenticate with `Authorization: Bearer fgr_...` (or exchange a registration token at `/api/v1/runner/register`). Every protocol response includes `X-FRG-Protocol-Version: 2`.

| Endpoint | Method | Purpose & Reliability Guarantees |
| --- | --- | --- |
| `/api/v1/runner/register` | `POST` | Exchanges single-use `{registration_token, name, labels?}` for `{name, scope, token}` (`201 Created`). |
| `/api/v1/runner/claim` | `POST` | Long-poll claim with `{protocol: 2, labels, features, version, wait, os, arch, executor, concurrency, max_memory, max_cpus}`. Rejects unsupported protocol versions with `426 Upgrade Required`. Returns `200 JobPayload` or `204 No Content`. |
| `/api/v1/runner/jobs/{id}/log?attempt=N&seq=M` | `POST` | Streams raw log bytes. Monotonic `seq` makes retries idempotent (duplicate chunks with `seq <= lastSeq` return `204` without duplicating log lines). Server applies defense-in-depth secret redaction. |
| `/api/v1/runner/jobs/{id}/heartbeat?attempt=N` | `POST` | Renews the job lease. Returns `{cancel: bool, draining: bool}`. Returns `409 Conflict` if the lease was lost or superseded by a newer attempt. |
| `/api/v1/runner/jobs/{id}/finish?attempt=N` | `POST` | Reports `{status, exit_code, failure_reason?}`. Idempotent: duplicate finish requests for an already-terminal attempt return `204 No Content`. |
| `/api/v1/runner/jobs/{id}/artifacts?attempt=N&name=...` | `POST` | Streams job artifact archive upload. |
| `/api/v1/runner/jobs/{id}/report?attempt=N` | `POST` | Uploads bounded test/coverage/security JSON summary. |
| `/api/v1/runner/jobs/{id}/release?attempt=N` | `POST` | Publishes the release of the job's tag (`release: true`) with `{packages: [{name, version}]}`, the generic packages it published. Idempotent. |

### Lease Expiration & Failure Recovery

- Active jobs hold a database-persisted lease (`heartbeat_at`). If a runner crashes or loses connectivity beyond `ci.stale_seconds`, the server's reaper expires the lease and marks the attempt failed/retriable according to the job's `retry:` policy.
- If a partitioned runner later reconnects and posts logs/heartbeats/finish for the stale attempt, the server rejects them with `409 Conflict` so stale workers cannot corrupt a newer attempt.
- The runner retries transient network errors (`5xx` / connection drops) with bounded exponential backoff; `?seq=M` prevents duplicate log entries and idempotent `finish` handles response drops after commit.

---

## Security Model & Trust Boundaries

### Secure Defaults

- **No host container socket by default:** `/var/run/docker.sock` is never mounted unless the operator explicitly configures `--docker-socket`, assigns an explicit repository allowlist, the job requests label `docker-socket`, **and** the run is **not** a fork pull request.
- **No privileged execution by default:** Job containers drop capabilities when configured (`cap_drop: [ALL]`), enforce `--pids-limit` (default `512`), and Kubernetes job Pods default to `allowPrivilegeEscalation: false`, `capabilities.drop: ["ALL"]`, `seccompProfile: RuntimeDefault`, and `automountServiceAccountToken: false`.
- **Clean host environment:** Job environment variables are passed via private `0600` `--env-file` / stdin / K8s `Secret` and are never added to the host `docker`/`podman` CLI environment or argv.

### Secret Protection

Secrets are scrubbed on **both** the runner and the forge server (defense in depth) before persistence:

- Raw values, individual lines of multi-line secrets, standard Base64, raw Base64, and URL-encoded variants (for secrets ≥ 6 bytes) are replaced with `***`.
- Secrets are never attached to service containers, never inlined in Kubernetes Pod manifests, and never returned in job metadata endpoints.
- Runner credentials can be loaded from `0600` token files (`--token-file` / `token_file`) and rotated immediately via API/CLI/UI.

### Untrusted Pull Request Boundaries

Pull requests (especially from forks or unprivileged contributors) are blocked by the server from accessing:

- **Protected secrets** (only delivered on protected branches/tags).
- **Protected runners** (never claim PR jobs).
- **Protected artifacts and trusted branch caches** (PR caches are isolated to PR trust scope and cannot poison default-branch caches).
- **Host Docker sockets and package publishing** (disabled for fork PRs).

### Shell Runner Limitations

> **Warning:** The `shell` executor executes commands directly as the runner's OS user with **no container, filesystem, PID, or network isolation**.

- Any user who can trigger a job on a `shell` runner can read files accessible to the runner user, inspect sibling workspaces, and persist processes on the host.
- FRG refuses to assign jobs to an instance-scoped `shell` runner unless an explicit repository allowlist (`runner repos <name> owner/repo` or `ci.runner_repos`) is configured (or the runner is explicitly project-scoped).
- Only use `shell` runners for trusted, private repositories on dedicated hosts. Use `podman`, `docker`, or `kubernetes` for multi-tenant or untrusted workloads.

---

## Performance Measurements

Measured with `go test -run=^$ -bench=. -benchmem -benchtime=500ms ./internal/runner/...` on a low-power 4-core Intel N150 (`linux/amd64`, Go 1.26):

| Benchmark | Time / op | Throughput | Memory / op | Allocs / op |
| --- | ---: | ---: | ---: | ---: |
| `BuildSecretMasks (10 secrets)` | 11.4 µs | — | 7.8 KiB | 66 |
| `BuildSecretMasks (50 secrets)` | 64.2 µs | — | 34.6 KiB | 272 |
| `RedactLogChunk (4 KiB, 10 secrets)` | 10.0 µs | 419.8 MB/s | 9.7 KiB | 2 |
| `RedactLogChunk (4 KiB, 50 secrets)` | 37.5 µs | 111.6 MB/s | 9.7 KiB | 2 |
| `K8sPodManifestBuild (init + 2 services)` | 9.3 µs | — | 12.2 KiB | 118 |

Because the Kubernetes executor is written in pure Go without `k8s.io/client-go` and runners use event-driven long-polling with throttled `last_seen` updates, idle server and runner overhead remains minimal on single-board computers such as the Raspberry Pi 5.
