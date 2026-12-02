# PENTAGRA Security Model

PENTAGRA is designed for infrastructure audits performed with the asset owner's authorization. The application enforces written scope, explicit action permissions, bounded execution, and evidence provenance. This document describes implemented behavior and known limits.

## Authorization and scope

- Network scans require a valid scope file and the explicit `--ack-authorized` flag.
- Each task checks the target, action, category, method, port, time window, rate, concurrency, exclusions, and host budget before it runs. Shared scan-wide and per-module rate gates pace task starts and adapter follow-up requests. Its execution context also ends at the earlier of the configured task timeout, engagement expiry, or the end of the active authorized time window.
- Auto-detect applies the same execution deadline and shares the scope host budget across DNS-resolved addresses, not just the input target list.
- DNS answers are not automatically treated as authorized targets. Active adapters re-check resolved addresses and omit or deny out-of-scope addresses. A domain-only grant does not authorize connections to its resolved IPs; include intended IPs or CIDRs in scope.
- Redirect hops are parsed and checked against scope before follow-up requests. Unsafe schemes, user information, loops, and out-of-scope destinations stop the chain. The HTTP adapter follows at most five HEAD redirects manually, re-resolves each hostname, authorizes every returned IP, and passes only the allowed IP set to httpx. A DNS answer that changes to an unauthorized address stops the chain before another request.
- The `passive` preset excludes active modules. `standard` and `deep` remain subject to scope; current planner adapter coverage and profile routing are documented in [Current Execution Coverage](CAPABILITIES.md).
- Local inventory requires `config_read` authorization for `local_inventory` and reads only allowlisted sources and paths. Network inventory reads interface addresses, Linux IPv4/IPv6 route tables, and TCP/UDP listener ports; it does not probe those destinations or infer process ownership from a port.

## Network checks

- HTTP checks use HEAD requests for root metadata and fixed diagnostic paths, plus one OPTIONS preflight only when scope permits it. The preflight sends a synthetic `Origin` and asks whether GET is allowed; a reflected origin is reported only when credentials are enabled and GET is allowed. A wildcard origin combined with credentials is reported as an informational contradiction, not as proof that browsers permit credentialed access. Fixed-path GET checks run only when GET is explicitly authorized for the host and each resolved IP. GET is restricted to `/metrics`, `/actuator`, `/actuator/health`, `/health`, `/swagger`, `/openapi.json`, `/graphiql`, `/.git/HEAD`, and `/.env`; httpx reads at most 4 KiB per response, records status and allowlisted headers, and does not store response bodies or follow GET redirects. A successful status is evidence that the route responds, not proof that sensitive content is readable. HTTP requests keep the configured URL scheme and do not fall back to another scheme or port.
- TLS checks record negotiated protocols and ciphers, peer-certificate count, verified-chain count, leaf validity dates, and SANs. The baseline uses the configured/system trust roots and verifies the requested hostname; mismatch, expiry, and trust errors remain distinct evidence categories even when verification prevents a completed handshake. The Common Name is reported as subject metadata but is not used as a hostname-validation fallback.
- Nmap is invoked through the Tool Manager using TCP connect, service/version detection, and XML output. IPv4 and IPv6 targets run in separate invocations, with `-6` enabled for IPv6. A fixed allowlist runs `smb-protocols`, `smb2-security-mode`, and `ssh2-enum-algos` in `standard`; `deep` adds `smb-security-mode` and `rdp-enum-encryption`. When Nmap identifies an open FTP control service on the selected TCP port, PENTAGRA reauthorizes the exact IP and port and sends one `AUTH TLS` command after reading a bounded FTP greeting. It sends no username, password, or file/data command and does not start a TLS handshake. Only a clear `AUTH TLS` refusal creates a finding; authentication-required, temporary, malformed, and timeout outcomes do not claim that TLS is unavailable. Raw FTP replies are discarded. TLS-wrapped FTP is not sent a plaintext command and is reported as a partial check. When Nmap identifies Redis on the selected open TCP port, PENTAGRA reauthorizes the exact IP and port, then sends one RESP `PING` without credentials. The response reader is capped at 256 bytes, uses the task deadline with a five-second maximum, and records only a categorical result; timeout is reported separately. No keys, server information, clients, or configuration are requested. A successful `PONG` confirms only unauthenticated access to `PING`. TLS-wrapped Redis is not sent plaintext and is reported as a partial check. Nmap output is filtered to the original authorized targets and selected TCP port before normalization. The adapter does not accept caller-provided scripts, script arguments, or category-wide NSE selectors. Script output is bounded and redacted before normalization. These are active protocol checks against explicitly selected ports; Nmap's `safe` category label is not a guarantee of zero service impact. OS detection and host-discovery expansion remain disabled.
- DNS, HTTP, and Nuclei adapters prefer machine-readable output. Missing or unverified tools, timeouts, launch errors, non-zero exits, and parse failures remain explicit module outcomes.
- Mail DNS checks query the scoped domain's MX, TXT, and `_dmarc` owners. Mail transport checks read greetings/capabilities and negotiate STARTTLS/STLS without authentication or message submission.
- DNSSEC checks request the DO bit for a fixed A/AAAA/CNAME/NS/MX/TXT/CAA/SOA set and report signatures observed plus the configured recursive resolver's AD assertion. PENTAGRA does not independently validate the full DNSKEY/DS chain; a missing signature is not a vulnerability finding.
- DKIM checks are limited to selector labels explicitly supplied by the operator. PENTAGRA does not guess selectors; evidence records selector provenance and key metadata while omitting `p=` key material.
- AXFR is opt-in and omitted from default profiles. It requires explicit selection of `dns-zone-transfer`, one zone value, and scope authorization for the nameserver, zone, TCP/53, and the resolved nameserver IP. It sends one TCP AXFR query per task, requires matching opening/closing SOA records for a complete-transfer finding, caps collection at 512 records/1 MiB, and discards record owners and values. If the server returns a valid opening SOA before the cap, the report records only a partial, lower-bound exposure finding; a pre-acceptance failure does not create a finding.
- SMTP transport checks follow MX priority and require each expanded MX hostname and resolved address to be in scope. Expansion and connection counts are bounded; IMAP and POP3 use the supplied host.
- Nuclei uses the workspace-pinned PENTAGRA HEAD template set, disables updates and external callbacks, and does not follow redirects automatically.

