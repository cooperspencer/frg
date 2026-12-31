# FRG Secure Deployment Guide

This guide provides concrete production hardening recommendations for running FRG as an internet-exposed, multi-user Git hosting and CI/CD platform.

---

## 1. Network, TLS & Reverse Proxy

- **Always terminate TLS in front of FRG** (Caddy, Nginx, Traefik, Envoy, or Kubernetes Ingress) and set `http.public_url` to an `https://` URL. This enables:
  - `__Host-frg_session` and `__Host-frg_oidc_state` cookies with `Secure`, `HttpOnly`, and `SameSite=Lax`.
  - `Strict-Transport-Security` (HSTS) headers on Web UI responses.
  - WebAuthn/Passkey support.
- **Bind `http.listen` to loopback (`127.0.0.1:23232`)** when the reverse proxy runs on the same host, so FRG's plaintext HTTP listener is never exposed directly to the network.
- **Configure `http.trusted_proxies`** with the exact CIDR(s) of your reverse proxy (e.g., `["127.0.0.1/32"]` or your ingress subnet) so FRG extracts real client IPs from `X-Forwarded-For` for per-IP rate limiting (including IPv6 `/64` bucketing) and accurate `audit_logs.remote_ip` attribution, without trusting spoofed headers from untrusted peers.
- **Apply edge rate limiting** at your reverse proxy on `/-/login`, `/-/auth/oidc/*`, `/api/v1/runner/register`, and `/api/v1/search/code` in addition to FRG's built-in rate limiter.
- **Set proxy upload limits** (`client_max_body_size`) consistent with your configured `packages.max_blob_mb`, `lfs.max_object_mb`, `git.max_pack_mb`, and `ci.max_artifact_mb`.
- **Do not forward untrusted `Host` or `X-Forwarded-Proto` headers** from external clients; overwrite them at the TLS reverse proxy.

- **Cache public package feeds** (`/api/packages/*/debian/dists/`, `/rpm/…/repodata/`, `/alpine/…/APKINDEX.tar.gz`) at the proxy if many hosts use them, only for anonymous requests: frg builds and signs them for each request.
- **SSH limits are built in:** 512 connections, 32 per address, 10 sessions per connection, 2 minutes to authenticate. Add a firewall limit if the port is attacked.

## 2. Configuration & Secret Hygiene

- **Lock down defaults for private/multi-tenant instances:**
  ```yaml
  anonymous_read: false
  allow_first_admin: false
  allow_registration: false
  ssh:
    idle_timeout: 1800
  http:
    listen: "127.0.0.1:23232"
    public_url: "https://git.example.com"
    trusted_proxies: ["127.0.0.1/32"]
  git:
    max_pack_mb: 512
    timeout_seconds: 900
  audit:
    keep_days: 90
    max_rows: 100000
  web:
    enabled: true
  ci:
    allow_debug: false
    keep_log_days: 90
    keep_artifact_days: 30
    max_job_artifacts_mb: 512
    max_repo_artifacts_mb: 5120
    max_total_artifacts_mb: 51200
    max_repo_cache_mb: 2048
    max_total_cache_mb: 20480
  metrics:
    enabled: true
    token_file: /etc/frg/metrics.token # mode 0600, >= 16 random chars
  pprof:
    enabled: false # enable only temporarily during active incident diagnostics
  log:
    format: json
    level: info
  ```
- **Store master secret keys outside `data_dir`:** Provide `secret_key_file` (mode `0600`, >= 32 random bytes) or `FRG_SECRET_KEY` so database/data-directory backups do not bundle the decryption key alongside encrypted secrets.
- **Enforce strict filesystem permissions:**
  - `chmod 700 /var/lib/frg` (`data_dir`)
  - `chmod 600 /etc/frg/*.token /etc/frg/*.key /etc/frg/frg.yaml`
  - Review startup logs for any `security config:` warnings emitted by `Config.SecurityWarnings()`.
- **Avoid inline secrets in YAML:** Prefer `*_file` options (`secret_key_file`, `metrics.token_file`, `smtp.password_file`, `storage.s3.secret_key_file`, `auth.oidc[*].client_secret_file`, `auth.ldap.bind_password_file`, runner `--token-file`) or environment variables.

## 3. Authentication, OIDC, LDAP & Account Lifecycle

- **Provision the first admin locally** (`frg admin user create --admin <name> <ssh-pubkey>` or `initial_admin_keys`) rather than enabling `allow_first_admin: true`.
- **OIDC (optional):**
  - Always use an `https://` `issuer`.
  - Set `auto_register: false` unless you explicitly want any user in your IdP to auto-provision an FRG account.
  - Ensure your IdP sets accurate `email_verified` claims; FRG ignores email claims marked `email_verified: false`.
  - Encourage users (especially site/org admins) to enable WebAuthn passkeys or TOTP MFA in FRG (`/-/account/security`).
