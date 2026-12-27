# Local Dashboard Guide

## Start the dashboard

```sh
penta ui
```

The command starts a local HTTP server bound to IPv4 loopback (`127.0.0.1`) and prints a one-time browser URL. Open that URL on the same computer. The server stays active until you stop it with `Ctrl+C`. Choose a fixed port when needed:

```sh
penta ui --port 8765
```

Use the focused entry points to open a particular view:

```sh
penta graph
penta notes
```

## Views

- **Overview** summarizes saved assets, services, panels, findings, recent scans, and finding severity. Recent scans show the engagement separately from the profile.
- **Infrastructure map** groups saved entities by type and links to the interactive graph.
- **Knowledge graph** shows persisted nodes and relationships. Search by label, filter by entity type, select nodes or edges, inspect provenance and qualitative confidence class, follow adjacent nodes, open evidence, and drag nodes to arrange the current view. Keyboard users can expand the paged entity list to inspect any saved node and its relationships. Legacy numeric confidence values are not presented as percentages.
- **Findings** filters evidence-backed findings by text and severity, and shows the evidence-derived classification, lifecycle state, confidence, verification status, lifecycle rationale, remediation, and linked evidence. Each finding with a persisted canonical identity can expand its cross-scan history, including status transitions, first/last-seen times, sanitized per-scan snapshots, and evidence links.
- **Evidence** displays collected evidence, its source, observation collection time when known, separate database record time, and the SHA-256 digest of the exact redacted content stored. The digest is absent when no content is retained; an unknown observation time remains blank.
- **Scan history** lists engagement, profile, targets, preset, status, and timestamps. The engagement is the authorized project name saved with the scan; the profile is the selected check set. **View execution** fetches the saved authorized targets, exclusions, permissions and limits together with report schema and tool versions, overall execution status, backend-derived coverage and limitations, resume/configuration warnings, per-check status, skip/error reason, linked-evidence count, safe typed failure code/component/retryability, external process parse/outcome details, and saved execution-attempt history. Legacy reports without per-check data are normalized to unknown coverage with an explicit limitation instead of appearing fully covered.
- **Timeline** orders saved scan and graph events by time.
- **Notes** stores searchable Markdown research notes, tags, explicit `[[wikilinks]]`, backlinks, revision history, and bounded attachments. Deleting a note asks for confirmation; incoming links remain as unresolved references.
- **Reports** lists saved reports with execution status, backend-derived coverage and limitations, asset/finding/evidence counts, and the saved tool-version snapshot. Open a report as a plain-text Markdown preview, download its canonical JSON or Markdown, or compare two saved scans with scope and coverage warnings. Graph records remain exportable as JSON, GraphML, CSV, Mermaid, or DOT; SVG and PNG are rendered locally. Notes can be exported as a ZIP vault containing Markdown, frontmatter, tags, links, and attachments.

The dashboard reads saved SQLite data; it does not start or resume a scan. Collection views announce loading and empty/error states and abort superseded fetches when a new request or view takes over. Report and note flows use request identity and selection guards so stale responses do not replace newer content. Report listing, export, preview, compare, execution details, evidence, and finding history use session-protected read-only APIs. Report previews are inserted as text rather than rendered HTML. Canonical report writers redact sensitive values before JSON or Markdown export. Coverage state, counts, limitations, and comparison results are computed by the report model and are not recalculated in the browser. Execution details use the authenticated `GET /api/scans/{id}/execution` endpoint and omit report evidence content. Finding history uses authenticated `GET /api/findings/{id}/history`; snapshots omit evidence content and expose only evidence IDs. Resume runs create a numbered attempt with its own scope/configuration references and status; earlier task outcomes remain in the attempt history. Attempts with measured timing also show checkpoint/final-report persistence and elapsed finalization; legacy attempts omit these fields. Start scans from the CLI with an explicit authorized scope, then refresh the dashboard to view new records.

## Sensitive evidence in older databases

The dashboard masks sensitive evidence labels before searching the graph or displaying the timeline. Evidence details omit content, digests and metadata for those records. If a saved report contains invalid JSON, the graph and evidence views hide the evidence details for that scan.

These protections apply when reading the database. Older database files, backups and previous exports can still contain the original values. Keep them private.

## Note attachments

Attachments are stored in the local SQLite database. Supported types are text, Markdown, CSV, JSON, YAML, log, PNG, JPEG, GIF, WebP, and PDF. Files are limited to 5 MiB each. Text attachments are redacted before storage. Attachment reads accept MIME values produced by the save path; parameterless `application/octet-stream` on a known text filename is canonicalized to UTF-8 plain text for safe legacy rows. SHA-256 values in legacy rows are treated as untrusted: metadata-only attachment lists omit the digest, while downloads and exports recompute it from the returned redacted content. The ZIP vault export is limited to 5,000 notes, 5,000 attachments, 32 tags per note, and 32 MiB of uncompressed note and attachment data; count and raw-byte checks run before sorted attachment content is read.

## Local security

The dashboard binds only to `127.0.0.1`. A random one-time capability in the startup URL bootstraps a bearer session that the browser keeps in origin-scoped `sessionStorage`; API calls send it in the `Authorization` header and omit ambient cookies. Mutating requests require the exact local `Origin` and a CSRF token. The server validates the `Host`, sets a restrictive Content Security Policy and response headers, and embeds its assets; it does not load remote scripts or stylesheets.
