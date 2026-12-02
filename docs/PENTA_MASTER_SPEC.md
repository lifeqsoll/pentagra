# PENTAGRA Master Specification

**Product:** PENTAGRA — **Pentest Audit & Graph**
**Executable and command:** `penta`
**Primary use:** Authorized infrastructure auditing, evidence management, and graph-ready asset inventory.

This is the maintained product specification. Product documentation is written in English.

## Product objective

PENTAGRA combines established security and diagnostic tools behind a scope-aware workflow. It helps a tester plan authorized audits, run selected modules, explain what each module observed, preserve sanitized evidence and provenance, and connect assets for review in a local knowledge graph.

Implemented checks must perform real work and report real outcomes, including missing-tool, timeout, denied-scope, malformed-output, and partial-collection states. The product must not invent findings, CVEs, CVSS scores, or evidence.

## Product commands

Build Linux binaries for x86-64, ARM64, and ARMv7:

```sh
./scripts/build-linux.sh
./dist/linux-amd64/penta ui
cd dist && sha256sum -c SHA256SUMS
```

When the matching architecture directory is on `PATH`:

```sh
penta ui
penta graph
penta notes
penta tui
penta doctor
```

`penta ui`, `penta graph`, and `penta notes` start the local dashboard on `127.0.0.1` and print a one-time session URL. The last command opens the terminal workflow. Running `penta` with no subcommand also starts the terminal workflow. Build and Go caches are kept inside the workspace by default.

## Current implementation

- Strict target parsing, explicit scope validation, profiles, and module registries.
- Tool Manager status and pinned workspace-local tool installation.
- Scoped discovery with DNS, TLS, HTTP metadata, and infrastructure fingerprints.
- Structured Nmap XML, DNS tool output, httpx JSONL, and Nuclei JSONL adapters.
- Bounded scheduling, presets, cancellation, per-module outcomes, SQLite task checkpoints, and scope-validated resume.
- PostgreSQL external protocol checks, authenticated catalog-only read-only audit, and allowlisted local PostgreSQL checks; scoped MySQL/MariaDB and MongoDB protocol capability checks; fixed read-only Elasticsearch/OpenSearch, Docker API, and Kubernetes API checks.
- Linux local inventory with per-source statuses and secret redaction.
- Web security headers, scope-authorized CORS preflight, diagnostic-path status, and bounded redirect chains with per-hop DNS/IP checks.
- Mail DNS policy checks and unauthenticated SMTP/IMAP/POP3 transport metadata checks.
- DNSSEC response status for a fixed perimeter record set, DKIM checks for operator-supplied selectors, and opt-in bounded AXFR checks for separately authorized nameservers/zones.
- Reports containing assets, services, evidence, findings, provenance, confidence, and graph-ready relations.
- An embedded local dashboard with overview, inventory, findings, evidence, scan history, timeline, and an interactive Sigma.js/Graphology graph.
- Searchable Markdown notes with tags, `[[wikilinks]]`, backlinks, revision history, bounded attachments, and ZIP export.
- Graph exports in JSON, GraphML, CSV, Mermaid, DOT, SVG, and PNG.

## Audit workflow

1. Load or create a scope file issued by the asset owner.
2. Inspect profiles, modules, and installed tools.
3. Preview a plan with `--dry-run`.
4. Run selected modules with `--ack-authorized` and explicit scope.
5. Review task status, evidence, findings, and graph relations in the JSON report or dashboard.
6. Resume incomplete tasks only after scope revalidation.
7. Export graph data or notes for review.

Example:

```sh
penta profiles list
penta modules list
penta tools status
penta doctor
penta scan --profile mail-security --target AUTHORIZED_DOMAIN \
  --preset standard --scope SCOPE.yaml --ack-authorized --dry-run --json
penta scan --profile mail-security --target AUTHORIZED_DOMAIN \
  --preset standard --scope SCOPE.yaml --ack-authorized --json \
  --output reports/mail-audit.json
penta resume SCAN_ID --scope SCOPE.yaml --ack-authorized --json
```

Replace placeholders only with targets and limits authorized by the asset owner. A dry run validates and prints a plan without running modules.

## Module contract

Each implemented module must validate input and scope before acting; respect target, port, method, time, rate, concurrency, and host-count limits; use Tool Manager resolution for external programs; prefer structured output; preserve partial valid records; and report explicit outcomes for skips and failures. Normalized results include assets, services, findings, evidence, provenance, confidence, and relations. Findings explain the observation, impact, and remediation without unsupported certainty. Secrets are redacted before logs, persistence, reports, dashboard display, and exports. Unit or integration tests cover successful, denied, and failure paths.

## Graph relation vocabulary

The report schema locks these relation types for graph storage and serialization:

`EXPOSES`, `RUNS`, `CONNECTS_TO`, `RESOLVES_TO`, `HOSTED_ON`, `MANAGED_BY`, `DEPENDS_ON`, `REVERSE_PROXIED_BY`, `TERMINATES_TLS`, `USES_PROTOCOL`, `ROUTES_TO`, `ASSOCIATED_WITH`, `FOUND_BY`, `EVIDENCED_BY`, `DOCUMENTED_IN`, `FIXED_BY`, `AFFECTS`, `BELONGS_TO_SCOPE`, and `RELATED_TO`.

## Scope and execution requirements

The scope file is authoritative. Active checks require the allowed action, category, method, target, and port. DNS answers, CIDR ranges, HTTP redirects, and discovered subdomains must not silently extend authorization. Rate, concurrency, timeout, and output limits are enforced.

External tool adapters resolve binaries through the Tool Manager. Processes use argument vectors, bounded output, task contexts, cancellation, and explicit status reporting. Missing tools do not abort unrelated modules. Scan resume revalidates authorization and deduplicates persisted entities by stable identifiers.

## Evidence and finding requirements

Findings require evidence, a source, confidence, and a clear rationale. A service banner or open port alone is an observation, not proof of a vulnerability. CVE and CVSS values may be included only when supported by verified advisory data. Reports distinguish an observed fact from an inference.

Sensitive values must not be persisted. Configuration audits may record that a secret exists or that a permission is weak, but must redact secret contents and private keys.

## Local artifacts and known gaps

The SQLite database, reports, managed tools, build caches, temporary files, and Linux artifacts are stored inside the workspace by default.

Every built-in module marked `implemented` currently has a planner/orchestrator adapter. `penta modules list` displays catalog state, adapter availability, and required external-tool status separately; a missing adapter fails preflight before a scan record is created. See [Current Execution Coverage](CAPABILITIES.md) for exact adapter behavior and limits. Elasticsearch/OpenSearch coverage is limited to root metadata; Docker and Kubernetes API coverage is limited to the documented unauthenticated summary reads. Windows/Active Directory, cloud, wireless, authenticated MySQL/MariaDB review, authenticated/local MongoDB review, and other database coverage are not implemented. `penta compare` provides a read-only differential report workflow with JSON artifacts and an optional exit status 2 when changes exist. Executable plugins and the `update` command are unavailable.
