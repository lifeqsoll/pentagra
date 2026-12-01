# Current Execution Coverage

PENTAGRA currently has two scan paths. The built-in profile runner handles one target at a time and writes a JSON report. The planner and orchestrator handle multi-target plans, module selection, presets, scheduling, SQLite checkpoints, and resume. Coverage differs between them.

## Orchestrator adapters

These eight modules currently have adapters registered in the planner/orchestrator:

| Module | Current behavior |
|---|---|
| `dns-inventory` | Structured DNS record collection through the Tool Manager-backed `dnsx` adapter. |
| `email-dns-audit` | Built-in MX, SPF, and DMARC metadata checks. |
| `mail-starttls-audit` | Built-in unauthenticated mail greeting and TLS metadata checks. |
| `passive-subdomain-discovery` | Passive subdomain collection through `subfinder`. |
| `tls-audit` | One scoped TLS handshake and certificate metadata check per task. |
| `http-analysis` | Scoped HTTP metadata and fixed-path checks through `httpx`. |
| `web-template-audit` | Workspace-pinned Nuclei templates using the configured read-only request set. |
| `network-service-audit` | Scoped TCP connect and service/version checks through Nmap XML output. |

The module catalog currently contains eight additional IDs without orchestrator adapters: `core-inventory`, `linux-inventory`, `network-inventory`, `panel-fingerprint`, `postgres-capability`, `postgres-inventory`, `proxy-inventory`, and `vpn-inventory`. A planned task for one of these IDs returns `failed_start` with the reason `no adapter is registered for the selected module`.

Some of those functions are available through the built-in profile runner, but that does not make them available to planner features such as module selection, multi-target execution, or resume. The catalog's `implemented` label alone does not indicate orchestrator adapter coverage.

## Built-in profile runner

When `penta scan` receives one target and no planner-specific options, it uses the built-in profile runner. It currently supports:

- Web metadata profiles: `https-landing`, `web-application`, and `rest-api`.
- `dns-server`.
- PostgreSQL external protocol checks, optional authenticated catalog-only checks, and local configuration checks through `postgresql`.
- Remote or local `proxy-vpn` metadata collection.
- Local read-only profiles: `linux-vps`, `internal-network`, `vpn`, and `proxy-infrastructure`.

This path does not use the orchestrator scheduler or its SQLite task checkpoints and cannot resume a profile run.

## Which path a scan uses

Planner/orchestrator mode is selected for `mail-security`, `passive-attack-surface`, and `network-service-audit`, and when the command includes multiple `--target` values, `--target-file`, `--modules`, `--exclude`, `--ports`, `--dry-run`, or an explicit `--preset`, `--threads`, `--rate`, or `--timeout` option. `--dry-run` only prints the plan. A real planner run that selects a module without a registered adapter records a failed task rather than running the built-in profile implementation.

The profiles `mail-security`, `passive-attack-surface`, and `network-service-audit` use modules that are all registered in the orchestrator and route there automatically. Web profiles also use registered adapters. The `postgresql`, `proxy-vpn`, and local inventory profiles include modules that are not registered there; run them through the built-in profile path until their adapters are implemented.

## Coverage limits

- PENTAGRA is not currently a replacement for a full pentest toolchain. It coordinates the supported checks above and presents normalized results; independent tools remain necessary for checks outside this coverage.
- Nmap performs TCP connect and service/version identification on selected scoped ports. The adapter does not run NSE scripts, OS detection, or host-discovery expansion.
- The TLS adapter records one negotiated protocol and cipher per connection. It does not enumerate every protocol version or cipher suite supported by a server.
- `deep` raises Nmap version intensity. The Nuclei adapter uses the same pinned template set in `standard` and `deep`.
- Mail DNS collection records MX hosts, but the current mail transport adapter resolves the supplied target's A/AAAA records. It does not yet use MX targets for SMTP checks.
- The module and profile catalog describes intended functionality; `penta modules list` does not currently show whether an adapter is registered for planner execution.
- `compare` and `update` are unavailable commands. No differential scan or plugin workflow is implemented.

Scope authorization remains in force for every scan path. A domain grant does not authorize connections to its resolved IP addresses; list authorized IPs or CIDRs in the scope file when active checks need them.
