# FRG Threat Model

This document defines FRG's security architecture, trust boundaries, assets, and realistic attack scenarios for an internet-exposed, multi-user Git hosting and CI/CD deployment that executes potentially hostile workloads.

## Operating assumptions

The control plane runs once per local data directory. Its OS account, Git installation,
server-installed hooks, database, encryption keys, identity providers and administrators
are trusted. Network clients, contributors, Git objects, package metadata, job output,
archive members, webhook destinations and files written by workloads are untrusted.
A site administrator can access repositories across organizations.

An attacker may operate a valid account, a revoked key, a narrowly scoped token or an
entire runner. They may submit concurrent operations and control a fork's pipeline,
dependencies and container image. Reviewers must check the pipeline and the exact code
it runs. Approval allows a run to start. It confers no additional trust on the job,
its artifacts or its cache.

A runner can see material delivered to its jobs and can lie about execution. Use
separate hosts, credentials and network policies for each trust level. A compromised
control plane, its local hooks or an administrator can bypass application controls.
The [review](security-review.md#remaining-risks) describes recovery and isolation limits.

## 1. High-Value Assets

| Asset | Confidentiality / Integrity Impact | Storage Location |
|---|---|---|
| Master encryption key (`secret.key` / `FRG_SECRET_KEY` / `secret_key_file`) | Decrypts all CI secrets, deployment environment secrets, mirror credentials, webhook secrets, package signing keys, and TOTP secrets | Local file (`0600`) or env var |
| SSH host private key (`ssh_host_ed25519`) | Prevents MITM impersonation of the SSH/Git server | `<data_dir>/ssh_host_ed25519` (`0600`) |
| SQLite control-plane DB (`frg.db`) | Accounts, org memberships, permissions, branch protections, token/session hashes, encrypted secrets, audit logs | `<data_dir>/frg.db` (`0600`/`0640`) |
| Bare Git repositories & wikis | Source code, commit history, refs, private repositories | `<data_dir>/repos/<owner>/<repo>.git` |
| Protected CI & environment secrets | Cloud credentials, signing keys, deployment tokens | Encrypted at rest with AES-256-GCM + AAD (`secretbox`) |
| Package signing keys (OpenPGP / RSA) | Supply-chain trust for APT/RPM/Alpine repositories | Encrypted at rest with AES-256-GCM + AAD |
| Runner bearer tokens (`fgr_`) & registration tokens (`fgrreg_`) | Authorize claiming jobs, receiving job secrets, uploading artifacts/caches/logs/reports | SHA-256 hashed in DB; plaintext on runner host (`0600`) |
| User credentials (PATs `fgp_`, web sessions `fgw_`, SSH keys, passkeys, TOTP) | Account access across API, Git, Web UI, SSH, TUI, and registries | Tokens/sessions SHA-256 hashed; TOTP AEAD-encrypted |
| Object storage (`local` or S3) | Package blobs, LFS objects, files in issues and comments, CI artifacts, shared CI caches | `<data_dir>/{packages,lfs,attachments,artifacts,caches}` or S3 bucket |

## 2. Trust Boundaries

```mermaid
flowchart TD
    Anon["Anonymous Internet Users"] -->|HTTP / SSH / Git| ControlPlane["FRG Control Plane (frg serve)"]
    AuthUser["Authenticated Users & Repo Contributors"] -->|Web UI / REST API / SSH / TUI / Git / Registries| ControlPlane
    OrgAdmin["Organization Administrators"] -->|Org & Repo Settings / Org Runners| ControlPlane
    SiteAdmin["Instance Administrators"] -->|Site Config / Users / Suspension / Audit / pprof| ControlPlane

    ControlPlane <-->|SQLite WAL| DB["Persistence Layer (frg.db)"]
    ControlPlane <-->|Local FS / SigV4 HTTPS| Storage["Storage Backends (Local / S3)"]
    ControlPlane -->|Outbound HTTPS/SSH/SMTP/LDAP/OIDC| Ext["External Integrations (OIDC, LDAP, Webhooks, Mirrors, SMTP)"]

    Runner["CI Runner Agent (frg runner)"] -->|HTTPS Bearer fgr_ / Job Protocol| ControlPlane
    Runner -->|Container / Pod Isolation| UntrustedJob["Untrusted CI Workloads (PRs, Fork PRs, Unprotected Branches)"]
    Runner -->|Dedicated Protected Runners| ProtectedJob["Protected CI Workloads (Protected Branches/Tags, Prod Deploys)"]
```

### Boundary Definitions

1. **Anonymous Users -> Control Plane**
   - Unauthenticated HTTP/SSH clients. When `anonymous_read: false` (recommended for private instances), zero repository or user metadata should be exposed except login/health endpoints. When `anonymous_read: true`, read-only access is strictly limited to public repositories, public packages, and public artifact/log views — never private repos, secrets, or write/compute amplification paths (e.g., keygen, unbounded decompression, login/OIDC DB floods).
2. **Authenticated Users -> Repository Contributors**
   - Authenticated users (SSH key, PAT, web session, passkey, OIDC, LDAP) have zero access to private repositories unless explicitly granted via ownership, org membership, or collaborator role. Suspended users must be rejected across every transport (SSH, HTTP, Git, LFS, API, Web UI, OIDC, LDAP, passkeys) and have all active sessions and PATs revoked immediately.
   - Access tokens (`fgp_`) enforce least-privilege scopes (`code`, `issues`, `ci`, `packages`, `admin`, `site-admin`, `*`) and optional repository patterns (`owner/repo`, `owner/*`). Tokens cannot mint or rotate tokens. The repository list also applies to what their pipelines do in other projects.
3. **Repository Contributors -> Organization Administrators**
   - Repository writers can push to unprotected branches, open/merge PRs (subject to branch protection), and trigger unprotected CI runs. They must NOT bypass branch protection (signed commits, required reviews, required checks), inject variables into protected manual runs, steal environment secrets, read private artifacts of sibling org repositories they cannot access, or escalate to org-wide settings/runners.
4. **Organization Administrators -> Instance Administrators**
   - Org owners manage org members, org repos, org secrets, org package quotas, and org-scoped runners. They must NOT access instance-wide runners, other organizations, site configuration, user suspension/deletion, global audit logs, or `/debug/pprof/*`.
   - Monitoring scrapers holding `metrics.token` are restricted strictly to `GET /metrics` (bounded, label-sanitized counters/gauges) and must NOT access `/debug/pprof/*`.
5. **Control Plane -> CI Runners**
   - Runners authenticate with scoped bearer tokens (`fgr_`, single-use `fgrreg_` registration). Runners are scoped to `instance`, `org`, or `repo`, and optionally marked `protected` and/or restricted to explicit repository allowlists (`runner_repos`, mandatory for `shell` and `docker-socket` runners).
   - A compromised runner must be treated as untrusted for any scope outside its assigned repos/org/instance and for any job not currently assigned to it (`ownJob` checks `runner_id`, `status == running`, and `attempt`).
6. **CI Runner Host -> Untrusted CI Workloads**
   - Operators must confine untrusted code (fork PRs, feature branches, dependencies and container images) inside ephemeral Docker/Podman containers or Kubernetes pods with `no-new-privileges`, capability drops (`--cap-drop=ALL`), PID/memory/CPU limits, and non-root execution where configured.
   - Host-side runner operations (checkout, artifact collection, cache extraction, report parsing, workspace sync) MUST treat every byte written into `/workspace` by the container (including `.git/config`, symlinks, archives, XML/JSON reports, and stdout) as hostile.
7. **Untrusted CI Workloads -> Protected CI Workloads**
   - Fork PRs from pushers without target write access require approval by a writer. All fork PRs require a non-protected container runner without a host socket, receive no CI secrets, never access private cross-project artifacts or triggers, use isolated cache scopes (`:fork-<pr>`), and cannot pin artifacts permanently with `expire_in: never`.
   - Protected secrets and persistent deployment environment secrets are gated by protected branch/tag status, non-PR execution, environment locks, wait timers, required approvers (with no self-approval), and post-decryption TOCTOU re-verification.
   - Protected runs require `protected: true` runners isolated from untrusted PR workloads.
8. **Control Plane -> External Integrations**
   - Outbound HTTP/Git/SSH traffic (webhooks, pull/push mirrors) crosses into untrusted remote endpoints and must enforce DNS-rebinding-resistant SSRF blocking (loopback, RFC1918, link-local, cloud metadata, CGNAT, IPv6-mapped IPv4, NAT64, 6to4, Teredo, disabled redirects, safe Git protocols, bounded output capture).
   - Optional OIDC and LDAP identity providers are external trust anchors: OIDC enforces discovery validation, PKCE (`S256`), browser-bound `state` cookies, `nonce`, strict asymmetric JWKS signature verification, `iss`/`aud`/`azp`/`exp`/`nbf`, `email_verified`, and FRG MFA enforcement; LDAP enforces RFC 4515 escaping, non-empty password binds, `baseObject` admin-group checks, and strict MFA/scope guards on HTTP Basic Auth fallback.
9. **Control Plane -> Storage Backends (Local FS / S3)**
   - Storage keys are validated against traversal/control characters; `LocalStore` confines reads/stats/deletes via `os.OpenRoot` (blocking symlinks) and `fsync`s writes; `S3Store` disables HTTP redirects, enforces response-header timeouts, signs requests with SigV4, and sanitizes upstream XML errors.

## 3. Realistic Attack Scenarios Evaluated

1. **Malicious Repository / Pull Request Targeting Runner Host (`V-01`, `V-07`, `V-09`, `V-12`, `V-16`):**
   - A malicious commit modifies `/workspace/.git/config` with `core.fsmonitor` and sets `artifacts: [{untracked: true}]` to trigger host-side `git ls-files` RCE -> **Mitigated** via isolated host-created `safeGitDir` with minimal clean config.
   - A malicious `.gitmodules` points to `http://169.254.169.254/...` or `file://` to perform runner-host SSRF during checkout -> **Mitigated** via `safeSubmodules` URL/IP validation and gating `git lfs pull` strictly on `repo.LFS`.
   - A malicious job outputs gigabytes of tar data in K8s `Fix()`, tampers with shared cache archives, or drops files into `.git/hooks/` via downloaded artifacts -> **Mitigated** via `limitedSyncBuf`, pre-rename SHA-256 verification, and `.git` rejection in `ValidWorkspacePath`/`localPath`.
2. **Low-Privilege Contributor Stealing Protected / Environment Secrets (`V-02`, `V-03`, `V-05`, `V-06`, `V-10`):**
   - Writer triggers manual run on `main` with `env: {BASH_ENV: ...}` -> **Mitigated** via restricted env blocklist + requiring `AccessAdmin` for manual `env` overrides on protected refs.
   - Writer defines `environment: {name: prod, action: stop}` to bypass lock/approvers and receive `prod` secrets -> **Mitigated** by enforcing lock, wait timer, and approvers on persistent environments regardless of `action`.
   - Collaborator on `org/public-tool` downloads artifacts from `org/private-core` -> **Mitigated** by removing same-owner blanket trust and checking actor `AccessRead` (and denying PR runs).
   - Contributor exploits base-branch push to hijack maintainer's `ActorID` in merge-result PR pipelines -> **Mitigated** by attributing merge-result runs to the PR head pusher/author and blocking cross-project triggers from all PR runs.
   - External template smuggles `secrets:` via `templates:` + `extends:` -> **Mitigated** in `Pipeline.bind()`.
3. **Authentication & Account Takeover Attacks:**
   - Attacker with stolen LDAP password bypasses FRG MFA via HTTP Basic Auth -> `POST /api/v1/user/ssh-keys` -> `ssh mfa reset` -> **Mitigated** by blocking LDAP Basic Auth when MFA is enabled and scoping LDAP Basic Auth to non-admin/non-full scopes.
   - Attacker forces victim into attacker's account via OIDC Login CSRF or bypasses FRG MFA via OIDC -> **Mitigated** via browser-bound `HttpOnly` state cookie and enforcing FRG MFA step on OIDC callbacks.
   - Attacker replays passkey assertion or resets MFA lockout across server restarts -> **Mitigated** by persisting `used_tickets` and `mfa_attempts` in SQLite.
4. **Malicious Package & Archive Uploads:**
   - Collaborator uploads `.deb` with duplicate `Package:` headers to hijack a sibling package under the org's PGP signature -> **Mitigated** by rejecting duplicate identity headers and validating RFC 822 field syntax.
   - Unauthorized user uploads `.deb`/`.apk` decompression bomb or 32M-entry `.rpm` header to exhaust disk/CPU/RAM -> **Mitigated** via pre-staging authorization (`CanStagePackageUpload`), `io.LimitReader` + `zstd` memory caps, and `maxRPMStringArray` bounds.
   - Crafted `.tar.gz` artifact with invalid-path skipped entry triggers server-side decompression bomb on browse -> **Mitigated** via stream-level `io.LimitReader` and pre-skip size accounting in `BrowseArtifact`/`OpenArtifactEntry`.
5. **Concurrent Push/Merge, `refs/replace/*` & Branch Protection Bypasses:**
   - Attacker pushes `refs/replace/*` to replace `.frg/ci.yaml` or commits on `main` to steal protected CI secrets, bypass `require_signed_commits`, or inject code into future merges -> **Mitigated** via `GIT_NO_REPLACE_OBJECTS=1`, `receive.hideRefs=refs/replace`, and unconditional `pre-receive` rejection of `refs/replace/*`, `refs/pull/*`, and `HEAD`.
   - Attacker opens a slow push before access revocation, suspension, or rule creation -> **Mitigated** by live SQLite re-evaluation of user suspension, repo mirror state, access level, and protection rules inside `frg hook pre-receive` right before refs move.
   - Attacker triggers a `manual` run on a PR head SHA to satisfy/override failed `pull_request` required checks or report policies, or uses multi-pusher/retargeted stacked PRs to bypass approvals -> **Mitigated** by filtering `PRStatus` checks strictly to `pull_request`/`push` runs, excluding all revision pushers (`AllPushers`), and dismissing approvals on stack retarget (`DismissPRApprovals`).
   - Two simultaneous `MergePR` requests land duplicate merge/squash commits, or unsigned merge/squash lands on a `RequireSigned` branch -> **Mitigated** via per-repo `mergeMu` lock, re-checking open state & `BaseSHA`, and refusing unsigned merge/squash on `RequireSigned` branches.
   - Concurrent push races `DeleteBranch`/`DeleteTag` or case-insensitive FS `MAIN` aliases `main` -> **Mitigated** via atomic `git update-ref -d <ref> <oldSHA>` and read-only `IsCaseInsensitiveDir` case-folding.
6. **Malicious Package, Backup & Runner-Host Attacks:**
   - Collaborator uses OCI `org.opencontainers.image.source` auto-linking to flip a pre-existing private org container package public -> **Mitigated** by restricting auto-link to brand-new packages with zero prior tags and requiring `AccessAdmin` on both package and target repo (or matching non-fork CI job).
   - Crafted `.rpm` triggers 64 GiB quadratic file-list expansion OOM or cross-package filename shadowing -> **Mitigated** by bounding reconstructed RPM path lengths/total bytes, rejecting hyphenated RPM versions / invalid APK versions, and blocking cross-package filename collisions even with `replace=true`.
   - Malicious backup archive uses `repos/../secret.key` or bare-repo `.git/config` `core.fsmonitor` to escape restore allowlist -> **Mitigated** via `storage.CleanKey` validation before allowlist checks, blocking `.git/hooks/` and `alternates`, and validating restored `.git/config` directives.
   - Malicious repo uses `.lfsconfig`, recursive `.gitmodules`, HTTP redirects, or same-host different-port URLs for runner-host SSRF -> **Mitigated** via `lfs.url` pinning, `safeLFSConfig`, `http.followRedirects=false`, full `scheme://host:port` origin matching, and level-by-level recursive submodule validation.
7. **Races Between People:**
   - The author of a pull request pushes while a reviewer approves or merges -> **Mitigated**: both name the commit that was shown, and another one is refused.
   - A push, a mirror sync or an edit that started earlier overwrites a newer decision (visibility, merged state) -> **Mitigated**: they write only the column they are about.
8. **Hiding Changes From Reviewers:**
   - A file with a huge line, or a strange name, disappears from the diff -> **Mitigated**: every changed file is listed, and marked if it isn't shown in full.
9. **Exhausting the Server or a Runner With Little Effort:**
   - Many stalled clones, archive listings or package index requests by one client -> **Mitigated** by slots of which one client gets at most half. Many clients together can still fill them: limit rates at the reverse proxy.
   - Oversized texts, diffs, package headers or git output -> **Mitigated** by limits on each.
   - A job swaps a file for a FIFO or prints without end while the runner collects its results -> **Mitigated** by non-blocking opens and bounded buffers.

## 4. Outside of This Model

- Whoever has the server's account, its data directory and its key can read and change everything. Audit entries don't protect against them.
- Whoever controls a runner gets the secrets of the jobs it is given.
- Weaknesses of git, the container runtime, the kernel, the identity provider and the browser.
- Floods of traffic that fill the network connection.

## Further reading

See the [OWASP CI/CD Security Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/CI_CD_Security_Cheat_Sheet.html)
for runner and pipeline isolation, [OWASP Session Management](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html)
for credential lifecycle, [OWASP SSRF Prevention](https://cheatsheetseries.owasp.org/cheatsheets/Server_Side_Request_Forgery_Prevention_Cheat_Sheet.html)
for outbound filtering and [OpenID Connect Core](https://openid.net/specs/openid-connect-core-1_0.html)
for identity token validation.
