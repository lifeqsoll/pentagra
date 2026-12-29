# Black-box Full: product implementation plan

## State and authority

- State: approved implementation plan; user requested implementation after this file is written.
- Working branch at plan start: engineering/production-readiness.
- Starting source checkpoint: e3edf22cfc49cb1d9d0ba07cda356699e8eef48e.
- This feature is a new user-directed product scope. Do not edit PRODUCTION_SPEC.md.
- rezerv40.ru is explicitly out of scope. Do not run any external target scan as part of this implementation.
- All adapter and scanner verification uses local fixtures, mocks, synthetic targets, and controlled test services.
- Keep production-readiness private journal and do not stage or publish private-directory contents.
- One subagent at a time. Subagent work must stay within the named block and must not edit the files assigned to the primary agent.

## Product intent

Deliver a usable external black-box audit workflow for a security engineer. The operator selects an engagement, reviews exact authorization and exclusions, optionally supplies test-account references, confirms additional request classes such as POST, and starts one adaptive audit. PENTAGRA discovers the permitted surface, selects checks from evidence, records progress, and produces a client report plus a detailed technical report.

The product must not imply that automation proves the target is secure. Every check, skip, denial, timeout, and unsupported area is visible. Findings distinguish confirmed vulnerabilities, candidates, observations, and untested areas.

## Goals

1. Reuse the current planner, scheduler, modules, adapters, SQLite checkpoints, reporting model, and Dashboard.
2. Discover apex and authorized subdomains, web routes, forms, API descriptions, and service signals without leaving scope.
3. Select tests from observed service and route evidence instead of running every module against every port.
4. Add a managed ZAP active web/API engine with a locked policy and PENTAGRA-owned scope/rate enforcement.
5. Add bounded SQLi and XSS validation without data extraction, DDL/DML, command execution, or service exhaustion.
6. Add opt-in POST testing and authenticated BOLA/BFLA comparisons using test identities.
7. Make long audits resumable and let operators switch between several saved audits.
8. Produce localized Markdown client and technical reports, with structured evidence and transparent coverage.
9. Preserve existing scope enforcement, redaction, provenance, and no-fabricated-results rules.

## Non-goals and hard boundaries

- No DoS, resource-exhaustion, credential stuffing, password guessing, unrestricted fuzzing, post-exploitation, shell execution, destructive business actions, or arbitrary template loading.
- No SQL table creation or other DDL/DML to prove SQLi. No SQL data extraction, stacked queries, or heavy delay probes.
- No external callback/OAST by default. A future callback mode would need a user-owned callback endpoint, explicit scope, and separate design.
- A plain stored marker such as Hello from PENTAGRA [scan ID] proves persistence and output only. It is not proof of XSS execution.
- Do not leave executable XSS content on a target. If execution confirmation is implemented, use a bounded browser-local canary and a dedicated test record with an explicit cleanup path.
- Do not send POST, PUT, PATCH, DELETE, or other state-changing operations unless the relevant action is separately authorized. POST authorization does not authorize business transactions, deletion, email sending, or account changes.
- Do not scan third-party CNAME destinations, external MX systems, or shared infrastructure merely because an in-scope hostname resolves to them.
- No claim of complete business-logic coverage without operator-supplied roles, test data, and expected workflow semantics.

## Current architecture and known gaps

- Every network scan goes through the common planner/orchestrator and scope policy.
- Scan records and task checkpoints are already stored in SQLite. CLI resume exists as penta resume SCAN_ID and reauthorizes pending work against the current scope.
- TUI has a Resume Previous Audit menu item, but it is currently unavailable/phase-gated. The menu must be wired to a real saved-audit selector.
- The report schema already has engagement, scope restrictions, module executions, evidence, findings, coverage, limitations, and reproducibility data. Markdown/JSON output already has 14 sections. Extend the existing model instead of introducing a parallel report format.
- web-application/rest-api currently provide generic DNS/TLS/HTTP checks, not route/schema/API authorization testing.
- Existing Nuclei integration uses workspace-pinned HEAD-only templates. It is not currently an SQLi/XSS parameter scanner.
- The module/tool catalog contains Katana and ZAP. Tool status must be rechecked in the real workspace before changing catalog state. ZAP requires a Java runtime. httpx/dnsx may be absent and must remain explicit unavailable outcomes unless installed through the Tool Manager.
- The current TUI Auto-Detect screen has a 10-minute timeout. Replace it with a configurable discovery budget that fits inside the overall audit budget.

## Operator workflow

1. Open the existing TUI and choose Auto Audit, or invoke the equivalent CLI command.
2. Select report language: ru, en, or all. With all, the reports are bilingual and live logs use English.
3. Create/select an engagement and review targets, exclusions, ports, windows, methods, subdomain policy, rate, concurrency, and total time budget.
4. Full scope can include apex plus wildcard subdomains. Show this explicitly before authorization. A domain grant does not implicitly authorize unrelated CNAME targets or IP ranges.
5. The Allow all checks in this scope action enables all implemented non-destructive checks over the already authorized targets and limits. It does not broaden the target list or silently enable POST, credentials, DoS, brute force, or destructive actions.
6. Optionally select a local auth-profile reference. Credentials are never embedded in the scope file or CLI arguments.
7. Run passive and read-only discovery first. Build an adaptive plan and show selected modules, targets, ports, routes, request classes, estimated volume, and reasons.
8. Ask for POST consent after discovery, showing discovered POST routes and planned request count. In TUI, selecting the exact routes and explicit POST consent then pressing Enter confirms. In noninteractive CLI, require exact `--allow-post-route` path selections, `--allow-post`, and authorization acknowledgement.
9. Run the approved plan. Display concise localized progress events with module, phase, progress, candidate findings, blocked work, and circuit-breaker events. Do not show raw secrets, tokens, cookies, or response bodies.
10. Offer client, technical, or both report variants in the selected language and open the report preview in the existing Dashboard.
11. A saved-audits view lists independent scan IDs. Resume continues pending tasks in one existing plan. Continue with additional checks creates a linked pass under the same engagement while preserving prior scan history.

### TUI interaction details (operator decisions captured)

