# FRG Artifacts, Dependency Caches & Object Storage

FRG provides first-class CI artifact management and shared dependency caching out of the box with local filesystem storage, plus an optional S3-compatible object storage backend (MinIO, AWS S3, OCI Object Storage, Cloudflare R2, Ceph RGW).

Pipeline authors never need to install S3/MinIO clients, manage storage credentials, or write manual upload scripts inside jobs — storage configuration belongs solely to the forge server and runner infrastructure.

## Artifacts vs. Dependency Caches

| | Artifacts | Dependency Caches |
|---|---|---|
| **Purpose** | Reliable, reproducible pipeline outputs (binaries, packages, reports, logs) | Optional performance optimization for downloaded dependencies & incremental build outputs |
| **Immutability** | Immutable once published; verified end-to-end with SHA-256 | Mutable / replaceable by key; evicted via LRU when quotas are reached |
| **Failure semantics** | Missing required artifact fails the dependent job before steps run | Cache misses or transient cache errors **never** fail an otherwise valid job |
| **Visibility & UI** | Browsable & downloadable via Web UI, TUI, REST API, SSH CLI, and downstream jobs | Scoped strictly to CI trust boundaries; inspectable and purgeable via Web UI, TUI, REST API, and SSH CLI |

---

## CI Artifacts

### Declaring Artifacts

A job's `artifacts:` field accepts three forms:

1. **Legacy path list** (backward compatible): `artifacts: [dist/app, coverage.out]`
2. **Single structured artifact object**:
   ```yaml
   artifacts:
     name: build-${{ matrix.os }}-${{ matrix.arch }}
     paths:
       - dist/**
     exclude:
       - "**/*.debug"
       - dist/tmp/**
     when: on_success      # on_success (default) | on_failure | always
     expire_in: 14d        # 30m, 12h, 7d, 2w, never
     compression: zstd     # gzip (default) | zstd
     untracked: false      # include git-untracked files
   ```
3. **Multiple named artifacts per job**:
   ```yaml
   artifacts:
     - name: binaries
       paths: [bin/**]
       exclude: ["bin/*.test"]
       when: on_success
       expire_in: 30d
       compression: zstd
     - name: diagnostics
       paths: [logs/**, tmp/core.*]
       when: on_failure
       expire_in: 7d
   ```

Structured artifacts support `${{ matrix.* }}` interpolation, recursive `**` globs, exclusions, `zstd` or `gzip` streaming compression, bounded parallel uploads (up to 3 concurrent streams per job), and end-to-end SHA-256 integrity verification.

### Artifact Dependencies (Same-Run, Cross-Pipeline & Cross-Project)

- **Automatic transfer via `needs:`**:
  ```yaml
  needs:
    - job: build
      artifacts: true
      path: dist-in     # optional workspace subdirectory
  ```
- **Job/default automatic transfer**: set `auto_artifacts: true` on a job or under `defaults:` to automatically pull available artifacts from every job listed in `needs:`.
- **Explicit `download:`** (same-run, cross-pipeline, or authorized cross-project):
  ```yaml
  download:
    - job: build
      artifacts: [binaries.tar.zst]
      matrix: { arch: arm64 }
      path: artifacts/arm64
    - ref: main
      pipeline: ci
      job: build-assets
      artifacts: [assets.tar.zst]
      path: static
    - project: acme/shared-sdk
      ref: main
      job: package
      artifacts: [sdk.tar.zst]
      path: vendor/sdk
      optional: true
  ```

### Expiration, Preservation & Quotas

- Expiration is governed by the shortest applicable limit among server `ci.keep_artifact_days`, repository `keep_artifact_days`, and per-artifact `expire_in` (unless `expire_in: never` or explicitly pinned via **Keep**).
- Artifacts of the latest successful runs are preserved automatically, and individual artifacts can be pinned (`kept`) or deleted through Web UI, TUI (`k`/`d`), REST API (`POST .../artifacts/{id}/keep`, `DELETE .../artifacts/{id}`), and SSH CLI (`ci artifact-keep`, `ci artifact-delete`).
- Quotas are enforced at four levels:
  - Single artifact: `ci.max_artifact_mb` (default 256 MB)
  - Per job: `ci.max_job_artifacts_mb`
  - Per repository: `ci.max_repo_artifacts_mb` (and optional per-repo `max_artifact_bytes`)
  - Server-wide: `ci.max_total_artifacts_mb` (tracked in O(1) without storage scans)

