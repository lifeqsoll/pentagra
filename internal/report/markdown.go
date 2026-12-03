package report

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"penta/internal/security"
)

var requiredSections = []string{
	"Executive Summary", "Audit Scope", "Methodology", "Infrastructure Overview", "Asset Inventory",
	"Network Findings", "Web Findings", "API Findings", "Proxy / VPN Findings", "Database Findings",
	"PostgreSQL Findings", "Identity Findings", "Configuration Findings", "Vulnerability Assessment",
	"Risk Classification", "Evidence", "Recommendations", "Remediation Roadmap", "Retest Results",
	"Tool Versions", "Module Execution", "Relationships", "Appendix",
}

func WriteMarkdown(w io.Writer, report Report) error {
	if w == nil {
		return fmt.Errorf("Markdown report writer must not be nil")
	}
	if err := report.validate(); err != nil {
		return fmt.Errorf("invalid report: %w", err)
	}
	safe := CanonicalizeReport(report)
	if err := safe.validate(); err != nil {
		return fmt.Errorf("invalid report: %w", err)
	}
	var out strings.Builder
	title := safe.Title
	if title == "" {
		title = "PENTAGRA Security Assessment Report"
	}
	fmt.Fprintf(&out, "# %s\n\n", escapeMarkdown(title))
	fmt.Fprintf(&out, "Generated: %s\n\n", escapeMarkdown(safe.GeneratedAt.UTC().Format("2006-01-02T15:04:05Z07:00")))
	fmt.Fprintf(&out, "Report schema: %s\n\n", escapeMarkdown(safe.SchemaVersion))
	for _, section := range requiredSections {
		fmt.Fprintf(&out, "## %s\n\n", section)
		switch section {
		case "Executive Summary":
			writeTextOrEmpty(&out, safe.Summary, "No executive summary supplied.")
		case "Audit Scope":
			writeScope(&out, safe.Scope)
		case "Methodology":
			writeListOrEmpty(&out, safe.Methodology, "No methodology recorded.")
		case "Infrastructure Overview":
			fmt.Fprintf(&out, "Assets recorded: %d\n\n", len(safe.Assets))
		case "Asset Inventory":
			writeAssets(&out, safe.Assets)
		case "Network Findings":
			writeFindings(&out, findingsFor(safe.Findings, "network", "dns"))
		case "Web Findings":
			writeFindings(&out, findingsFor(safe.Findings, "web", "http", "tls"))
		case "API Findings":
			writeFindings(&out, findingsFor(safe.Findings, "api"))
		case "Proxy / VPN Findings":
			writeFindings(&out, findingsFor(safe.Findings, "proxy", "vpn", "proxy-vpn"))
		case "Database Findings":
			writeFindings(&out, findingsFor(safe.Findings, "database", "databases", "postgresql"))
		case "PostgreSQL Findings":
			writeFindings(&out, findingsFor(safe.Findings, "postgresql"))
		case "Identity Findings":
			writeFindings(&out, findingsFor(safe.Findings, "identity"))
		case "Configuration Findings":
			writeFindings(&out, findingsFor(safe.Findings, "configuration", "config"))
		case "Vulnerability Assessment":
			writeFindings(&out, safe.Findings)
		case "Risk Classification":
			writeRiskCounts(&out, safe.Findings)
		case "Evidence":
			writeEvidence(&out, safe.Evidence)
		case "Recommendations":
			writeListOrEmpty(&out, safe.Recommendations, "No recommendations recorded.")
		case "Remediation Roadmap":
			writeRoadmap(&out, safe.RemediationRoadmap)
		case "Retest Results":
			writeRetest(&out, safe.RetestResults)
		case "Tool Versions":
			writeToolVersions(&out, safe.ToolVersions, safe.Tools, safe.Reproducibility)
		case "Module Execution":
			if safe.ExecutionStatus != "" {
				fmt.Fprintf(&out, "Execution outcome: **%s**\n\n", escapeMarkdown(string(safe.ExecutionStatus)))
			}
			writeModuleExecutions(&out, safe.ModuleExecutions)
			out.WriteString("Limitations:\n")
			writeList(&out, safe.Limitations)
			out.WriteString("\n")
		case "Relationships":
			writeRelations(&out, safe.Relations)
		case "Appendix":
			writeListOrEmpty(&out, safe.Appendix, "No appendix items recorded.")
			if len(safe.Warnings) > 0 {
				out.WriteString("\nWarnings:\n")
				writeList(&out, safe.Warnings)
				out.WriteString("\n")
			}
		}
	}
	if _, err := io.WriteString(w, out.String()); err != nil {
		return fmt.Errorf("write Markdown report: %w", err)
	}
	return nil
}