## PostgreSQL

- External PostgreSQL checks send a scoped SSLRequest, optional GSSENCRequest, and a single no-password StartupMessage when an explicit role and database are supplied. They stop before sending a password.
- Authenticated audit uses fixed catalog-only SQL in read-only transactions with timeouts. It does not read user tables or write data.
- Local PostgreSQL checks use known paths, inspect file permissions, and record secret presence without storing secret values.
- Findings use observed evidence. PENTAGRA does not invent CVEs, CVSS scores, or affected versions.

## MySQL and MariaDB

- The `mysql` profile requires an explicitly selected port allowed by scope; no default port is inferred. The adapter parses one bounded greeting and, when TLS is advertised, attempts TLS 1.2 or 1.3 before continuing. It does not validate certificate identity; run the separately scoped `tls-audit` profile against the same endpoint for certificate inspection.
- It sends one protocol handshake response with an empty username and zero-length authentication data, then reads one server reply. It does not send a password, SQL statement, database command, or plaintext fallback after failed TLS negotiation.
- Evidence keeps only a validated server version, an allowlisted authentication plugin label (`other` for unknown names), TLS negotiation metadata, and a categorical login result. Server error text and authentication challenge bytes are discarded. A finding is emitted only for a valid OK reply and is limited to acceptance of the empty-user handshake; it does not establish access to database contents.

## MongoDB

- The `mongodb` profile requires an explicitly selected port allowed by scope. For each authorized IP it attempts one TLS 1.2–1.3 handshake with a 3-second limit; if that attempt fails or reaches its limit while the task remains active, a separately authorized connection may try the fixed plaintext protocol. Every additional connection uses both the scan-wide rate gate and the module-specific rate cap, so the lower applicable limit is preserved for TLS fallback and additional resolved addresses. The overall task timeout and cancellation do not trigger plaintext retry, and it never falls back after TLS succeeds. The probe does not validate certificate identity; use the separately scoped `tls-audit` profile for that check.
- The adapter sends one OP_MSG `hello`, then only when the returned wire-version range supports it sends one read-only `listDatabases` request to `admin`, with `nameOnly:true` and `authorizedDatabases:true`. It sends no credentials or write/admin commands and reads no collections or documents.
- It validates bounded OP_MSG frames and BSON documents, then discards database names, topology arrays, arbitrary fields, and raw server errors. Evidence contains only scalar wire-version metadata, a coarse role, TLS version/cipher, database count, and categorical command status. A finding requires a successful unauthenticated listing with at least one database name and is limited to database-name visibility; it does not prove access to collections or documents.

