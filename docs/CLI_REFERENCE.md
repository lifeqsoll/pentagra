# PENTAGRA CLI Reference

The executable and short command are both named `penta`. PENTAGRA means **Pentest Audit & Graph**.

## Launch

```sh
penta
penta tui
penta ui [--port PORT]
penta graph [--port PORT]
penta notes [--port PORT]
penta doctor
penta version
```

`penta` and `penta tui` open the interactive terminal workflow. `penta ui` starts the local web dashboard; `penta graph` and `penta notes` open its graph and notes views. The dashboard binds only to `127.0.0.1`, prints a one-time session URL, and runs until interrupted. Port `0` selects an available port; choose `--port 1..65535` to use a specific local port.

From a source checkout:

```sh
./scripts/build-linux.sh
./dist/linux-amd64/penta ui
cd dist && sha256sum -c SHA256SUMS
```

The build script produces static Linux x86-64, ARM64, and ARMv7 executables. Add the matching directory to `PATH` to use `penta` directly. Native runtime checks cover x86-64; ARM64 and ARMv7 outputs are cross-compiled and checksum-verified, but runtime behavior has not been validated on matching hardware.

## Dashboard views and exports

The local dashboard includes an overview, infrastructure inventory, interactive knowledge graph, findings, evidence, scan history, audit timeline, notes, and reports. The Reports view lists saved report metadata, coverage and limitations, tool versions, and entity counts; it provides a plain-text Markdown preview, JSON/Markdown download, and comparison of two saved scans. Report comparison uses the saved scope and execution plan and retains coverage comparability warnings. The graph view supports node-type filters, text search, selection, connected-node inspection, evidence navigation, node dragging, and camera reset.

Available graph exports are JSON, GraphML, CSV, Mermaid, and DOT. SVG and PNG images are generated in the browser. Notes export to a Markdown ZIP with frontmatter, tags, `[[wikilinks]]`, and stored attachments.

## Discovery and configuration

```sh
penta profiles list
penta modules list
penta tools list
penta tools status
penta config show
penta scope check --file SCOPE.yaml --host AUTHORIZED_HOST --action passive
penta scope check --file SCOPE.yaml --host AUTHORIZED_HOST --action active \
  --port 443 --category web --method POST --allow-post
penta auth-profile validate --file AUTH_PROFILE.yaml
```

An auth-profile is a local YAML file with owner-only permissions. It names actors and roles and refers to bearer tokens, cookies, and form-login credentials through environment-variable names; it never contains credential values. `auth-profile validate` checks the file and that the referenced environment values are present, then prints counts only. It does not authenticate to a target.

Start from [`examples/auth-profile.example.yaml`](../examples/auth-profile.example.yaml), copy it to a private file with mode `0600`, and replace the environment-variable names with names set in the current process environment. The two `user` actors enable a basic cross-account comparison; an `admin` actor enables additional role comparisons. Route and object discovery default to `auto`. Optional object seeds select named test objects from an actor's bounded collection response; they do not prove ownership. `function_access` is an optional, explicit list of exact GET routes and allowed/denied actor roles. PENTAGRA schedules a BFLA comparison only when OpenAPI discovery and actor route observations independently confirm that exact route. Do not put token, cookie, username, or password values in the file.

Configuration YAML is limited to 1 MiB and is rejected before parsing when it exceeds that size.
Human-readable `scan`, `report`, `compare`, `detect`, tool status/install, and `penta tui` output renders terminal control characters as visible escape sequences. Dynamic TUI text and diagnostics are also checked by the credential redactor before display. Report Markdown escapes Markdown syntax; detection and tool diagnostics redact recognizable credential patterns before display.

`penta detect` accepts domains, URLs, IP addresses, CIDRs, and target files. It requires an explicit scope file and authorization acknowledgment. It collects DNS record metadata, TLS certificate metadata, and allowlisted HTTP `HEAD` response headers only; it does not read response bodies, follow aliases or redirects, expand CIDRs, inventory local files, or identify CMS, REST/GraphQL/SOAP, OAuth/OIDC/SAML, or WebSocket implementations. Those categories remain unknown unless a supported audit module provides evidence. Run a local inventory with an orchestrated local profile, for example `penta scan --profile linux-vps --local` with the required scope and acknowledgment.

```sh
penta detect --target AUTHORIZED_TARGET --scope SCOPE.yaml \
  --ack-authorized --non-interactive --json
penta detect --target-file targets.txt --scope SCOPE.yaml \
  --ack-authorized --json
```