- The TUI owns the complete flow; CLI flags remain available for automation and must enforce the same policy. Do not require an operator to hand-author route/object checks as the normal path.
- The first wizard page creates a new audit or opens **Saved audits**. Saved audits are separate records with independent scan IDs, so an unfinished audit can be left while another starts and later resumed by selecting its own row.
- Each saved-audit row shows engagement/name, scan ID, target summary, profile, status, last update, completion/coverage, pending work, and last blocked/paused reason. The detail view offers: Resume this audit, Start another audit, Add checks as a linked pass, View report, and Cancel/return. Resume never silently switches to another scan ID.
- The selector keeps separate rows for unfinished, failed/interrupted, and completed audits; opening another row never replaces or merges its scan ID. Resume shows pending work and current reauthorization results before starting network activity.
- **Add checks as a linked pass** allows selecting additional supported modules/check categories for the same engagement. It creates a new pass linked to the selected audit and preserves earlier attempts, findings, and evidence; it does not rewrite completed work or inherit old POST/auth consent.
- Wizard pages, in order: language; create/select engagement; targets and exclusions; scope/ports/methods/subdomain discovery; rate/concurrency/time budget; authorization summary; optional auth-profile; discovery; adaptive plan preview; separate POST decision; run; report/export. Back navigation must preserve entered values without treating a preview as consent.
- The scope page presents apex and wildcard subdomains separately. When the operator enters a domain and selects the full external-audit profile, the wizard automatically proposes passive subdomain discovery plus the explicit `*.domain` grant, then displays both as part of the authorization summary for confirmation. The operator can remove that grant or add exclusions before confirming. Discovered children are added only within the confirmed wildcard and host/task budgets. The **Allow all checks in this scope** control only enables supported checks after target scope is confirmed; it cannot add an unreviewed root, third-party CNAME target, IP range, method, or action.
- Auth-profile setup is driven by the versioned profile format in this plan. The TUI selects or validates a local profile, lists actor aliases/roles and missing secret references without exposing secret values, and resolves credentials only at run time. The usual BOLA/BFLA path is automatic: discover routes/specs and bounded read-only object candidates, establish each actor's own-object baseline, then compare same-role actors and elevated roles. The preview lists generated comparisons and their evidence readiness. Do not ask the operator to provide a route-by-route matrix when evidence is sufficient. Ask for only a small seed mapping (role, collection, owned test object IDs, expected access) when ownership or permission semantics remain ambiguous; otherwise record that area as not tested.
- Before POST, show the exact discovered routes, supported probe class, request count, whether a harmless marker may remain, and available cleanup behavior. POST has its own scope permission and run-time confirmation. A plain unique `Hello from PENTAGRA`-style marker may be created only under that gate; record its ID/route and attempt authorized cleanup when the application exposes a clearly identified test record and cleanup is explicitly supported. Never use a state-changing business action or executable stored payload as a generic test. If cleanup is unavailable or fails, mark the remaining marker clearly in the report and audit UI.
- Progress is a structured event stream. TUI and CLI logs show current audit ID, phase/module, concise progress, discovered counts, candidate/confirmed state, rate/backoff, scope denials, unavailable tools, and why work is paused/skipped. `all` selects English live logs; report output remains RU and EN variants with shared finding/evidence IDs. Never display credentials, cookies, tokens, raw bodies, or unmasked sensitive values.
- If the configured time budget expires, persist current results and pending queue, show the reason and estimated continuation, and offer to return to the saved-audit list or resume later. Cancellation and interruption also preserve completed checkpoints. The operator must be able to start or resume another scan without losing this audit's identity or state.

## Authorization and data models

### Scope policy

Prefer extending the current explicit scope contract over creating a second authorization system. Add fields only when current fields cannot express the requested behavior.

Required permissions include passive discovery, active non-destructive checks, authorized subdomain discovery, allowed ports/methods/categories, authenticated audit, and the opt-in POST action. Do not infer authorization from a CLI flag alone: action flag and scope permission must both allow the request.

Subdomain behavior:

- Full Black-box profile can request apex plus wildcard subdomains in its scope preview.
- Passive discovery may enumerate names only within the authorized root domain.
- Active checks may use a discovered subdomain only if wildcard/subdomain scope was explicitly confirmed and host/IP resolution remains authorized.
- Out-of-domain CNAMEs and unresolved/unapproved addresses are observed or blocked, never silently scanned.
- Apply max_hosts and task budgets to discovered names.

### Auth-profile

Create a versioned, validated local YAML format. Scope holds authorization; auth-profile holds actor labels, login configuration, and references to secrets. Secret values must not appear in YAML, argv, logs, reports, or SQLite checkpoints.

Example shape:

    version: 1
    id: client-test-accounts
    origin: https://app.example.test
    actors:
      - id: user_a
        role: user
        auth:
          type: bearer-env
          token_env: PENTA_USER_A_TOKEN
      - id: user_b
        role: user
        auth:
          type: bearer-env
          token_env: PENTA_USER_B_TOKEN
      - id: admin
        role: admin
        auth:
          type: cookie-env
          cookie_env: PENTA_ADMIN_COOKIE
    discovery:
      routes: auto
      owned_objects: auto
    optional_seeds: []

Minimum modes: bearer token, cookie/session reference, and supported form login/recorded flow after adapter review. Unsupported SSO or multi-step authentication must be reported as not tested, not silently treated as anonymous coverage.

Automatic BOLA/BFLA discovery:

- Authenticate actors separately and build per-actor route/response inventories.
- Import OpenAPI operations and routes observed through safe GET/HEAD browsing.
- Identify candidate object collections and IDs only from bounded, in-scope, read-only responses.
- Compare same-role actor object sets for BOLA candidates; compare role-visible functions for BFLA candidates.
- Run owner-to-own-object baseline checks before cross-actor checks.
- In the TUI plan preview, show the route, method, candidate object collection, actors/roles covered, source of the candidate (OpenAPI or observed safe response), and whether an owner baseline is established. Build the ordinary comparison matrix automatically from this evidence rather than asking for route-by-route checks.
- Show each planned comparison as **auto-ready**, **needs a small mapping**, **not tested**, or **blocked by scope/policy**, with the reason. A missing optional seed must never silently become an assumed owner or an authorization expectation.
- Do not infer ownership solely from IDs or response status. If ownership or expected access cannot be established, ask for a small optional resource/role/object seed mapping in the TUI and mark unresolved tests not tested.
- Two same-role test actors cover a basic BOLA matrix. A third elevated actor is recommended for BFLA.
- Authenticated requests must use the same rate, route, method, secret-redaction, and cancellation controls as unauthenticated checks.

### POST and stored XSS

- Default discovery records forms and POST API operations but sends no POST.
- The operator's allow-post action is required in the UI/CLI and in scope. CLI additionally names exact reviewed routes with repeatable `--allow-post-route /path`; broad consent alone never schedules a marker.
- After permission, only discovered in-scope operations and supported test classes are eligible.
- A plain unique marker may be left as a documented test record if the operator chose POST and accepts that artifact. The report records its route and marker ID.
- Treat marker persistence/echo as observation. Confirm XSS only if output context or an isolated browser-local canary gives sufficient evidence.
- Never leave executable payloads available to ordinary users; use a test-only record and normal authorized cleanup if an execution canary is needed.

