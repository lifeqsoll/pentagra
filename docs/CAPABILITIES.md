# Current Execution Coverage

Every `penta scan` profile uses the planner and orchestrator, including single-target and local scans. The unified path handles module selection, presets, scheduling, SQLite checkpoints, and resume. All built-in modules marked `implemented` have a planner adapter.

## Orchestrator adapters

These modules currently have adapters registered in the planner/orchestrator:

| Module | Current behavior |
|---|---|
| `dns-inventory` | Structured DNS record collection through the Tool Manager-backed `dnsx` adapter. |
| `email-dns-audit` | Built-in MX, SPF, and DMARC metadata checks. |
| `mail-starttls-audit` | SMTP checks follow MX records (or implicit-MX fallback when no MX exists); IMAP/POP3 use the explicitly supplied host. Each MX name and resolved address is scope-checked before a paced, unauthenticated metadata probe. |
| `passive-subdomain-discovery` | Passive subdomain collection through `subfinder`. |
| `tls-audit` | A verified TLS baseline, per-version TLS 1.0–1.3 probes, and five selected TLS 1.2 cipher probes. Each connection is reauthorized and paced. |
| `http-analysis` | Scoped HTTP metadata through `httpx`, including fixed-path HEAD checks and scope-authorized diagnostic GET metadata. |
| `web-template-audit` | Workspace-pinned Nuclei templates using the configured read-only request set. |
| `network-service-audit` | Scoped TCP connect and service/version checks plus fixed SSH, SMB, and RDP NSE metadata checks through Nmap XML output. When Nmap identifies Redis on the selected open TCP port, PENTAGRA sends one scope-checked RESP `PING` and records only whether it was accepted, requires authentication, or was denied by ACL. |
| `linux-inventory`, `network-inventory`, `proxy-inventory`, `vpn-inventory`, `core-inventory` | Read-only, module-scoped local inventory. Optional commands and unreadable sources report per-source status. |
| `container-inventory` | Read-only local Docker/Podman inspection. Reports confirmed privileged mode, host namespaces, explicit root users, selected dangerous capabilities, unconfined profiles, sensitive mounts/runtime sockets, and wildcard-published ports. Environment values, raw inspect output, and host mount paths are omitted. |
| `kubernetes-inventory` | Offline checks of regular workload YAML files in `/etc/kubernetes/manifests`. Reports privileged settings, host namespaces, explicit UID 0, privilege escalation, dangerous capabilities, unconfined seccomp, writable root filesystems, host ports, hostPath mounts, and known runtime sockets only when `hostPath.type` explicitly declares `Socket`. Raw YAML, kubeconfigs, environment values, and host paths are omitted. |
| `panel-fingerprint` | Scoped HTTP fingerprint checks for supported management panels. |
| `postgres-capability` | External passwordless PostgreSQL capability probe. |
| `postgres-inventory` | Authenticated read-only catalog audit when credentials are configured; never reads user tables. |
| `mysql-capability` | MySQL/MariaDB greeting, optional TLS negotiation, and one empty-user/empty-auth authentication check on an explicitly selected port. |

`penta modules list` reports catalog state, planner adapter availability, and installed status for required external tools in separate columns. A missing adapter is rejected during preflight before the scan database is opened or a scan record is created. Missing external tools still produce the adapter's explicit skip/failure result.

## Scan path

Every `penta scan` profile uses the planner and orchestrator, including single-target and local profiles. The same scope checks, module adapters, task checkpoints, report normalization, and resume behavior apply throughout. `--modules`, `--exclude`, `--ports`, `--target-file`, `--preset`, `--threads`, `--rate`, and `--timeout` customize that plan. `--dry-run` validates and prints the plan without running adapters or creating a scan record.

## Coverage limits

