# PENTAGRA Implementation Roadmap

PENTAGRA means **Pentest Audit & Graph**. The executable is invoked as `penta`. A phase is complete only when its code, tests, and maintained product documentation support that claim.

| Phase | Scope | Status |
|---|---|---|
| 1 — Go core | CLI/TUI, config, SQLite, scope, registries, logging, reports | Complete |
| 2 — Auto-detect | Target normalization, scoped DNS/TLS/HTTP metadata, fingerprints, questionnaire | Complete |
| 3 — Tool Manager | Embedded tool catalog, status, pinned installs, checksums, doctor | Complete |
| 4 — Initial profiles | Web/API, DNS, PostgreSQL, Linux/network inventory, VPN/proxy indicators | Complete |
| 5 — Proxy/VPN intelligence | Panel candidates, local core tool status, scoped reports | Complete |
| 6 — Pentest orchestrator | Structured adapters, scheduler, presets, scope checks, persistence, resume, audit modules | Complete |
| 7 — Knowledge graph | Local dashboard, graph browser, evidence navigation, notes, exports, timeline | Complete |
| 8 — Extended profiles | Windows/Active Directory, additional databases, cloud, containers/orchestration, wireless | Planned |
| 9 — Advanced workflows | Plugins, differential scans, report extensions, CI/CD, graph analytics | Planned |

## Phase 6 — Pentest orchestrator

The orchestrator plans scoped targets and modules, applies preset and resource limits, runs independent tasks concurrently, records per-module statuses, and persists checkpoints in SQLite. Resume revalidates authorization and retries incomplete tasks using idempotent upserts.

Adapters include structured Nmap XML, dnsx/subfinder and httpx JSONL, Nuclei JSONL, TLS metadata, mail DNS and STARTTLS metadata, PostgreSQL protocol/catalog audits, and local Linux inventory. External executables are resolved only through the Tool Manager. Missing optional tools or partial collector failures remain visible without aborting independent modules.

## Phase 7 — Knowledge graph and local dashboard

`penta ui`, `penta graph`, and `penta notes` start the same loopback-only dashboard with the requested initial view. The dashboard reads saved SQLite scans, entities, findings, evidence, and relations. It includes overview, infrastructure, interactive graph, finding/evidence, scan history, timeline, notes, and report views.

The graph supports search, node-type filters, selection, connected-node inspection, evidence navigation, node dragging, and camera reset. Notes include Markdown, tags, `[[wikilinks]]`, backlinks, revision history, text/image/PDF attachments, confirmed deletion, and Obsidian-compatible ZIP export. Graph exports include JSON, GraphML, CSV, Mermaid, DOT, SVG, and PNG. The server binds to IPv4 loopback, uses a one-time capability bootstrap and CSRF-protected session, embeds its frontend, and validates Host and Origin.

## Phase 8 — Extended profiles

Add real modules for Windows/Active Directory, MySQL and other database services, cloud inventories, container/orchestration inventories, and wireless auditing. Each profile needs scope-aware inputs, explicit tool outcomes, structured normalization, secret handling, and tests. The existing local Linux collector already records optional container metadata; that does not claim complete Docker or Kubernetes security auditing.

## Phase 9 — Advanced workflows

Add evidence-backed graph analytics, differential scan comparison, report extensions, plugins, and CI/CD integration. Keep plugin execution and external writes opt-in, scope-bound, and separately tested. Until implemented, `compare` and `update` remain unavailable commands and must not be described as complete.

## Verification expectations

For the completed dashboard checkpoint, run focused Go tests, Node dashboard unit tests, the full Go suite, dashboard bundle generation, Linux x86-64/ARM64/ARMv7 builds, CLI help and doctor checks, local HTTP smoke checks, checksum verification, and `git diff --check`. Product documentation is in English. Working plans and scratch notes stay in ignored local storage and never enter commits.