## Adaptive audit modules

### Discovery

- Existing DNS inventory and DNSSEC modules.
- Existing passive-subdomain-discovery/subfinder, only with explicit subdomain scope.
- New bounded GET-only route-discovery adapter for forms, OpenAPI/Swagger discovery, and route metadata. Prefer a PENTAGRA in-process HTTP client so every request can pass the existing authorization/rate gate and handle redirects explicitly. Use the external Katana binary only if the enforcement proof in the next section succeeds; otherwise report Katana as unavailable/unused and do not invoke it.
- No Katana automatic form fill, login submission, destructive action, or external-origin crawl by default.
- OpenAPI/Swagger parsing is bounded by response size and task/time budget and produces route/parameter inventory, not automatic invocation of every operation.

### Web and API validation

- Keep existing HTTP, TLS, panel, and pinned Nuclei modules.
- Add managed OWASP ZAP integration with a pinned, locked scan policy. Active scan rules must be categorized by method and risk.
- SQLi: minimal read-only differential/error probes on eligible parameters. No DDL/DML, data extraction, stacked statements, or heavy timing tests. Database service detection remains a separate observation.
- XSS: reflection/context check; optional isolated browser-local canary; stored checks use the explicit POST and test-record policy above.
- Other low-impact categories can be added only with a clear test contract and evidence rule: path/config exposure, security header/CORS issues, and narrowly scoped authentication/authorization checks.
- SSRF, command injection, RCE, OAST, and any state-changing validation require separate risk classification and are not enabled by the first automatic policy.

### Service selection

Reuse current DNS/TLS/Nmap/mail/database/service API modules. Use evidence-based routing: only call a protocol adapter after service signals meet its precondition. Port/version banners alone do not create confirmed products or findings.

## Scope and rate enforcement for external tools

ZAP/Katana must not bypass PENTAGRA policy. Before enabling active external scans:

1. Define a supported integration boundary that constrains exact hosts, resolved IPs, ports, redirect behavior, methods, rate, concurrency, request count, response size, and time.
2. Configure external tool scope/context and locked policy from the approved PENTAGRA plan.
3. Add an egress guard/proxy or an equivalent request interception design. Verify what it can and cannot enforce for HTTPS CONNECT, redirects, DNS changes, and methods.
4. Ensure every external request consumes the shared scan/module budget or a demonstrably equivalent bounded gate.
5. Test attempted out-of-scope redirects, changed DNS, unapproved POST, cross-origin links, cancellation, rate ceilings, and tool child-process termination with local fixtures.
6. Keep the active adapter disabled if any request path cannot be shown to remain in scope.

## Long-running audit and saved-audit management

- Initial configurable full-run budget: 90 minutes, extendable to 180 minutes. Discovery may take longer than the old 10-minute Auto-Detect cap.
- Estimate work from authorized targets, discovered routes/parameters, enabled rules, configured rate/concurrency, and per-task timeouts. Do not use an arbitrary total of ten requests.
- Respect scope rate and concurrency even when target responses are fast. Back off or stop on 429/5xx/latency/error thresholds.
- Persist bounded progress checkpoints and partial report snapshots.
- At deadline, save results, list remaining tasks and reasons, estimate continuation, and offer resume. Do not discard queued work or claim full coverage.
- Saved-audit selector shows scan ID, engagement, targets, profile, status, last update, coverage, attempt, and pending-task count.
- Continue one scan by scan ID. Starting another creates another scan ID. Add-more-checks creates a new linked pass in the same engagement; it does not rewrite earlier scan attempts.
- Reauthorize every resumed or newly added task against current scope. Existing resume behavior is preserved.

## Reports and live progress

### Report outputs

Produce from one canonical report model:

- Client report: executive summary, scope and authorization, exclusions, methodology, timeline, coverage, findings, impact, remediation, limitations, and conclusion.
- Technical report: exact module/rule/version, route/parameter/method, probe class, timestamp, sanitized request/response evidence, confidence/verification status, reproduction notes, and reason for skipped/blocked tests.
- Both reports in Markdown, with tables for scope, modules, coverage, findings, tools, timeline, and task outcomes.
- Language ru, en, or all. In all mode, emit complete Russian and English report variants with stable shared finding/evidence IDs; live logs are English.
- JSON remains the canonical machine-readable artifact. PDF is a later export from the accepted Markdown/report model.

### Sensitive evidence

If a secret or other high-risk value is observed, report the responsible module and experiment, URL/field, category, severity, masked sample or fingerprint, evidence ID, and urgent recommendation. Never copy the raw secret into console logs, ordinary Markdown, or unencrypted artifacts.

### Live event stream

Use a structured event type as the source for TUI and CLI. Display phase, module, progress, discovered endpoints, finding state, rate/backoff, scope denial, unavailable tools, cancellation, and resume reasons. Language behavior follows the report-language selection. Sensitive request bodies and credentials are never rendered.

## Implementation work blocks and ownership

### Block 0 — Baseline and contracts (primary)

Files: this plan, module/profile catalog, scope model, CLI references, capabilities documentation.

- Record current behavior and tool availability without a target scan.
- Define the scope/action matrix, audit states, profile IDs, coverage mapping, report contract, and TUI flow.
- Update this plan/ledger when implementation findings change the contract.

### Block 1 — Scope extensions and auth-profile foundation (primary)

Likely files: internal/scope, internal/config, new internal/authprofile, CLI wiring.

- Implement wildcard/subdomain permission semantics without widening current scope behavior.
- Implement auth-profile schema validation and secret references.
- Add exact consent gates for authenticated checks and POST.
- Add CLI parsing and private file validation.

Acceptance: secrets never persisted; default scope still denies unauthorized actions; wildcard and explicit targets have distinct tests.

### Block 2 — bounded route/OpenAPI discovery (primary)

Likely files: modules/web, profiles/web, a bounded route-discovery adapter (new), adapter registration, Tool Manager catalog.

- Implement bounded route/form/spec discovery with GET-only policy. The implementation may be in-process instead of invoking Katana if that is what makes per-request PENTAGRA enforcement auditable.
- Parse strict structured output; sanitize URL and response metadata.
- Feed discovered in-scope hosts/routes into the next plan phase.
- Keep external-origin and out-of-scope discoveries as skipped evidence.

Acceptance: fixture crawler discovery produces stable route IDs, respects depth/page/time/response-size/rate/host budgets, manually validates every redirect and DNS/host transition, and cannot submit forms or crawl external targets. Any external crawler path remains disabled until it independently passes the same enforcement tests.