---

## Dependency Caching

Jobs can declare a single `cache:` object or a list of up to 4 cache definitions:

```yaml
cache:
  key: go-mod-${{ runner.os }}-${{ runner.arch }}
  files:
    - "**/go.sum"
  restore_keys:          # fallback_keys is an accepted alias
    - go-mod-${{ runner.os }}-${{ runner.arch }}-
  paths:
    - .cache/gomod
    - .cache/gobuild
  policy: pull-push      # pull-push (default) | pull | push
  when: on_success       # on_success (default) | on_failure | always
  expire_in: 14d         # capped by server ci.cache_ttl_days
  compression: zstd      # zstd (default) | gzip
```

### Shared + Local Dual-Tier Caching & Trust Boundaries

- **Fast local + shared remote tiers**: Runners check their local LRU cache for an exact primary key hit first (zero network latency), then query FRG's shared server cache (`GET /api/v1/runner/jobs/{id}/cache`, backed by local FS or S3) so ephemeral and distributed runner pools share caches transparently.
- **Architecture isolation**: Every cache entry is automatically scoped by `GOOS/GOARCH` (`linux/amd64`, `linux/arm64`, etc.) so multi-architecture runner fleets never corrupt each other's build caches.
- **Cache poisoning prevention**: The server assigns opaque, non-reusable per-repository scope tokens split into three strict trust boundaries:
  1. `<repo>:protected` — protected branches & tags only
  2. `<repo>:unprotected` — unprotected branches & same-repo pull requests
  3. `<repo>:fork-<pr>` — isolated per fork pull request (cannot read or poison target repository caches)
- **Concurrency-safe publication**: Concurrent uploads for the same key write to distinct object keys before atomically updating metadata and deleting the superseded object.
- **Invalidation & purging**: Purging a repository's caches (Web UI Settings, TUI `C`, `DELETE /api/v1/repos/{owner}/{repo}/caches`, or `ssh host ci cache-purge owner/repo`) deletes all shared cache objects **and** rotates the repository's scope token so runner-local caches are invalidated immediately too.

---

## Storage Backends (Local Filesystem & Optional S3)

Local filesystem storage under `data_dir` is the default (`storage.backend: local`) and requires zero external services.

When `storage.backend: s3` is configured, FRG uses its built-in pure-Go AWS SigV4 streaming client (with bounded-memory multipart upload and automatic abort on failure) to store:
- CI artifacts
- Shared CI dependency caches
- Git LFS objects
- Files in issues, pull requests and comments
- Package & container registry blobs

Bare Git repositories and the SQLite database remain on local disk for low-latency POSIX/ACID access.

### MinIO Example (`frg.yaml`)

```yaml
storage:
  backend: s3
  s3:
    endpoint: "http://127.0.0.1:9000"
    region: "us-east-1"
    bucket: "frg-objects"
    prefix: "prod"
    access_key: "frg-minio"
    secret_key_file: /etc/frg/s3.secret
    path_style: true
    part_size_mb: 16
```

### AWS S3 Example (`frg.yaml`)

```yaml
storage:
  backend: s3
  s3:
    endpoint: "https://s3.eu-central-1.amazonaws.com"
    region: "eu-central-1"
    bucket: "my-frg-storage"
    access_key: "AKIA..."
    secret_key_file: /etc/frg/aws-s3.secret
    path_style: false
    part_size_mb: 32
```

### OCI Object Storage (S3 Compatibility API) Example (`frg.yaml`)

```yaml
storage:
  backend: s3
  s3:
    endpoint: "https://<namespace>.compat.objectstorage.eu-frankfurt-1.oraclecloud.com"
    region: "eu-frankfurt-1"
    bucket: "frg-oci-bucket"
    access_key: "<oci-customer-secret-access-key>"
    secret_key_file: /etc/frg/oci-s3.secret
    path_style: true
    part_size_mb: 16
```

### CI Storage & Cache Server Settings (`frg.yaml`)