func writeScope(out *strings.Builder, scope AuditScope) {
	if scope.Engagement != "" {
		fmt.Fprintf(out, "Engagement: %s\n\n", escapeMarkdown(scope.Engagement))
	}
	if len(scope.Targets) == 0 && len(scope.Exclusions) == 0 && scope.Restrictions == nil {
		out.WriteString("No scope details recorded.\n\n")
		return
	}
	if len(scope.Targets) > 0 {
		out.WriteString("Targets:\n")
		writeList(out, scope.Targets)
	}
	if len(scope.Exclusions) > 0 {
		out.WriteString("Exclusions:\n")
		writeList(out, scope.Exclusions)
	}
	if restrictions := scope.Restrictions; restrictions != nil {
		out.WriteString("Authorized restrictions:\n")
		fmt.Fprintf(out, "- Passive: %t; active scanning: %t; authenticated audit: %t; exploitation: %t; DoS: %t; credential attacks: %t\n",
			restrictions.Passive, restrictions.ActiveScanning, restrictions.AuthenticatedAudit,
			restrictions.Exploitation, restrictions.DoS, restrictions.CredentialAttacks)
		fmt.Fprintf(out, "- Maximum rate: %d requests/s; concurrency: %d; hosts: %d\n", restrictions.MaxRate, restrictions.MaxConcurrency, restrictions.MaxHosts)
		if len(restrictions.AllowedPorts) > 0 {
			ports := make([]string, len(restrictions.AllowedPorts))
			for index, port := range restrictions.AllowedPorts {
				ports[index] = fmt.Sprint(port)
			}
			fmt.Fprintf(out, "- Allowed ports: %s\n", strings.Join(ports, ", "))
		}
		if len(restrictions.AllowedMethods) > 0 {
			fmt.Fprintf(out, "- Allowed methods: %s\n", strings.Join(escapeMarkdownStrings(restrictions.AllowedMethods), ", "))
		}
		if len(restrictions.AllowedCategories) > 0 {
			fmt.Fprintf(out, "- Allowed categories: %s\n", strings.Join(escapeMarkdownStrings(restrictions.AllowedCategories), ", "))
		}
		for _, window := range restrictions.TimeWindows {
			fmt.Fprintf(out, "- Authorized time window: %s–%s\n", escapeMarkdown(window.Start), escapeMarkdown(window.End))
		}
	}
	out.WriteString("\n")
}

func writeAssets(out *strings.Builder, assets []Asset) {
	if len(assets) == 0 {
		out.WriteString("No assets recorded.\n\n")
		return
	}
	out.WriteString("| Type | Name | Address | Services | Source | Confidence | Evidence |\n|---|---|---|---|---|---:|---|\n")
	for _, asset := range assets {
		services := make([]string, 0, len(asset.Services))
		for _, service := range asset.Services {
			parts := []string{fmt.Sprintf("%d/%s", service.Port, service.Protocol)}
			if service.State != "" {
				parts = append(parts, service.State)
			}
			if service.Name != "" {
				parts = append(parts, service.Name)
			}
			if service.Version != "" {
				parts = append(parts, service.Version)
			}
			assessment := confidenceDisplay(service.ConfidenceClass)
			if assessment != "unknown" {
				parts = append(parts, "confidence="+assessment)
			}
			if service.VerificationStatus != "" {
				parts = append(parts, "verification="+string(service.VerificationStatus))
			}
			if service.ConfidenceRationale != "" {
				parts = append(parts, service.ConfidenceRationale)
			}
			services = append(services, strings.Join(parts, " "))
		}
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n", escapeMarkdown(asset.Type), escapeMarkdown(asset.Name), escapeMarkdown(asset.Address), escapeMarkdown(strings.Join(services, ", ")), escapeMarkdown(asset.Source), escapeMarkdown(confidenceDisplay(asset.ConfidenceClass)), escapeMarkdown(strings.Join(asset.EvidenceIDs, ", ")))
	}
	out.WriteString("\n")
}