### Block 3 — ZAP adapter and request enforcement (primary)

Likely files: internal/scanner/adapters/zap (new), internal/tools, internal/requestgate or a dedicated scoped proxy, adapter registration and catalog.

- Verify Java/runtime and pinned ZAP installation contract.
- Implement a small integration spike before active scans.
- Generate a locked ZAP policy and exact context from the plan.
- Route all traffic through the validated enforcement boundary.

Acceptance: no active ZAP run is enabled until the local integration test proves allowed requests pass and unapproved target/method/rate requests are blocked.

### Block 4 — SQLi/XSS and POST validation (primary)

Likely files: modules/web, internal/scanner/adapters/zap, internal/report finding provenance.

- Define low-risk rule set and confidence criteria.
- Add SQLi read-only differential/error validation and XSS reflection/context checks.
- Add plain stored marker workflow with explicit POST gate.
- Add optional isolated browser-local XSS execution canary only if no persistent executable artifact is left.

Acceptance: synthetic fixtures demonstrate candidate versus confirmed classifications; there is no DDL/DML or data extraction test.

### Block 5 — Adaptive profile and long-running orchestration (primary)

Likely files: profiles, internal/scanner/plan.go, internal/app/orchestrator.go, progress persistence.

- Add blackbox-full profile/entry point.
- Build stage graph: scope → discovery → evidence classification → plan preview → POST consent → service-specific audit → report.
- Persist dynamic work and partial results within existing checkpoints.
- Compute estimates and offer resume at time budget.

Acceptance: fixture signals select only applicable modules; restart/resume does not repeat completed work and reauthorizes pending work.

### Block 6 — Authenticated BOLA/BFLA (primary, after Blocks 1–3)

Likely files: internal/authprofile, web/auth adapters, adaptive plan, evidence model.

- Authenticate actors independently using secret references.
- Auto-discover routes and owned object candidates from bounded read-only responses.
- Compare owner/self and cross-actor reads; compare role-visible functions.
- Ask only for minimal mappings when ownership/expected permissions cannot be inferred.

Acceptance: two same-role fixture actors can exercise a BOLA matrix; optional admin adds BFLA checks; missing semantics are reported as not tested, not findings.

### Block 7 — Reports/localization/technical report (single subagent block)

Likely files: internal/report/report.go, internal/report/markdown.go, report export/presentation paths, report localization tests.

- Extend the existing schema rather than fork report generation.
- Add client/technical/both variants, Markdown tables, ru/en/all language selection, bilingual all output, and safe secret summaries.
- Preserve existing report fields, IDs, validation, coverage semantics, and older schema compatibility.
- Do not edit scope, scanner adapters, profile planning, or TUI audit-list files.

Acceptance: fixture report renders RU, EN, and bilingual variants from the same canonical data, preserves stable IDs, redacts secrets, and shows partial/unknown coverage honestly.

### Block 8 — TUI audit workflow and saved-audit selector (primary after interfaces)

Likely files: internal/tui, storage read API, command adapters.

- Implement full audit wizard with target/scope review, wildcard subdomain consent, Allow all within scope, auth-profile selection, discovery progress, and explicit POST review.
- Implement audit list, resume one saved scan, start another independent scan, and create a linked pass with additional modules.
- Implement the ordered wizard and saved-audit detail actions from “TUI interaction details”; selecting an audit is always explicit and does not collapse parallel engagements into one current slot.
- Implement auth-profile entry/selection without exposing secrets. Auto-discover BOLA/BFLA route/object candidates from evidence; prompt for only the minimal unresolved role/object mapping, never require per-route manual authoring as the default.
- Show exact POST routes and marker/cleanup implications before the separate Enter confirmation; preserve partial work and offer a later continuation when a budget expires.
- Make all prompts and live progress respect selected language; all mode logs are English.

Acceptance: several saved scans can be selected independently; current scope is revalidated before resume/extension; completed work and history remain intact.

### Block 9 — Integration, local lab, release readiness (primary + subagent review)

- Run unit/integration tests using local fake web/API/auth services only.
- Test cancellation, child process cleanup, scope, redaction, rate limits, budget expiry, resume, report variants, and tool-unavailable states.
- Review full diff and update README, CLI_REFERENCE, CAPABILITIES, and operator documentation.
- Generate a synthetic sample client and technical report so the operator can inspect the exact output before any real engagement.
- Do not scan rezerv40.ru as part of release validation.

## Dependencies and parallel work

Order: Block 0 → Block 1 → Block 2 and Block 7 in parallel → Block 3 → Blocks 4/5 → Block 6 → Block 8 → Block 9.

Use exactly one subagent at a time. Assign each subagent one bounded block or review task and name the files it may change; the primary agent owns integration files outside that assignment. Coordinate shared report or planner fields through this plan before edits and avoid simultaneous changes to shared files. Future agents must read this plan and the private implementation journal before editing.

## Acceptance gates

1. TUI/CLI show exact target, subdomain, port, method, and permission scope before active work.
2. Allow-all applies only within that scope; POST and auth checks require their explicit scope grants and operator confirmations.
3. Every tool request is bounded and externally mediated/configured; if enforcement cannot be established, active integration is disabled.
4. SQLi/XSS results are evidence-backed and correctly separated into confirmed, candidate, observation, or not tested.
5. Auth checks use actor-role/object comparisons and do not expose secrets.
6. Runs can coexist as separate scan IDs; selected scan resume, new scan, and linked additional pass work independently.
7. Time expiry saves partial work, gives the reason and remaining queue, and offers continuation.
8. Client and technical Markdown reports render in ru/en/all with tables, scope, permissions/prohibitions, tool versions, test details, findings, redacted evidence, coverage, limitations, and resume state.
9. All validation uses local fixtures/mocks and synthetic data. No result is fabricated and no test is disabled to pass.
10. Full report and coverage do not claim that categories marked partial, blocked, unsupported, or not tested were cleared.

## Implementation ledger

Append one dated entry per completed block with changed files, commit, checks run, results, unresolved findings, and next block. Preserve the user's current branch and existing changes. Commit and push significant complete blocks after their relevant checks pass; do not push private journal files.

### 2026-12-24 — Block 5 adaptive web pipeline (working-tree checkpoint)

