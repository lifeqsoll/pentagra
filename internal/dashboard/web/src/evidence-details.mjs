export function evidenceDetails(evidence = {}) {
  const metadata = evidence.metadata || {};
  return [
    ["Source", evidence.source_tool],
    ["Collected", metadata.collected_at],
    ["Recorded", evidence.created_at],
    ["SHA-256", evidence.sha256],
    ["Collector", metadata.collector_id],
    ["Source type", metadata.source_type],
    ["Observation", metadata.observation_type],
    ["Observed value", metadata.observed_value],
    ["Interpretation", metadata.interpretation],
    ["Upstream confidence", metadata.upstream_confidence],
    ["Imported report", metadata.imported ? "yes" : undefined],
    ["Confidence", metadata.confidence_class],
    ["Confidence rationale", metadata.confidence_rationale],
    ["Verification status", metadata.verification_status],
  ].filter(([, value]) => value !== undefined && value !== null && value !== "");
}

export function confidenceDetails(entity = {}) {
  const metadata = entity.metadata || {};
  return [
    ["Confidence", metadata.confidence_class || "unknown"],
    ["Confidence rationale", metadata.confidence_rationale],
    ["Verification status", metadata.verification_status],
  ].filter(([, value]) => value !== undefined && value !== null && value !== "");
}

export function findingDetails(finding = {}) {
  const metadata = finding.metadata || {};
  return [
    ["Classification", metadata.classification || "insufficient_evidence"],
    ["Lifecycle", finding.status || "unknown"],
    ["Confidence", metadata.confidence_class || "unknown"],
    ["Verification status", metadata.verification_status || "unknown"],
    ["Lifecycle rationale", metadata.lifecycle_rationale],
    ["Lifecycle evidence", (metadata.lifecycle_evidence_ids || []).join(", ")],
    ["Remediation", metadata.remediation],
  ].filter(([, value]) => value !== undefined && value !== null && value !== "");
}
