import assert from "node:assert/strict";
import test from "node:test";

import { confidenceDetails, evidenceDetails, findingDetails } from "../src/evidence-details.mjs";

test("evidence details show provenance and confidence separately", () => {
  const details = evidenceDetails({
    source_tool: "nmap",
    created_at: "2026-12-02T10:00:03Z",
    sha256: "abc123",
    metadata: {
      collected_at: "2026-12-02T10:00:00Z",
      collector_id: "nmap",
      source_type: "self_reported",
      observation_type: "service_banner",
      observed_value: "PHP 7.4.33",
      interpretation: "service claims PHP 7.4.33",
      upstream_confidence: "10",
      imported: true,
      confidence_class: "self-reported",
      confidence_rationale: "The claim may be spoofed.",
      verification_status: "unverified",
    },
  });

  assert.deepEqual(details, [
    ["Source", "nmap"],
    ["Collected", "2026-12-02T10:00:00Z"],
    ["Recorded", "2026-12-02T10:00:03Z"],
    ["SHA-256", "abc123"],
    ["Collector", "nmap"],
    ["Source type", "self_reported"],
    ["Observation", "service_banner"],
    ["Observed value", "PHP 7.4.33"],
    ["Interpretation", "service claims PHP 7.4.33"],
    ["Upstream confidence", "10"],
    ["Imported report", "yes"],
    ["Confidence", "self-reported"],
    ["Confidence rationale", "The claim may be spoofed."],
    ["Verification status", "unverified"],
  ]);
});

test("evidence details omit absent provenance fields", () => {
  assert.deepEqual(evidenceDetails({}), []);
});

test("evidence details keep unknown collection time absent", () => {
  assert.deepEqual(evidenceDetails({ created_at: "2026-12-02T10:00:03Z", metadata: { collected_at: null } }), [
    ["Recorded", "2026-12-02T10:00:03Z"],
  ]);
});

test("graph confidence details use qualitative provenance instead of legacy scores", () => {
  assert.deepEqual(confidenceDetails({
    confidence: 0.95,
    metadata: { confidence_class: "self-reported", confidence_rationale: "May be spoofed.", verification_status: "unverified" },
  }), [
    ["Confidence", "self-reported"],
    ["Confidence rationale", "May be spoofed."],
    ["Verification status", "unverified"],
  ]);
  assert.deepEqual(confidenceDetails({ confidence: 0.95 }), [["Confidence", "unknown"]]);
});

test("finding details show classification, lifecycle, confidence, and remediation", () => {
  assert.deepEqual(findingDetails({
    status: "under_review",
    metadata: {
      classification: "unverified_potential_issue",
      confidence_class: "self-reported",
      verification_status: "unverified",
      lifecycle_rationale: "Awaiting owner review.",
      lifecycle_evidence_ids: ["evidence-retest"],
      remediation: "Restrict access.",
    },
  }), [
    ["Classification", "unverified_potential_issue"],
    ["Lifecycle", "under_review"],
    ["Confidence", "self-reported"],
    ["Verification status", "unverified"],
    ["Lifecycle rationale", "Awaiting owner review."],
    ["Lifecycle evidence", "evidence-retest"],
    ["Remediation", "Restrict access."],
  ]);
  assert.deepEqual(findingDetails({}), [
    ["Classification", "insufficient_evidence"],
    ["Lifecycle", "unknown"],
    ["Confidence", "unknown"],
    ["Verification status", "unknown"],
  ]);
});