- Added the `blackbox-full` web profile. Its static stage is the existing scoped DNS/TLS/HTTP baseline plus workspace-pinned read-only Nuclei templates; adaptive route discovery starts only after matching HTTP service metadata is present.
- Registered the bounded `web-parameter-validation` module and planner. Completed route evidence produces one stable GET-only task with at most 32 eligible targets. It excludes POST, response values, sensitive parameter names, action-like paths, token-like paths, and unresolved object placeholders. SQLi/XSS checks use the existing in-process adapter and request gate.
- The orchestrator persists each expanded plan before scheduling its tasks. Resume rebuilds dynamic requests from saved HTTP and route results, checks stored task shapes against the rebuilt plan, reauthorizes each derived GET against the current scope, and runs only pending work. Added an explicit task-timeout cap for dynamically generated work.
- New adaptive route/validation work is limited to `blackbox-full` at orchestration and planning boundaries. Resume retains compatibility with older non-full scans only for adaptive task IDs already present in their saved checkpoint; it rebuilds those tasks from stored evidence, compares request shapes, and reauthorizes them under the current scope. It does not add new adaptive work to legacy scans.
- Reports now carry `blackbox-full` coverage warnings, including unavailable ZAP, authenticated BOLA/BFLA, POST, and non-web protocol audit categories; route-stage absence, safe-policy skips, and candidate-limit truncation are surfaced. Filtered GET candidates make the planned validation partial and are reported as an aggregate count with policy reasons, without parameter names or values. Known generated warnings render in RU/EN/all technical and client Markdown.
- Local tests cover evidence gating, stable IDs, GET-only target handoff, dynamic plan persistence, end-to-end fake-adapter orchestration, and resume that does not repeat completed HTTP/route stages. All tests use synthetic hostnames and fake adapters; no external requests were made.
- Verification: after the profile gate, aggregate coverage reporting, legacy checkpoint compatibility, scope-denial wording, and localization changes, `GOTOOLCHAIN=local GOPROXY=off go test ./... -count=1`, `GOTOOLCHAIN=local GOPROXY=off go vet ./...`, and `git diff --check` passed. Independent read-only review found and then rechecked the profile-scope, coverage-report, resume-compatibility, and denial-reason paths with no remaining blocker in this slice. No commit or push yet.
- Block 5 remains partial: adaptive web routing is integrated, but broader evidence-based non-web service selection, long-run budget/continuation UI, and associated progress UX remain. Block 3 remains blocked by missing local ZAP/runtime and absent proven subprocess request enforcement. No full-audit claim is made.

### 2026-12-27 — Blocks 7–9, local report archive and privacy checkpoint

- Block 7. The shared export path in `internal/report` suppresses payloads from marked sensitive evidence. Localized Markdown shows recorded attempt numbers and puts outcomes on completion events. Updated both Russian examples under `docs/examples`.
- Block 8, read-only portion. `internal/storage`, `internal/app` and `internal/tui` now support a paged archive, English and Russian controls, combined report previews and an earlier-attempt indicator. The Dashboard masks legacy sensitive evidence at read time. Existing database files and prior exports retain their original contents.
- Block 9, local checks and documentation. Updated README, CLI_REFERENCE, CAPABILITIES and DASHBOARD. Offline `go test ./... -count=1` passed in 36 packages. Focused race tests passed in storage, report, tui and app. `go build ./...`, `go vet ./...`, formatting and `git diff --check` passed.
- Full acceptance remains open. The archive has no execution actions. The active engine, authenticated checks, additional active validation, execution wizard, continuation and linked runs remain outside this checkpoint. No external assessment or release was performed.

### 2026-12-27 — Block 8, selected-audit resume (partial)

- Added `r` from a Saved Audits detail view to resume that selected scan ID. The operator must enter a current scope file, review the scan and path, and type `YES`; the existing CLI resume command reauthorizes pending work. POST is not enabled by this TUI action.
- TUI resume has a 90-minute context budget. Escape cancels the active context, the existing checkpoint/finalization path retains recorded work, and late results for a cancelled or changed selection are ignored. Errors shown in the terminal are redacted and control characters are escaped.
- Added synthetic TUI tests for the required scope and confirmation, exact selected scan ID, completed-audit rejection, cancellation, report handoff, and a CLI preflight test that rejects a missing current scope before opening the scan database.
- Verification: `GOTOOLCHAIN=local GOPROXY=off go test ./... -count=1`, `GOTOOLCHAIN=local GOPROXY=off go vet ./...`, and `GOTOOLCHAIN=local GOPROXY=off go build ./...` passed. The focused TUI/app run and `go test -race ./internal/app ./internal/tui -run 'TestSaved|TestResumeSavedAudit' -count=1` also passed. `git diff --check` passed after the documentation update.
- Remaining in Block 8: start a separate audit from the selector, create a linked additional pass, use the full ordered Black-box Full wizard, expose live structured progress, and offer a budget-expiry continuation flow. Full acceptance remains open.

### 2026-12-27 — Block 2 acceptance audit

- Source-to-test review confirmed the in-process route adapter pins authorized resolved IPs, manually validates same-origin redirects and current scope before each request, applies page/depth/time/body/header/rate/operation budgets, inventories forms without submission, and inventories OpenAPI/Swagger operations without invoking them. The adaptive orchestrator accepts matching HTTP evidence and only produces safe same-origin GET parameter candidates for `blackbox-full`.
- Added `TestAdapterRejectsResolvedAddressSetAboveHostBudgetBeforeDial`, using a fake resolver and loopback server. It proves an authorized hostname with two resolved IPs is denied before any dial when the task's resolved-address budget is one.
- Focused verification: `GOTOOLCHAIN=local GOPROXY=off go test ./internal/scanner/adapters/webdiscovery ./internal/scanner ./internal/app -run 'TestAdapter|TestBuildWebParameterValidationPlan|TestWebRouteDiscovery|TestWebParameterValidation|TestAdaptiveWeb' -count=1` passed. Block 2 is VERIFIED against the acceptance criteria listed in this plan. No external network target was contacted.

### 2026-12-27 — Block 4 GET validation acceptance slice

- Source and fixture-test review confirmed bounded read-only SQL probes, corroboration before a confirmed SQLi finding, candidate-only reporting when corroboration is missing, inert XSS reflection markers without script execution, response-body omission, and scope/consent/path gates on the separately tested POST adapter.
- The `blackbox-full` planner currently generates only safe GET validation tasks. POST marker code is not scheduled by the production profile; its UI consent, authorized cleanup path and remaining-marker report flow are still missing. Block 4 as a whole remains PARTIAL.
- Focused verification: `GOTOOLCHAIN=local GOPROXY=off go test ./internal/scanner/adapters/webvalidation ./internal/scanner ./internal/app -run 'TestAdapter.*(SQL|XSS|POST|Marker|Redirect|Sensitive)|TestBuildWebParameterValidationPlan|TestAdaptiveWeb' -count=1` passed with synthetic/loopback fixtures only.

### 2026-12-28 — Block 5 run budget and report export privacy