## Scan

A scan requires a built-in profile, an explicit scope file, and `--ack-authorized`. Use `--dry-run` to validate and print the plan without running adapters or creating a scan record. `scope_preview` separates exact domain grants, wildcard domain grants, IPs, and CIDRs in the file from the targets selected for this plan. The preview also records scope expiry, the scope reference, exclusions, policy limits, and the selected run budget when applicable. Check each planned task for its method, port, and any scope denial. `adaptive_work_unplanned` indicates that later work depends on evidence from an actual run.

```sh
penta scan --profile PROFILE --target AUTHORIZED_TARGET \
  --preset standard --scope SCOPE.yaml --ack-authorized --dry-run --json
```

Select modules or adjust execution limits with `--modules`, `--exclude`, `--ports`, `--threads`, `--rate`, or `--timeout`:

```sh
penta scan --profile network-service-audit --target AUTHORIZED_IP \
  --modules network-service-audit --ports 22,443,8443 --preset standard \
  --scope SCOPE.yaml --ack-authorized --json
```

The web profile checks security headers and version metadata from scoped HEAD responses, sends one OPTIONS CORS preflight only when `OPTIONS` is allowed, and follows at most five root-response redirects manually. Each redirect hostname and resolved IP must pass the same scope checks; loops and changed out-of-scope DNS answers stop the chain. Fixed diagnostic GET checks run only when `GET` is allowed and read at most 4 KiB per response. Bodies are not stored. Route/form/OpenAPI inventory is available by explicitly selecting `web-route-discovery`; it uses bounded same-origin GET requests and does not submit forms or invoke API operations.

The adaptive `blackbox-full` profile starts with the scoped DNS/TLS/HTTP baseline and pinned read-only Nuclei templates. When HTTP response metadata confirms a web service, it adds bounded same-origin GET route discovery and then read-only SQL parameter differential and inert XSS reflection checks for eligible discovered GET parameters. POST forms are recorded during discovery. The initial `scan` command cannot authorize a POST marker: first run discovery, inspect the saved report and exact routes, then resume with `--allow-post` and repeat `--allow-post-route /path` for every approved route. A marker is submitted only if the scope grants `allow_post: true` and each exact path matches an eligible discovered form. The profile sends one plain marker to one eligible text field per approved safe form, up to its configured candidate budget. The report records route, parameter, marker ID and whether it may remain. A durable attempt checkpoint is written before network I/O; unknown outcomes are not replayed on resume, even after fresh consent. No generic cleanup request is made. If `--auth-profile` is supplied, the profile schedules an authenticated same-origin GET route observation per configured actor and confirmed web origin. It compares objects only when at least two supported actors share a role and discovery provides a safe OpenAPI GET collection/detail pair. This comparison samples at most three supported IDs per collection and at most eight same-role peers per task. It reports an unverified, low-severity BOLA candidate only when the peer's collection omits an object but its detail GET returns the same ID and canonical response as the source actor. Optional object seeds can select declared test IDs from the owner's collection but do not establish ownership. If the auth-profile contains `function_access` rules, a separate BFLA stage compares an explicitly allowed-role actor and denied-role actor for exact, non-parameterized GET routes supported by either a scoped OpenAPI operation or safe same-origin crawler evidence. The allowed role must have a successful route observation; the denied role may have a successful response or an observed 401/403/404. PENTAGRA re-fetches both actors through the shared request gate. Matching bounded canonical JSON produces a low-severity unverified candidate; an authorization denial is recorded as a checked outcome and never creates a finding. The configured role expectation may be wrong, so manual review is required. These checks do not cover non-GET functions, parameterized routes, or business-logic workflows. Authenticated requests require `policy.authenticated_audit: true`, an allowed HTTP GET, and an exact auth-profile origin match. Only bearer and cookie environment references are applied at runtime; form login is not supported. Same-origin redirects are followed manually after origin and scope revalidation; cross-origin and out-of-scope redirects are not followed. Every request is paced and scope-checked, and response bodies, raw object IDs, and credential values are not stored. Adaptive stages are persisted in the scan plan before they run, and `penta resume SCAN_ID` rebuilds them from saved route evidence and rechecks the current scope. Active ZAP rules and non-web protocol-specific audits remain coverage gaps. It does not prove that a target is secure.

