# PENTA Implementation Roadmap

The complete product target and acceptance criteria are in [`PENTA_MASTER_SPEC.md`](PENTA_MASTER_SPEC.md). The project is implemented in real, testable phases; a phase is not called complete until its runtime behavior, tests, and documentation are present.

| Phase | Scope | Status | Detailed plan |
|---|---|---|---|
| 1 — Go Core | Cobra, Bubble Tea, config, SQLite, strict scope, profile/module registries, logging, first reports | Complete | [`phase-1-go-core.md`](superpowers/plans/2026-11-30-phase-1-go-core.md) |
| 2 — Auto-Detect | Target parser, normalization, passive DNS/TLS/HTTP, evidence-based fingerprints, confidence, recommendations, questionnaire | Complete | [`phase-2-autodetect.md`](superpowers/plans/2026-11-30-phase-2-autodetect.md) |
| 3 — Tool Manager | Registry, OS/architecture checks, managed local installation, checksum verification, binary hashes, status, doctor | Complete | [`2026-11-30-phase-3-tool-manager.md`](superpowers/plans/2026-11-30-phase-3-tool-manager.md) |
| 4 — Initial Profiles | Web/API/DNS metadata, PostgreSQL SSL capability, local Linux/network inventory, VPN/proxy port indicators | Complete | [`2026-11-30-phase-4-initial-profiles.md`](superpowers/plans/2026-11-30-phase-4-initial-profiles.md) |
| 5 — ProxyVPN Intelligence | Low-confidence panel fingerprints, selected core binary versions, scoped ProxyVPN reports | Complete | [`2026-11-30-phase-5-proxyvpn-intelligence.md`](superpowers/plans/2026-11-30-phase-5-proxyvpn-intelligence.md) |
| 6 — Pentest Orchestrator | Real Nmap/DNS/HTTP/TLS/Nuclei adapters, structured parsers, module presets, deep read-only audits, findings/evidence/relations, worker pool, cancellation, resume | In progress | [`2026-11-30-phase-6-pentest-orchestrator.md`](superpowers/plans/2026-11-30-phase-6-pentest-orchestrator.md) |
| 7 — Knowledge Graph | Local dashboard, graph model, Sigma.js/Graphology, notes, evidence links, exports, timeline | Pending | To be written after Phase 6 |
| 8 — Extended Profiles | AD/Windows, MySQL, Redis, cloud, Docker, Kubernetes, wireless, enterprise | Pending | To be written after Phase 7 |
| 9 — Advanced | Isolated JSON-RPC plugins, differential scans, evidence/report extensions, live dashboard, CI/CD, graph analytics | Pending | To be written after Phase 8 |

## Cross-phase completion checks

- Every active module checks scope immediately before an action; redirects, DNS answers, exclusions, and CDN/shared-hosting boundaries are revalidated.
- Scanner execution is argument-vector based, time-bounded, rate-limited, cancellable, resource-limited, and logged. No shell-string execution is allowed.
- Findings always carry evidence, provenance, timestamp, and confidence. No synthetic findings, invented CVEs, or unsupported CVSS values.
- Tool adapters prefer structured output, normalize assets/findings/evidence/relations, and report missing-tool, timeout, launch, exit-code, parse, scope-denial, cancellation, and dependency-blocked states.
- Configuration and evidence paths are allowlisted. Secrets are redacted before persistence, logging, reporting, export, and graph creation.
- The dashboard binds only to `127.0.0.1` by default, ships without external CDN/telemetry, and exposes no arbitrary filesystem or command operations.
- Missing optional tools degrade only the related module. Tool installation never performs full-system upgrades or runs automatically during an audit.
- Full product verification includes Go unit/integration/security tests, CLI behavior, build, dashboard offline/runtime checks, and the acceptance criteria in section 33 of the master specification.

## Local artifact policy

The Go toolchain is already available. The project wrapper redirects Go module/build caches under `.cache/`; frontend package caches and `node_modules` will also live inside this workspace. Tool manager payloads will live under the PENTA-managed directory inside this project by default. No dependency or generated artifact is placed on another drive.