- Added a per-invocation `blackbox-full` CLI budget of 90 minutes by default, configurable through 180 minutes. Expiry persists the scan and marks it paused only while scheduler-retryable work remains. Resume uses the saved scan ID, revalidates the current scope and gets a fresh budget; new POST consent is not carried from prior attempts.
- Added a conservative plan-work estimator for the remaining queue. It reports task counts, configured timeout envelope, minimum global start-rate pacing, and explicit caveats for adapter request volume, module-rate caps, and response-dependent Black-box work. The CLI labels the timeout sum as a task-budget envelope rather than a wall-clock forecast.
- Hardened canonical export of imported evidence: nested route/URL metadata and text are redacted, including protocol-relative URLs; route-bearing evidence IDs receive stable hashed replacements and all evidence references are remapped. Tests cover JSON and every Markdown variant, nested metadata, IDs, all reference locations, deterministic output, and input immutability.
- Updated `README.md`, `docs/CLI_REFERENCE.md`, `docs/CAPABILITIES.md`, and `REMAINING.md` with current behavior and gaps.
- Verification: `GOTOOLCHAIN=local GOPROXY=off go test ./... -count=1`, `GOTOOLCHAIN=local GOPROXY=off go vet ./...`, `GOTOOLCHAIN=local GOPROXY=off go build ./...`, `gofmt -d` on changed Go files, and `git diff --check` passed. Tests used synthetic plans, local fixtures, mocks, and no external target requests.
- Commit `2c4cd44` was pushed to `origin/engineering/blackbox-reporting`.
- Block 5 remains PARTIAL: complete service-specific non-web selection, structured/localized progress, and TUI continuation remain. Blocks 3 and 6 are still blocked or unimplemented; Block 9 full acceptance remains open.

### 2026-12-28 — Block 6 authenticated credential runtime foundation (partial)

- Added `Profile.ApplyReadOnlyCredentials` for bearer-env and cookie-env references. It applies credentials only to same-origin GET/HEAD requests, rejects `Host` overrides outside the profile origin, clears stale actor headers, rejects invalid/oversized values without echoing them, and does not mutate or retain credential values in the profile. Form-env remains validate-only and is not resolved by this runtime.
- Added `NoRedirectClient`, which returns redirect responses without following them. Automatic Go redirects can otherwise forward explicit Authorization/Cookie headers to a subdomain; future authenticated adapters must use this client or manually validate every redirect and reauthorize current scope before each request.
- Tests use only synthetic profile data and a fake RoundTripper. Focused RED→GREEN: the first runtime test compile failed because the method was absent; the nil-Header regression failed with a real `nil map` panic before initialization was added; the redirect-client test failed while `NoRedirectClient` was absent. `GOTOOLCHAIN=local GOPROXY=off go test ./internal/authprofile -count=1`, the app auth-profile tests and `go vet ./internal/authprofile` passed.
- This is not a runnable authenticated scan: the helper is not wired into CLI/scanner, and no authenticated route inventory, ownership inference, BOLA/BFLA comparison, per-request scope gate or report coverage exists yet. Block 6 remains PARTIAL; no finding or audit coverage is claimed.

### 2026-12-28 — Block 6 authenticated route observation (partial)

- Wired `--auth-profile` into `blackbox-full` scan and resume. The persisted plan contains profile ID, safe actor descriptors (alias, role, auth type), and a stable digest of normalized origin/actor configuration/credential references; credential environment names/values and profile path are excluded. Resume validates the profile digest and actor contract and reauthorizes pending dynamic tasks under current scope.
- Added opt-in `authenticated-web-observation`. After scoped route discovery completes, the adaptive scheduler creates a bounded GET-only same-origin pass for each bearer/cookie actor. It reuses the existing in-process crawler and resolver, applies credentials separately per actor, consumes the shared request gate, checks hostname/IP/method/category/port/scope per request, manually revalidates and paces same-origin redirects, refuses cross-origin redirects, and retains no response body or credential.
- Actors using `form-env` are not sent requests by this runtime; the scheduler records an explicit warning and skips them. Local fixtures verify permission gating, credential/body non-persistence, actor attribution, redirect refusal, request pacing, and resume reauthorization.
- This slice provides actor-specific route/response metadata only. It does not infer ownership, establish expected access, compare objects across actors, or test BOLA/BFLA. Block 6 remains PARTIAL and no access-control finding is claimed.
- Updated README, CLI_REFERENCE, CAPABILITIES, SECURITY_MODEL, and REMAINING.md to match runtime coverage.
- Verification: `GOTOOLCHAIN=local GOPROXY=off go test ./... -count=1`, targeted auth `go test -race`, `go vet ./...`, `go build ./...`, `gofmt` and `git diff --check` passed. The first full-suite attempt exposed a missing always-available planner adapter and an existing test path using system DNS for a reserved fixture name; the adapter is now registered with no-profile runs returning an explicit configuration skip, and the test uses a synthetic out-of-scope address. No external service target was scanned.

### 2026-12-28 — Block 4 POST marker orchestration (partial)

- Connected `BuildWebPostMarkerPlan` to the adaptive `blackbox-full` stage. It selects one eligible text field per discovered safe POST form, with a bounded form count, only when both the scope grants POST and the current invocation supplies `--allow-post`. The GET SQLi/XSS plan remains separate. Discovery and planning alone never send a POST request.
- Added a fail-closed durable intent hook from the scheduler to scan persistence. The web validation adapter must persist marker ID, path fingerprint, parameter, and an ambiguous `marker_may_remain` record before it calls the transport. If persistence fails, the request is blocked. Response bodies are not retained, and the report does not claim cleanup that was not attempted.
- `resume` rebuilds prior marker tasks without inheriting saved run consent, rechecks current scope and requires fresh `--allow-post`. Any durably recorded attempt with an unknown/possible remaining marker becomes terminal for automatic replay. A pre-write connection failure is recorded as not sent and can be retried after consent.
- Added local fixtures for scope/consent planning, pre-network durable checkpoint ordering, missing recorder denial, ambiguous server-received outcome, pre-write refusal, localized report wording, resume consent reset, and full SQLite-backed resume that proves an ambiguous marker is not sent again. No external target was contacted.
- Updated `README.md`, `docs/CLI_REFERENCE.md`, `docs/CAPABILITIES.md`, `docs/SECURITY_MODEL.md`, and `REMAINING.md`. No TUI code was changed.
- Block 4 remains PARTIAL: there is no separate TUI confirmation/review screen and no generic cleanup contract. The operator must inspect reported residual markers; the tool never claims removal.

### 2026-12-28 — Block 4 route-review and resume hardening (partial)

