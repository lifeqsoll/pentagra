import test from "node:test";
import assert from "node:assert/strict";
import { formatAttemptOutcome, formatCheckOutcome, formatCoverageSummary, formatExecutionFailure, formatProcessOutcome } from "../src/execution-details.mjs";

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

test("check and process summaries retain failure and parse state", () => {
  assert.equal(formatCheckOutcome({ name: "HEAD /health", required: true, status: "failed", error_message: "fixture timed out" }), "HEAD /health · required · failed · fixture timed out");
  assert.equal(formatProcessOutcome({ tool_id: "httpx", status: "failed_timeout", duration_ms: 1000, parsing_status: "partial", output_truncated: true }), "httpx · failed_timeout · 1000 ms · parsing partial · output truncated");
});

test("execution attempt summary preserves status and does not invent missing dates", () => {
  assert.equal(formatAttemptOutcome({ attempt_number: 2, status: "partial" }), "Attempt 2 · partial");
  assert.equal(formatAttemptOutcome({ attempt_number: 1, status: "completed", started_at: "2026-12-02T10:00:00Z" }).startsWith("Attempt 1 · completed · started "), true);
});

test("typed execution failures expose stable category, component, and retry guidance", () => {
  assert.equal(formatExecutionFailure({
    code: "deadline_exceeded", component: "http-analysis", message: "Task deadline elapsed", retryable: true,
  }), "deadline_exceeded · http-analysis · Task deadline elapsed · retryable");
  assert.equal(formatExecutionFailure(null), "");
});
