# FRG Engineering Principles

## Project Vision

FRG is a lightweight, fully open-source, self-hosted DevOps platform combining:

- The simplicity and low resource consumption of Gitea.
- The CI/CD capabilities and flexibility of GitLab.
- The integrated developer experience of OneDev.
- The lightweight, distributed execution model of Drone and Woodpecker.
- First-class terminal, web, API, Git and Jujutsu workflows.

FRG is not a clone of any existing forge. Existing platforms are references for proven concepts, not architectural templates.

## Non-Negotiable Principles

- All self-hosted features must remain available without commercial licensing.
- No enterprise-only functionality or artificial feature restrictions.
- No mandatory external services.
- No mandatory cloud connectivity or telemetry.
- SQLite and local filesystem storage must remain viable defaults.
- Linux AMD64 and ARM64 must be first-class platforms.
- External infrastructure must be optional.
- The server must remain a lightweight control plane.
- Resource-intensive CI workloads must execute on runners.
- Business logic must be shared between the TUI, web UI and API.
- Authorization must be enforced at the service layer, not merely in frontend code.
- Features must be consistently available across supported interfaces where appropriate.
- Operational simplicity is a core product feature.

## Performance

Treat resource efficiency as a core product feature.

Avoid unnecessary background processes, polling, database queries, goroutines, allocations and filesystem operations.

Prefer:

- Event-driven architecture.
- Streaming I/O.
- Bounded concurrency.
- Lazy initialization.
- Efficient database queries.
- Predictable resource consumption.
- Minimal external dependencies.

Measure performance before and after significant changes.

Initial aspirational targets:

- Idle server memory consumption below 100 MB on a minimal installation.
- Startup time below two seconds on documented reference hardware.
- Negligible idle CPU consumption.
- No unbounded memory growth.
- Predictable resource consumption under concurrent workloads.
- Comfortable operation on a Raspberry Pi.

Do not claim these targets have been achieved without reproducible measurements.

## Development Workflow

Before implementing any feature:

1. Inspect the existing implementation, architecture, documentation and tests.
2. Identify existing functionality that can be reused or extended.
3. Identify security, performance and compatibility implications.
4. Implement the smallest coherent architectural change.
5. Add unit, integration and end-to-end tests as appropriate.
6. Update documentation and configuration examples.
7. Run relevant tests, linters and benchmarks.

Do not replace working subsystems unnecessarily.

Avoid premature abstraction, unnecessary dependencies and speculative architecture.

Maintain backward compatibility wherever practical.

Do not introduce placeholder implementations, fake functionality or silently ignored configuration options.

Prefer maintainable, idiomatic Go over clever implementations.

Every new feature must be evaluated against the project's resource efficiency, security and operational simplicity goals.

## Architecture

Maintain a clear separation between:

- Forge control plane.
- CI execution plane.
- Persistence layer.
- Storage layer.
- User interfaces.
- External integrations.

The TUI, web UI and API must not independently implement business logic.

Optional infrastructure must enhance scalability without becoming a requirement for basic installations.

A single-user installation must have access to the same functionality as a large multi-user installation. Infrastructure capacity, not licensing, determines scalability.

## Definition of Done

A feature is complete when:

- Its implementation is functional.
- Authorization is enforced.
- Error handling is complete.
- Relevant edge cases are covered.
- Resource consumption is bounded.
- Automated tests are present.
- Documentation is updated.
- Existing functionality continues to work.
- No unnecessary infrastructure requirements have been introduced.