- The noninteractive CLI now requires two passes for adaptive POST: an initial `blackbox-full scan` can discover and report POST forms but rejects `--allow-post` and `--allow-post-route`; the operator must inspect the saved route inventory and then use `resume SCAN_ID` with fresh consent and exact paths. This makes pre-discovery path guessing unable to authorize a POST in the same scan.
- The planner requires exact normalized route paths selected after discovery and emits a separate task for each eligible form candidate. A random 128-bit marker ID distinguishes attempts across audits. Durable intent is still written before transport I/O; unknown outcomes remain terminal for replay.
- Checkpoint compatibility now excludes adaptive web tasks from the plan-level digest. Resume separately rebuilds each stored adaptive task from saved discovery evidence and compares the full task shape, then reauthorizes it under the current scope. This lets newly approved POST work be added without rerunning completed HTTP/discovery tasks, while static configuration changes still invalidate those checkpoints.
- Adaptive task-shape comparison ignores only transient `PostConsent`, `InitialStatus`, and `InitialReason`; request fields and evidence-derived route shape are still compared. A SQLite regression test covers consented POST work, an intervening resume without consent, then fresh-consent resume; denied tasks do not abort the audit, and the ambiguous marker is never replayed.
- Updated CLI guidance, capabilities, security model, README and localized generated report warnings to explain the discover-review-resume sequence.
- RED→GREEN tests cover rejection of initial-scan POST flags, additive adaptive task digest compatibility without accepting changed static settings, and SQLite-backed discovery followed by two resumes: an ambiguous marker is not replayed while another cancelled route resumes. Marker identity uniqueness and exact-route planning have focused tests.
- The first independent review identified a route-selection ordering gap; the initial-scan rejection closes it. A subsequent SQLite test also reproduced that resuming denied adaptive work later with fresh consent failed shape comparison on transient authorization status; the status normalization above fixed it. The fresh whole-diff review found no remaining issue.
- Verification: `GOTOOLCHAIN=local GOPROXY=off go test ./... -count=1`, `go vet ./...`, `go build ./...`, race tests for scanner, webvalidation, app, report and requestgate, `gofmt` and `git diff --check` all passed after the final fix. All tests are local fixtures/SQLite; no external target was contacted.
- Implementation, documentation, tests, and this ledger entry were pushed on `engineering/blackbox-reporting` as `266a79a`.
- Ruling: route approval is accepted only during resume because a path supplied before discovery cannot satisfy the plan's required review of discovered routes; cost if wrong: CLI operators need two commands instead of one, but every POST is tied to visible saved discovery evidence before its per-route confirmation.
- Block 4 remains PARTIAL: TUI post-discovery confirmation and cleanup are not implemented. The exact route gate is operator authorization of a discovered route; it does not claim that generic form metadata can prove a route has no business side effects.

### 2026-12-28 — Block 6 same-role object-access candidate slice (partial)

- Added adaptive `authenticated-object-access` planning for safe OpenAPI GET collection/detail pairs only. Route pairs stay bound to the exact route-discovery target, and tasks are generated per supported same-role bearer/cookie actor. Scope is rechecked on every request and the shared request gate paces each GET.
- The adapter reads a bounded collection, samples up to three supported IDs, establishes a source-actor detail baseline, checks a peer collection, then issues a peer detail GET only when that collection omitted the object. A low-severity, unverified CWE-639 candidate requires the same object ID and canonical response; response status alone cannot produce a finding.
- Raw IDs and response bodies stay in memory. Persisted plans contain route templates only; evidence records actor aliases, route templates, statuses, and an opaque reference. JSON parsing rejects duplicate object keys, unsafe dot-segment IDs, sensitive/camel-case ID parameter names, oversized bodies, and excessive nesting/node counts.
- Adaptive tasks rebuild from saved route evidence and are reauthorized against current scope on resume. Russian, English, and bilingual Markdown use the requested language for generated candidate text.
- Local synthetic tests cover candidate/no-candidate, peer collection membership, 403 denial, secret/body/ID non-persistence, unsafe route rejection, multi-target route binding, scope denial, adaptive stage integration, and resume rebuild/tamper detection.
- Block 6 remains PARTIAL: BFLA, role-to-function expectations, ownership/expected-access seeds, and manual mapping are not implemented. Candidate matches still need human review; no ownership policy is inferred.


### 2026-12-29 — Block 6 explicit function-access comparison and owner seed selection (partial)

- Added optional `function_access` auth-profile rules: exact literal GET paths, non-empty known allow/deny roles, disjoint role sets, duplicate/path/action rejection, 32-rule bound, canonical ordering, and resume fingerprint coverage. Actor credential values are still resolved only at runtime and are not added to the rule contract.
- Added an adaptive BFLA comparison stage only when the exact path exists in scoped OpenAPI GET inventory and both configured role classes have successful actor-attributed route observations. The stage re-fetches one allowed and one denied actor through the same pinned GET client, shared request gate, and current scope checks. It emits only a low/unverified candidate for equal bounded canonical JSON; 401/403/404 or different responses do not create findings. Wrong role expectations, non-GET and parameterized routes, and business-logic workflows remain possible gaps.
- Connected optional object seeds to source-actor collection selection. IDs must still be observed in the bounded collection; missing IDs are reported as partial and are not requested. Evidence records whether selection came from the collection sample or a configured seed, while raw IDs and response bodies remain in memory only.
- Added the module descriptor and example profile mapping. Updated CLI/capability/security documentation and `REMAINING.md` to distinguish implemented candidate behavior from verified application policy.
- Local fixtures cover actor-specific bearer application, equal-response candidates, 403 and different-response non-candidates, exact OpenAPI/actor route gating, unsafe paths, root GET routing, profile validation/fingerprint changes, owner-seed selection, report localization, and resume rebuild/tamper rejection. `GOTOOLCHAIN=local GOPROXY=off go test ./... -count=1`, `go vet ./...`, `go build ./...`, and race tests for app/authprofile/webdiscovery/report pass. The example auth-profile validates with synthetic environment values. A read-only independent review found two P2 issues (a stale BFLA coverage warning and a `/` route validation mismatch); both were fixed, and re-review found no new issue.
- Block 6 remains PARTIAL: profile rules are operator-supplied, TUI mapping and preview are absent, automatic ownership/expected-access inference is not established, and unsupported auth/API semantics remain not tested.

### 2026-12-29 — Block 6 safe crawler routes and denied-role rechecks (partial)

