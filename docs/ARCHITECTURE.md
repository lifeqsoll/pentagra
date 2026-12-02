# PENTAGRA Architecture

PENTAGRA is a local Go application invoked as `penta`. It combines a Cobra CLI, Bubble Tea terminal workflow, scope and profile engines, Tool Manager, scanner scheduler, report normalizer, SQLite persistence, and an embedded browser dashboard.

## Scan flow

Every `penta scan` profile uses the planner and orchestrator. Module catalog status, adapter availability, and required external-tool installation status are reported separately by `penta modules list`. A missing adapter fails preflight before opening SQLite. See [Current Execution Coverage](CAPABILITIES.md) for adapter behavior and limits.

1. Parse and canonicalize targets.
2. Load the explicit authorization scope and selected profile, modules, preset, ports, and limits.
3. Authorize each planned operation against target, exclusions, action, category, method, port, time window, rate, concurrency, and host budget.
4. Execute independent tasks with bounded workers, cancellation, deadlines, output limits, and a 25,000-task plan ceiling. The scheduler's scan-wide and per-module rate gates also pace adapter follow-up requests, not only task starts.
5. Resolve external executables through the Tool Manager, prefer structured output, and keep skip, timeout, parse, launch, and exit failures visible per module.
6. Normalize assets, services, findings, evidence, and relations with provenance and confidence.
7. Persist each completed task and the current report snapshot immediately in SQLite. Resume revalidates every pending task against the current scope: a renewed grant can clear denial inherited only from an expired saved scope, while removed targets and ports stay denied. Stable identifiers are upserted; deleting a dashboard note cannot be undone by a late update request.
8. Render a JSON report or write a private workspace-local report. `penta compare` opens SQLite read-only and produces a stable entity/evidence diff between saved reports.

## Main packages

- `internal/target` parses domains, URLs, IP addresses, CIDRs, and local targets.
- `internal/scope` validates policy documents and authorizes each planned operation.
- `internal/modules` and `internal/profiles` load strict embedded YAML registries.
- `internal/scanner` builds bounded plans, schedules dependency-aware tasks, applies shared scan and module request-rate gates, and checkpoints completed task results as they arrive. A module dependency is a required execution prerequisite; independent adapters must not declare one just to share a target or repeat metadata collection.
- `internal/scanner/adapters` contains structured DNS and DNSSEC, email/DKIM, opt-in bounded AXFR, HTTP, Nmap, Nuclei, MongoDB, MySQL/MariaDB, PostgreSQL, service API, Proxy/VPN, TLS, and local inventory adapters. DNSSEC results retain resolver assertions rather than claiming independent chain validation. AXFR stores aggregate counts only. The service API adapter performs fixed scoped GET checks against Elasticsearch/OpenSearch, Docker Engine, and Kubernetes endpoints and stores normalized metadata only.
- `internal/scanner/process` resolves registered executables through the Tool Manager and runs argument vectors with bounded output, contexts, timeouts, and sanitized statuses.
- `internal/audit` implements PostgreSQL protocol/catalog checks, allowlisted local Linux inventory, bounded Docker/Podman configuration metadata collection, and offline Kubernetes manifest checks. PostgreSQL follow-up probes consume the scheduler's shared rate gates. The MySQL/MariaDB adapter performs its bounded protocol exchange directly and does not issue SQL. The MongoDB adapter uses the pinned official BSON package for bounded OP_MSG encoding and parsing; it reads no collections or documents.
- `internal/report` validates and serializes evidence-backed findings and graph relations, and compares normalized report entities plus effective scan targets, modules, ports, task selections, and scope exclusions.
- `internal/storage` owns SQLite migrations, scan checkpoints, graph reads and upserts, dashboard notes, note history, and attachments; report comparison uses a separate read-only database opener and does not run migrations.
- `internal/dashboard` serves the loopback API, authentication bootstrap, export handlers, and embedded web assets. Note autosaves are flushed before switching notes, stale save responses cannot replace the current editor selection, and updates cannot recreate notes deleted concurrently.
- `internal/netutil` closes active protocol sockets when their operation context is cancelled so blocked reads stop promptly.
- `internal/security` redacts sensitive values before persistence and user-visible output.
- `internal/tools` maintains the embedded tool catalog, platform checks, versions, and explicitly requested workspace-local installs.

## Future executable-plugin boundary

PENTAGRA does not currently load executable plugins. Any future manifest must declare a schema version, plugin ID/version, a Tool Manager tool ID (never an arbitrary executable path), supported target kinds, requested scope categories/methods, input/output schemas, and resource limits. The host must verify a trusted signature before launch, run the process in an isolated environment, enforce scope, deadline, cancellation, CPU/memory/output bounds, validate structured output before normalization, redact secrets, and preserve explicit failure statuses. Plugin enablement remains blocked until isolation and signature verification have platform-specific tests; this is an acceptance contract, not a shipped feature.

## Graph and provenance

SQLite stores normalized graph nodes and edges. Scan persistence creates evidence nodes and `EVIDENCED_BY` links alongside asset, service, and finding relations. Notes create `RELATED_TO` edges for explicit Markdown wikilinks; unresolved targets remain reference nodes and can resolve when a matching entity or note appears.

The stable relation vocabulary includes `EXPOSES`, `RUNS`, `CONNECTS_TO`, `RESOLVES_TO`, `HOSTED_ON`, `MANAGED_BY`, `DEPENDS_ON`, `REVERSE_PROXIED_BY`, `TERMINATES_TLS`, `USES_PROTOCOL`, `ROUTES_TO`, `ASSOCIATED_WITH`, `FOUND_BY`, `EVIDENCED_BY`, `DOCUMENTED_IN`, `FIXED_BY`, `AFFECTS`, `BELONGS_TO_SCOPE`, and `RELATED_TO`.

## Dashboard

`penta ui`, `penta graph`, and `penta notes` start the same local server and select the initial view. The server binds to `127.0.0.1`, embeds the Sigma.js/Graphology frontend, and serves data from the workspace SQLite database. A one-time URL capability bootstraps a bearer session held in origin-scoped `sessionStorage`; API calls send it in the `Authorization` header without ambient cookies. Mutating requests require the exact local `Origin` and a CSRF token. Graph exports are generated from persisted records; SVG and PNG images are rendered locally by the browser.

## Workspace data

The scan database is stored at `.local/share/penta/penta.db` inside the workspace. Build and Go caches, temporary files, managed tools, and reports also stay inside the workspace by default. The `scripts/go.sh` wrapper is for development; the built application is a native Go executable.
