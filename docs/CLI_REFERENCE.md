# PENTAGRA CLI Reference

The executable is named **penta**. PENTAGRA stands for **Pentest Audit & Graph**.

## Launch

~~~sh
penta
penta ui
penta doctor
penta version
~~~

Both penta and penta ui open the interactive terminal interface. The doctor command checks configuration, embedded metadata, SQLite migration, platform support, Go availability, the managed-tool directory, and locally detected tools. The local dashboard and graph browser are planned for Phase 7.

When working from a source checkout:

~~~sh
./scripts/build-linux.sh
./dist/linux-amd64/penta ui
cd dist && sha256sum -c SHA256SUMS
~~~

The wrapper keeps Go caches inside the repository workspace. For a direct penta invocation, add the matching architecture directory to PATH.

## Discovery and configuration

~~~sh
penta profiles list
penta modules list
penta tools list
penta tools status
penta config show
penta scope check --file SCOPE.yaml --host AUTHORIZED_HOST --action passive
~~~

penta detect accepts domains, URLs, IP addresses, CIDRs, and target files. It requires an explicit scope file and authorization acknowledgment.

~~~sh
penta detect --target AUTHORIZED_TARGET --scope SCOPE.yaml --ack-authorized --non-interactive --json
penta detect --target-file targets.txt --scope SCOPE.yaml --ack-authorized --json
~~~

## Scan

A scan requires a built-in profile, an explicit scope file, and --ack-authorized. Use --dry-run to print the plan without executing adapters or creating the SQLite scan record.

~~~sh
penta scan --profile PROFILE --target AUTHORIZED_TARGET --preset standard --scope SCOPE.yaml --ack-authorized --dry-run --json
~~~

Run selected modules or alter the plan with --modules, --exclude, --ports, --threads, --rate, or --timeout:

~~~sh
penta scan --profile network-service-audit --target AUTHORIZED_IP --modules network-service-audit --ports 22,443,8443 --preset standard --scope SCOPE.yaml --ack-authorized --json
~~~

Run the mail audit profile:

~~~sh
./dist/linux-amd64/penta scan --profile mail-security --target mail.example.test --preset standard --scope examples/mail.scope.example.yaml --ack-authorized --dry-run --json
penta scan --profile mail-security --target AUTHORIZED_DOMAIN --preset standard --scope SCOPE.yaml --ack-authorized --json --output reports/mail-audit.json
~~~

The profile contains passive DNS inventory and email authentication checks plus scoped SMTP, IMAP, and POP3 transport metadata checks on standard service ports. The plan only creates transport tasks for standard mail ports present in the selected port set and scope.

Supported presets are passive, standard, and deep. The passive preset omits active modules. Standard and deep run the profile's implemented modules, subject to scope. The Nmap deep preset uses greater version-detection intensity; it does not enable NSE scripts or OS detection.

Important scan options:

| Option | Meaning |
|---|---|
| --profile ID | Select an embedded profile. |
| --target TARGET | Add a domain, URL, IP address, or CIDR. May be repeated. |
| --target-file PATH | Read one target per line. |
| --modules ID | Include a module; may be repeated. |
| --exclude ID | Exclude a module; may be repeated. |
| --ports LIST | Select TCP ports or ranges, for example 80,443,8000-8010. |
| --preset NAME | Select passive, standard, or deep. |
| --threads N | Set concurrency without exceeding scope limits. |
| --rate N | Set requests per second without exceeding scope limits. |
| --timeout DURATION | Set a task timeout without exceeding module limits. |
| --dry-run | Print the authorized plan without running modules or creating a scan record. |
| --scope PATH | Load the explicit YAML authorization scope. |
| --ack-authorized | Confirm that the listed targets are authorized for this audit. |
| --json | Write structured JSON to stdout. |
| --output PATH | Save a private JSON report under the workspace; existing files are not overwritten. |

The authenticated PostgreSQL legacy profile accepts --pg-user, --pg-database, and --pg-password-env. The password value is read from the named environment variable and is not placed in argv or report output. Authenticated checks require explicit scope permission and use catalog-only read-only transactions.

## Resume and reports

~~~sh
penta resume SCAN_ID --scope SCOPE.yaml --ack-authorized --json
penta report --input reports/scan.json --format markdown --output reports/scan.md
~~~

Resume revalidates the saved and current authorization scope, applies the stricter limits, and schedules only incomplete tasks. Existing results are upserted using stable scan-scoped identifiers.

## Tool installation

Installation requires an explicit confirmation flag. Tools are installed into the workspace-managed directory from pinned catalog entries.

~~~sh
penta tools install TOOL_ID --yes
penta tools update TOOL_ID --yes
penta setup --preset core --yes
~~~

Scans never install or update tools automatically. Consult penta tools status for missing, unverified, or unsupported tools and their recorded reasons.
