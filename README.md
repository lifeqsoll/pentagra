<h1 align="center">PENTAGRA</h1>

<p align="center">
  <strong>From reconnaissance to infrastructure intelligence.</strong>
</p>

<p align="center">
  A local-first security auditing platform for infrastructure assessment,<br>
  asset intelligence, data correlation, and evidence-driven analysis.
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Built%20with-Go-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go">
  <img src="https://img.shields.io/badge/Platform-Linux-FCC624?style=flat-square&logo=linux&logoColor=black" alt="Linux">
  <img src="https://img.shields.io/badge/Storage-SQLite-003B57?style=flat-square&logo=sqlite&logoColor=white" alt="SQLite">
  <img src="https://img.shields.io/badge/Local--first-Yes-2E8B57?style=flat-square" alt="Local-first">
  <img src="https://img.shields.io/badge/Status-Active%20Development-D97706?style=flat-square" alt="Active development">
</p>

<p align="center">
  <a href="#overview">Overview</a> ·
  <a href="#features">Features</a> ·
  <a href="#getting-started">Getting Started</a> ·
  <a href="#documentation">Documentation</a> ·
  <a href="#roadmap">Roadmap</a>
</p>

---

## Overview

**PENTAGRA (Pentest Audit & Graph)** is a Go-based workspace for authorized infrastructure security assessments. Its goal is to bring audit orchestration, asset inventory, evidence, research notes, and infrastructure visualization into a single local environment.

The project began as an integration layer for existing security tools. It is evolving into a broader platform that treats tool output as structured observations rather than isolated reports, helping analysts understand what is known about an infrastructure, how its components relate, and how that knowledge changes over time.

PENTAGRA is not intended to replace established security tools. It brings them together under a common workflow and data model, with the long-term goal of reducing repetitive work and making the reasoning behind findings and relationships easier to review.

> [!NOTE]
> PENTAGRA is under active development. Some capabilities described in the roadmap are planned or being expanded, rather than available as complete features today.

## Features

The current repository documents the following capabilities:

| Component | Capability |
| --- | --- |
| Audit orchestration | Shared planning and execution workflow, explicit scope, configurable presets, resource limits, and cancellation. |
| Tool Manager | Integrations with Nmap, dnsx, subfinder, httpx, and Nuclei, with explicit reporting of execution failures. |
| Built-in checks | DNS and mail security, TLS, infrastructure services, database interfaces, container infrastructure, and local Linux collectors. |
| Asset inventory | Common representations of assets, services, findings, supporting evidence, and relationships. |
| Knowledge graph | Interactive infrastructure visualization using Sigma.js. |
| Scan history | SQLite-backed persistence, checkpoints, interrupted-run recovery, and comparison of saved assessments. |
| Research workspace | Searchable Markdown notes, tags, wikilinks, backlinks, revisions, attachments, and Obsidian-compatible export. |
| Interfaces | Local web dashboard, CLI, and TUI. |
| Data export | Graph exchange formats and local image rendering. |

For module-specific behavior and limitations, see [Current Execution Coverage](docs/CAPABILITIES.md).

## Static workspace for GitHub Pages

The [interactive map](internal/dashboard/web/src/topology.mjs) is shared by the local dashboard and a static workspace. The static build opens on the map and includes Overview, Findings, Evidence and Timeline. It uses fictional records from `src/sample.mjs` and runs without a server session. Select a node to inspect its connections, press Escape to return, or export the visible subgraph as JSON. The map shows up to 120 nodes at a time. Search or filter to narrow larger datasets.

```sh
cd internal/dashboard/web
npm ci
npm test
npm run pages
```

Open `pages/index.html` locally. For GitHub Pages, select GitHub Actions as the Pages source and run the **PENTAGRA Pages** workflow from the default branch. The workflow uploads only the generated `pages/` directory. Run `npm run build` to rebuild the local dashboard embedded in Go.

## Asset intelligence & knowledge graph

PENTAGRA brings observations from different sources into a common representation of infrastructure. The existing graph and inventory provide the foundation for a more comprehensive **Asset Intelligence** and **Correlation Engine**.