```sh
penta scan --profile blackbox-full --target https://AUTHORIZED_WEB_HOST \
  --ports 443 --scope SCOPE.yaml --ack-authorized --json
```

After the read-only discovery finishes, review the discovered routes in the report. POST flags on the initial scan are rejected. Use the reviewed exact paths only when resuming:

```sh
penta resume SCAN_ID --scope SCOPE.yaml --ack-authorized \
  --allow-post --allow-post-route /feedback --allow-post-route /reviews --json
```

The scope grant, `--allow-post`, and each exact path are separate gates. Resume requires the route selection and confirmation again before any still-pending marker can run.

The auth-profile is a private local YAML file containing actor aliases, roles, an exact web origin, and environment-variable names for credentials. Keep it owner-readable only; credential values are read from the environment at runtime. A resume requires the same profile ID and a fingerprint match for its normalized origin, actor configuration, and credential references; only the digest and safe actor descriptors are persisted.

```sh
penta scan --profile blackbox-full --target https://AUTHORIZED_WEB_HOST \
  --ports 443 --scope SCOPE.yaml --auth-profile PRIVATE_AUTH_PROFILE.yaml \
  --ack-authorized --json
```

`blackbox-full` has an overall run budget of 90 minutes by default. Set `--run-budget` from 90m through 180m to change it. If the budget expires, PENTAGRA saves completed results and pending task checkpoints, marks the report partial, and prints a resume command in text mode. It also reports the remaining eligible task count and the sum of their configured task timeouts. Adapter request counts and future adaptive work remain unknown, so this is a task-budget envelope, not a wall-clock forecast. Resume the same scan ID with the current scope and authorization acknowledgement; each resume run receives a fresh 90-minute budget by default, or a new value from 90m through 180m.

```sh
penta scan --profile blackbox-full --target https://AUTHORIZED_WEB_HOST \
  --ports 443 --scope SCOPE.yaml --ack-authorized --run-budget 150m

penta resume SCAN_ID --scope SCOPE.yaml --ack-authorized --run-budget 120m
```

`--run-budget` is only available for `blackbox-full`. A paused audit is not resumed automatically; use the saved scan ID and reauthorize the current scope before continuing.

```sh
penta scan --profile rest-api --target https://AUTHORIZED_API_HOST \
  --modules web-route-discovery --ports 443 --scope SCOPE.yaml \
  --ack-authorized --json
```

The mail profile audits MX, SPF, DMARC, and DNSSEC metadata and can inspect SMTP, IMAP, and POP3 transport security when the selected ports and scope allow those checks. SMTP probes follow MX priority; each MX hostname and resolved address must be in scope, and expansion is bounded. IMAP and POP3 use the supplied target host. The checks do not authenticate or submit mail. Add `--dkim-selector SELECTOR` once per known selector to query DKIM; PENTAGRA does not guess or enumerate selectors and omits the public-key value from reports.

POST requires `policy.allow_post: true`, `POST` in `allowed_methods`, and a separate `--allow-post` confirmation. For adaptive `blackbox-full`, the initial `scan` cannot carry this confirmation: after discovery, inspect the saved report and resume with `--allow-post` plus exact paths through repeatable `--allow-post-route /path`. `penta scope check` accepts `--allow-post` to check the scope policy without a network request. These controls do not authorize PUT, PATCH, DELETE, or business transactions. Other built-in profiles do not send POST requests. Every resume requires fresh `--allow-post` and exact route selections before a still-pending marker can run.

```sh
penta scan --profile mail-security --target AUTHORIZED_DOMAIN \
  --dkim-selector selector1 --dkim-selector selector2026 \
  --scope SCOPE.yaml --ack-authorized --json
```

DNSSEC results use the configured recursive resolver's AD assertion and returned signatures. PENTAGRA does not independently validate the full DNSKEY/DS chain, and missing observed signatures are not reported as vulnerabilities.

AXFR is an opt-in module and is not included in the default DNS profile plan. It sends one bounded TCP transfer request per explicitly selected nameserver task, only after the nameserver, zone, port, and resolved IP pass scope authorization. The response is capped at 512 records and 1 MiB; individual zone owners and values are omitted.

```sh
penta scan --profile dns-server --target AUTHORIZED_NAMESERVER \
  --modules dns-zone-transfer --axfr-zone AUTHORIZED_ZONE --ports 53 \
  --scope SCOPE.yaml --ack-authorized --json
```