func writeFindings(out *strings.Builder, findings []Finding) {
	if len(findings) == 0 {
		out.WriteString("No findings recorded.\n\n")
		return
	}
	out.WriteString("| ID | Title | Severity | Classification | Affected asset | Lifecycle |\n|---|---|---|---|---|---|\n")
	for _, finding := range findings {
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s |\n", escapeMarkdown(finding.ID), escapeMarkdown(finding.Title), escapeMarkdown(finding.Severity), escapeMarkdown(string(finding.Classification)), escapeMarkdown(finding.Asset), escapeMarkdown(finding.Status))
	}
	out.WriteString("\n")
	for _, finding := range findings {
		fmt.Fprintf(out, "### %s\n\n", escapeMarkdown(finding.Title))
		if finding.Description != "" {
			fmt.Fprintf(out, "%s\n\n", escapeMarkdown(finding.Description))
		}
		if finding.Rationale != "" {
			fmt.Fprintf(out, "Why it matters: %s\n\n", escapeMarkdown(finding.Rationale))
		}
		if finding.SourceTool != "" {
			fmt.Fprintf(out, "Source: %s\n\n", escapeMarkdown(finding.SourceTool))
		}
		if finding.ConfidenceClass != "" || finding.Confidence != 0 {
			fmt.Fprintf(out, "Confidence: %s\n\n", escapeMarkdown(confidenceDisplay(finding.ConfidenceClass)))
		}
		if finding.VerificationStatus != "" {
			fmt.Fprintf(out, "Verification status: %s\n\n", escapeMarkdown(string(finding.VerificationStatus)))
		}
		if finding.LifecycleRationale != "" {
			fmt.Fprintf(out, "Lifecycle rationale: %s\n\n", escapeMarkdown(finding.LifecycleRationale))
		}
		if len(finding.LifecycleEvidenceIDs) > 0 {
			fmt.Fprintf(out, "Lifecycle evidence IDs: %s\n\n", escapeMarkdown(strings.Join(finding.LifecycleEvidenceIDs, ", ")))
		}
		if finding.ConfidenceRationale != "" {
			fmt.Fprintf(out, "Confidence rationale: %s\n\n", escapeMarkdown(finding.ConfidenceRationale))
		}
		evidenceIDs := append([]string(nil), finding.EvidenceIDs...)
		if finding.EvidenceID != "" {
			evidenceIDs = append(evidenceIDs, finding.EvidenceID)
		}
		if len(evidenceIDs) > 0 {
			fmt.Fprintf(out, "Evidence IDs: %s\n\n", escapeMarkdown(strings.Join(uniqueStrings(evidenceIDs), ", ")))
		}
		if finding.Impact != "" {
			fmt.Fprintf(out, "Impact: %s\n\n", escapeMarkdown(finding.Impact))
		}
		if finding.Remediation != "" {
			fmt.Fprintf(out, "Remediation: %s\n\n", escapeMarkdown(finding.Remediation))
		}
	}
}