- PENTAGRA is not currently a replacement for a full pentest toolchain. It coordinates the supported checks above and presents normalized results; independent tools remain necessary for checks outside this coverage.
- Nmap performs TCP connect and service/version identification on selected scoped ports. It runs a fixed NSE allowlist: `standard` checks SMB dialects, SMB2 signing policy, and SSH algorithms; `deep` adds SMB security mode and RDP encryption metadata. A confirmed Redis service receives one bounded, read-only `PING`; only a `PONG` creates a low-severity finding, and the finding explicitly limits its claim to the `PING` command. `NOAUTH`, ACL denial, unknown replies, transport failure, and timeout remain distinct. Redis keys, `INFO`, client lists, and configuration are never requested. TLS-wrapped Redis is reported as a partial result because TLS application probing is not implemented. Nmap output is filtered back to the requested target addresses and selected TCP port before normalization. It does not use arbitrary scripts, NSE categories, script arguments, OS detection, or host-discovery expansion.
- The `mysql` profile requires an explicitly selected TCP port; it does not assume port 3306. The adapter parses the protocol greeting, negotiates TLS when advertised, and sends exactly one handshake response with an empty username and zero-length authentication response. It sends no password, SQL, or subsequent database command. It records validated version metadata, an allowlisted plugin label, negotiated TLS version/cipher, and a categorical response. A low-severity finding is created only for a structurally valid server OK response to that empty-user/empty-auth handshake; it does not claim access to schemas, databases, tables, or rows. This profile does not validate the certificate identity; run the separately scoped `tls-audit` profile against the same endpoint to inspect its certificate. No plaintext fallback is attempted after a failed advertised TLS negotiation.
- The TLS adapter chooses one deterministic in-scope IP per task and tests four protocol versions and five selected TLS 1.2 cipher suites with the Go TLS runtime, up to ten paced connections per task. Additional authorized DNS addresses are reported as omitted, so the task status is `partial`. A failed handshake is recorded as `not_negotiated`; it does not prove that the server categorically disables that version or suite. The selected cipher set is bounded and is not exhaustive enumeration.
- `deep` raises Nmap version intensity, adds the SMB/RDP NSE checks above, and allows the pinned Nuclei set's additional medium-severity HEAD checks. `standard` uses light Nmap version identification and the base SMB/SSH NSE checks, and limits Nuclei to info/low templates. Both use the same workspace-pinned, validated read-only template set.
- Mail transport checks cap MX expansion at four hosts and four resolved addresses per task. SMTP checks do not submit mail or authenticate. Every expanded MX name and each resolved address must independently be in scope; excluded destinations are reported and not probed.
- `container-inventory` audits Docker and Podman metadata only on a local Linux target. Runtime tools are optional; missing or failed runtimes produce per-runtime status and a partial module result. Inspect is bounded to 32 containers per runtime and batched in groups of eight. Kubernetes API inventory, image-layer scanning, and Windows containers are not implemented.
- `kubernetes-inventory` reads only bounded, regular YAML manifests directly under `/etc/kubernetes/manifests`; it rejects symlinks and YAML aliases, omits raw manifests and host paths, and reports partial status for malformed or unreadable files. It does not load kubeconfig credentials or connect to a Kubernetes API. RBAC/API inventory, non-static workload discovery, image-layer scanning, and Windows containers are not implemented.
- HTTP diagnostic GET checks run only when GET is explicitly allowed by scope and only against the fixed paths `/metrics`, `/actuator`, `/actuator/health`, `/health`, `/swagger`, `/openapi.json`, `/graphiql`, `/.git/HEAD`, and `/.env`. httpx is limited to reading 4 KiB per response; only status and allowlisted headers are normalized, and response bodies are not stored. GET redirects are not followed. A successful status confirms that a route responds, not that sensitive content is readable.
- Nuclei sends HEAD requests only. Its local template set is bounded and is not a substitute for a general-purpose vulnerability template catalog.
- `mysql` provides external protocol capability checks only. Authenticated catalog review and local MySQL configuration/secret audits are not implemented. MongoDB, Elasticsearch/OpenSearch, and additional database coverage remain unimplemented.
- `compare` and `update` are unavailable commands. No differential scan or plugin workflow is implemented.

Scope authorization remains in force for every scan path. A domain grant does not authorize connections to its resolved IP addresses; list authorized IPs or CIDRs in the scope file when active checks need them.
