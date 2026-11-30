# PENTAGRA Master Specification

**Product name:** PENTAGRA
**Meaning:** Pentest Audit & Graph
**Executable and command:** penta
**Primary use:** Authorized infrastructure security auditing, evidence management, and graph-ready asset inventory.

This file is the current product specification. It replaces older draft language that described unimplemented commands as available. The maintained product documentation is written in English. Agent plans and scratch notes are local ignored files, not product documentation.

## Product objective

PENTAGRA combines established security and diagnostic tools behind one scope-aware workflow. It should help a tester plan and run authorized audits, explain what each module checked, preserve evidence and provenance, and connect assets for later graph visualization.

PENTAGRA is a technical audit tool. Implemented profile checks should perform real work and report real outcomes, including missing-tool, timeout, denied-scope, malformed-output, and partial-collection states. The product must not invent findings, CVEs, CVSS scores, or evidence.

## Product identity and commands

The compiled Go executable is named penta. From a source checkout, build it with:

~~~sh
./scripts/build-linux.sh
./dist/linux-amd64/penta ui
./dist/linux-amd64/penta doctor
cd dist && sha256sum -c SHA256SUMS
~~~

When the matching architecture directory is on PATH, use the short commands:

~~~sh
penta ui
penta doctor
penta scan --help
penta resume --help
~~~

The project wrapper is for development and keeps build caches on the workspace disk. It is not the product executable. The build script creates Linux x86-64, ARM64, and ARMv7 binaries without a dynamic C library dependency. The current ui command opens the interactive terminal interface. A local web dashboard is a later phase.

## Current implementation

The repository currently provides:

- Strict target parsing and explicit scope validation.
- Embedded profile and module registries.
- Tool Manager status and pinned workspace-local tool installation.
- Auto-detection with scoped DNS, TLS, and HTTP metadata.
- Structured Nmap XML, dnsx/subfinder, httpx, and Nuclei adapters.
- Bounded task scheduling, presets, cancellation, and independent module results.
- SQLite scan/task checkpoints, idempotent upserts, and scope-validated resume.
- PostgreSQL external protocol checks and authenticated catalog-only read-only audit.
- Linux allowlisted local inventory with per-source statuses and secret redaction.
- Web security headers, CORS metadata, diagnostic path status, and redirect scope checks.
- Email DNS policy checks for MX/SPF/DMARC and unauthenticated SMTP/IMAP/POP3 transport metadata.
- Reports containing assets, services, evidence, findings, provenance, confidence, and graph relations.
- The short CLI commands penta ui and penta doctor.

The repository does not yet provide the Phase 7 graph dashboard, graph browsing, notes system, or timeline UI. Extended Windows, AD, cloud, container orchestration, MySQL, Redis, and wireless profiles remain later work. The roadmap is in IMPLEMENTATION_ROADMAP.md.

## Audit workflow

1. Load or create a scope file issued by the asset owner.
2. Inspect available profiles, modules, and tools.
3. Preview the plan with --dry-run.
4. Run the selected profile with --ack-authorized and the explicit scope.
5. Review task statuses, evidence, findings, and graph relations.
6. Resume incomplete tasks only after scope revalidation.
7. Export a JSON or Markdown report for review.

Example commands:

~~~sh
penta profiles list
penta modules list
penta tools status
penta doctor
penta scan --profile mail-security --target AUTHORIZED_DOMAIN --preset standard --scope SCOPE.yaml --ack-authorized --dry-run --json
penta scan --profile mail-security --target AUTHORIZED_DOMAIN --preset standard --scope SCOPE.yaml --ack-authorized --json --output reports/mail.json
penta resume SCAN_ID --scope SCOPE.yaml --ack-authorized --json
~~~

Replace placeholders only with targets and scope limits approved by the asset owner. The dry-run command validates the plan but does not perform the audit.

## Module contract

Each implemented module must:

- Validate input and the exact scope permission before acting.
- Respect target, port, method, time, rate, concurrency, and host-count limits.
- Use a Tool Manager adapter for external programs.
- Prefer structured tool output and preserve partial valid records when parsing fails.
- Return a clear execution status and sanitized reason for skip or failure.
- Normalize assets, services, findings, evidence, and relations.
- Explain the observation, its impact, and remediation without unsupported certainty.
- Redact secrets before logging, persistence, report rendering, or export.
- Have unit or integration tests for successful, denied, and failure paths.

Relation names are fixed in the report schema: EXPOSES, RUNS, CONNECTS_TO, RESOLVES_TO, HOSTED_ON, MANAGED_BY, DEPENDS_ON, REVERSE_PROXIED_BY, and TERMINATES_TLS.

## Scope and execution requirements

The scope file is authoritative. Active checks require an allowed action, category, method, target, and port. DNS answers, CIDR ranges, HTTP redirects, and discovered subdomains must not silently extend authorization. Rate, concurrency, timeout, and output limits are enforced.

External tool adapters must resolve their binaries through the Tool Manager. Processes use argument vectors, bounded output, task contexts, cancellation, and explicit status reporting. Missing tools do not abort unrelated modules. Scan resume must revalidate authorization and deduplicate persisted entities by stable IDs.

## Evidence and finding requirements

Findings require evidence, a source, confidence, and a clear rationale. A service banner or port alone is an observation, not proof of a vulnerability. CVE and CVSS values may be included only when supported by verified advisory data. Reports must identify tool/module provenance and distinguish an observed fact from an inference.

Sensitive values must not be persisted. Configuration audits may record that a secret exists or that a permission is weak, but must redact secret contents and private keys.

## Local artifact policy

Product data, SQLite, tools, reports, build caches, temporary files, and Linux build artifacts are stored inside the workspace by default. The Go wrapper points its caches at workspace-local paths. Local plans and scratch notes live under the ignored .work/ directory and are excluded from commits.
