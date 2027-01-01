# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in FRG, please **do not** open a public GitHub issue, pull request, or discussion.

Instead, report it privately using one of the following channels:

1. **GitHub Security Advisories (preferred):** Use the repository's **Security -> Advisories -> Report a vulnerability** workflow to open a private security report directly with the maintainers.
2. **Direct maintainer contact:** If private advisories are unavailable, contact the project maintainers privately with the subject prefix `[FRG SECURITY]` and encrypt sensitive details when a maintainer PGP key is published.

Use a disposable local installation and synthetic accounts to reproduce the issue.
Do not test other tenants or share real credentials, private code, raw backups or CI logs.
If a credential may already be exposed, revoke it and preserve a redacted timeline with
the relevant audit event IDs, UTC times, job attempts and affected repositories.

### What to Include

Please include as much of the following as possible to help reproduce and triage the issue quickly:

- Affected FRG version or commit SHA (`frg --version`), deployment topology (reverse proxy, SQLite vs S3, runner executor: Docker/Podman/Kubernetes/Shell), and relevant configuration (with secrets redacted).
- Impact and affected trust boundary (e.g., anonymous -> authenticated, fork PR -> protected secret, container -> runner host).
- Minimal proof-of-concept steps, HTTP/SSH requests, or pipeline YAML that reproduce the issue.
- Any known workarounds or suggested remediations.

### Response & Disclosure Process

- **Acknowledgement:** Maintainers aim to acknowledge receipt within **3 business days**.
- **Triage & Severity Assessment:** Confirmed vulnerabilities are prioritized by exploitability and impact (Critical / High / Medium / Low) against FRG's [Threat Model](docs/security/threat-model.md).
- **Remediation & Regression Testing:** Fixes include automated regression tests (and fuzz targets where applicable) before release.
- **Coordinated Disclosure:** We coordinate disclosure timing with the reporter and publish an advisory with upgrade guidance and mitigations once a fix is released (default target: within 90 days of report, accelerated for actively exploited critical issues).

## Supported Versions

Security fixes are released on the latest minor release line and `main`. Operators running internet-exposed instances should track the latest release and review [Deployment Hardening](docs/security/deployment-hardening.md).

## Out-of-Scope / Deployment Responsibility

Operators control the following deployment choices. Please report any failure of FRG to enforce its documented restrictions, including a fork PR reaching a shell runner or a protected job reaching an ordinary runner.

- Running the `shell` CI executor with untrusted repositories or pull requests (the `shell` executor provides no OS/container isolation and is restricted to explicitly allowlisted trusted repositories).
- Mounting `/var/run/docker.sock` into untrusted job containers (Docker socket access is equivalent to host root).
- Exposing FRG over plaintext HTTP without a TLS-terminating reverse proxy.
- Leaving `data_dir` or secret/token files readable by other local OS users.
