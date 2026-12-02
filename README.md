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

The database, reports, managed tools, Go caches, temporary files, and build outputs stay in the workspace by default. Sensitive values are redacted before persistence and export.

## Documentation

- [CLI Reference](docs/CLI_REFERENCE.md)
- [Dashboard Guide](docs/DASHBOARD.md)
- [Architecture](docs/ARCHITECTURE.md)
- [Current Execution Coverage](docs/CAPABILITIES.md)
- [Security Model](docs/SECURITY_MODEL.md)
- [Master Specification](docs/PENTA_MASTER_SPEC.md)

## Development checks

```sh
./scripts/go.sh test ./... -count=1
npm --prefix internal/dashboard/web test
./scripts/build-dashboard.sh
./scripts/build-linux.sh
```

PENTAGRA supports authorized audits. Scope checks, bounded execution, secret redaction, and evidence provenance are part of the scan pipeline.
