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

- **Overview** summarizes saved assets, services, panels, findings, recent scans, and finding severity.
- **Infrastructure map** groups saved entities by type and links to the interactive graph.
- **Knowledge graph** shows persisted nodes and relationships. Search by label, filter by entity type, select nodes or edges, inspect provenance and confidence, follow adjacent nodes, open evidence, and drag nodes to arrange the current view.
- **Findings** filters evidence-backed findings by text and severity.
- **Evidence** displays collected evidence and its source, timestamp, and digest.
- **Scan history** lists profiles, targets, presets, status, and timestamps.
- **Timeline** orders saved scan and graph events by time.
- **Notes** stores searchable Markdown research notes, tags, explicit `[[wikilinks]]`, backlinks, revision history, and bounded attachments. Deleting a note asks for confirmation; incoming links remain as unresolved references.
- **Reports** exports graph records as JSON, GraphML, CSV, Mermaid, or DOT; SVG and PNG are rendered locally. Notes can be exported as a ZIP vault containing Markdown, frontmatter, tags, links, and attachments.

The dashboard reads saved SQLite data; it does not start a scan. Start scans from the CLI with an explicit authorized scope, then refresh the dashboard to view new records.

## Note attachments

Attachments are stored in the local SQLite database. Supported types are text, Markdown, CSV, JSON, YAML, log, PNG, JPEG, GIF, WebP, and PDF. Files are limited to 5 MiB each. Text attachments are redacted before storage. The ZIP vault export is limited to 5,000 notes, 5,000 attachments, and 32 MiB of uncompressed note and attachment data.

## Local security

The dashboard binds only to `127.0.0.1`. A random one-time capability in the startup URL bootstraps a bearer session that the browser keeps in origin-scoped `sessionStorage`; API calls send it in the `Authorization` header and omit ambient cookies. Mutating requests require the exact local `Origin` and a CSRF token. The server validates the `Host`, sets a restrictive Content Security Policy and response headers, and embeds its assets; it does not load remote scripts or stylesheets.