The scope must include both the nameserver and zone, allow TCP/53, category `dns`, method `DNS_AXFR`, active scanning, and the nameserver's IP address. The DNSSEC check remains passive and is enabled by the `dns-server` and `mail-security` defaults.

Supported presets are `passive`, `standard`, and `deep`; the default is `standard`. `passive` excludes active modules. `standard` uses light Nmap service detection and fixed SMB/SSH NSE metadata checks. `deep` raises Nmap service-detection intensity, adds SMB/RDP NSE metadata checks, and includes additional pinned medium-severity Nuclei HEAD templates. For either active preset, confirmed open FTP endpoints receive one unauthenticated `AUTH TLS` capability check, while confirmed Redis endpoints receive one bounded `PING`. Both active presets remain subject to the same scope, selected ports, rate, concurrency, and timeout limits. Nmap does not accept arbitrary scripts or enable OS detection or host-discovery expansion.

### Execution path and adapter coverage

Every profile, including a single-target scan, runs through the planner and orchestrator. The same scope checks, adapters, SQLite checkpoints, and resume behavior apply to local and network profiles. Plans are limited to 25,000 tasks; reduce targets, ports, or modules when a plan exceeds the limit. Use `--dry-run` to validate and print a plan without running adapters or creating a scan record.

All implemented built-in modules have adapters, including DNS, email, TLS, HTTP, Nuclei, Nmap, local inventory, panel fingerprinting, PostgreSQL, MySQL/MariaDB, MongoDB, Elasticsearch/OpenSearch, Docker API, and Kubernetes API checks. `penta modules list` shows catalog state, adapter availability, and required external-tool status separately. Use `penta modules list --config CONFIG.yaml` to read tool settings from a specific config file. Missing adapters fail preflight before SQLite is opened; missing external binaries remain explicit per-module outcomes.

Every scan profile creates resumable SQLite task records. For exact profile/module coverage and technical limits, see [Current Execution Coverage](CAPABILITIES.md).

| Option | Meaning |
|---|---|
| `--profile ID` | Select an embedded audit profile. |
| `--target TARGET` | Add a domain, URL, IP, or CIDR. May be repeated where supported. |
| `--target-file PATH` | Read one target per line where supported. |
| `--modules ID` | Include a module; may be repeated. Opt-in modules such as `dns-zone-transfer` run only when explicitly selected. |
| `--exclude ID` | Exclude a module from the initial plan and adaptive stages. May be repeated. Resume retains the saved exclusions. |
| `--ports LIST` | Select TCP ports or ranges, such as `80,443,8000-8010`. |
| `--preset NAME` | Select `passive`, `standard`, or `deep`. |
| `--threads N` | Set concurrency without exceeding scope limits. |
| `--rate N` | Set requests per second without exceeding scope limits. |
| `--timeout DURATION` | Set a task timeout within module limits. |
| `--dry-run` | Validate and print the plan without running modules. |
| `--scope PATH` | Load the explicit YAML authorization scope. |
| `--ack-authorized` | Confirm authorization for the listed target. |
| `--local` | Run a supported local read-only profile against the local host. |
| `--json` | Write a structured JSON report to stdout. |
| `--output PATH` | Save a private report inside the workspace; existing files are not overwritten. |
| `--dkim-selector LABEL` | Query one explicit DKIM selector; may be repeated up to 16 times with `email-dns-audit`. |
| `--axfr-zone DOMAIN` | Set the one zone for an explicitly selected `dns-zone-transfer` task. |

The PostgreSQL profile accepts `--pg-user`, `--pg-database`, and `--pg-password-env`. The password is read from the named environment variable and is not placed in argv or report output. Authenticated checks require explicit scope permission and use catalog-only read-only transactions.

The `mysql` profile checks a MySQL/MariaDB endpoint only on a port explicitly selected by the target or `--ports` and authorized by the scope. It performs a passwordless protocol check; it has no credential flags and does not issue SQL.

```sh
penta scan --profile mysql --target AUTHORIZED_DB:3306 --ports 3306 \
  --preset standard --scope SCOPE.yaml --ack-authorized --json
```

The scope must allow category `mysql`, method `MYSQL_CAPABILITY`, and port `3306` (or the selected port). A domain target also needs its resolved destination IPs listed in scope for the active connection.

The `mongodb` profile sends a fixed `hello` followed by one read-only `listDatabases` request only when the server's wire-version metadata permits it. It retains the database count, not database names, and reads no collections or documents.

