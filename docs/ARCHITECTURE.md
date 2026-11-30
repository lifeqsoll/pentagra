# PENTAGRA Architecture

PENTAGRA (Pentest Audit & Graph) is a local Go application invoked as penta. The current runtime is a Cobra CLI with a Bubble Tea terminal interface, embedded YAML profiles/modules, a scope engine, a Tool Manager, a scanner scheduler, report normalization, and a local SQLite store.

## Runtime flow

1. Parse and canonicalize targets without network access.
2. Load and validate the explicit authorization scope.
3. Resolve a profile, module dependencies, preset, ports, and per-target tasks.
4. Authorize each task against targets, exclusions, action, category, method, ports, rate, concurrency, time window, and host budget.
5. Execute independent tasks through a bounded worker pool. Adapters revalidate addresses and redirects immediately before network actions.
6. Parse structured tool output, normalize entities and evidence, and retain explicit execution status for skips or failures.
7. Persist task progress and report entities in SQLite. Resume upserts stable scan-scoped IDs to avoid duplicate assets, evidence, findings, or relations.
8. Render the JSON report or write it atomically inside the workspace.

## Main packages

- internal/target parses domains, URLs, IP addresses, CIDRs, and local targets.
- internal/scope validates policy documents and authorizes each planned operation.
- internal/modules and internal/profiles load strict embedded YAML registries.
- internal/scanner builds plans, schedules dependency-aware tasks, applies rate/concurrency/deadline limits, and persists task results.
- internal/scanner/adapters contains structured adapters for Nmap, DNS tools, HTTP, TLS, Nuclei, and email DNS/TLS metadata.
- internal/scanner/process resolves registered executables through the Tool Manager and runs argument vectors with bounded output, context cancellation, timeouts, and sanitized statuses.
- internal/audit implements PostgreSQL protocol/catalog checks and allowlisted local Linux inventory.
- internal/report validates reports and serializes evidence-backed findings and graph-ready relations.
- internal/storage owns SQLite migrations, scans, task checkpoints, report upserts, and resume state.
- internal/security redacts sensitive values before they enter persistent or user-visible outputs.
- internal/tools maintains the embedded tool catalog, platform checks, versions, and explicitly requested workspace-local installs.

## Adapters and data

Nmap uses TCP connect and service/version detection with XML output. DNS, HTTP, and Nuclei adapters prefer structured JSON or JSONL. Tool processes are found only through the Tool Manager; adapters do not hardcode executable paths. Mail DNS uses the Go resolver to query MX/TXT and _dmarc records. The mail transport adapter probes SMTP, POP3, and IMAP on standard ports; a custom port-to-protocol mapping can be supplied by an embedding application.

Normalized assets, findings, evidence, and relations carry source and confidence metadata. The report relation vocabulary is fixed as EXPOSES, RUNS, CONNECTS_TO, RESOLVES_TO, HOSTED_ON, MANAGED_BY, DEPENDS_ON, REVERSE_PROXIED_BY, and TERMINATES_TLS.

## Persistence and local files

The scan database is stored at .local/share/penta/penta.db inside the workspace. Build caches, temporary files, managed tools, and reports also stay inside the workspace by default. The scripts/go.sh wrapper is for development; the built application is a native Go executable.

Agent plans, scratch notes, and temporary work are stored under the ignored .work/ directory and are not part of the maintained product documentation.
