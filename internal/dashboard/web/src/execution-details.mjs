export function formatCoverageSummary(coverage) {
  if (!coverage || coverage.state === "unknown" || !coverage.total_checks) {
    return "Per-check coverage is unavailable for this saved report.";
  }
  const state = String(coverage.state || "unknown").replaceAll("_", " ");
  const counts = [
    `${coverage.completed_required_checks || 0}/${coverage.required_checks || 0} required checks completed`,
    `${coverage.failed_checks || 0} failed`,
    `${coverage.timed_out_checks || 0} timed out`,
    `${coverage.cancelled_checks || 0} cancelled`,
    `${coverage.skipped_checks || 0} skipped`,
    `${coverage.not_supported_checks || 0} not supported`,
    `${coverage.pending_checks || 0} pending`,
  ];
  return `${state[0].toUpperCase()}${state.slice(1)} coverage · ${counts.join(" · ")}`;
}

export function formatCheckOutcome(check) {
  const requirement = check.required ? "required" : "optional";
  const detail = check.error_message || check.skip_reason;
  return `${check.name || check.id} · ${requirement} · ${check.status}${detail ? ` · ${detail}` : ""}`;
}

export function formatProcessOutcome(process) {
  const fields = [process.status || "unknown status"];
  if (Number.isFinite(process.duration_ms)) fields.push(`${process.duration_ms} ms`);
  if (process.parsing_status) fields.push(`parsing ${process.parsing_status}`);
  if (process.output_truncated) fields.push("output truncated");
  if (process.termination_reason) fields.push(process.termination_reason);
  return `${process.tool_name || process.tool_id || "Tool"} · ${fields.join(" · ")}`;
}

export function formatExecutionFailure(failure) {
  if (!failure) return "";
  const fields = [failure.code || "unknown_error"];
  if (failure.component) fields.push(failure.component);
  if (failure.message) fields.push(failure.message);
  fields.push(failure.retryable ? "retryable" : "not retryable");
  return fields.join(" · ");
}

export function formatAttemptOutcome(attempt) {
  const number = Number.isInteger(attempt?.attempt_number) ? attempt.attempt_number : "unknown";
  const fields = [`Attempt ${number}`, attempt?.status || "unknown status"];
  if (attempt?.started_at) fields.push(`started ${new Date(attempt.started_at).toLocaleString()}`);
  if (attempt?.completed_at) fields.push(`finished ${new Date(attempt.completed_at).toLocaleString()}`);
  return fields.join(" · ");
}
