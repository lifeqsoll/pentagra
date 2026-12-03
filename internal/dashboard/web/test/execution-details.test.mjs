import test from "node:test";
import assert from "node:assert/strict";
import { formatAttemptOutcome, formatCheckOutcome, formatCoverageSummary, formatExecutionFailure, formatLimitations, formatModulePhaseOutcome, formatProcessOutcome, formatReportSchemaVersion, formatScopeSummary, formatToolVersions } from "../src/execution-details.mjs";

test("coverage summary distinguishes complete and incomplete required coverage", () => {
  assert.match(formatCoverageSummary({
    state: "partial", total_checks: 4, required_checks: 2, completed_required_checks: 1,
    failed_checks: 1, timed_out_checks: 1, cancelled_checks: 0, skipped_checks: 1,
    not_supported_checks: 0, pending_checks: 0,
  }), /^Partial coverage · 1\/2 required checks completed · 1 failed · 1 timed out/);
});

test("legacy reports retain unknown coverage and unknown timestamps", () => {
  assert.equal(formatCoverageSummary({ state: "unknown", total_checks: 0 }), "Per-check coverage is unavailable for this saved report.");
  assert.equal(formatCheckOutcome({ id: "legacy-check", status: "unknown", required: true }), "legacy-check · required · unknown");
});

test("execution details preserve sanitized report limitations", () => {
  assert.deepEqual(formatLimitations([" Coverage is partial. ", "", null]), ["Coverage is partial."]);
  assert.deepEqual(formatLimitations(undefined), []);
});

test("execution details show the canonical report schema and tool versions", () => {
  assert.equal(formatReportSchemaVersion("3"), "Report schema: 3");
  assert.equal(formatReportSchemaVersion(""), "Report schema: unknown");
  assert.deepEqual(formatToolVersions({ penta: "dev", nmap: "7.95" }), ["nmap: 7.95", "penta: dev"]);
  assert.deepEqual(formatToolVersions(undefined), []);
});

test("check and process summaries retain failure and parse state", () => {
  assert.equal(formatCheckOutcome({ name: "HEAD /health", required: true, status: "failed", error_message: "fixture timed out" }), "HEAD /health · required · failed · fixture timed out");
  assert.equal(formatProcessOutcome({ tool_id: "httpx", status: "failed_timeout", duration_ms: 1000, configuration_validation_duration_ns: 250000, tool_resolution_duration_ms: 4, preparation_duration_ms: 5, parsing_status: "partial", output_truncated: true }), "httpx · failed_timeout · 1000 ms · phases validate 250 µs, tool lookup 4 ms, prepare 5 ms · parsing partial · output truncated");
});

test("module execution summary shows measured parsing and normalization phases", () => {
  assert.equal(formatModulePhaseOutcome({ parsing_duration_ns: 250000, normalization_duration_ns: 500000 }), "Phases: parse 250 µs · normalize 500 µs");
  assert.equal(formatModulePhaseOutcome({}), "");
});

test("execution attempt summary preserves status and does not invent missing dates", () => {
  assert.equal(formatAttemptOutcome({ attempt_number: 2, status: "partial" }), "Attempt 2 · partial");
  assert.equal(formatAttemptOutcome({ attempt_number: 1, status: "completed", started_at: "2026-12-02T10:00:00Z" }).startsWith("Attempt 1 · completed · started "), true);
  assert.equal(formatAttemptOutcome({ attempt_number: 3, status: "completed", persistence_duration_ns: 1_250_000, finalization_duration_ns: 2_500_000 }), "Attempt 3 · completed · persistence 1.25 ms · finalization 2.5 ms");
});

test("typed execution failures expose stable category, component, and retry guidance", () => {
  assert.equal(formatExecutionFailure({
    code: "deadline_exceeded", component: "http-analysis", message: "Task deadline elapsed", retryable: true,
  }), "deadline_exceeded · http-analysis · Task deadline elapsed · retryable");
  assert.equal(formatExecutionFailure(null), "");
});

test("scope summary shows saved targets and authorization limits", () => {
  assert.equal(formatScopeSummary({
    targets: ["127.0.0.1"], exclusions: ["port:22"], restrictions: {
      passive: true, active_scanning: false, authenticated_audit: false, exploitation: false,
      dos: false, credential_attacks: false, max_rate: 2, max_concurrency: 1, max_hosts: 1,
      allowed_ports: [443], allowed_methods: ["HEAD"], allowed_categories: ["http"],
      time_windows: [{ start: "09:00", end: "17:00" }],
    },
  }), [
    "Targets: 127.0.0.1", "Exclusions: port:22",
    "Permissions: passive=true, active scanning=false, authenticated audit=false, exploitation=false, DoS=false, credential attacks=false",
    "Limits: rate=2 requests/s, concurrency=1, hosts=1", "Allowed ports: 443", "Allowed methods: HEAD",
    "Allowed categories: http", "Time window: 09:00–17:00",
  ].join("\n"));
  assert.equal(formatScopeSummary({}), "Scope details are unavailable for this saved report.");
});
