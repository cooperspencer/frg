# FRG Secure Deployment Guide

This guide provides concrete production hardening recommendations for running FRG as an internet-exposed, multi-user Git hosting and CI/CD platform.

---

## Upgrade checklist

1. Drain jobs, stop writers and take a verified backup. Keep the matching encryption and SSH keys
   separately. Rehearse the upgrade and restore on an isolated copy. A schema upgrade changes
   credential validity. Restoring an older backup can revive revoked credentials.
2. Run one FRG server per local SQLite data directory. Start the new binary with the data owner
   account. A missing migration record or newer schema stops startup. Investigate with a copy,
   preserve the pre-migration snapshot and avoid hand-editing `schema_migrations`. For rollback
   restore the matching pre-upgrade data, keys and binary together.
3. Schema 55 removes codes and sessions bound to downgraded SSH keys. It expires previously
   unlimited personal tokens 90 days after upgrade and caps distant expiries at one year.
   Inventory tokens in Account → Tokens. Issue replacements with narrow scopes and repository
   filters. Rotation keeps the expiry. Plan for new credentials whenever site admin status changes.
4. Native `http.listen` and Compose's host publication (`FRG_HTTP_BIND`) now default to
   loopback. Check proxy connectivity and set `http.public_url` to the external HTTPS URL
   before enabling the web UI or OIDC outside loopback.
   Anonymous repository and package reads now require `anonymous_read: true`. OIDC and LDAP
   account creation both require explicit `auto_register: true`. Verify exact issuer strings,
   including trailing slashes. Use TLS outside loopback and keep a local recovery admin.
   FRG rejects external logins when administrator group synchronization fails. Removing
   an identity at the provider alone does not revoke local credentials. Suspend the FRG account too.
5. Upgrade runners alongside the server. Provide a separate protected runner for protected refs
   and an unprotected container pool for fork PRs. Verify an approved fork receives no CI secrets
   and a protected job stays queued when only ordinary runners are online. Check the actual
   isolation, network rules and resource limits on each host. Labels and executor metadata come
   from the runner. They cannot establish that the host is trustworthy.
6. Confirm both Git receive hooks can execute on the data volume and the installation path is
   writable only by trusted operators. Native Git clients must use SSH or smart HTTP.
   Check `/readyz`, a push to a test repository and a denied protected update before routing traffic.
7. Scrape `frg_audit_write_failures_total` and alert on increases. `frg_draining` is 1 during
   shutdown while scrapes can still reach the listener. Route on `/readyz` and allow time for
   in-flight requests and background work to finish. Limit slow requests, response duration,
   open connections and per-client throughput at the proxy. Use OS limits for Git processes.

## 1. Network, TLS & Reverse Proxy

- **Always terminate TLS in front of FRG** (Caddy, Nginx, Traefik, Envoy, or Kubernetes Ingress) and set `http.public_url` to an `https://` URL. This enables:
  - `__Host-frg_session` and `__Host-frg_oidc_state` cookies with `Secure`, `HttpOnly`, and `SameSite=Lax`.
  - `Strict-Transport-Security` (HSTS) headers on Web UI responses.
  - WebAuthn/Passkey support.
- **Bind `http.listen` to loopback (`127.0.0.1:23232`)** when the reverse proxy runs on the same host, so FRG's plaintext HTTP listener is never exposed directly to the network.
- **Configure `http.trusted_proxies`** with the exact CIDR(s) of your reverse proxy (e.g., `["127.0.0.1/32"]` or your ingress subnet) so FRG extracts real client IPs from `X-Forwarded-For` for per-IP rate limiting (including IPv6 `/64` bucketing) and accurate `audit_logs.remote_ip` attribution, without trusting spoofed headers from untrusted peers.
- **Apply edge rate limiting** at your reverse proxy on `/-/login`, `/-/auth/oidc/*`, `/api/v1/runner/register`, and `/api/v1/search/code` in addition to FRG's built-in rate limiter.
- **SSH logins** are limited by address: clients can offer 30 keys at once, and one more every two seconds. A login with a registered key gives back what its connection used, so only keys that don't lead to an account count. People behind one address share the limit.
- **Set proxy upload limits** (`client_max_body_size`) consistent with your configured `packages.max_blob_mb`, `lfs.max_object_mb`, `attachments.max_file_mb`, `git.max_pack_mb`, and `ci.max_artifact_mb`.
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
- **Avoid inline secrets in YAML:** Prefer `*_file` options (`secret_key_file`, `metrics.token_file`, `healthchecks.ping_url_file`, `smtp.password_file`, `storage.s3.secret_key_file`, `auth.oidc[*].client_secret_file`, `auth.ldap.bind_password_file`, runner `--token-file`) or environment variables.

