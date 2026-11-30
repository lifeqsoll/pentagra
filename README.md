# PENTAGRA

**Pentest Audit & Graph**

PENTAGRA is a local workspace for authorized infrastructure security audits. The executable and command-line invocation are named **penta**. Use **penta ui** to open the interactive terminal interface and **penta doctor** to check local readiness.

## Current capabilities

- Scope-aware target parsing, planning, rate and concurrency limits, cancellation, SQLite persistence, and resume for orchestrated scans.
- Tool Manager-backed adapters for Nmap, dnsx, subfinder, httpx, and Nuclei, plus built-in DNS, TLS, PostgreSQL, mail, and local Linux collectors.
- Structured Nmap XML and JSON/JSONL parsing, normalized assets, services, findings, evidence, and graph-ready relations.
- Web checks for selected security headers, CORS metadata, fixed diagnostic paths, and scope-validated redirect hops.
- PostgreSQL external protocol checks and authenticated catalog-only read-only audit.
- Linux local inventory with per-source statuses and secret redaction.
- Email DNS checks for MX, SPF, and DMARC, and unauthenticated SMTP, IMAP, and POP3 TLS metadata checks on standard ports.
- Idempotent scan resume and persistence for assets, evidence, findings, and relations.

A local web dashboard and interactive knowledge-graph browser are not implemented yet. The command **penta ui** opens the current terminal UI; it does not claim to be the Phase 7 dashboard.

## Build and launch

The project is written in Go. The scripts/go.sh wrapper is for development and keeps Go caches and temporary files in this workspace. It does not turn PENTAGRA into a script.

Build Linux executables for x86-64, ARM64, and ARMv7:

~~~sh
./scripts/build-linux.sh
./dist/linux-amd64/penta doctor
./dist/linux-amd64/penta ui
cd dist && sha256sum -c SHA256SUMS
~~~

The same architecture build is intended to run on common Linux distributions; the build does not depend on the distribution's C library. Select the matching architecture directory and add it to PATH:

~~~sh
export PATH="$PWD/dist/linux-amd64:$PATH"
penta doctor
penta ui
~~~

After a packaged installation places the executable on PATH, use the same penta commands directly.

## Common commands

List profiles and modules:

~~~sh
penta profiles list
penta modules list
penta tools status
penta doctor
~~~

Preview an authorized plan without starting network actions:

~~~sh
./dist/linux-amd64/penta scan --profile mail-security --target mail.example.test --preset standard --scope examples/mail.scope.example.yaml --ack-authorized --dry-run --json
~~~

Run an authorized audit and save the JSON report inside the workspace:

~~~sh
penta scan --profile mail-security --target AUTHORIZED_DOMAIN --preset standard --scope SCOPE.yaml --ack-authorized --json --output reports/mail-audit.json
~~~

Resume an interrupted scan after revalidating its scope:

~~~sh
penta resume SCAN_ID --scope SCOPE.yaml --ack-authorized --json
~~~

Replace placeholders only with targets and scope limits approved by the asset owner. A scope file and the explicit --ack-authorized flag are required for scans.

## Profiles and modules

Built-in profile IDs are listed by penta profiles list. Current profiles include web/API, DNS, mail security, PostgreSQL, Linux, network services, VPN, and proxy infrastructure.

The mail-security profile queries the target domain's MX, TXT, and _dmarc records. It checks SPF/DMARC policy metadata when MX records exist, and probes standard SMTP/IMAP/POP3 ports that are both selected by the plan and allowed by scope. It sends greetings/capability commands and STARTTLS/STLS upgrades only; it does not authenticate or submit mail.

The network-service-audit module uses Nmap TCP connect and version detection from structured XML output. The deep preset raises Nmap version intensity. Nmap NSE scripts and OS detection are not enabled by this module.

## Tool handling and data

External executables are resolved through the built-in Tool Manager catalog. Missing or unverified tools, launch errors, timeouts, parse failures, and non-zero exits remain visible as per-module statuses. Scans do not install or update tools automatically.

Reports, SQLite state, tool caches, build caches, and temporary files are kept within the workspace by default. Secret-like values are redacted before persistence and export. The scan --output option writes a private report under the workspace and does not overwrite an existing file. The report export command creates a new private file at the requested path.

See [CLI Reference](docs/CLI_REFERENCE.md), [Architecture](docs/ARCHITECTURE.md), [Security Model](docs/SECURITY_MODEL.md), [Implementation Roadmap](docs/IMPLEMENTATION_ROADMAP.md), and [Master Specification](docs/PENTA_MASTER_SPEC.md).

## Development checks

~~~sh
./scripts/go.sh test ./... -count=1
./scripts/build-linux.sh
./scripts/go.sh run ./cmd/penta --help
~~~

PENTAGRA is intended for audits authorized by the owners of the listed systems. Scope checks, explicit port and method policies, bounded execution, and evidence provenance are part of the scan pipeline.