```yaml
ci:
  max_artifact_mb: 256
  max_job_artifacts_mb: 1024
  max_repo_artifacts_mb: 10240
  max_total_artifacts_mb: 0       # 0 = unlimited instance total
  keep_artifact_days: 180
  cache_enabled: true             # server-backed shared dependency caches
  max_cache_entry_mb: 256         # runners have their own limit: --cache-max-entry-mb
  max_repo_cache_mb: 2048
  max_total_cache_mb: 0           # 0 = unlimited instance total
  cache_ttl_days: 14
```

---

## Security & Performance Guarantees

- **Archive & path safety**: All workspace reads, cache restores, and artifact extractions are confined inside `os.OpenRoot(ws)` with strict path validation; symlinks, hardlinks, device nodes, absolute paths, and `..` traversals are rejected; `O_EXCL` prevents overwriting checkout files; archive decompression enforces entry-count and unpacked-byte limits plus full gzip/zstd trailer verification.
- **Immutability & atomic visibility**: Artifacts and caches stream to temporary staging files/multipart uploads, verify SHA-256 and quotas, and only become visible upon atomic commit; interrupted uploads are aborted and cleaned up.
- **Authorization**: Private repository and protected-branch artifacts are enforced at the service layer (`internal/forge`); fork pull requests can never access private cross-project artifacts, protected pipeline outputs, or repository caches.

---

## Realistic Pipeline Examples

### Go Project (Module & Build Cache + Binary Artifacts + Failure Logs)

```yaml
version: 1
name: go-ci
stages: [test, build]

jobs:
  test:
    stage: test
    image: golang:1.26
    env:
      GOMODCACHE: .cache/gomod
      GOCACHE: .cache/gobuild
    cache:
      - key: go-mod-${{ runner.os }}-${{ runner.arch }}
        files: ["**/go.sum"]
        restore_keys: ["go-mod-${{ runner.os }}-${{ runner.arch }}-"]
        paths: [".cache/gomod"]
        policy: pull-push
        compression: zstd
      - key: go-build-${{ runner.os }}-${{ runner.arch }}
        files: ["go.sum"]
        restore_keys: ["go-build-${{ runner.os }}-${{ runner.arch }}-"]
        paths: [".cache/gobuild"]
        policy: pull-push
    steps:
      - mkdir -p reports
      - go test -race -coverprofile=reports/coverage.out ./...
    artifacts:
      - name: coverage
        paths: ["reports/coverage.out"]
        when: always
        expire_in: 14d

  build:
    stage: build
    image: golang:1.26
    env:
      GOMODCACHE: .cache/gomod
      GOCACHE: .cache/gobuild
    cache:
      key: go-mod-${{ runner.os }}-${{ runner.arch }}
      files: ["**/go.sum"]
      paths: [".cache/gomod"]
      policy: pull
    steps:
      - mkdir -p dist
      - go build -o dist/server ./cmd/server
    artifacts:
      name: server-binary
      paths: ["dist/**"]
      exclude: ["**/*.debug"]
      when: on_success
      expire_in: 30d
      compression: zstd
```

### Rust Project (Cargo Registry + Incremental Target Cache)

```yaml
version: 1
name: rust-ci
stages: [check, release]

jobs:
  check:
    stage: check
    image: rust:1.85
    env:
      CARGO_HOME: .cache/cargo
      CARGO_TARGET_DIR: target
    cache:
      key: cargo-${{ runner.os }}-${{ runner.arch }}
      files: ["Cargo.lock"]
      fallback_keys: ["cargo-${{ runner.os }}-${{ runner.arch }}-"]
      paths: [".cache/cargo", "target"]
      policy: pull-push
      expire_in: 14d
      compression: zstd
    steps:
      - cargo test --locked
      - cargo build --release --locked
    artifacts:
      - name: rust-release
        paths: ["target/release/myapp"]
        when: on_success
        expire_in: 30d
        compression: zstd
      - name: rust-test-logs
        paths: ["target/nextest/**"]
        when: on_failure
        expire_in: 7d

  package:
    stage: release
    image: alpine:3.20
    needs:
      - job: check
        artifacts: true
        path: dist
    steps:
      - ls -la dist/target/release/myapp
```