- Expanded exact `function_access` route evidence from OpenAPI-only to exact GET operations from scoped OpenAPI or the bounded same-origin crawler (`bounded-get-crawl` / `same-origin-link`). Both mapped roles still need actor-attributed observations from the same target and port; routes are never guessed, and parameterized/action-like paths remain excluded.
- Persisted route provenance (`openapi` or `safe-crawler`) in adaptive probes and comparison evidence. Runtime rejects unknown provenance before sending a request; route, scope, pinned address, shared request-gate, response-size and canonical JSON controls remain in force.
- A denied-role observation of 401/403/404 is now scheduled for an independent bounded recheck after an allowed-role success. The explicit denial is recorded as a completed outcome and never creates a finding; equal canonical JSON from a denied role remains only an unverified candidate.
- RED→GREEN fixtures cover safe-crawler and OpenAPI provenance, unknown provenance rejection, same-origin-link inventory, role-attributed 403 scheduling and runtime recheck, plus Russian/English/all warning text. Documentation and `REMAINING.md` now describe these exact conditions. Block 6 remains partial for operator-supplied policy, missing TUI preview/mapping, ownership semantics, unsupported auth and non-GET/business-logic coverage.

### 2026-12-29 — Block 7 report acceptance audit

- Verified the existing canonical report path meets Block 7 acceptance: client/technical/both Markdown variants, ru/en/all output, bilingual English/Russian sections, structured Markdown tables, stable finding IDs, safe sensitive-evidence summaries, and explicit partial/unknown coverage.
- Added a schema v2 fixture that renders the client and technical sections in both languages and preserves the report ID, summary, and unknown coverage.
- Verification: focused report acceptance tests and `GOTOOLCHAIN=local GOPROXY=off go test ./internal/report -count=1` pass. Legacy finding normalization, JSON round-trip, redaction and validation coverage remain covered by existing tests.
- Historical SQLite/files/backups are not rewritten by report export, and arbitrary free-form text without recognizable secret markers cannot be guaranteed clean; these remain explicit limits. Block 7 acceptance is verified; Block 9 integration/release acceptance remains open.

### 2026-12-29 — Blocks 5 and 7 checkpoint coverage

- Reports include planned tasks with no recorded outcome. Runnable tasks appear as pending and known planning denials retain their status and reason. Rows have no fabricated timestamps, and the scheduler and stored task checkpoints still use actual outcomes.
- A synthetic regression combines a completed task, a pending task and a scope denial. The original report showed full coverage. The corrected JSON export reports partial coverage and bilingual Markdown preserves the budget expiry notice and pending state.

### 2026-12-29 — Blocks 5 and 7 continuation in saved reports

- The canonical report stores why a deadline paused the attempt, its remaining task count, the sum of known task timeouts, and gaps in the estimate. The localized and default Markdown exports read the same data. Earlier reports can omit the continuation field.
- The configured run budget and the calling session's deadline are recorded as separate causes. A later completed attempt drops the continuation section. A SQLite fixture verifies the saved pause and reopen flow with synthetic adapters.

### 2026-12-29 — Blocks 7 and 8 historical report export

- SQLite migration 8 adds one archived report per numbered attempt. The transition to a new attempt preserves the preceding report in the same transaction. A numbered write from an older attempt is rejected.
- `report --scan-id SCAN_ID --attempt N` reads the exact snapshot through the existing read-only export path. The latest report remains the default for `--scan-id` alone. Existing report formats and `--input` remain supported. Earlier snapshots unavailable at migration time and old reports without an explicit attempt number are not reconstructed.

### 2026-12-29 — Block 7 sensitive evidence in standard and localized reports

- Explicitly sensitive evidence drops the subject identifier and observation payload before confidence assessment. Both a sensitive summary reference and a `secret_observation` marker apply the same rule.
- Standard Markdown includes the existing technical summary with module, experiment, service origin, field, evidence ID, severity, fingerprint, and recommendation. The client summary includes the responsible module and experiment with localized severity. JSON and Markdown continue to use the same canonical report.

### 2026-12-29 — Block 7 technical report provenance

- Localized technical Markdown joins repeated check IDs to their specific module execution. Module and tool versions are separate. Evidence rows include the recorded collector and structured rule identifiers when present, along with the existing evidence ID and timestamp.
- Bilingual fixtures cover repeated check IDs, distinct module versions, linked evidence, and table column counts. A sensitive-evidence fixture covers rule and template fields so their display retains the existing redaction boundary.

### 2026-12-29 — Block 8 read-only attempt list

- `report --scan-id SCAN_ID --list-attempts` lists attempt state, timestamps, and whether its report is current, archived, or missing. The attempt list and snapshot locations come from a single read-only SQLite transaction. The CLI renders Markdown or JSON.
- Fixtures verify archived and missing entries while a later attempt runs, its current snapshot after completion, and current-report discovery before migration 8. This adds archive navigation from the CLI. Starting a linked pass and the full terminal workflow remain open.

### 2026-12-29 — Blocks 1 and 5 dry-run authorization preview

- JSON dry runs show validated scope grants separately from the tasks and targets selected for that run. Exact domains, wildcard grants, IPs, CIDRs, expiry, and the normalized scope reference are available for review. The starting plan records the configured budget and explicitly flags adaptive work that is absent from the preview.
- The preview uses existing policy limits and task authorization outcomes. Its POST consent flag is consistent with the plan. The focused fixture covers distinct grants and selection, a denied port, lower requested limits, and the absence of adapter initialization. Acknowledgement requirements and authorization behavior remain in force.

### 2026-12-29 — Blocks 1 and 7 scope declarations in archived reports

- The canonical report retains the original scope grants and expiry, separate from selected targets. A resume records the scope document supplied for that attempt with its grants, policy, and exclusions. These declarations are distinct from individual execution outcomes. The default and localized Markdown display both documents when available.
- The removed-target fixture verifies denial on resume, separate original and current scope declarations, and preservation of the original report in SQLite. The new fields are optional for historical reports and are not part of the persisted execution plan or its compatibility digest.

### 2026-12-29 — Blocks 7 and 9 scope comparability

- Report comparison treats equivalent scope grant ordering and equivalent expiration timestamps consistently. A repeated copy of the original scope on resume does not create a scope change. A changed resume declaration remains a comparison boundary.
- Older reports without resume declarations use the available scope references. When a reference is missing for comparison with a legacy resumed report, additions and removals are indeterminate. Fixtures cover both failure modes even when both reports show full check coverage.

### 2026-12-29 — Blocks 7 and 9 check coverage comparability

- Saved report comparison verifies the recorded check IDs and required flags per stable module execution. Changing which optional checks completed also makes additions and removals indeterminate, even if aggregate coverage remains full in both snapshots.
- Fixtures reproduce a replacement check with unchanged coverage totals and an optional check completed for a different execution. Reordered declarations remain comparable. The output schema is unchanged.
