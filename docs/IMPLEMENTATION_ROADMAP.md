# PENTAGRA Implementation Roadmap

PENTAGRA means **Pentest Audit & Graph**. The executable is invoked as **penta**. This roadmap describes the repository's current state; a phase is complete only when the code, tests, and maintained product documentation support that claim.

| Phase | Scope | Status |
|---|---|---|
| 1 — Go core | CLI/TUI, config, SQLite, scope, registries, logging, reports | Complete |
| 2 — Auto-detect | Target normalization, scoped DNS/TLS/HTTP metadata, fingerprints, questionnaire | Complete |
| 3 — Tool Manager | Embedded tool catalog, status, pinned installs, checksums, doctor | Complete |
| 4 — Initial profiles | Web/API, DNS, PostgreSQL protocol, Linux/network inventory, VPN/proxy indicators | Complete |
| 5 — Proxy/VPN intelligence | Low-confidence panel candidates, local core tool status, scoped reports | Complete |
| 6 — Pentest orchestrator | Structured adapters, scheduler, presets, scope checks, persistence, resume, deep audit modules | In progress; Task 9 is being completed |
| 7 — Knowledge graph | Local dashboard, graph browser, evidence navigation, notes, exports, timeline | Planned |
| 8 — Extended profiles | Windows/AD, MySQL, Redis, cloud, Docker/Kubernetes, wireless | Planned |
| 9 — Advanced workflows | Plugins, differential scans, report extensions, CI/CD, graph analytics | Planned |

## Phase 6 implementation

The current orchestrator plans targets and modules, applies scope and resource limits, runs tasks concurrently, captures per-module statuses, and persists progress to SQLite. Resume revalidates scope and retries incomplete tasks only.

Available adapters include Nmap XML; dnsx and subfinder structured output; httpx JSONL; TLS metadata; local Nuclei templates; mail DNS and STARTTLS metadata; PostgreSQL protocol/catalog audits; and local Linux inventory. The module registry lists applicable profiles and required tools. Missing optional tools produce explicit skip/failure results while independent modules continue.

Task 9 adds the mail-security profile, certificate-aware mail TLS findings, English product documentation, and the PENTAGRA identity. Broader review, unsupported protocol modules, and future phases remain outside this checkpoint.

## Product commands

~~~sh
penta ui
penta doctor
penta profiles list
penta modules list
penta scan --profile PROFILE --target AUTHORIZED_TARGET --preset standard --scope SCOPE.yaml --ack-authorized --dry-run --json
penta resume SCAN_ID --scope SCOPE.yaml --ack-authorized --json
~~~

## Verification expectations

For Phase 6 completion, run focused package tests, the full Go suite, a Linux binary build, CLI help/doctor checks, loopback protocol fixtures, and git diff whitespace validation. Linux build artifacts are emitted per supported architecture. Product documentation remains in English. Working plans and agent scratch notes stay in ignored local storage and are not committed.
