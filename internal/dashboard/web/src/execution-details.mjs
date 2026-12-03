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

export function formatScopeSummary(scope) {
  if (!scope || (!scope.engagement && !scope.targets?.length && !scope.exclusions?.length && !scope.restrictions)) {
    return "Scope details are unavailable for this saved report.";
  }
  const lines = [];
  if (scope.engagement) lines.push(`Engagement: ${scope.engagement}`);
  if (scope.targets?.length) lines.push(`Targets: ${scope.targets.join(", ")}`);
  if (scope.exclusions?.length) lines.push(`Exclusions: ${scope.exclusions.join(", ")}`);
  const policy = scope.restrictions;
  if (policy) {
    lines.push(`Permissions: passive=${Boolean(policy.passive)}, active scanning=${Boolean(policy.active_scanning)}, authenticated audit=${Boolean(policy.authenticated_audit)}, exploitation=${Boolean(policy.exploitation)}, DoS=${Boolean(policy.dos)}, credential attacks=${Boolean(policy.credential_attacks)}`);
    lines.push(`Limits: rate=${policy.max_rate ?? "unknown"} requests/s, concurrency=${policy.max_concurrency ?? "unknown"}, hosts=${policy.max_hosts ?? "unknown"}`);
    if (policy.allowed_ports?.length) lines.push(`Allowed ports: ${policy.allowed_ports.join(", ")}`);
    if (policy.allowed_methods?.length) lines.push(`Allowed methods: ${policy.allowed_methods.join(", ")}`);
    if (policy.allowed_categories?.length) lines.push(`Allowed categories: ${policy.allowed_categories.join(", ")}`);
    for (const window of policy.time_windows || []) lines.push(`Time window: ${window.start}–${window.end}`);
  }
  return lines.join("\n");
}

export function formatLimitations(limitations) {
  if (!Array.isArray(limitations)) return [];
  return limitations
    .filter((limitation) => typeof limitation === "string" && limitation.trim())
    .map((limitation) => limitation.trim());
}

export function formatReportSchemaVersion(version) {
  const value = typeof version === "string" && version.trim() ? version.trim() : "unknown";
  return `Report schema: ${value}`;
}

export function formatToolVersions(versions) {
  if (!versions || typeof versions !== "object" || Array.isArray(versions)) return [];
  return Object.entries(versions)
    .filter(([tool, version]) => tool.trim() && typeof version === "string" && version.trim())
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([tool, version]) => `${tool}: ${version}`);
}

export function formatCheckOutcome(check) {
  const requirement = check.required ? "required" : "optional";
  const detail = check.error_message || check.skip_reason;
  return `${check.name || check.id} · ${requirement} · ${check.status}${detail ? ` · ${detail}` : ""}`;
}

export function formatProcessOutcome(process) {
  const fields = [process.status || "unknown status"];
  if (Number.isFinite(process.duration_ms)) fields.push(`${process.duration_ms} ms`);
  const phases = [
    ["tool lookup", process.tool_resolution_duration_ms, "ms"],
    ["prepare", process.preparation_duration_ms, "ms"],
    ["start", process.startup_duration_ms, "ms"],
    ["execute", process.execution_duration_ms, "ms"],
    ["collect output", process.output_collection_duration_ms, "ms"],
  ].filter(([, duration]) => Number.isFinite(duration) && duration > 0)
    .map(([name, duration, unit]) => `${name} ${duration} ${unit}`);
  const validationDuration = formatPhaseDurationNS(process.configuration_validation_duration_ns);
  if (validationDuration) phases.unshift(`validate ${validationDuration}`);
  if (phases.length) fields.push(`phases ${phases.join(", ")}`);
  if (process.parsing_status) fields.push(`parsing ${process.parsing_status}`);
  if (process.output_truncated) fields.push("output truncated");
  if (process.termination_reason) fields.push(process.termination_reason);
  return `${process.tool_name || process.tool_id || "Tool"} · ${fields.join(" · ")}`;
}

export function formatModulePhaseOutcome(module) {
  const phases = [
    ["parse", module?.parsing_duration_ns],
    ["normalize", module?.normalization_duration_ns],
  ].filter(([, duration]) => Number.isFinite(duration) && duration > 0)
    .map(([name, duration]) => `${name} ${formatPhaseDurationNS(duration)}`);
  return phases.length ? `Phases: ${phases.join(" · ")}` : "";
}

function formatPhaseDurationNS(nanoseconds) {
  if (!Number.isFinite(nanoseconds) || nanoseconds <= 0) return "";
  if (nanoseconds < 1_000) return `${nanoseconds} ns`;
  if (nanoseconds < 1_000_000) return `${Number((nanoseconds / 1_000).toFixed(3))} µs`;
  return `${Number((nanoseconds / 1_000_000).toFixed(3))} ms`;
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
  const persistence = formatPhaseDurationNS(attempt?.persistence_duration_ns);
  const finalization = formatPhaseDurationNS(attempt?.finalization_duration_ns);
  if (persistence) fields.push(`persistence ${persistence}`);
  if (finalization) fields.push(`finalization ${finalization}`);
  return fields.join(" · ");
}