## Search, Docker, and Kubernetes APIs

- The `search-api`, `docker-api`, and `kubernetes-api` profiles use fixed unauthenticated GET requests on one scoped domain or IP and an explicitly allowed TCP port. They do not send credentials, follow redirects, load kubeconfig or Docker credentials, or accept user-supplied paths.
- Search checks only `/`. Docker reads `/version` and then requests a versioned running-container list limited to one item. Kubernetes reads `/version` and then requests a namespace list limited to one item. The parser rejects a list response containing more than one item.
- Only validated product/version metadata and the list count are retained. Container identifiers/names/images/labels/ports, namespace names and metadata, response bodies, and raw server errors are discarded. A result proves only that the named read operation returned a valid response; it does not establish write, execution, workload, index, or document access.
- Each DNS answer is checked against scope and pinned for the connection; at most four authorized addresses are contacted. Redirects are not followed and response bodies are capped at 32 KiB. HTTPS negotiates TLS 1.2–1.3, but certificate identity is not verified by this adapter; run the separately scoped `tls-audit` profile for certificate checks.

## Local inventory and secret handling

- Linux inventory reads allowlisted OS, kernel, interface, route, listener, process, systemd, firewall, container, and service-configuration metadata. Optional commands and route tables have independent statuses so one unavailable source does not abort the inventory.
- Allowlisted config files are capped at 128 KiB and path components are checked for symlinks before reading. Raw config bodies are not included in output; only selected settings, file metadata, and a generic secret-presence signal are retained. Sensitive values, credentials, UUIDs, private keys, tokens, and subscription URLs are redacted before persistence or export.
- Process arguments are filtered for secret-like values. PostgreSQL local checks use known paths and inspect permissions for data, WAL, backup, server-key, and configuration paths without reading key or backup contents. They record PGPASSWORD, PGPASSFILE, and `~/.pgpass` presence without values; unknown data directories are not followed. Arbitrary user files and arbitrary filesystem paths are not collected.
- Reports, task results, scan state, dashboard notes, and attachments are stored locally in the workspace. Text attachments are redacted before storage. Report output is private and does not overwrite existing files.

## Dashboard boundary

- The embedded dashboard binds only to `127.0.0.1`; requests with a different `Host` are rejected.
- A random one-time capability in the startup URL bootstraps a bearer session held in origin-scoped `sessionStorage`. API calls send it in the `Authorization` header without ambient cookies. Mutating requests require the exact local `Origin` and CSRF token.
- A restrictive Content Security Policy and response headers are set. Dashboard scripts, styles, and graph libraries are embedded; remote assets are not loaded.
- Attachments are restricted to text, common image, and PDF types, limited to 5 MiB each, and downloaded as attachments.

## Tool execution and persistence

- External executables are resolved only through the embedded Tool Manager catalog. Adapters pass argument vectors directly; they do not construct shell commands or hardcode executable paths.
- Tool checks and scanner processes have timeouts and output limits. Scans do not install or update tools automatically.
- SQLite stores scan checkpoints and graph-ready entities. Resume revalidates current scope and upserts stable scan-scoped IDs.

## Known limits

PENTAGRA is an audit orchestrator, not a guarantee that a system is secure. Service/version detection and response metadata can be incomplete or misleading. External tools must be installed and verified before their adapters can run. The dashboard displays saved SQLite data and does not start scans. Windows/Active Directory, cloud, wireless, and additional database audit coverage is not currently implemented. The search, Docker, and Kubernetes API profiles cover only the fixed operations documented above. `penta compare` reads persisted reports in SQLite and writes only an optional private comparison artifact; `--fail-on-change` returns status 2 for a non-empty diff. Executable plugins are not accepted. Scope and owner authorization remain the operator's responsibility.