- **LDAP (optional):**
  - Always use `ldaps://` or `ldap://` with `starttls: true`, and keep `insecure_skip_verify: false`.
  - Users with FRG MFA enabled cannot use LDAP passwords over HTTP Basic Auth and must use scoped, expiring personal access tokens (`fgp_`) for Git HTTPS and API access.
- **Personal Access Tokens:**
  - Issue minimal scopes (`code:read`, `packages:write`, etc.), restrict tokens to specific repositories (`owner/repo`; this also limits what their pipelines reach in other projects), set explicit expirations (e.g., 30–90 days), and rotate periodically via `/-/account/tokens`.
- **Offboarding / Incident Response:**
  - Suspend compromised or departing accounts immediately (`/-/admin/users/<name>` or `POST /api/v1/users/{name}/suspend`), which revokes all active web sessions and PATs, ends SSH and debug sessions, and blocks SSH/HTTP/Git/LFS/OIDC/LDAP/passkey auth without destroying repositories.
  - Inspect `GET /api/v1/admin/audit-logs` and structured `"audit": true` JSON logs. Every entry has `by`, `action` (such as `repo.visibility`, `protection.remove`, `ssh_key.add`), `target`, `outcome`, `remote_ip` and `detail`. Behind a proxy the address is only right with `http.trusted_proxies`.
  - Send the log to another host: the `audit_logs` table is in the same database that an attacker with access to the server could change.

## 4. CI/CD Runner Isolation

- **Never run the `shell` executor for untrusted repositories or pull requests.** Reserve `shell` strictly for single-purpose trusted repositories via `ci.runner_repos`.
- **Separate protected runners from untrusted PR runners:**
  - Register dedicated `protected: true` runners with distinct labels (e.g., `prod`, `protected`) for protected branches/tags and production deployments.
  - Run untrusted PR workloads on ephemeral, unprivileged Docker/Podman or Kubernetes runners with strict egress filtering.
- **Docker / Podman runners:**
  - Drop all capabilities (`--cap-drop ALL`), enforce `--memory`, `--cpus`, and `--pids-limit`, and avoid mounting `/var/run/docker.sock` into job containers.
  - Run rootless Docker/Podman or isolate runner VMs per trust tier.
  - Set `TimeoutStopSec=660s` (systemd) or `stop_grace_period: 11m` (Docker Compose) so graceful runner drains (`drain_timeout: 10m`) finish cleanly without SIGKILL.
- **Kubernetes runners:**
  - Dedicate the `frg-ci` namespace exclusively to FRG CI workloads; apply `deploy/kubernetes/networkpolicy.yaml` (which blocks IPv4 & IPv6 cloud metadata, loopback, link-local, CGNAT, and RFC1918 egress).
  - Pin container images by digest or immutable release tag (never `:latest`), enable `run_as_non_root: true` in `runner.yaml` where job images support it, and keep `automount_service_account_token: false` on `frg-job`.
  - Keep `terminationGracePeriodSeconds: 660` above `drain_timeout: 10m`.
  - Size the runner's work directory (`emptyDir`, 8 GiB in `deploy/kubernetes/deployment.yaml`) for its checkouts plus 528 MiB per concurrent job: workspaces pass through it on their way back from the pod.
- **Runner credentials:** Always use `--token-file` (mode `0600`) or Kubernetes Secrets (`defaultMode: 0400`), never CLI `--token` flags visible in process listings. Rotate runner tokens periodically (`POST /api/v1/runners/{name}/rotate`).

## 5. Storage, Backups & Operational Readiness

- **S3 Object Storage (optional):**
  - Always use an `https://` endpoint with valid TLS certificates (`insecure_skip_verify: false`).
  - Scope IAM/bucket credentials to the single bucket and `prefix` used by FRG.
- **Health, Readiness & Metrics:**
  - Wire load-balancer / Kubernetes probes to `GET /healthz` (liveness) and `GET /readyz` (readiness, which checks DB read/write, local storage, hooks, S3 reachability, and flips to `503` immediately on shutdown).
  - Scrape `GET /metrics` with a dedicated `metrics.token`. Keep `pprof.enabled: false` in steady state; when enabled for debugging, `/debug/pprof/*` requires a site-admin token (`site-admin` scope) and refuses `metrics.token`.
- **Backups & Integrity Verification:**
  - Schedule regular online backups with `frg admin backup /var/backups/frg-$(date +%F).tar` (without `--with-keys`; back up `secret.key` and `ssh_host_ed25519` separately in a KMS/vault).
  - Regularly run `frg admin verify` (live storage/DB/git integrity) and test full `frg admin restore` drills into an isolated staging directory.
  - Restore only backups you trust: the database in one decides who is an admin. Files that a backup of frg never contains, and git settings that could run commands, are refused.
- **Dependency & Build Verification:**
  - Run `go test -race ./...`, `go vet ./...`, and `govulncheck ./...` in CI on every release.