## 3. Authentication, OIDC, LDAP & Account Lifecycle

- **Provision the first admin locally** (`frg admin user create --admin <name> <ssh-pubkey>` or `initial_admin_keys`) rather than enabling `allow_first_admin: true`.
- **OIDC (optional):**
  - Always use an `https://` `issuer`.
  - Set `auto_register: false` unless you explicitly want any user in your IdP to auto-provision an FRG account.
  - Ensure your IdP sets accurate `email_verified` claims; FRG imports the address only for a boolean `email_verified: true`. Never reuse a provider name for another issuer.
  - Encourage users (especially site/org admins) to enable WebAuthn passkeys or TOTP MFA in FRG (`/-/account/security`).
- **LDAP (optional):**
  - Always use `ldaps://` or `ldap://` with `starttls: true`, and keep `insecure_skip_verify: false`.
  - Users with FRG MFA enabled cannot use LDAP passwords over HTTP Basic Auth and must use scoped, expiring personal access tokens (`fgp_`) for Git HTTPS and API access.
- **Personal Access Tokens:**
  - Issue minimal scopes (`code:read`, `packages:write`, etc.), restrict tokens to specific repositories (`owner/repo`; this also limits what their pipelines reach in other projects), set explicit expirations (e.g., 30–90 days), and rotate periodically via `/-/account/tokens`.
- **Offboarding / Incident Response:**
  - Suspend compromised or departing accounts immediately (`/-/admin/users/<name>` or `POST /api/v1/users/{name}/suspend`), which revokes all active web sessions and PATs, ends SSH and debug sessions, and blocks SSH/HTTP/Git/LFS/OIDC/LDAP/passkey auth without destroying repositories.
  - Inspect `GET /api/v1/admin/audit-logs` and structured `"audit": true` JSON logs. Structured fields include `by`, `action` (such as `repo.visibility`, `protection.remove`, `ssh_key.add`), `target`, `outcome`, `remote_ip` and `detail`. Behind a proxy the address is only right with `http.trusted_proxies`.
  - Forward the structured log to a separate host. The server can modify its local audit database.
    During repeated `rate limited` denials, FRG keeps emitting structured events and updating
    counters. It samples SQLite writes at roughly one per minute per action and source IP
    (IPv6 /64). The limiter has bounded memory and resets on process restart.

## 4. CI/CD Runner Isolation

- **Never run the `shell` executor for untrusted repositories or pull requests.** Reserve `shell` strictly for single-purpose trusted repositories via `ci.runner_repos`.
- **Separate protected runners from untrusted PR runners:**
  - Register dedicated `protected: true` runners with distinct labels (e.g., `prod`, `protected`) for protected branches/tags and production deployments.
  - Run untrusted PR workloads on disposable, unprivileged Docker/Podman or Kubernetes runners. Deny access to host sockets, metadata, internal networks and privileged service accounts. Limit CPU, memory, processes, work volume size and runtime. Keep protected caches, credentials and networks separate.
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
  - Set `healthchecks.ping_url_file` to be alerted by Healthchecks.io, or your own instance of it, when the server is down or not ready. This is the only monitoring here that sends requests out; they carry the generic reason of `/readyz` at most.
- **Backups & Integrity Verification:**
  - Schedule regular online backups with `frg admin backup /var/backups/frg-$(date +%F).tar` (without `--with-keys`; back up `secret.key` and `ssh_host_ed25519` separately in a KMS/vault).
  - Regularly run `frg admin verify` (live storage/DB/git integrity) and test full `frg admin restore` drills into an isolated staging directory.
  - Restore only backups you trust: the database in one decides who is an admin. Files that a backup of frg never contains, and git settings that could run commands, are refused.
- **Dependency & Build Verification:**
  - Run `go test -race ./...`, `go vet ./...`, and `govulncheck ./...` in CI on every release.