```sh
penta scan --profile mongodb --target AUTHORIZED_DB:27017 --ports 27017 \
  --preset standard --scope SCOPE.yaml --ack-authorized --json
```

The scope must allow category `mongodb`, method `MONGODB_CAPABILITY`, and the selected TCP port. Domain targets also require the destination IP to be explicitly in scope. The adapter attempts TLS first; certificate identity is checked separately by `tls-audit`.

The service API profiles issue only fixed unauthenticated GET requests and need explicit scope grants for their category, method, and selected port. A domain target also requires its resolved IP addresses to be in scope. Known service ports infer the scheme; custom ports require `http://` or `https://` in the target.

```sh
penta scan --profile search-api --target http://AUTHORIZED_SEARCH:9200 \
  --ports 9200 --preset standard --scope SCOPE.yaml --ack-authorized --json

penta scan --profile docker-api --target http://AUTHORIZED_DOCKER:2375 \
  --ports 2375 --preset standard --scope SCOPE.yaml --ack-authorized --json

penta scan --profile kubernetes-api --target https://AUTHORIZED_K8S:6443 \
  --ports 6443 --preset standard --scope SCOPE.yaml --ack-authorized --json
```

The scope methods are `SEARCH_API_GET`, `DOCKER_API_GET`, and `KUBERNETES_API_GET`; categories are `search`, `docker_api`, and `kubernetes_api`. Search checks only `GET /`. Docker checks `GET /version` and at most one running-container summary; Kubernetes checks `GET /version` and at most one namespace summary. Raw response bodies and identifying list fields are discarded. HTTPS certificate identity is not checked by these profiles; use `tls-audit` separately.

## Resume and reports

```sh
penta resume SCAN_ID --scope SCOPE.yaml --ack-authorized --json
penta report --input reports/scan.json --format markdown --output reports/scan.md
penta report --scan-id SCAN_ID --list-attempts
penta report --scan-id SCAN_ID --attempt 1 --variant technical --language all
penta compare BASE_SCAN_ID CURRENT_SCAN_ID --json \
  --output reports/scan-comparison.json --fail-on-change
penta compare BASE_SCAN_ID CURRENT_SCAN_ID --markdown
```

Resume reauthorizes pending tasks against the newly supplied scope, applies the stricter rate and concurrency limits, and schedules incomplete tasks. A renewed grant can clear a denial inherited only from an expired saved scope; removed targets and ports remain denied. Results are upserted using stable scan-scoped identifiers. On Linux, a per-scan OS lock prevents a second live process from resuming the same scan; after an unclean process exit, the next resume records the interrupted attempt as failed and starts a new numbered attempt while retaining valid checkpoints. Older running records without the ownership marker are rejected for manual review so a newer binary cannot mistakenly steal a live scan from an older process. Persistent scan execution currently requires Linux. `penta report` validates an existing JSON report and exports Markdown or JSON; both formats include the report `schema_version`, PENTAGRA/tool version metadata, backend-derived coverage, and sanitized limitations. If the application build version is unavailable, it is labeled `unknown`. Reports with unknown or incomplete coverage explicitly state that absence of findings does not establish that no issues exist. Older stored reports normalize missing check data to unknown coverage when read. Standalone HTML and SARIF reports are not available. Imported evidence is sanitized, marked as imported, and has confidence recalculated from its provenance, so supplied verification labels are not trusted. Markdown goes to stdout by default; terminal control characters in report text are rendered as visible escape sequences. Its 14 sections are Executive Summary, Engagement Information, Scope and Restrictions, Methodology, Execution Overview, Coverage and Limitations, Asset Inventory, Findings Summary, Detailed Findings, Evidence References, Remediation Recommendations, Tool Versions, Execution Errors, and Conclusion.

With `--scan-id`, `penta report` reads the latest saved report from the workspace database. Add `--attempt` to export a specific attempt. When a new attempt starts, PENTAGRA archives the previous numbered report, including any saved pause details. A missing historical report returns an error. Read-only export leaves the database unchanged. History starts with snapshots that are still available when the updated build begins a new attempt.

`--list-attempts` prints attempt numbers, status, timestamps, and report availability for one scan. `current` identifies the latest saved report, `archived` identifies an earlier snapshot, and `missing` means that attempt has no numbered report available. Use `--format json` for a machine-readable list.