func writeModuleExecutions(out *strings.Builder, executions []ModuleExecution) {
	if len(executions) == 0 {
		out.WriteString("No module execution statuses recorded.\n\n")
	}
	if summary := AggregateCoverage(executions); summary != nil {
		fmt.Fprintf(out, "Overall check coverage: **%s** — %d/%d required checks completed; %d failed, %d timed out, %d cancelled, %d skipped, %d not supported, %d pending; %d evidence records referenced.\n\n",
			escapeMarkdown(string(summary.State)), summary.CompletedRequiredChecks, summary.RequiredChecks,
			summary.FailedChecks, summary.TimedOutChecks, summary.CancelledChecks, summary.SkippedChecks,
			summary.NotSupportedChecks, summary.PendingChecks, summary.EvidenceCount)
	}
	if len(executions) == 0 {
		return
	}
	out.WriteString("| Module | Tool | Status | Exit | Duration | Processing phases | External processes | Reason |\n|---|---|---|---:|---:|---|---|---|\n")
	for _, execution := range executions {
		exitCode := ""
		if execution.ExitCode != nil {
			exitCode = fmt.Sprint(*execution.ExitCode)
		}
		reason := execution.Reason
		if execution.Failure != nil {
			failure := fmt.Sprintf("%s (%s): %s; retryable=%t", execution.Failure.Code, execution.Failure.Component, execution.Failure.Message, execution.Failure.Retryable)
			if reason == "" {
				reason = failure
			} else {
				reason += " [" + failure + "]"
			}
		}
		fmt.Fprintf(out, "| %s | %s | %s | %s | %d ms | %s | %s | %s |\n",
			escapeMarkdown(execution.ModuleID), escapeMarkdown(execution.ToolID), escapeMarkdown(string(execution.Status)),
			escapeMarkdown(exitCode), execution.DurationMS, escapeMarkdown(modulePhaseDurationsText(execution)), escapeMarkdown(processExecutionsText(execution.Processes)), escapeMarkdown(reason))
	}
	out.WriteString("\n")
	for _, execution := range executions {
		if len(execution.Checks) == 0 {
			continue
		}
		if execution.Coverage != nil {
			fmt.Fprintf(out, "### %s checks — %s, %d/%d required completed\n\n",
				escapeMarkdown(execution.ModuleID), escapeMarkdown(string(execution.Coverage.State)), execution.Coverage.CompletedRequiredChecks, execution.Coverage.RequiredChecks)
		}
		out.WriteString("| Check | Status | Required | Evidence | Error / skip reason |\n|---|---|---:|---|---|\n")
		for _, check := range execution.Checks {
			reason := strings.TrimSpace(check.ErrorMessage)
			if reason == "" {
				reason = check.SkipReason
			}
			if check.ErrorCode != "" {
				reason = check.ErrorCode + ": " + reason
			}
			fmt.Fprintf(out, "| %s (%s) | %s | %t | %s | %s |\n", escapeMarkdown(check.Name), escapeMarkdown(check.ID), escapeMarkdown(string(check.Status)), check.Required,
				escapeMarkdown(strings.Join(check.EvidenceIDs, ", ")), escapeMarkdown(reason))
		}
		out.WriteString("\n")
	}
}

func modulePhaseDurationsText(execution ModuleExecution) string {
	phases := make([]string, 0, 2)
	if execution.ParsingDurationNS > 0 {
		phases = append(phases, "parse "+formatPhaseDurationNS(execution.ParsingDurationNS))
	}
	if execution.NormalizationDurationNS > 0 {
		phases = append(phases, "normalize "+formatPhaseDurationNS(execution.NormalizationDurationNS))
	}
	return strings.Join(phases, ", ")
}