The direction of development is to make relationships explainable, preserve their supporting evidence, distinguish established facts from hypotheses, and let analysts review the associations suggested by the platform.

Graph exports currently include JSON, GraphML, CSV, Mermaid, and DOT. SVG and PNG rendering takes place in the browser.

## Research workspace

Research notes are stored alongside assessment data, making it possible to keep documentation, observations, and supporting material in one workspace. The notes interface supports Markdown, internal links, backlinks, tags, search, revision history, and attachments. Notes can also be exported as an Obsidian-compatible ZIP archive.

## Getting started

### Build and launch

From the repository root, build the Linux executables and open the dashboard:

```sh
./scripts/build-linux.sh
./dist/linux-amd64/penta ui
```

The build script creates static Linux x86-64, ARM64, and ARMv7 executables with `CGO_ENABLED=0`. Native runtime checks cover x86-64; ARM64 and ARMv7 are cross-build targets whose runtime behavior has not been validated on matching hardware.

The dashboard provides a one-time local URL and listens on `127.0.0.1`. Keep the process running while using the interface. A fixed local port can be selected with `--port`.

To verify the packaged build artifacts:

```sh
cd dist && sha256sum -c SHA256SUMS
```

### Interfaces

Once the appropriate executable directory is available on your `PATH`, the following commands are available:

```sh
penta doctor
penta ui
penta tui
penta graph
penta notes
```

The graph and notes commands open the corresponding views of the local dashboard. Running `penta` without a subcommand opens the terminal workflow.

