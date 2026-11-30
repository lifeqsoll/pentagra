# PENTAGRA Security Model

PENTAGRA is designed for infrastructure audits performed with the asset owner's authorization. The application enforces a written scope, explicit action permissions, bounded execution, and evidence provenance. This document describes implemented behavior and its current limits.

## Authorization and scope

- Network scans require a valid scope file and the explicit --ack-authorized flag.
- Each task checks the target, action, category, method, port, time window, rate, concurrency, exclusions, and host budget before it runs.
- DNS answers are not automatically treated as authorized targets. Active adapters re-check each resolved address and omit or deny addresses outside the supplied scope. A domain-only grant does not authorize connections to its resolved IP addresses; include the intended IPs or CIDRs in scope.
- Redirect hops are parsed and checked against scope before each follow-up request. Unsafe schemes, user information, and out-of-scope destinations stop the chain.
- The passive preset excludes active modules. Standard and deep presets select implemented modules but still obey the scope.
- Local inventory requires config_read authorization for local_inventory and reads only allowlisted sources and paths.

## Network checks

- HTTP checks use fixed paths, HEAD requests, selected response headers, and an OPTIONS preflight only when scope permits it. Response bodies are not collected. CORS observations are based on the explicit preflight response.
- TLS checks record protocol, cipher, and certificate metadata. A certificate validation failure is recorded separately from whether the handshake completed.
- Nmap is invoked through the Tool Manager using TCP connect and version detection with XML output. The current module does not invoke NSE scripts or OS detection.
- DNS, HTTP, and Nuclei adapters prefer machine-readable output. Missing tools, unverified tools, timeouts, launch errors, non-zero exits, and parse failures are retained as explicit module outcomes.
- The mail DNS module queries only the scoped domain's MX, TXT, and _dmarc owners. SPF/DMARC findings are emitted only when MX records indicate mail routing.
- The mail transport module supports SMTP ports 25, 465, and 587; POP3 ports 110 and 995; and IMAP ports 143 and 993. It reads greetings/capabilities and negotiates STARTTLS/STLS without authentication or message submission. Certificate hostname, trust-store, validity, protocol, and cipher metadata are recorded.

## PostgreSQL

- External PostgreSQL checks send scoped SSLRequest, optional GSSENCRequest, and a single no-password StartupMessage when an explicit role and database are supplied. They stop before sending a password.
- Authenticated audit uses fixed catalog-only SQL in read-only transactions with timeouts. It does not read user tables or write data.
- Local PostgreSQL checks use known paths, inspect file permissions, and record secret presence without storing secret values.
- Findings use observed evidence. The application does not invent CVEs, CVSS scores, or affected versions.

## Local inventory and secret handling

- Linux inventory reads allowlisted OS, network, process, systemd, firewall, container, and service-configuration metadata. Optional sources have independent statuses so one unavailable command does not abort the inventory.
- Sensitive configuration values, credentials, UUIDs, private keys, tokens, and subscription URLs are redacted before persistence or export.
- Process arguments are filtered for secret-like values. Arbitrary user files and arbitrary filesystem paths are not collected.
- Reports, task results, and scan state are stored locally in the workspace. Report output is private and does not overwrite existing files.

## Tool execution and persistence

- External executables are resolved only through the embedded Tool Manager catalog. Adapters pass argument vectors directly; they do not construct shell commands or hardcode executable paths.
- Tool version checks and scanner processes have timeouts and output limits. Scans do not install or update tools automatically.
- SQLite stores scan checkpoints and graph-ready entities. Resume revalidates the current scope and upserts stable scan-scoped IDs.
- Agent plans and scratch work are outside the product docs in the ignored .work/ directory.

## Known limits

PENTAGRA is an audit orchestrator, not a guarantee that a system is secure. Service/version detection and response metadata can be incomplete or misleading. External tools must be installed and verified before their adapters can run. The local web dashboard, graph browser, plugins, and differential scan UI are not implemented yet. Scope and owner authorization remain the operator's responsibility.