func processExecutionsText(executions []ProcessExecution) string {
	if len(executions) == 0 {
		return "not recorded"
	}
	items := make([]string, 0, len(executions))
	for _, execution := range executions {
		label := execution.ToolID
		if execution.ToolVersion != "" {
			label += " " + execution.ToolVersion
		}
		label += " " + string(execution.Status)
		if execution.ParsingStatus != "" {
			label += "; parse " + execution.ParsingStatus
		}
		label += fmt.Sprintf("; %d ms", execution.DurationMS)
		phases := make([]string, 0, 6)
		if execution.ConfigurationValidationDurationNS > 0 {
			phases = append(phases, "validate "+formatPhaseDurationNS(execution.ConfigurationValidationDurationNS))
		}
		for _, phase := range []struct {
			name     string
			duration int64
		}{
			{name: "tool lookup", duration: execution.ToolResolutionDurationMS},
			{name: "prepare", duration: execution.PreparationDurationMS},
			{name: "start", duration: execution.StartupDurationMS},
			{name: "execute", duration: execution.ExecutionDurationMS},
			{name: "collect output", duration: execution.OutputCollectionDurationMS},
		} {
			if phase.duration > 0 {
				phases = append(phases, fmt.Sprintf("%s %d ms", phase.name, phase.duration))
			}
		}
		if len(phases) > 0 {
			label += "; phases " + strings.Join(phases, ", ")
		}
		if execution.TimedOut {
			label += "; timeout"
		} else if execution.Cancelled {
			label += "; cancelled"
		}
		if execution.OutputTruncated {
			label += "; output truncated"
		} else if execution.OutputAvailable {
			label += "; output available"
		}
		if execution.TerminationReason != "" {
			label += "; " + execution.TerminationReason
		}
		items = append(items, label)
	}
	return strings.Join(items, "; ")
}

func formatPhaseDurationNS(nanoseconds int64) string {
	switch {
	case nanoseconds < 1_000:
		return fmt.Sprintf("%d ns", nanoseconds)
	case nanoseconds < 1_000_000 && nanoseconds%1_000 == 0:
		return fmt.Sprintf("%d µs", nanoseconds/1_000)
	case nanoseconds < 1_000_000:
		return fmt.Sprintf("%.3f µs", float64(nanoseconds)/1_000)
	case nanoseconds%1_000_000 == 0:
		return fmt.Sprintf("%d ms", nanoseconds/1_000_000)
	default:
		return fmt.Sprintf("%.3f ms", float64(nanoseconds)/1_000_000)
	}
}

func writeRelations(out *strings.Builder, relations []Relation) {
	if len(relations) == 0 {
		out.WriteString("No relationships recorded.\n\n")
		return
	}
	out.WriteString("| ID | From | Relation | To | Source | Confidence | Evidence |\n|---|---|---|---|---|---:|---|\n")
	for _, relation := range relations {
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n",
			escapeMarkdown(relation.ID), escapeMarkdown(relation.FromID), escapeMarkdown(string(relation.Type)), escapeMarkdown(relation.ToID),
			escapeMarkdown(relation.Source), escapeMarkdown(confidenceDisplay(relation.ConfidenceClass)), escapeMarkdown(strings.Join(relation.EvidenceIDs, ", ")))
	}
	out.WriteString("\n")
}