### Node.js Project (npm Cache + Dist Bundle + Test Artifacts)

```yaml
version: 1
name: node-ci
stages: [build, verify]

jobs:
  build:
    stage: build
    image: node:22-alpine
    env:
      npm_config_cache: .cache/npm
    cache:
      key: npm-${{ runner.os }}-${{ runner.arch }}
      files: ["package-lock.json"]
      restore_keys: ["npm-${{ runner.os }}-${{ runner.arch }}-"]
      paths: [".cache/npm"]
      policy: pull-push
      compression: zstd
    steps:
      - npm ci
      - npm run build
    artifacts:
      name: web-dist
      paths: ["dist/**"]
      exclude: ["dist/**/*.map", "dist/tmp/**"]
      when: on_success
      expire_in: 14d
      compression: zstd

  e2e:
    stage: verify
    image: node:22-alpine
    needs:
      - job: build
        artifacts: true
        path: built
    cache:
      key: npm-${{ runner.os }}-${{ runner.arch }}
      files: ["package-lock.json"]
      paths: [".cache/npm"]
      policy: pull
    steps:
      - ls -la built/dist
```

### Multi-Architecture Build (`linux/amd64` + `linux/arm64`)

```yaml
version: 1
name: multiarch-release
stages: [compile, bundle]

jobs:
  compile:
    stage: compile
    image: golang:1.26
    matrix:
      arch: [amd64, arm64]
    runs-on: ["linux", "${{ matrix.arch }}"]
    env:
      GOMODCACHE: .cache/gomod
      GOCACHE: .cache/gobuild
    cache:
      key: go-${{ matrix.arch }}-${{ runner.os }}-${{ runner.arch }}
      files: ["go.sum"]
      restore_keys: ["go-${{ matrix.arch }}-${{ runner.os }}-${{ runner.arch }}-"]
      paths: [".cache/gomod", ".cache/gobuild"]
      policy: pull-push
      compression: zstd
    steps:
      - mkdir -p dist/${{ matrix.arch }}
      - go build -o dist/${{ matrix.arch }}/app ./cmd/app
    artifacts:
      name: app-linux-${{ matrix.arch }}
      paths: ["dist/${{ matrix.arch }}/**"]
      when: on_success
      expire_in: 90d
      compression: zstd

  bundle:
    stage: bundle
    image: alpine:3.20
    needs: [compile]
    download:
      - job: compile
        matrix: { arch: amd64 }
        path: release
      - job: compile
        matrix: { arch: arm64 }
        path: release
    steps:
      - sha256sum release/dist/amd64/app release/dist/arm64/app > release/SHA256SUMS
    artifacts:
      name: release-checksums
      paths: ["release/SHA256SUMS"]
      expire_in: never
```

---

## Interface Parity

| Operation | SSH CLI | REST API | Web UI | TUI |
|---|---|---|---|---|
| Download artifact | `ci artifact owner/repo <id>` | `GET .../artifacts/{id}` | Run page download link | Artifacts subpage (`a`) |
| Latest artifact by ref/job | — | `GET .../ci/artifacts/latest/{job}/{name}?ref=` | — | — |
| Browse archive files | `ci artifact-files owner/repo <id> [path]` | `GET .../artifacts/{id}/files`, `.../files/{path...}` | `Files` button on Run page | `Enter`/`b` on Artifacts subpage |
| Preserve (keep/unkeep) artifact | `ci artifact-keep owner/repo <id> [--unkeep]` | `POST .../artifacts/{id}/keep` | `Keep`/`Unkeep` button on Run page | `k` on Artifacts subpage |
| Delete artifact | `ci artifact-delete owner/repo <id>` | `DELETE .../artifacts/{id}` | `Delete` button on Run page | `d` on Artifacts subpage |
| List shared caches & usage | `ci caches owner/repo` | `GET .../caches` | Settings → General | Settings tab |
| Delete a cache entry | `ci cache-delete owner/repo <id>` | `DELETE .../caches/{id}` | Settings → General (`Delete`) | `d` on Settings tab |
| Purge all repo caches & rotate scope | `ci cache-purge owner/repo` | `DELETE .../caches` | Settings → General (`Purge all caches`) | `C` on Settings tab |