Choose **Saved Audits** in `penta tui` to browse the [read-only archive](docs/CLI_REFERENCE.md#saved-audit-history). Open a saved report in English, Russian or both languages. The preview flags reports from earlier attempts.

### Explore the workspace

```sh
penta profiles list
penta modules list
penta tools status
```

Before conducting a network assessment, define the authorized scope and review the proposed plan. PENTAGRA requires an explicit scope file and authorization acknowledgement for network scans. Refer to the [CLI Reference](docs/CLI_REFERENCE.md) for audit, dry-run, resume, and comparison workflows.

## Execution & local data

External tools are managed separately from scan execution. PENTAGRA reports missing tools, verification errors, timeouts, unsuccessful processes, and parsing errors as module outcomes rather than treating them as valid observations. Tools are not automatically installed or updated during a scan.

The workspace holds the database, assessment reports, managed executables, caches, temporary data, and build artifacts by default. Sensitive values are subject to redaction before storage and export.

Saved scan comparisons operate on the database in read-only mode. See the [CLI Reference](docs/CLI_REFERENCE.md) for comparison output, exit status, and artifact handling.

## Roadmap

The next stage of PENTAGRA focuses on expanding the existing workspace into a more complete audit lifecycle and infrastructure intelligence platform.

- [ ] Expanded project management and black-box, grey-box, and white-box audit templates.
- [ ] Flexible, reusable audit profiles and improved configuration interfaces.
- [ ] Extended Asset Intelligence and explainable Correlation Engine.
- [ ] Cross-project knowledge analysis with access controls.
- [ ] Advanced graph views, grouping, filtering, relationship review, and change history.
- [ ] Clear separation of confirmed observations, hypotheses, and potential findings.
- [ ] Evidence processing, finding deduplication, and confidence assessment.
- [ ] Rich technical and analytical reports with visualizations, recommendations, and review workflows.
- [ ] Further improvements to the execution engine, SQLite storage, resource management, and interruption recovery.
- [ ] Continued refinement of the dashboard, CLI, and TUI.

This roadmap describes the intended direction, including improvements to features that already exist in a more limited form.

## Documentation

| Document | Description |
| --- | --- |
| [CLI Reference](docs/CLI_REFERENCE.md) | Commands, options, and workflows. |
| [Dashboard Guide](docs/DASHBOARD.md) | Local web interface. |
| [Architecture](docs/ARCHITECTURE.md) | Internal components and system design. |
| [Current Execution Coverage](docs/CAPABILITIES.md) | Implemented modules and their limitations. |
| [Security Model](docs/SECURITY_MODEL.md) | Scope, safety boundaries, and data handling. |
| [Compatibility and Migrations](docs/MIGRATIONS.md) | Legacy input behavior and SQLite upgrades. |
| [Master Specification](docs/PENTA_MASTER_SPEC.md) | Project specification. |

## Development

Run the existing development checks from the repository root:

```sh
./scripts/go.sh test ./... -count=1
npm --prefix internal/dashboard/web test
./scripts/build-dashboard.sh
./scripts/build-linux.sh
```

The Go wrapper stores module and build caches in the workspace. It uses `PENTA_GO_TMPDIR` when set, then `TMPDIR`, and otherwise `/tmp` for Go temporary files.

Feedback, bug reports, and suggestions are welcome through [GitHub Issues](https://github.com/lifeqsoll/pentagra/issues).

## Responsible use

PENTAGRA is designed for authorized security assessments. Use it only against systems you own or have explicit permission to assess. Discovered assets should not be treated as automatically authorized targets. Scope validation, constrained execution, sensitive-data redaction, and evidence provenance are central to the project's security model.

---

<p align="center">
  <strong>PENTAGRA</strong><br>
  From reconnaissance to infrastructure intelligence.
</p>
# PENTAGRA

**Pentest Audit & Graph** is a local workspace for authorized infrastructure security audits. The compiled executable is named `penta`.

## Start here

Build Linux binaries for x86-64, ARM64, and ARMv7, then launch the local dashboard:

```sh
./scripts/build-linux.sh
./dist/linux-amd64/penta ui
```

`penta ui` prints a one-time localhost URL. Open it in a browser and keep the process running while using the dashboard. It binds to `127.0.0.1`; `--port` can select a fixed local port. The terminal workflow remains available as `penta tui` or by running `penta` with no subcommand.

When the matching binary directory is on `PATH`, use the short commands directly:

```sh
export PATH="$PWD/dist/linux-amd64:$PATH"
penta doctor
penta ui
penta graph
penta notes
```

`penta graph` and `penta notes` open the same dashboard on their respective views. Linux binaries are built with `CGO_ENABLED=0` and do not depend on a distribution-specific C library. Verify packaged artifacts from the `dist` directory:

```sh
cd dist && sha256sum -c SHA256SUMS
```

## What PENTAGRA does

- Plans and runs selected audit modules with explicit target scope, presets, rate, concurrency, timeouts, cancellation, and per-module results.
- Runs Tool Manager-backed adapters for Nmap, dnsx, subfinder, httpx, and Nuclei, alongside built-in DNS/DNSSEC, explicit-selector DKIM, opt-in bounded AXFR, TLS, mail, PostgreSQL, MySQL/MariaDB, MongoDB, Elasticsearch/OpenSearch, Docker API, and Kubernetes API checks, plus local Linux collectors.
- Parses structured output, normalizes assets, services, findings, evidence, and graph relations, then stores scan checkpoints in SQLite for idempotent resume.
- Presents saved inventory, findings, evidence, scan history, and an interactive Sigma.js knowledge graph in the local dashboard.
- Provides searchable Markdown research notes with tags, `[[wikilinks]]`, backlinks, revision history, bounded attachments, and an Obsidian-compatible ZIP export.
- Exports graph data as JSON, GraphML, CSV, Mermaid, or DOT. SVG and PNG graph images are rendered locally in the browser.

Every scan profile, including single-target and local scans, uses the same planner and orchestrator. All built-in modules marked implemented have adapters; their behavior and remaining coverage limits are described in [Current Execution Coverage](docs/CAPABILITIES.md).

## Run an authorized audit

Inspect available profiles, modules, and tools:

```sh
penta profiles list
penta modules list
penta tools status
penta doctor
```

For an adaptive, evidence-gated web assessment, use the `blackbox-full` profile with an explicit authorization scope. It runs bounded GET route discovery and read-only SQLi/XSS parameter checks only after scoped HTTP service evidence is found. POST is a two-pass CLI flow: first run discovery without POST flags, review the saved route inventory, then resume that scan with `--allow-post` and one or more exact reviewed `--allow-post-route /path` values. A plain marker can be sent to eligible forms only when the scope also grants `allow_post`; marker identity and persistence uncertainty are recorded, and an ambiguous attempt is never replayed automatically. An optional owner-only `--auth-profile` enables same-origin GET observations for supported bearer/cookie actors. When at least two actors share a role and OpenAPI provides a safe GET collection/detail pair, PENTAGRA makes bounded cross-actor comparisons and records only low-severity, unverified BOLA candidates when an object absent from a peer's collection returns the same ID and canonical response. It never treats status alone as proof, stores raw object IDs or response bodies, or infers ownership policy. Explicit `function_access` rules enable bounded BFLA comparisons for exact non-parameterized GET routes backed by a scoped OpenAPI operation or safe same-origin crawler evidence. The allowed role must have a successful observation; the denied role may have a successful response or an observed 401/403/404. PENTAGRA rechecks both actors. Equal bounded canonical JSON responses produce only unverified candidates; an authorization denial is recorded as a checked outcome and never creates a finding. Rules may be wrong and require manual review; non-GET functions, parameterized routes, and business-logic workflows remain uncovered. Authenticated checks require `authenticated_audit` scope permission and the exact profile origin. Each CLI run has a 90-minute default budget, configurable up to 180 minutes; an expired run preserves pending checkpoints and can be resumed explicitly by scan ID with the same auth-profile. Active ZAP and non-web protocol-specific checks are not currently part of this profile; see [Current Execution Coverage](docs/CAPABILITIES.md) for its limits.

Preview a scoped plan without running modules:

```sh
penta scan --profile mail-security --target mail.example.test \
  --preset standard --scope examples/mail.scope.example.yaml \
  --ack-authorized --dry-run --json
```

Run an audit and save its JSON report in the workspace:

```sh
penta scan --profile mail-security --target AUTHORIZED_DOMAIN \
  --preset standard --scope SCOPE.yaml --ack-authorized \
  --json --output reports/mail-audit.json
```

Resume an interrupted scan after revalidating its scope:

```sh
penta resume SCAN_ID --scope SCOPE.yaml --ack-authorized --json
```

Compare two saved scans and optionally produce a CI-friendly JSON artifact and exit status:

```sh
penta compare BASE_SCAN_ID CURRENT_SCAN_ID --json \
  --output reports/scan-comparison.json --fail-on-change
```

`penta compare` reads SQLite in read-only mode. It reports changes to scope and exclusions, effective targets and URL schemes, scan profile/preset/modules, explicit ports and task selections, assets, services, findings, evidence, and relationships. Exit status is `2` when `--fail-on-change` sees a difference, `0` when there are none, and `1` for an operational error. The artifact stays inside the workspace, uses mode `0600`, and is never overwritten.

Replace placeholders only with targets and scope limits approved by the asset owner. Network scans require an explicit scope file and `--ack-authorized`.

## Tools and local data

External executables are resolved through the Tool Manager. Missing or unverified binaries, launch errors, timeouts, non-zero exits, and parse failures are reported as explicit module outcomes; they do not silently become fabricated results. Scans do not install or update tools automatically.

The database, reports, managed tools, Go caches, and build outputs stay in the workspace by default. The development Go wrapper uses the configured system temporary directory for short-lived files. Sensitive values are redacted before persistence and export.

## Documentation

- [CLI Reference](docs/CLI_REFERENCE.md)
- [Dashboard Guide](docs/DASHBOARD.md)
- [Architecture](docs/ARCHITECTURE.md)
- [Current Execution Coverage](docs/CAPABILITIES.md)
- [Security Model](docs/SECURITY_MODEL.md)
- [Compatibility and Migrations](docs/MIGRATIONS.md)
- [Master Specification](docs/PENTA_MASTER_SPEC.md)

## Development checks

```sh
./scripts/go.sh test ./... -count=1
npm --prefix internal/dashboard/web test
./scripts/build-dashboard.sh
./scripts/build-linux.sh
```

PENTAGRA supports authorized audits. Scope checks, bounded execution, secret redaction, and evidence provenance are part of the scan pipeline.