func confidenceDisplay(class ConfidenceClass) string {
	if class == "" {
		return string(ConfidenceUnknown)
	}
	return string(class)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func findingsFor(findings []Finding, categories ...string) []Finding {
	wanted := make(map[string]struct{}, len(categories))
	for _, category := range categories {
		wanted[strings.ToLower(category)] = struct{}{}
	}
	var selected []Finding
	for _, finding := range findings {
		if _, ok := wanted[strings.ToLower(finding.Category)]; ok {
			selected = append(selected, finding)
		}
	}
	return selected
}

func writeRiskCounts(out *strings.Builder, findings []Finding) {
	if len(findings) == 0 {
		out.WriteString("No findings to classify.\n\n")
		return
	}
	counts := make(map[string]int)
	for _, finding := range findings {
		counts[strings.ToLower(finding.Severity)]++
	}
	for _, severity := range []string{"critical", "high", "medium", "low", "informational"} {
		if counts[severity] > 0 {
			fmt.Fprintf(out, "- %s: %d\n", escapeMarkdown(strings.Title(severity)), counts[severity])
		}
	}
	out.WriteString("\n")
}

func writeEvidence(out *strings.Builder, evidence []Evidence) {
	if len(evidence) == 0 {
		out.WriteString("No evidence recorded.\n\n")
		return
	}
	for _, item := range evidence {
		label := item.ID
		if label == "" {
			label = item.Kind
		}
		fmt.Fprintf(out, "- **%s** (%s): %s", escapeMarkdown(label), escapeMarkdown(item.SourceTool), escapeMarkdown(item.Summary))
		if item.Content != "" {
			fmt.Fprintf(out, " — %s", escapeMarkdown(item.Content))
		}
		provenance := make([]string, 0, 8)
		if item.CollectorID != "" {
			provenance = append(provenance, evidenceProvenance("collector", item.CollectorID))
		}
		if item.SourceType != "" {
			provenance = append(provenance, evidenceProvenance("source", item.SourceType))
		}
		if item.ObservationType != "" {
			provenance = append(provenance, evidenceProvenance("observation", item.ObservationType))
		}
		if item.ObservedValue != "" {
			provenance = append(provenance, evidenceProvenance("observed", item.ObservedValue))
		}
		if item.Interpretation != "" {
			provenance = append(provenance, evidenceProvenance("interpretation", item.Interpretation))
		}
		if item.UpstreamConfidence != "" {
			provenance = append(provenance, evidenceProvenance("upstream_confidence", item.UpstreamConfidence))
		}
		if item.ConfidenceClass != "" {
			provenance = append(provenance, evidenceProvenance("confidence", string(item.ConfidenceClass)))
		}
		if item.VerificationStatus != "" {
			provenance = append(provenance, evidenceProvenance("verification", string(item.VerificationStatus)))
		}
		if item.ConfidenceRationale != "" {
			provenance = append(provenance, evidenceProvenance("rationale", item.ConfidenceRationale))
		}
		if item.Redaction.Applied && item.Redaction.Policy != "" {
			provenance = append(provenance, evidenceProvenance("redaction", item.Redaction.Policy))
		}
		if item.Imported {
			provenance = append(provenance, evidenceProvenance("imported_report", "true"))
		}
		if len(provenance) > 0 {
			fmt.Fprintf(out, " — %s", strings.Join(provenance, "; "))
		}
		out.WriteString("\n")
	}
	out.WriteString("\n")
}

func evidenceProvenance(field, value string) string {
	return escapeMarkdown(field) + "=" + escapeMarkdown(value)
}

func writeRoadmap(out *strings.Builder, items []RoadmapItem) {
	if len(items) == 0 {
		out.WriteString("No remediation roadmap recorded.\n\n")
		return
	}
	for _, item := range items {
		fmt.Fprintf(out, "- [%s] %s", escapeMarkdown(item.Priority), escapeMarkdown(item.Action))
		if item.Owner != "" {
			fmt.Fprintf(out, " — owner: %s", escapeMarkdown(item.Owner))
		}
		if item.DueDate != "" {
			fmt.Fprintf(out, " — due: %s", escapeMarkdown(item.DueDate))
		}
		out.WriteString("\n")
	}
	out.WriteString("\n")
}

func writeRetest(out *strings.Builder, results []RetestResult) {
	if len(results) == 0 {
		out.WriteString("No retest results recorded.\n\n")
		return
	}
	for _, result := range results {
		fmt.Fprintf(out, "- %s: %s", escapeMarkdown(result.FindingID), escapeMarkdown(result.Status))
		if result.Notes != "" {
			fmt.Fprintf(out, " — %s", escapeMarkdown(result.Notes))
		}
		out.WriteString("\n")
	}
	out.WriteString("\n")
}

func writeToolVersions(out *strings.Builder, versions map[string]string, tools []ToolSnapshot, reproducibility Reproducibility) {
	if len(versions) == 0 {
		out.WriteString("No tool versions recorded.\n\n")
	} else {
		versionIDs := make([]string, 0, len(versions))
		for name := range versions {
			versionIDs = append(versionIDs, name)
		}
		sort.Strings(versionIDs)
		for _, name := range versionIDs {
			fmt.Fprintf(out, "- %s: %s\n", escapeMarkdown(name), escapeMarkdown(versions[name]))
		}
		out.WriteString("\n")
	}
	if len(tools) > 0 {
		out.WriteString("Tool availability and actual use:\n")
		for _, tool := range tools {
			fmt.Fprintf(out, "- %s (%s): version %s; detection %s; availability %s; usage %s", escapeMarkdown(tool.ToolID), escapeMarkdown(tool.DisplayName), escapeMarkdown(tool.DetectedVersion), escapeMarkdown(tool.VersionDetectionStatus), escapeMarkdown(tool.Availability), escapeMarkdown(tool.UsageStatus))
			if tool.DetectionError != "" {
				fmt.Fprintf(out, "; detection issue: %s", escapeMarkdown(tool.DetectionError))
			}
			out.WriteString("\n")
		}
		out.WriteString("\n")
	}
	if reproducibility.EngagementID != "" || reproducibility.AttemptNumber > 0 || reproducibility.ScopeReference != "" || reproducibility.ProfileReference != "" || reproducibility.ConfigurationDigest != "" || len(reproducibility.ModuleVersions) > 0 || reproducibility.ExecutionStartedAt != nil || reproducibility.ExecutionCompletedAt != nil {
		out.WriteString("Reproducibility metadata:\n")
		writeMetadataValue(out, "Engagement ID", reproducibility.EngagementID)
		if reproducibility.AttemptNumber > 0 {
			writeMetadataValue(out, "Execution attempt", fmt.Sprint(reproducibility.AttemptNumber))
		}
		writeMetadataValue(out, "Scope reference", reproducibility.ScopeReference)
		writeMetadataValue(out, "Profile reference", reproducibility.ProfileReference)
		writeMetadataValue(out, "Configuration digest", reproducibility.ConfigurationDigest)
		writeMetadataValue(out, "Execution started", formatOptionalTime(reproducibility.ExecutionStartedAt))
		writeMetadataValue(out, "Execution completed", formatOptionalTime(reproducibility.ExecutionCompletedAt))
		moduleIDs := make([]string, 0, len(reproducibility.ModuleVersions))
		for id := range reproducibility.ModuleVersions {
			moduleIDs = append(moduleIDs, id)
		}
		sort.Strings(moduleIDs)
		for _, id := range moduleIDs {
			fmt.Fprintf(out, "- Module %s: %s\n", escapeMarkdown(id), escapeMarkdown(reproducibility.ModuleVersions[id]))
		}
		out.WriteString("\n")
	}
}

func writeMetadataValue(out *strings.Builder, label, value string) {
	if value == "" {
		value = "unknown"
	}
	fmt.Fprintf(out, "- %s: %s\n", escapeMarkdown(label), escapeMarkdown(value))
}

func formatOptionalTime(value *time.Time) string {
	if value == nil {
		return "unknown"
	}
	return value.UTC().Format("2006-01-02T15:04:05Z07:00")
}

func writeListOrEmpty(out *strings.Builder, values []string, empty string) {
	if len(values) == 0 {
		fmt.Fprintf(out, "%s\n\n", empty)
		return
	}
	writeList(out, values)
	out.WriteString("\n")
}

func writeList(out *strings.Builder, values []string) {
	for _, value := range values {
		fmt.Fprintf(out, "- %s\n", escapeMarkdown(value))
	}
}

func writeTextOrEmpty(out *strings.Builder, value, empty string) {
	if value == "" {
		value = empty
	}
	fmt.Fprintf(out, "%s\n\n", escapeMarkdown(value))
}

func escapeMarkdown(value string) string {
	value = security.Redact(value)
	var out strings.Builder
	for _, char := range value {
		switch char {
		case '&':
			out.WriteString("&amp;")
		case '<':
			out.WriteString("&lt;")
		case '>':
			out.WriteString("&gt;")
		case '\n', '\r':
			out.WriteString(" / ")
		case '\\', '`', '*', '_', '{', '}', '[', ']', '(', ')', '#', '+', '-', '.', '!', '|', '~':
			out.WriteByte('\\')
			out.WriteRune(char)
		default:
			out.WriteString(security.EscapeTerminalControls(string(char)))
		}
	}
	return out.String()
}

func escapeMarkdownStrings(values []string) []string {
	result := make([]string, len(values))
	for index, value := range values {
		result[index] = escapeMarkdown(value)
	}
	return result
}