`penta compare` reads two saved reports and scan plans from the local SQLite database without modifying it. Comparison schema version 2 compares scope exclusions, effective target URLs/schemes, profile/preset/module selection, explicit ports, task selections, assets, services, findings, evidence, relations, coverage, execution outcome, and tool/module versions using stable IDs (with deterministic derived IDs for legacy entities lacking one). It reports added, removed, changed, unchanged, not-observed, and indeterminate entities. A removal requires comparable scope and plan plus full required coverage in both scans. That comparison includes the recorded check IDs and required flags per module execution and which optional checks completed. With comparable checks and full base coverage, an entity missing from an incomplete current scan is `not_observed`. A mismatch or incomplete base coverage produces `indeterminate` for an entity present in only one scan. Comparability warnings are included. JSON changes include sanitized before/after records and evidence reference additions/removals.

`--json` prints JSON; `--markdown` prints a Markdown summary with comparability warnings. These flags cannot be combined. `--output` writes the selected format as a private mode-0600 artifact inside the workspace and never overwrites an existing file. `--fail-on-change` returns exit status 2 for added/removed/changed entities, not-observed entities, or indeterminate comparisons; other command errors exit 1. This supports basic CI gating, but there is no severity threshold, SARIF conversion, or CI-specific scan policy yet.

Comparison uses the recorded original and resume scope declarations when available. Reordering grants or restating the same expiration in another timezone keeps them comparable. For older reports without the resume scope details, a changed or unavailable scope reference prevents conclusions about additions and removals.

Comparison removes the scan ID prefix from module execution IDs before matching checks. Completed route discovery checks match by stable route evidence references.

Executable plugins are not loaded. Before any plugin support is enabled, the project requires a versioned manifest, signature verification, process isolation, Tool Manager-only executable resolution, explicit scope/action declarations, bounded output/resources, deadlines/cancellation, strict structured-output validation, and secret-redaction tests. The dashboard provides interactive graph filters and exports, but PENTAGRA has no general-purpose graph query language or analytics CLI.

## Tool installation

Tool installation requires an explicit confirmation flag. Tools are installed into the workspace-managed directory from pinned catalog entries.

```sh
penta tools install TOOL_ID --yes
penta tools update TOOL_ID --yes
penta setup --preset core --yes
```

Scans do not install or update tools automatically. Use `penta tools status` to inspect missing, unverified, or unsupported tools and their recorded reasons.

### Saved audit history

Open **Saved Audits** in `penta tui` to read local history. Each page holds up to 100 entries, sorted by most recent update. Browsing the archive and report preview are read-only. From an audit's detail view, press `r` to resume that scan ID. Enter the path to the current scope file, review the selected scan and scope path, then type `YES`. Resume uses the existing CLI reauthorization path. Pending POST checks remain disabled because the TUI does not pass `--allow-post`. The TUI run has a 90-minute context budget and preserves the normal scan checkpoints if cancelled.

| Key | In the archive | In a report |
| --- | --- | --- |
| ↑ / ↓ | Select an entry or scroll its details | Scroll by line |
| ← / → | Load newer or older entries | Pan across wide tables |
| PgUp / PgDn | Move by one screen | Scroll by one screen |
| Home / End | Jump within the loaded page or details | Jump to the first or last line |
| Enter | Open details, then open the saved report | |
| r | Reload the entry list, or resume the selected audit from its detail view | |
| l | Cycle through English, Russian and bilingual output | Change the report language |
| v | | Cycle through client, technical and combined reports |
| Esc | Return to the previous screen | Return to the selected entry |

Bilingual mode uses English controls. Task counts cover recorded checkpoints only. Failed and cancelled tasks appear separately. Coverage stays unknown when a report is missing or belongs to a different attempt. **Archive 1/2** means the saved report comes from attempt 1 and the latest attempt is 2. The preview reads both numbers together when it opens. Reopen the report to check for updates.

A report saved at a deadline includes the reason for the pause, remaining task count, and sum of configured task timeouts. JSON exports include these values under `continuation`. Markdown shows the same values in an **Audit Continuation** section. The estimate describes the queue at the time of the saved attempt. Actual duration can differ.

Resume requires pending, running, failed, cancelled, or otherwise incomplete work. A completed audit without outstanding tasks cannot be resumed. This action only resumes the selected scan. Starting an independent audit and adding a linked pass are not available from the archive yet.

See the synthetic [client report](examples/blackbox-client-report.ru.md) and [technical report](examples/blackbox-technical-report.ru.md) in Russian.
