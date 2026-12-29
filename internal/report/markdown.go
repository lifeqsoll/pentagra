package report

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/security"
)

var requiredSections = []string{
	"Executive Summary", "Engagement Information", "Scope and Restrictions", "Methodology",
	"Execution Overview", "Coverage and Limitations", "Asset Inventory", "Findings Summary",
	"Detailed Findings", "Evidence References", "Remediation Recommendations", "Tool Versions",
	"Execution Errors", "Conclusion",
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
		case "Engagement Information":
			writeEngagementInformation(&out, safe)
		case "Scope and Restrictions":
			writeScope(&out, safe.Scope)
		case "Methodology":
			writeListOrEmpty(&out, safe.Methodology, "No methodology recorded.")
		case "Execution Overview":
			writeExecutionOverview(&out, safe)
			writeAuditContinuation(&out, safe.Continuation, labelsFor(ReportLanguageEnglish), "###")
		case "Coverage and Limitations":
			writeCoverageAndLimitations(&out, safe)
		case "Asset Inventory":
			fmt.Fprintf(&out, "Assets recorded: %d\n\n", len(safe.Assets))
			writeAssets(&out, safe.Assets)
		case "Findings Summary":
			writeRiskCounts(&out, safe.Findings)
		case "Detailed Findings":
			writeFindings(&out, safe.Findings, len(safe.Limitations) > 0)
		case "Evidence References":
			writeEvidence(&out, safe.Evidence)
			if len(safe.SensitiveEvidence) > 0 {
				writeSensitiveSummary(&out, safe.SensitiveEvidence, labelsFor(ReportLanguageEnglish), "###", true)
			}
			writeRelations(&out, safe.Relations)
		case "Remediation Recommendations":
			writeListOrEmpty(&out, safe.Recommendations, "No recommendations recorded.")
			out.WriteString("Remediation Roadmap:\n")
			writeRoadmap(&out, safe.RemediationRoadmap)
			out.WriteString("Retest Results:\n")
			writeRetest(&out, safe.RetestResults)
		case "Tool Versions":
			writeToolVersions(&out, safe.ToolVersions, safe.Tools)
		case "Execution Errors":
			writeExecutionErrors(&out, safe)
		case "Conclusion":
			writeConclusion(&out, safe)
		}
	}
	if _, err := io.WriteString(w, out.String()); err != nil {
		return fmt.Errorf("write Markdown report: %w", err)
	}
	return nil
}

func writeEngagementInformation(out *strings.Builder, report Report) {
	writeMetadataValue(out, "Engagement", report.Scope.Engagement)
	writeMetadataValue(out, "Report ID", report.ID)
	writeMetadataValue(out, "Engagement ID", report.Reproducibility.EngagementID)
	if report.Reproducibility.AttemptNumber > 0 {
		writeMetadataValue(out, "Execution attempt", fmt.Sprint(report.Reproducibility.AttemptNumber))
	}
	if attempt := report.Reproducibility.LatestAttemptNumber; attempt > 0 {
		writeMetadataValue(out, "Latest recorded attempt", fmt.Sprint(attempt))
		out.WriteString("This snapshot predates the latest recorded attempt.\n\n")
	}
	writeMetadataValue(out, "Scope reference", report.Reproducibility.ScopeReference)
	writeMetadataValue(out, "Profile reference", report.Reproducibility.ProfileReference)
	writeMetadataValue(out, "Configuration digest", report.Reproducibility.ConfigurationDigest)
	moduleIDs := make([]string, 0, len(report.Reproducibility.ModuleVersions))
	for id := range report.Reproducibility.ModuleVersions {
		moduleIDs = append(moduleIDs, id)
	}
	sort.Strings(moduleIDs)
	for _, id := range moduleIDs {
		fmt.Fprintf(out, "- Module %s version: %s\n", escapeMarkdown(id), escapeMarkdown(report.Reproducibility.ModuleVersions[id]))
	}
	out.WriteString("\n")
}

func writeExecutionOverview(out *strings.Builder, report Report) {
	status := string(report.ExecutionStatus)
	if status == "" {
		status = "unknown"
	}
	fmt.Fprintf(out, "Execution outcome: **%s**\n\n", escapeMarkdown(status))
	if report.Reproducibility.ExecutionStartedAt != nil {
		fmt.Fprintf(out, "Started: %s\n\n", escapeMarkdown(formatOptionalTime(report.Reproducibility.ExecutionStartedAt)))
	}
	if report.Reproducibility.ExecutionCompletedAt != nil {
		fmt.Fprintf(out, "Finished: %s\n\n", escapeMarkdown(formatOptionalTime(report.Reproducibility.ExecutionCompletedAt)))
	}
	if start, finish := report.Reproducibility.ExecutionStartedAt, report.Reproducibility.ExecutionCompletedAt; start != nil && finish != nil {
		fmt.Fprintf(out, "Elapsed: %s\n\n", escapeMarkdown(finish.Sub(*start).String()))
	}
	writeModuleExecutions(out, report.ModuleExecutions)
}

func writeCoverageAndLimitations(out *strings.Builder, report Report) {
	summary := report.Coverage
	if summary == nil {
		summary = AggregateCoverage(report.ModuleExecutions)
	}
	if summary == nil {
		out.WriteString("Overall check coverage: unknown.\n\n")
	} else {
		fmt.Fprintf(out, "Overall check coverage: **%s** — %d/%d required checks completed; %d failed, %d timed out, %d cancelled, %d skipped, %d not supported, %d pending; %d evidence records referenced.\n\n",
			escapeMarkdown(string(summary.State)), summary.CompletedRequiredChecks, summary.RequiredChecks,
			summary.FailedChecks, summary.TimedOutChecks, summary.CancelledChecks, summary.SkippedChecks,
			summary.NotSupportedChecks, summary.PendingChecks, summary.EvidenceCount)
	}
	writeCheckCoverage(out, report.ModuleExecutions)
	out.WriteString("Limitations:\n")
	writeListOrEmpty(out, report.Limitations, "No additional limitations recorded.")
}

func writeExecutionErrors(out *strings.Builder, report Report) {
	found := false
	if len(report.Warnings) > 0 {
		out.WriteString("Warnings:\n")
		writeList(out, report.Warnings)
		out.WriteString("\n")
		found = true
	}
	for _, execution := range report.ModuleExecutions {
		if execution.Status != ExecutionCompleted || execution.Failure != nil || strings.TrimSpace(execution.Reason) != "" {
			message := strings.TrimSpace(execution.Reason)
			if execution.Failure != nil {
				failure := fmt.Sprintf("%s (%s): %s; retryable=%t", execution.Failure.Code, execution.Failure.Component, execution.Failure.Message, execution.Failure.Retryable)
				if message != "" {
					message += " [" + failure + "]"
				} else {
					message = failure
				}
			}
			if message == "" {
				message = "No error detail recorded."
			}
			fmt.Fprintf(out, "- Module %s — %s: %s\n", escapeMarkdown(execution.ModuleID), escapeMarkdown(string(execution.Status)), escapeMarkdown(message))
			found = true
		}
		for _, process := range execution.Processes {
			if process.Status == ExecutionCompleted && !process.TimedOut && !process.Cancelled && !process.OutputTruncated && process.ParsingStatus != "failed" {
				continue
			}
			message := process.TerminationReason
			if process.TimedOut {
				message = appendStatusDetail(message, "timeout")
			}
			if process.Cancelled {
				message = appendStatusDetail(message, "cancelled")
			}
			if process.OutputTruncated {
				message = appendStatusDetail(message, "output truncated")
			}
			if process.ParsingStatus != "" && process.ParsingStatus != "complete" {
				message = appendStatusDetail(message, "parse "+process.ParsingStatus)
			}
			if message == "" {
				message = "No process error detail recorded."
			}
			fmt.Fprintf(out, "- Process %s — %s: %s\n", escapeMarkdown(process.ToolID), escapeMarkdown(string(process.Status)), escapeMarkdown(message))
			found = true
		}
		for _, check := range execution.Checks {
			if check.Status == CheckCompleted {
				continue
			}
			message := strings.TrimSpace(check.ErrorMessage)
			if message == "" {
				message = strings.TrimSpace(check.SkipReason)
			}
			if check.ErrorCode != "" {
				message = appendStatusDetail(message, string(check.ErrorCode))
			}
			if message == "" {
				message = "No check error or skip detail recorded."
			}
			fmt.Fprintf(out, "- Check %s (%s) — %s: %s\n", escapeMarkdown(check.Name), escapeMarkdown(check.ID), escapeMarkdown(string(check.Status)), escapeMarkdown(message))
			found = true
		}
	}
	if !found {
		out.WriteString("No execution errors recorded.\n\n")
		return
	}
	out.WriteString("\n")
}

func writeConclusion(out *strings.Builder, report Report) {
	status := string(report.ExecutionStatus)
	if status == "" {
		status = "unknown"
	}
	coverage := CoverageUnknown
	if report.Coverage != nil {
		coverage = report.Coverage.State
	}
	fmt.Fprintf(out, "Execution outcome: **%s**; coverage: **%s**.\n\n", escapeMarkdown(status), escapeMarkdown(string(coverage)))
	fmt.Fprintf(out, "Recorded counts — assets: %d; findings: %d; evidence records: %d.\n\n", len(report.Assets), len(report.Findings), len(report.Evidence))
	out.WriteString("Absence of findings does not prove that the assessed environment is secure.\n\n")
	writeListOrEmpty(out, report.Appendix, "No additional report notes.")
}

func appendStatusDetail(message, detail string) string {
	if strings.TrimSpace(message) == "" {
		return detail
	}
	return message + "; " + detail
}

func writeScope(out *strings.Builder, scope AuditScope) {
	if len(scope.Targets) == 0 && len(scope.Exclusions) == 0 && scope.Restrictions == nil && scope.Grants == nil && scope.ResumeScope == nil {
		out.WriteString("No scope details recorded.\n\n")
		return
	}
	if len(scope.Targets) > 0 {
		out.WriteString("Targets:\n")
		writeList(out, scope.Targets)
	}
	text := labelsFor(ReportLanguageEnglish)
	if scope.ResumeScope != nil {
		fmt.Fprintf(out, "### %s\n\n", text["original_scope"])
	}
	writeScopeGrants(out, scope.Grants, text)
	if len(scope.Exclusions) > 0 {
		out.WriteString("Exclusions:\n")
		writeList(out, scope.Exclusions)
	}
	if restrictions := scope.Restrictions; restrictions != nil {
		out.WriteString("Authorized restrictions:\n")
		fmt.Fprintf(out, "- Passive: %t; active scanning: %t; authenticated audit: %t; exploitation: %t; DoS: %t; credential attacks: %t\n",
			restrictions.Passive, restrictions.ActiveScanning, restrictions.AuthenticatedAudit,
			restrictions.Exploitation, restrictions.DoS, restrictions.CredentialAttacks)
		fmt.Fprintf(out, "- Subdomain discovery: %t; POST authorization: %t; POST operator consent: %t\n",
			restrictions.SubdomainDiscovery, restrictions.AllowPost, restrictions.PostConsent)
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
	if resumed := scope.ResumeScope; resumed != nil {
		writeResumedScope(out, resumed, text, ReportLanguageEnglish)
	}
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

func writeFindings(out *strings.Builder, findings []Finding, hasAssessmentLimitations bool) {
	if len(findings) == 0 {
		out.WriteString("No findings recorded.\n\n")
		return
	}
	out.WriteString("| ID | Title | Category | Severity | Classification | Affected asset | Lifecycle |\n|---|---|---|---|---|---|---|\n")
	for _, finding := range findings {
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n", escapeMarkdown(finding.ID), escapeMarkdown(finding.Title), escapeMarkdown(finding.Category), escapeMarkdown(finding.Severity), escapeMarkdown(string(finding.Classification)), escapeMarkdown(finding.Asset), escapeMarkdown(finding.Status))
	}
	out.WriteString("\n")
	for _, finding := range findings {
		fmt.Fprintf(out, "### %s\n\n", escapeMarkdown(finding.Title))
		category := finding.Category
		if category == "" {
			category = "unknown"
		}
		fmt.Fprintf(out, "Category: %s\n\n", escapeMarkdown(category))
		if finding.Description != "" {
			fmt.Fprintf(out, "%s\n\n", escapeMarkdown(finding.Description))
		}
		if finding.Rationale != "" {
			fmt.Fprintf(out, "Severity rationale: %s\n\n", escapeMarkdown(finding.Rationale))
		} else {
			out.WriteString("Severity rationale: not recorded.\n\n")
		}
		location := make([]string, 0, 2)
		if finding.Asset != "" {
			location = append(location, "asset="+finding.Asset)
		}
		if finding.Service != "" {
			location = append(location, "service="+finding.Service)
		}
		if len(location) == 0 {
			out.WriteString("Affected location: unknown\n\n")
		} else {
			fmt.Fprintf(out, "Affected location: %s\n\n", escapeMarkdown(strings.Join(location, ", ")))
		}
		if identifiers := findingIdentifiers(finding); identifiers != "" {
			fmt.Fprintf(out, "Validated identifiers and score: %s\n\n", escapeMarkdown(identifiers))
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
		} else {
			out.WriteString("Remediation: not recorded.\n\n")
		}
		if hasAssessmentLimitations {
			out.WriteString("Assessment limitations: see Coverage and Limitations.\n\n")
		}
	}
}

func writeModuleExecutions(out *strings.Builder, executions []ModuleExecution) {
	if len(executions) == 0 {
		out.WriteString("No module execution statuses recorded.\n\n")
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
}

func writeCheckCoverage(out *strings.Builder, executions []ModuleExecution) {
	for _, execution := range executions {
		if len(execution.Checks) == 0 {
			continue
		}
		summary := SummarizeCoverage(execution.Checks)
		fmt.Fprintf(out, "### %s checks — %s, %d/%d required completed\n\n",
			escapeMarkdown(execution.ModuleID), escapeMarkdown(string(summary.State)), summary.CompletedRequiredChecks, summary.RequiredChecks)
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

func writeToolVersions(out *strings.Builder, versions map[string]string, tools []ToolSnapshot) {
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

// ReportVariant selects the detail level of a localized Markdown report.
type ReportVariant string

const (
	ReportVariantClient    ReportVariant = "client"
	ReportVariantTechnical ReportVariant = "technical"
	ReportVariantBoth      ReportVariant = "both"
)

// ReportLanguage selects the labels and static copy used in Markdown output.
type ReportLanguage string

const (
	ReportLanguageRussian ReportLanguage = "ru"
	ReportLanguageEnglish ReportLanguage = "en"
	ReportLanguageAll     ReportLanguage = "all"
)

type MarkdownOptions struct {
	Variant  ReportVariant
	Language ReportLanguage
}

// WriteMarkdownWithOptions renders client, technical, or combined Markdown
// variants from the canonical report model. WriteMarkdown remains unchanged
// for callers that rely on its historical English layout.
func WriteMarkdownWithOptions(w io.Writer, input Report, options MarkdownOptions) error {
	if w == nil {
		return fmt.Errorf("Markdown report writer must not be nil")
	}
	if options.Variant == "" {
		options.Variant = ReportVariantBoth
	}
	if options.Language == "" {
		options.Language = ReportLanguageEnglish
	}
	if options.Variant != ReportVariantClient && options.Variant != ReportVariantTechnical && options.Variant != ReportVariantBoth {
		return fmt.Errorf("unsupported report variant %q; use client, technical, or both", options.Variant)
	}
	if options.Language != ReportLanguageEnglish && options.Language != ReportLanguageRussian && options.Language != ReportLanguageAll {
		return fmt.Errorf("unsupported report language %q; use ru, en, or all", options.Language)
	}
	if err := input.validate(); err != nil {
		return fmt.Errorf("invalid report: %w", err)
	}
	safe := CanonicalizeReport(input)
	if err := safe.validate(); err != nil {
		return fmt.Errorf("invalid report: %w", err)
	}
	languages := []ReportLanguage{options.Language}
	if options.Language == ReportLanguageAll {
		languages = []ReportLanguage{ReportLanguageEnglish, ReportLanguageRussian}
	}
	var output strings.Builder
	for index, language := range languages {
		if index > 0 {
			output.WriteString("\n---\n\n")
		}
		writeLocalizedReport(&output, safe, options.Variant, language)
	}
	if _, err := io.WriteString(w, output.String()); err != nil {
		return fmt.Errorf("write localized Markdown report: %w", err)
	}
	return nil
}

type markdownDictionary map[string]string

func labelsFor(language ReportLanguage) markdownDictionary {
	if language == ReportLanguageRussian {
		return markdownDictionary{
			"client_report": "Клиентский отчёт", "technical_report": "Технический отчёт", "both_report": "Клиентский и технический отчёт",
			"latest_attempt": "Последняя записанная попытка", "earlier_snapshot": "Этот отчёт был сохранён до последней записанной попытки.",
			"continuation": "Продолжение аудита", "run_budget_expired": "Истёк лимит времени запуска", "parent_deadline": "Истёк срок вызывающего сеанса",
			"run_budget": "Лимит времени запуска", "remaining_tasks": "Задач к продолжению", "timeout_sum": "Сумма заданных тайм-аутов задач", "tasks_without_timeout": "Задач без тайм-аута",
			"timeout_sum_notice":     "Сумма тайм-аутов показывает настроенные лимиты. Фактическая длительность неизвестна.",
			"adapter_volume_unknown": "Число запросов внутри адаптеров неизвестно.", "additional_work_unknown": "Дополнительные задачи, которые могут появиться при продолжении, неизвестны.",
			"generated": "Создано", "report_id": "ID отчёта", "executive_summary": "Резюме", "scope": "Объём и разрешение",
			"targets": "Указанная цель", "exclusions": "Исключения",
			"original_scope": "Исходная область разрешения", "resume_scope": "Область разрешения при возобновлении",
			"grant": "Разрешение", "declared_authorized": "Разрешение заявлено", "exact_domains": "Точные домены", "wildcard_domains": "Маски поддоменов",
			"ip_grants": "Разрешённые IP", "cidr_grants": "Разрешённые сети CIDR", "scope_expires": "Действует до",
			"exclusion": "Исключение", "reason": "Причина", "restrictions": "Ограничение", "value": "Значение",
			"methodology": "Методология", "timeline": "Хронология", "time_utc": "Время (UTC)", "event": "Событие",
			"outcome": "Результат", "details": "Подробности", "coverage": "Покрытие", "coverage_state": "Состояние",
			"total": "Всего", "required": "Обязательных", "completed_required": "Завершено обязательных", "failed": "Ошибок",
			"timed_out": "По тайм-ауту", "cancelled": "Отменено", "skipped": "Пропущено", "unsupported": "Не поддерживается",
			"pending": "Ожидает", "evidence_count": "Свидетельств", "partial_notice": "Покрытие неполное; отсутствие находок не доказывает отсутствие проблем.",
			"unknown_notice": "Покрытие проверок неизвестно; отсутствие находок не доказывает отсутствие проблем.", "none_notice": "Обязательные проверки не завершены; отсутствие находок не доказывает отсутствие проблем.",
			"full_notice": "Полное покрытие означает завершение обязательных проверок, а если обязательных нет — всех запланированных. Необязательные проверки могут остаться незавершёнными. Это не доказывает безопасность всей системы.",
			"findings":    "Находки и рекомендации", "finding_id": "ID находки", "title": "Название", "severity": "Критичность",
			"classification": "Классификация", "asset": "Затронутый ресурс", "evidence_ids": "ID свидетельств", "lifecycle": "Статус",
			"description": "Описание", "impact": "Влияние", "remediation": "Исправление", "no_findings": "Находки не зарегистрированы.",
			"identifiers_score": "Идентификаторы и оценка",
			"recommendations":   "Рекомендации", "limitations": "Ограничения", "warnings": "Предупреждения", "conclusion": "Вывод", "absence_notice": "Отсутствие находок не доказывает безопасность проверенной среды.",
			"technical_details": "Технические детали", "modules": "Выполнение модулей", "module": "Модуль", "tool": "Инструмент",
			"status": "Статус", "version": "Версия", "module_reason": "Причина", "check_outcomes": "Выполнение проверок",
			"check_id": "ID проверки", "check": "Проверка", "evidence": "Свидетельства", "check_reason": "Причина ошибки / пропуска",
			"execution_id": "ID выполнения", "module_version": "Версия модуля", "tool_version": "Версия инструмента", "collector": "Источник сбора",
			"start": "Начало (UTC)", "finish": "Завершение (UTC)", "check_budget": "Лимит времени (мс)",
			"no_modules": "Статусы выполнения модулей не сохранены.", "no_checks": "План отдельных проверок неизвестен.",
			"detailed_findings": "Подробные находки", "confidence": "Уверенность", "verification": "Проверка результата",
			"reproduction": "Воспроизведение", "rationale": "Обоснование", "evidence_references": "Технические свидетельства",
			"source": "Источник", "type": "Тип", "safe_summary": "Безопасное описание", "route_parameter_method_probe": "Маршрут / параметр / метод / проба",
			"tools": "Версии инструментов", "availability": "Доступность", "use": "Использование", "not_recorded": "Не записано",
			"sensitive_evidence": "Сводка обнаруженных секретов", "experiment": "Эксперимент", "url": "URL", "field": "Поле",
			"category": "Категория", "fingerprint": "SHA-256 отпечаток", "urgent_recommendation": "Срочная рекомендация",
			"no_sensitive": "Сводки чувствительных данных не зарегистрированы.", "reproducibility": "Воспроизводимость", "engagement": "Проверка",
			"execution_status": "Состояние выполнения", "unknown": "неизвестно", "yes": "да", "no": "нет", "completed": "завершено", "failed_status": "ошибка",
			"available": "доступен", "unavailable": "недоступен", "used": "использовался", "not_used": "не использовался",
			"skipped_configuration":   "пропущено по настройкам",
			"skipped_missing_tool":    "пропущено — инструмент отсутствует",
			"skipped_unverified_tool": "пропущено — инструмент не проверен",
			"denied_scope":            "запрещено областью проверки",
			"failed_start":            "ошибка запуска",
			"failed_timeout":          "превышено время ожидания",
			"full":                    "полное", "partial": "частичное", "none": "нет", "failed_exit": "ошибка завершения", "failed_parse": "ошибка разбора",
			"failed_output_limit": "превышен лимит вывода", "cancelled_status": "отменено", "blocked_dependency": "заблокировано зависимостью",
			"pending_status": "ожидает", "running": "выполняется", "skipped_status": "пропущено", "timed_out_status": "тайм-аут", "unsupported_status": "не поддерживается",
			"confirmed_finding": "подтверждённая находка", "unverified_potential_issue": "неподтверждённая потенциальная проблема", "informational_observation": "информационное наблюдение",
			"false_positive": "ложное срабатывание", "not_applicable": "не применимо", "insufficient_evidence": "недостаточно свидетельств",
			"self-reported": "заявлено источником", "inferred": "выведено", "corroborated": "подтверждено несколькими источниками", "verified": "проверено",
			"unverified": "не проверено", "conflicted": "противоречивые свидетельства",
			"critical": "критическая", "high": "высокая", "medium": "средняя", "low": "низкая", "informational": "информационная", "info": "информация",
			"new_status": "новая", "existing_status": "ранее найденная", "under_review_status": "на проверке", "resolved_status": "исправлена", "reopened_status": "повторно обнаружена", "not_observed_status": "не наблюдается",
		}
	}
	return markdownDictionary{
		"client_report": "Client Report", "technical_report": "Technical Report", "both_report": "Client and Technical Report",
		"latest_attempt": "Latest recorded attempt", "earlier_snapshot": "This snapshot predates the latest recorded attempt.",
		"continuation": "Audit Continuation", "run_budget_expired": "Run budget expired", "parent_deadline": "Calling session reached its deadline",
		"run_budget": "Run budget", "remaining_tasks": "Tasks remaining", "timeout_sum": "Sum of configured task timeouts", "tasks_without_timeout": "Tasks without a timeout",
		"timeout_sum_notice":     "The sum describes configured limits. Actual elapsed time is unknown.",
		"adapter_volume_unknown": "Adapter request counts are unknown.", "additional_work_unknown": "Additional tasks that may be added during continuation are unknown.",
		"generated": "Generated", "report_id": "Report ID", "executive_summary": "Executive Summary", "scope": "Scope and Authorization",
		"targets": "Listed target", "exclusions": "Exclusions",
		"original_scope": "Original scope", "resume_scope": "Scope supplied on resume",
		"grant": "Grant", "declared_authorized": "Authorization declared", "exact_domains": "Exact domains", "wildcard_domains": "Wildcard domains",
		"ip_grants": "Allowed IPs", "cidr_grants": "Allowed CIDRs", "scope_expires": "Expires at",
		"exclusion": "Exclusion", "reason": "Reason", "restrictions": "Restriction", "value": "Value", "methodology": "Methodology",
		"timeline": "Timeline", "time_utc": "Time (UTC)", "event": "Event", "outcome": "Outcome", "details": "Details",
		"coverage": "Coverage", "coverage_state": "State", "total": "Total", "required": "Required", "completed_required": "Required complete",
		"failed": "Failed", "timed_out": "Timed out", "cancelled": "Cancelled", "skipped": "Skipped", "unsupported": "Not supported",
		"pending": "Pending", "evidence_count": "Evidence records", "failed_status": "failed", "available": "available", "unavailable": "unavailable", "used": "used", "not_used": "not used", "partial_notice": "Coverage is partial; absence of findings does not establish that no issues exist.",
		"unknown_notice": "Per-check coverage is unknown; absence of findings does not establish that no issues exist.",
		"none_notice":    "No required checks completed; absence of findings does not establish that no issues exist.",
		"full_notice":    CoverageLimitation(CoverageFull),
		"findings":       "Findings and Recommendations", "finding_id": "Finding ID", "title": "Title", "severity": "Severity",
		"classification": "Classification", "asset": "Affected asset", "evidence_ids": "Evidence IDs", "lifecycle": "Status",
		"description": "Description", "impact": "Impact", "remediation": "Remediation", "no_findings": "No findings recorded.",
		"identifiers_score": "Identifiers and score",
		"recommendations":   "Recommendations", "limitations": "Limitations", "warnings": "Warnings", "conclusion": "Conclusion", "absence_notice": "Absence of findings does not prove that the assessed environment is secure.",
		"technical_details": "Technical Evidence", "modules": "Module Executions", "module": "Module", "tool": "Tool",
		"status": "Status", "version": "Version", "module_reason": "Reason", "check_outcomes": "Check Outcomes",
		"check_id": "Check ID", "check": "Check", "evidence": "Evidence IDs", "check_reason": "Reason",
		"execution_id": "Execution ID", "module_version": "Module version", "tool_version": "Tool version", "collector": "Collector",
		"start": "Started (UTC)", "finish": "Finished (UTC)", "check_budget": "Budget (ms)",
		"no_modules": "No module execution statuses recorded.", "no_checks": "The individual check plan is unknown.",
		"detailed_findings": "Detailed Findings", "confidence": "Confidence", "verification": "Verification status",
		"reproduction": "Reproduction", "rationale": "Rationale", "evidence_references": "Evidence References",
		"source": "Source", "type": "Type", "safe_summary": "Sanitized summary", "route_parameter_method_probe": "Route / parameter / method / probe",
		"tools": "Tool Versions", "availability": "Availability", "use": "Use", "not_recorded": "Not recorded",
		"sensitive_evidence": "Sensitive Evidence Summary", "experiment": "Experiment", "url": "URL", "field": "Field",
		"category": "Category", "fingerprint": "SHA-256 fingerprint", "urgent_recommendation": "Urgent recommendation",
		"no_sensitive": "No sensitive evidence summaries recorded.", "reproducibility": "Reproducibility", "engagement": "Engagement",
		"execution_status": "Execution status", "unknown": "unknown", "yes": "yes", "no": "no", "completed": "completed",
		"skipped_configuration":   "skipped by configuration",
		"skipped_missing_tool":    "skipped — missing tool",
		"skipped_unverified_tool": "skipped — unverified tool",
		"denied_scope":            "denied by scope",
		"failed_start":            "failed to start",
		"failed_timeout":          "timed out",
		"full":                    "full", "partial": "partial", "none": "none", "failed_exit": "failed exit", "failed_parse": "failed parse",
		"failed_output_limit": "failed output limit", "cancelled_status": "cancelled", "blocked_dependency": "blocked dependency",
		"pending_status": "pending", "running": "running", "skipped_status": "skipped", "timed_out_status": "timed out", "unsupported_status": "not supported",
		"confirmed_finding": "confirmed finding", "unverified_potential_issue": "unverified potential issue", "informational_observation": "informational observation",
		"false_positive": "false positive", "not_applicable": "not applicable", "insufficient_evidence": "insufficient evidence",
		"self-reported": "self-reported", "inferred": "inferred", "corroborated": "corroborated", "verified": "verified", "unverified": "unverified", "conflicted": "conflicted",
		"critical": "critical", "high": "high", "medium": "medium", "low": "low", "informational": "informational", "info": "info",
		"new_status": "new", "existing_status": "existing", "under_review_status": "under review", "resolved_status": "resolved", "reopened_status": "reopened", "not_observed_status": "not observed",
	}
}

func writeLocalizedReport(out *strings.Builder, report Report, variant ReportVariant, language ReportLanguage) {
	text := labelsFor(language)
	title := text["both_report"]
	if variant == ReportVariantClient {
		title = text["client_report"]
	} else if variant == ReportVariantTechnical {
		title = text["technical_report"]
	}
	fmt.Fprintf(out, "# %s\n\n", title)
	fmt.Fprintf(out, "%s: %s\n\n", text["generated"], escapeMarkdown(report.GeneratedAt.UTC().Format(time.RFC3339)))
	if report.ID != "" {
		fmt.Fprintf(out, "%s: %s\n\n", text["report_id"], escapeMarkdown(report.ID))
	}
	if report.Reproducibility.AttemptNumber > 0 {
		fmt.Fprintf(out, "%s: %d\n\n", localizedValue("Attempt", language), report.Reproducibility.AttemptNumber)
	}
	if attempt := report.Reproducibility.LatestAttemptNumber; attempt > 0 {
		fmt.Fprintf(out, "%s: %d\n\n%s\n\n", text["latest_attempt"], attempt, text["earlier_snapshot"])
	}
	if report.Title != "" {
		fmt.Fprintf(out, "%s: %s\n\n", text["title"], escapeMarkdown(report.Title))
	}
	writeAuditContinuation(out, report.Continuation, text, "##")
	if variant == ReportVariantClient || variant == ReportVariantBoth {
		writeClientReport(out, report, text, language)
	}
	if variant == ReportVariantTechnical || variant == ReportVariantBoth {
		writeTechnicalReport(out, report, text, language)
	}
}

func writeAuditContinuation(out *strings.Builder, next *AuditContinuation, text markdownDictionary, heading string) {
	if next == nil {
		return
	}
	fmt.Fprintf(out, "%s %s\n\n| %s | %s |\n|---|---|\n", heading, text["continuation"], text["details"], text["value"])
	fmt.Fprintf(out, "| %s | %s |\n", text["reason"], text[string(next.Reason)])
	if next.RunBudget > 0 {
		fmt.Fprintf(out, "| %s | %s |\n", text["run_budget"], next.RunBudget)
	}
	fmt.Fprintf(out, "| %s | %d |\n| %s | %s |\n", text["remaining_tasks"], next.RemainingTasks, text["timeout_sum"], next.TaskTimeoutSum)
	if next.TasksWithoutTimeout > 0 {
		fmt.Fprintf(out, "| %s | %d |\n", text["tasks_without_timeout"], next.TasksWithoutTimeout)
	}
	fmt.Fprintf(out, "\n%s\n\n", text["timeout_sum_notice"])
	if next.AdapterRequestVolumeUnknown {
		fmt.Fprintf(out, "%s\n\n", text["adapter_volume_unknown"])
	}
	if next.AdditionalWorkUnknown {
		fmt.Fprintf(out, "%s\n\n", text["additional_work_unknown"])
	}
}

func localizedSection(out *strings.Builder, title string) {
	fmt.Fprintf(out, "## %s\n\n", title)
}

func writeClientReport(out *strings.Builder, report Report, text markdownDictionary, language ReportLanguage) {
	localizedSection(out, text["executive_summary"])
	writeTextOrEmpty(out, report.Summary, text["not_recorded"])
	localizedSection(out, text["scope"])
	writeLocalizedScope(out, report.Scope, text, language)
	localizedSection(out, text["methodology"])
	writeListOrEmpty(out, report.Methodology, text["not_recorded"])
	localizedSection(out, text["timeline"])
	writeLocalizedTimeline(out, report, text, language)
	localizedSection(out, text["coverage"])
	writeLocalizedCoverageSummary(out, report, text, language)
	localizedSection(out, text["findings"])
	writeLocalizedFindings(out, report.Findings, text, language, false)
	writeSensitiveSummary(out, report.SensitiveEvidence, text, "##", false)
	localizedSection(out, text["recommendations"])
	writeListOrEmpty(out, report.Recommendations, text["not_recorded"])
	localizedSection(out, text["limitations"])
	writeLocalizedListOrEmpty(out, report.Limitations, text["not_recorded"], language)
	if len(report.Warnings) > 0 {
		localizedSection(out, text["warnings"])
		writeLocalizedListOrEmpty(out, report.Warnings, text["not_recorded"], language)
	}
	localizedSection(out, text["conclusion"])
	fmt.Fprintf(out, "%s: **%s**.\n\n%s\n\n", text["execution_status"], escapeMarkdown(localizedStatus(string(report.ExecutionStatus), text)), text["absence_notice"])
}

func writeTechnicalReport(out *strings.Builder, report Report, text markdownDictionary, language ReportLanguage) {
	localizedSection(out, text["scope"])
	writeLocalizedScope(out, report.Scope, text, language)
	localizedSection(out, text["methodology"])
	writeListOrEmpty(out, report.Methodology, text["not_recorded"])
	localizedSection(out, text["modules"])
	writeLocalizedModules(out, report, text, language)
	localizedSection(out, text["coverage"])
	writeLocalizedCoverageSummary(out, report, text, language)
	localizedSection(out, text["check_outcomes"])
	writeLocalizedCheckOutcomes(out, report.ModuleExecutions, text, language)
	localizedSection(out, text["detailed_findings"])
	writeLocalizedFindings(out, report.Findings, text, language, true)
	localizedSection(out, text["technical_details"])
	writeLocalizedEvidence(out, report.Evidence, text, language)
	writeSensitiveSummary(out, report.SensitiveEvidence, text, "##", true)
	localizedSection(out, text["tools"])
	writeLocalizedTools(out, report.ToolVersions, report.Tools, text, language)
	localizedSection(out, text["timeline"])
	writeLocalizedTimeline(out, report, text, language)
	localizedSection(out, text["limitations"])
	writeLocalizedListOrEmpty(out, report.Limitations, text["not_recorded"], language)
	if len(report.Warnings) > 0 {
		localizedSection(out, text["warnings"])
		writeLocalizedListOrEmpty(out, report.Warnings, text["not_recorded"], language)
	}
	localizedSection(out, text["reproducibility"])
	writeLocalizedReproducibility(out, report, text, language)
}

func writeLocalizedScope(out *strings.Builder, scope AuditScope, text markdownDictionary, language ReportLanguage) {
	if len(scope.Targets) == 0 && len(scope.Exclusions) == 0 && scope.Restrictions == nil && scope.Grants == nil && scope.ResumeScope == nil {
		fmt.Fprintf(out, "%s.\n\n", text["not_recorded"])
		return
	}
	if len(scope.Targets) > 0 {
		fmt.Fprintf(out, "| %s |\n|---|\n", text["targets"])
		for _, target := range scope.Targets {
			fmt.Fprintf(out, "| %s |\n", escapeMarkdown(target))
		}
		out.WriteString("\n")
	}
	if scope.ResumeScope != nil {
		fmt.Fprintf(out, "### %s\n\n", text["original_scope"])
	}
	writeScopeGrants(out, scope.Grants, text)
	writeLocalizedScopePolicy(out, scope.Exclusions, scope.Restrictions, text, language)
	if resumed := scope.ResumeScope; resumed != nil {
		writeResumedScope(out, resumed, text, language)
	}
}

func writeResumedScope(out *strings.Builder, resume *ScopeAuthorization, text markdownDictionary, language ReportLanguage) {
	fmt.Fprintf(out, "### %s\n\n", text["resume_scope"])
	writeScopeGrants(out, resume.Grants, text)
	writeLocalizedScopePolicy(out, resume.Exclusions, resume.Restrictions, text, language)
}

func writeScopeGrants(out *strings.Builder, grants *ScopeGrants, text markdownDictionary) {
	if grants == nil {
		return
	}
	fmt.Fprintf(out, "| %s | %s |\n|---|---|\n", text["grant"], text["value"])
	rows := [][2]string{
		{"declared_authorized", localizedBool(grants.DeclaredAuthorized, text)},
		{"exact_domains", strings.Join(grants.ExactDomains, ", ")},
		{"wildcard_domains", strings.Join(grants.WildcardDomains, ", ")},
		{"ip_grants", strings.Join(grants.IPs, ", ")},
		{"cidr_grants", strings.Join(grants.CIDRs, ", ")},
		{"scope_expires", grants.ExpiresAt},
	}
	for _, row := range rows {
		if row[1] != "" {
			fmt.Fprintf(out, "| %s | %s |\n", text[row[0]], escapeMarkdown(row[1]))
		}
	}
	out.WriteString("\n")
}

func writeLocalizedScopePolicy(out *strings.Builder, exclusions []string, restrictions *ScopeRestrictions, text markdownDictionary, language ReportLanguage) {
	if len(exclusions) > 0 {
		fmt.Fprintf(out, "| %s | %s |\n|---|---|\n", text["exclusion"], text["reason"])
		for _, exclusion := range exclusions {
			fmt.Fprintf(out, "| %s | %s |\n", escapeMarkdown(exclusion), localizedValue("excluded", language))
		}
		out.WriteString("\n")
	}
	if restrictions != nil {
		fmt.Fprintf(out, "| %s | %s |\n|---|---|\n", text["restrictions"], text["value"])
		rows := [][2]string{
			{localizedValue("passive discovery", language), localizedBool(restrictions.Passive, text)},
			{localizedValue("active scanning", language), localizedBool(restrictions.ActiveScanning, text)},
			{localizedValue("authenticated audit", language), localizedBool(restrictions.AuthenticatedAudit, text)},
			{localizedValue("subdomain discovery", language), localizedBool(restrictions.SubdomainDiscovery, text)},
			{localizedValue("POST authorization", language), localizedBool(restrictions.AllowPost, text)},
			{localizedValue("POST operator consent", language), localizedBool(restrictions.PostConsent, text)},
			{localizedValue("exploitation", language), localizedBool(restrictions.Exploitation, text)},
			{localizedValue("DoS", language), localizedBool(restrictions.DoS, text)},
			{localizedValue("credential attacks", language), localizedBool(restrictions.CredentialAttacks, text)},
			{localizedValue("maximum rate", language), fmt.Sprintf("%d %s", restrictions.MaxRate, localizedValue("requests/s", language))},
			{localizedValue("maximum concurrency", language), fmt.Sprint(restrictions.MaxConcurrency)},
			{localizedValue("maximum hosts", language), fmt.Sprint(restrictions.MaxHosts)},
		}
		for _, row := range rows {
			fmt.Fprintf(out, "| %s | %s |\n", escapeMarkdown(row[0]), escapeMarkdown(row[1]))
		}
		if len(restrictions.AllowedPorts) > 0 {
			ports := make([]string, len(restrictions.AllowedPorts))
			for index, port := range restrictions.AllowedPorts {
				ports[index] = fmt.Sprint(port)
			}
			fmt.Fprintf(out, "| %s | %s |\n", localizedValue("allowed ports", language), escapeMarkdown(strings.Join(ports, ", ")))
		}
		if len(restrictions.AllowedMethods) > 0 {
			fmt.Fprintf(out, "| %s | %s |\n", localizedValue("allowed methods", language), escapeMarkdown(strings.Join(restrictions.AllowedMethods, ", ")))
		}
		if len(restrictions.AllowedCategories) > 0 {
			fmt.Fprintf(out, "| %s | %s |\n", localizedValue("allowed categories", language), escapeMarkdown(strings.Join(restrictions.AllowedCategories, ", ")))
		}
		for _, window := range restrictions.TimeWindows {
			fmt.Fprintf(out, "| %s | %s–%s |\n", localizedValue("authorized window", language), escapeMarkdown(window.Start), escapeMarkdown(window.End))
		}
		out.WriteString("\n")
	}
}

func writeLocalizedModules(out *strings.Builder, report Report, text markdownDictionary, language ReportLanguage) {
	if len(report.ModuleExecutions) == 0 {
		fmt.Fprintf(out, "%s\n\n", text["no_modules"])
		return
	}
	fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n|---|---|---|---|---|---|---|\n",
		text["execution_id"], text["module"], text["module_version"], text["tool"], text["tool_version"], text["status"], text["module_reason"])
	for _, execution := range report.ModuleExecutions {
		moduleVersion := execution.ModuleVersion
		if moduleVersion == "" {
			moduleVersion = report.Reproducibility.ModuleVersions[execution.ModuleID]
		}
		if moduleVersion == "" {
			moduleVersion = text["unknown"]
		}
		toolVersion := "—"
		if execution.ToolID != "" {
			toolVersion = report.ToolVersions[execution.ToolID]
			if toolVersion == "" {
				for _, tool := range report.Tools {
					if tool.ToolID == execution.ToolID {
						toolVersion = tool.DetectedVersion
						break
					}
				}
			}
			if toolVersion == "" {
				toolVersion = text["unknown"]
			}
		}
		reason := localizedGeneratedText(execution.Reason, language)
		if execution.Failure != nil {
			failure := string(execution.Failure.Code) + ": " + execution.Failure.Message
			if reason == "" {
				reason = failure
			} else {
				reason += " [" + failure + "]"
			}
		}
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n",
			escapeMarkdown(execution.ID), escapeMarkdown(execution.ModuleID), escapeMarkdown(moduleVersion), escapeMarkdown(execution.ToolID),
			escapeMarkdown(toolVersion), escapeMarkdown(localizedStatus(string(execution.Status), text)), escapeMarkdown(reason))
	}
	out.WriteString("\n")
}

func writeLocalizedCoverageSummary(out *strings.Builder, report Report, text markdownDictionary, language ReportLanguage) {
	summary := report.Coverage
	if summary == nil {
		summary = AggregateCoverage(report.ModuleExecutions)
	}
	if summary == nil {
		fmt.Fprintf(out, "%s.\n\n", text["unknown_notice"])
		return
	}
	fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n",
		text["coverage_state"], text["total"], text["required"], text["completed_required"], text["failed"], text["timed_out"], text["cancelled"], text["skipped"], text["unsupported"], text["pending"], text["evidence_count"])
	fmt.Fprintf(out, "| %s | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d |\n\n",
		escapeMarkdown(localizedStatus(string(summary.State), text)), summary.TotalChecks, summary.RequiredChecks, summary.CompletedRequiredChecks,
		summary.FailedChecks, summary.TimedOutChecks, summary.CancelledChecks, summary.SkippedChecks, summary.NotSupportedChecks, summary.PendingChecks, summary.EvidenceCount)
	notice := text["unknown_notice"]
	switch summary.State {
	case CoverageFull:
		notice = text["full_notice"]
	case CoveragePartial:
		notice = text["partial_notice"]
	case CoverageNone:
		notice = text["none_notice"]
	}
	fmt.Fprintf(out, "%s\n\n", notice)
	_ = language
}

func writeLocalizedCheckOutcomes(out *strings.Builder, executions []ModuleExecution, text markdownDictionary, language ReportLanguage) {
	checkCount := 0
	for _, execution := range executions {
		checkCount += len(execution.Checks)
	}
	if checkCount == 0 {
		fmt.Fprintf(out, "%s\n\n", text["no_checks"])
		return
	}
	fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n|---|---|---|---|---|---|---:|---|---|---|---|\n",
		text["execution_id"], text["check_id"], text["check"], text["module"], text["status"], text["required"], text["check_budget"], text["start"], text["finish"], text["evidence_ids"], text["check_reason"])
	for _, execution := range executions {
		for _, check := range execution.Checks {
			reason := localizedGeneratedText(strings.TrimSpace(check.ErrorMessage), language)
			if reason == "" {
				reason = localizedGeneratedText(check.SkipReason, language)
			}
			if check.ErrorCode != "" {
				reason = appendStatusDetail(reason, check.ErrorCode)
			}
			budget := "—"
			if check.ConfiguredBudgetMS > 0 {
				budget = fmt.Sprint(check.ConfiguredBudgetMS)
			}
			fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
				escapeMarkdown(execution.ID), escapeMarkdown(check.ID), escapeMarkdown(localizedGeneratedText(check.Name, language)), escapeMarkdown(check.ModuleID),
				escapeMarkdown(localizedStatus(string(check.Status), text)), localizedBool(check.Required, text), budget,
				escapeMarkdown(localizedOptionalTime(check.StartedAt, text)), escapeMarkdown(localizedOptionalTime(check.FinishedAt, text)),
				escapeMarkdown(strings.Join(check.EvidenceIDs, ", ")), escapeMarkdown(reason))
		}
	}
	out.WriteString("\n")
}

func writeLocalizedFindings(out *strings.Builder, findings []Finding, text markdownDictionary, language ReportLanguage, technical bool) {
	if len(findings) == 0 {
		fmt.Fprintf(out, "%s\n\n", text["no_findings"])
		return
	}
	fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s |\n|---|---|---|---|---|---|\n",
		text["finding_id"], text["title"], text["severity"], text["classification"], text["asset"], text["evidence_ids"])
	for _, finding := range findings {
		evidenceIDs := append([]string(nil), finding.EvidenceIDs...)
		if finding.EvidenceID != "" {
			evidenceIDs = append(evidenceIDs, finding.EvidenceID)
		}
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s |\n",
			escapeMarkdown(finding.ID), escapeMarkdown(localizedGeneratedText(finding.Title, language)), escapeMarkdown(localizedStatus(finding.Severity, text)),
			escapeMarkdown(localizedStatus(string(finding.Classification), text)), escapeMarkdown(finding.Asset), escapeMarkdown(strings.Join(uniqueStrings(evidenceIDs), ", ")))
	}
	out.WriteString("\n")
	for _, finding := range findings {
		fmt.Fprintf(out, "### %s — %s\n\n", escapeMarkdown(finding.ID), escapeMarkdown(localizedGeneratedText(finding.Title, language)))
		if finding.Description != "" {
			fmt.Fprintf(out, "**%s:** %s\n\n", text["description"], escapeMarkdown(localizedGeneratedText(finding.Description, language)))
		}
		if finding.Category != "" {
			fmt.Fprintf(out, "**%s:** %s\n\n", text["category"], escapeMarkdown(localizedGeneratedText(finding.Category, language)))
		}
		if finding.Impact != "" {
			fmt.Fprintf(out, "**%s:** %s\n\n", text["impact"], escapeMarkdown(localizedGeneratedText(finding.Impact, language)))
		}
		if finding.Remediation != "" {
			fmt.Fprintf(out, "**%s:** %s\n\n", text["remediation"], escapeMarkdown(localizedGeneratedText(finding.Remediation, language)))
		}
		if technical {
			if identifiers := findingIdentifiers(finding); identifiers != "" {
				fmt.Fprintf(out, "**%s:** %s\n\n", text["identifiers_score"], escapeMarkdown(identifiers))
			}
			if finding.ConfidenceClass != "" || finding.ConfidenceRationale != "" {
				fmt.Fprintf(out, "**%s:** %s", text["confidence"], escapeMarkdown(localizedStatus(confidenceDisplay(finding.ConfidenceClass), text)))
				if finding.ConfidenceRationale != "" {
					fmt.Fprintf(out, " — %s", escapeMarkdown(localizedGeneratedText(finding.ConfidenceRationale, language)))
				}
				out.WriteString("\n\n")
			}
			if finding.VerificationStatus != "" {
				fmt.Fprintf(out, "**%s:** %s\n\n", text["verification"], escapeMarkdown(localizedStatus(string(finding.VerificationStatus), text)))
			}
			if finding.Reproducibility != "" {
				fmt.Fprintf(out, "**%s:** %s\n\n", text["reproduction"], escapeMarkdown(localizedGeneratedText(finding.Reproducibility, language)))
			}
			if finding.Rationale != "" {
				fmt.Fprintf(out, "**%s:** %s\n\n", text["rationale"], escapeMarkdown(localizedGeneratedText(finding.Rationale, language)))
			}
			if finding.Status != "" {
				fmt.Fprintf(out, "**%s:** %s\n\n", text["lifecycle"], escapeMarkdown(localizedStatus(finding.Status, text)))
			}
		}
	}
}

func findingIdentifiers(finding Finding) string {
	var parts []string
	if finding.CVE != "" {
		parts = append(parts, "CVE="+finding.CVE)
	}
	if finding.CWE != "" {
		parts = append(parts, "CWE="+finding.CWE)
	}
	if finding.CVSS != nil {
		parts = append(parts, fmt.Sprintf("CVSS=%.1f", *finding.CVSS))
	}
	return strings.Join(parts, ", ")
}

func writeLocalizedEvidence(out *strings.Builder, evidence []Evidence, text markdownDictionary, language ReportLanguage) {
	if len(evidence) == 0 {
		fmt.Fprintf(out, "%s\n\n", text["not_recorded"])
		return
	}
	fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n|---|---|---|---|---|---|---|\n",
		text["evidence_ids"], text["source"], text["type"], text["time_utc"], text["safe_summary"], text["route_parameter_method_probe"], text["confidence"]+" / "+text["verification"])
	for _, item := range evidence {
		label := item.ID
		if label == "" {
			label = item.Kind
		}
		summary := localizedGeneratedText(item.Summary, language)
		if item.ObservedValue != "" {
			summary = appendStatusDetail(summary, localizedGeneratedText(item.ObservedValue, language))
		}
		if item.Interpretation != "" {
			summary = appendStatusDetail(summary, localizedGeneratedText(item.Interpretation, language))
		}
		source := item.SourceTool
		if item.CollectorID != "" && item.CollectorID != item.SourceTool {
			source = appendStatusDetail(source, text["collector"]+": "+item.CollectorID)
		}
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n",
			escapeMarkdown(label), escapeMarkdown(source), escapeMarkdown(item.Kind), escapeMarkdown(formatEvidenceTime(item.CollectedAt)),
			escapeMarkdown(summary), escapeMarkdown(technicalEvidenceMetadata(item.Metadata)),
			escapeMarkdown(strings.Trim(strings.Join([]string{localizedStatus(string(item.ConfidenceClass), text), localizedStatus(string(item.VerificationStatus), text)}, " / "), " /")))
	}
	out.WriteString("\n")
}

func technicalEvidenceMetadata(metadata map[string]any) string {
	keys := []string{"rule_id", "rule_version", "template_id", "template_set_version", "route", "parameter", "method", "probe_class", "request_summary", "response_summary", "reproduction_notes", "skip_reason", "blocked_reason"}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		value, exists := metadata[key]
		if !exists || value == nil {
			continue
		}
		text, ok := value.(string)
		if !ok {
			continue
		}
		parts = append(parts, key+"="+text)
	}
	return strings.Join(parts, "; ")
}

func writeSensitiveSummary(out *strings.Builder, summaries []SensitiveEvidenceSummary, text markdownDictionary, heading string, technical bool) {
	fmt.Fprintf(out, "%s %s\n\n", heading, text["sensitive_evidence"])
	if len(summaries) == 0 {
		fmt.Fprintf(out, "%s\n\n", text["no_sensitive"])
		return
	}
	if technical {
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n|---|---|---|---|---|---|---|---|---|\n",
			text["evidence_ids"], text["module"], text["experiment"], text["url"], text["field"], text["category"], text["severity"], text["fingerprint"], text["urgent_recommendation"])
		for _, summary := range summaries {
			fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
				escapeMarkdown(summary.EvidenceID), escapeMarkdown(summary.ModuleID), escapeMarkdown(summary.Experiment), escapeMarkdown(summary.URL), escapeMarkdown(summary.Field),
				escapeMarkdown(summary.Category), escapeMarkdown(localizedStatus(summary.Severity, text)), escapeMarkdown(summary.FingerprintSHA256), escapeMarkdown(summary.Recommendation))
		}
	} else {
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s |\n|---|---|---|---|---|---|\n",
			text["evidence_ids"], text["module"], text["experiment"], text["category"], text["severity"], text["urgent_recommendation"])
		for _, summary := range summaries {
			fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s |\n", escapeMarkdown(summary.EvidenceID), escapeMarkdown(summary.ModuleID), escapeMarkdown(summary.Experiment),
				escapeMarkdown(summary.Category), escapeMarkdown(localizedStatus(summary.Severity, text)), escapeMarkdown(summary.Recommendation))
		}
	}
	out.WriteString("\n")
}

func writeLocalizedTools(out *strings.Builder, versions map[string]string, tools []ToolSnapshot, text markdownDictionary, language ReportLanguage) {
	toolVersions := make(map[string]ToolSnapshot, len(tools))
	for _, tool := range tools {
		toolVersions[tool.ToolID] = tool
	}
	for tool, version := range versions {
		if _, exists := toolVersions[tool]; !exists {
			toolVersions[tool] = ToolSnapshot{ToolID: tool, DisplayName: tool, DetectedVersion: version, Availability: text["unknown"], UsageStatus: text["unknown"]}
		}
	}
	if len(toolVersions) == 0 {
		fmt.Fprintf(out, "%s\n\n", text["not_recorded"])
		return
	}
	ids := make([]string, 0, len(toolVersions))
	for id := range toolVersions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	fmt.Fprintf(out, "| %s | %s | %s | %s |\n|---|---|---|---|\n", text["tool"], text["version"], text["availability"], text["use"])
	for _, id := range ids {
		tool := toolVersions[id]
		version := tool.DetectedVersion
		if version == "" {
			version = text["unknown"]
		}
		fmt.Fprintf(out, "| %s | %s | %s | %s |\n", escapeMarkdown(tool.ToolID), escapeMarkdown(version),
			escapeMarkdown(localizedStatus(tool.Availability, text)), escapeMarkdown(localizedStatus(tool.UsageStatus, text)))
	}
	out.WriteString("\n")
	_ = language
}

type localizedTimelineEvent struct {
	at      time.Time
	event   string
	outcome string
	details string
}

func writeLocalizedTimeline(out *strings.Builder, report Report, text markdownDictionary, language ReportLanguage) {
	var events []localizedTimelineEvent
	if report.Reproducibility.ExecutionStartedAt != nil {
		events = append(events, localizedTimelineEvent{at: report.Reproducibility.ExecutionStartedAt.UTC(), event: localizedValue("audit started", language), outcome: "—"})
	}
	for _, execution := range report.ModuleExecutions {
		if !execution.StartedAt.IsZero() {
			events = append(events, localizedTimelineEvent{at: execution.StartedAt.UTC(), event: localizedValue("module started", language), outcome: "—", details: execution.ModuleID})
		}
		for _, check := range execution.Checks {
			if check.StartedAt != nil {
				events = append(events, localizedTimelineEvent{at: check.StartedAt.UTC(), event: localizedValue("check started", language), outcome: "—", details: check.ID + " — " + localizedGeneratedText(check.Name, language)})
			}
			if check.FinishedAt != nil {
				events = append(events, localizedTimelineEvent{at: check.FinishedAt.UTC(), event: localizedValue("check finished", language), outcome: localizedStatus(string(check.Status), text), details: check.ID + " — " + localizedGeneratedText(check.Name, language)})
			}
		}
		if !execution.CompletedAt.IsZero() {
			events = append(events, localizedTimelineEvent{at: execution.CompletedAt.UTC(), event: localizedValue("module finished", language), outcome: localizedStatus(string(execution.Status), text), details: execution.ModuleID})
		}
	}
	if report.Reproducibility.ExecutionCompletedAt != nil {
		events = append(events, localizedTimelineEvent{at: report.Reproducibility.ExecutionCompletedAt.UTC(), event: localizedValue("audit finished", language), outcome: localizedStatus(string(report.ExecutionStatus), text)})
	}
	events = append(events, localizedTimelineEvent{at: report.GeneratedAt.UTC(), event: localizedValue("report generated", language), outcome: text["completed"], details: report.ID})
	sort.SliceStable(events, func(i, j int) bool { return events[i].at.Before(events[j].at) })
	fmt.Fprintf(out, "| %s | %s | %s | %s |\n|---|---|---|---|\n", text["time_utc"], text["event"], text["outcome"], text["details"])
	for _, event := range events {
		fmt.Fprintf(out, "| %s | %s | %s | %s |\n", event.at.Format(time.RFC3339), escapeMarkdown(event.event), escapeMarkdown(event.outcome), escapeMarkdown(event.details))
	}
	out.WriteString("\n")
}

func writeLocalizedReproducibility(out *strings.Builder, report Report, text markdownDictionary, language ReportLanguage) {
	rows := [][2]string{
		{localizedValue("engagement ID", language), report.Reproducibility.EngagementID},
		{localizedValue("Attempt", language), ""},
		{localizedValue("scope reference", language), report.Reproducibility.ScopeReference},
		{localizedValue("profile reference", language), report.Reproducibility.ProfileReference},
		{localizedValue("configuration digest", language), report.Reproducibility.ConfigurationDigest},
		{text["execution_status"], localizedStatus(string(report.ExecutionStatus), text)},
	}
	if report.Reproducibility.AttemptNumber > 0 {
		rows[1][1] = fmt.Sprint(report.Reproducibility.AttemptNumber)
	}
	fmt.Fprintf(out, "| %s | %s |\n|---|---|\n", text["restrictions"], text["value"])
	for _, row := range rows {
		if row[1] == "" {
			continue
		}
		fmt.Fprintf(out, "| %s | %s |\n", escapeMarkdown(row[0]), escapeMarkdown(row[1]))
	}
	out.WriteString("\n")
}

func localizedBool(value bool, text markdownDictionary) string {
	if value {
		return text["yes"]
	}
	return text["no"]
}

func localizedStatus(value string, text markdownDictionary) string {
	key := strings.ToLower(strings.TrimSpace(value))
	statusKeys := map[string]string{
		"": "unknown", "unknown": "unknown", "full": "full", "partial": "partial", "none": "none",
		"completed": "completed", "completed_with_findings": "completed", "completed_clean": "completed",
		"skipped_configuration":   "skipped_configuration",
		"skipped_missing_tool":    "skipped_missing_tool",
		"skipped_unverified_tool": "skipped_unverified_tool",
		"denied_scope":            "denied_scope",
		"failed_start":            "failed_start",
		"failed_timeout":          "failed_timeout",
		"pending":                 "pending_status", "running": "running", "failed": "failed_status", "failed_exit": "failed_exit", "failed_parse": "failed_parse",
		"failed_output_limit": "failed_output_limit", "cancelled": "cancelled_status", "blocked_dependency": "blocked_dependency",
		"skipped": "skipped_status", "timed_out": "timed_out_status", "not_supported": "unsupported_status", "available": "available", "unavailable": "unavailable", "used": "used", "not_used": "not_used",
		"confirmed_finding": "confirmed_finding", "unverified_potential_issue": "unverified_potential_issue", "informational_observation": "informational_observation",
		"false_positive": "false_positive", "not_applicable": "not_applicable", "insufficient_evidence": "insufficient_evidence",
		"self-reported": "self-reported", "inferred": "inferred", "corroborated": "corroborated", "verified": "verified", "unverified": "unverified", "conflicted": "conflicted",
		"critical": "critical", "high": "high", "medium": "medium", "low": "low", "informational": "informational", "info": "info",
		"new": "new_status", "existing": "existing_status", "under_review": "under_review_status", "resolved": "resolved_status", "reopened": "reopened_status", "not_observed": "not_observed_status",
	}
	label := statusKeys[key]
	if label == "" {
		return value
	}
	if localized := text[label]; localized != "" {
		return localized
	}
	return value
}

func localizedValue(value string, language ReportLanguage) string {
	if language != ReportLanguageRussian {
		return value
	}
	translations := map[string]string{
		"requests/s": "запр/с", "excluded": "Исключена из согласованного объёма", "passive discovery": "Пассивное обнаружение", "active scanning": "Активное сканирование",
		"authenticated audit": "Аутентифицированная проверка", "exploitation": "Эксплуатация", "credential attacks": "Атаки на учётные данные",
		"subdomain discovery": "Обнаружение поддоменов", "POST authorization": "Разрешение POST", "POST operator consent": "Согласие оператора на POST",
		"maximum rate": "Максимальная частота", "maximum concurrency": "Максимальная параллельность", "maximum hosts": "Максимум узлов",
		"allowed ports": "Разрешённые порты", "allowed methods": "Разрешённые методы", "allowed categories": "Разрешённые категории", "authorized window": "Разрешённое окно",
		"report generated": "Отчёт создан", "audit started": "Аудит начат", "audit finished": "Аудит завершён", "module started": "Модуль запущен", "module finished": "Модуль завершён", "check finished": "Проверка завершена",
		"check started": "Проверка начата",
		"engagement ID": "ID проверки", "Attempt": "Попытка", "scope reference": "Ссылка на область", "profile reference": "Ссылка на профиль", "configuration digest": "Хэш конфигурации",
	}
	if translated := translations[value]; translated != "" {
		return translated
	}
	return value
}

// localizedGeneratedText translates only known, exact PENTAGRA-generated
// phrases. Unknown and composite report text is returned unchanged because it
// may contain user or target supplied wording that has no safe translation.
func localizedGeneratedText(value string, language ReportLanguage) string {
	if language != ReportLanguageRussian {
		return value
	}
	const (
		webSkipPrefix  = "web parameter validation skipped "
		webSkipSuffix  = " discovered candidate(s) by the GET-only, path-safety, scope, and candidate-limit policies."
		postSkipPrefix = "web POST marker validation skipped "
		postSkipSuffix = " discovered form candidate(s) by field-safety, path-safety, exact-route approval, scope, or candidate-limit policies."
	)
	if strings.HasPrefix(value, webSkipPrefix) {
		countText, remainder, ok := strings.Cut(strings.TrimPrefix(value, webSkipPrefix), webSkipSuffix)
		if ok && remainder == "" {
			if count, err := strconv.Atoi(countText); err == nil && count > 0 {
				return fmt.Sprintf("Веб-проверка параметров пропустила кандидатов: %d. Применены ограничения GET, безопасности путей, scope и лимита кандидатов.", count)
			}
		}
	}
	if strings.HasPrefix(value, postSkipPrefix) {
		countText, remainder, ok := strings.Cut(strings.TrimPrefix(value, postSkipPrefix), postSkipSuffix)
		if ok && remainder == "" {
			if count, err := strconv.Atoi(countText); err == nil && count > 0 {
				return fmt.Sprintf("Веб-проверка POST-маркеров пропустила кандидатов: %d. Применены ограничения полей, безопасности путей, точного подтверждения маршрута, scope и лимита кандидатов.", count)
			}
		}
	}
	const functionAccessPrefix = "Expected function-access mapping for GET "
	functionAccessWarnings := []struct {
		suffix string
		text   string
	}{
		{" was not tested because discovery did not find that exact OpenAPI operation or safe crawler route.", "Ожидаемое правило function_access для GET %s не проверялось: точный маршрут не найден в OpenAPI или безопасном crawler inventory."},
		{" was not tested because no allowed-role actor completed that exact route successfully.", "Ожидаемое правило function_access для GET %s не проверялось: разрешённая роль не получила успешный ответ на точном маршруте."},
		{" was not tested because no denied-role actor fetched that exact route successfully or with an authorization denial.", "Ожидаемое правило function_access для GET %s не проверялось: запрещённая роль не получила ответ на точном маршруте и не наблюдался отказ авторизации."},
	}
	for _, warning := range functionAccessWarnings {
		if strings.HasPrefix(value, functionAccessPrefix) && strings.HasSuffix(value, warning.suffix) {
			route := strings.TrimSuffix(strings.TrimPrefix(value, functionAccessPrefix), warning.suffix)
			if route != "" {
				return fmt.Sprintf(warning.text, route)
			}
		}
	}
	translations := map[string]string{
		CoverageLimitation(CoverageFull): labelsFor(ReportLanguageRussian)["full_notice"],
		"Coverage is partial; absence of findings does not establish that no issues exist.":     "Покрытие неполное; отсутствие находок не доказывает отсутствие проблем.",
		"Overall run budget expired; incomplete tasks were preserved for resume.":               "Общий лимит времени истёк; незавершённые задачи сохранены для продолжения аудита.",
		"The calling session reached its deadline; incomplete tasks were preserved for resume.": "Истёк срок вызывающего сеанса. Незавершённые задачи сохранены для продолжения аудита.",
		"No outcome recorded yet.": "Результат пока не сохранён.",
		"No required checks completed; absence of findings does not establish that no issues exist.":  "Обязательные проверки не завершены; отсутствие находок не доказывает отсутствие проблем.",
		"Per-check coverage is unknown; absence of findings does not establish that no issues exist.": "Покрытие отдельных проверок неизвестно; отсутствие находок не доказывает отсутствие проблем.",
		"The claim is based on a statement made by the observed service and may be spoofed.":          "Утверждение основано на заявлении наблюдаемого сервиса, которое может быть подделано.",
		"The claim is inferred from one indirect evidence source.":                                    "Утверждение выведено из одного косвенного источника свидетельств.",
		"The claim is supported by multiple independent evidence sources.":                            "Утверждение подтверждено несколькими независимыми источниками свидетельств.",
		"The claim was confirmed by an explicit verification method.":                                 "Утверждение подтверждено явным методом проверки.",
		"There is not enough evidence to assign a confidence classification.":                         "Недостаточно свидетельств для определения уровня уверенности.",
		"Cross-account object access needs manual review":                                             "Проверка межаккаунтного доступа к объекту требует ручного анализа.",
		"Function access needs manual review":                                                         "Проверка функционального доступа требует ручного анализа.",
		"Authenticated function access comparison":                                                    "Сравнение функционального доступа по ролям",
		"An actor in a role explicitly listed as denied received the same bounded JSON response as an allowed-role actor for this GET route. This is an unverified candidate: the configured role expectation may not reflect the application's intended policy.": "Актёр с ролью, явно указанной как запрещённая, получил такой же ограниченный JSON-ответ, что и актёр с разрешённой ролью для этого GET-маршрута. Это неподтверждённый кандидат: заданное ожидание роли может не соответствовать политике приложения.",
		"the explicitly denied role received a bounded JSON response matching the allowed-role baseline":                                             "явно запрещённая роль получила ограниченный JSON-ответ, совпадающий с базовым ответом разрешённой роли",
		"the denied-role request returned an authorization denial or a different bounded JSON response":                                              "запрос от запрещённой роли получил отказ авторизации или другой ограниченный JSON-ответ",
		"Explicit role expectation compared two bounded same-origin GET responses; response bodies and credentials were not retained":                "Явное ожидание ролей проверено сравнением двух ограниченных GET-ответов одного origin; тела ответов и credentials не сохранялись.",
		"If the configured role expectation is correct, a lower-privileged actor may be able to read a function response reserved for another role.": "Если заданное ожидание ролей верно, актёр с меньшими привилегиями может читать ответ функции, предназначенный для другой роли.",
		"Confirm the intended role policy and enforce authorization for this function on every request.":                                             "Проверьте ожидаемую политику ролей и проверяйте разрешение на эту функцию при каждом запросе.",
		"access-control": "контроль доступа",
		"A same-role peer actor fetched an object absent from its own collection, and the bounded detail response matched the owner's response. This is a candidate only: the application may intentionally expose shared objects, and PENTAGRA cannot infer ownership policy from these responses.": "Одинаковая по роли соседняя учётная запись получила объект, которого нет в её собственной коллекции, а ограниченный ответ детализации совпал с ответом исходной учётной записи. Это только кандидат: приложение может намеренно открывать общие объекты, и PENTAGRA не может определить политику владения по этим ответам.",
		"peer detail returned the same object identifier and canonical response; ownership policy needs manual confirmation":                                                                                                                                                                         "Ответ детализации для соседней учётной записи содержал тот же идентификатор объекта и совпал с каноническим ответом; политику владения нужно проверить вручную.",
		"peer detail did not return the same canonical object response":                                                                      "Ответ детализации для соседней учётной записи не совпал с каноническим ответом объекта.",
		"object is present in the peer collection":                                                                                           "Объект присутствует в коллекции соседней учётной записи.",
		"Bounded same-role authenticated GET comparison; response bodies and raw object identifiers were not retained":                       "Ограниченное аутентифицированное GET-сравнение учётных записей одной роли; тела ответов и исходные идентификаторы объектов не сохранены.",
		"If the resource is intended to be private to its owner, another authenticated account may be able to read it by object identifier.": "Если ресурс должен быть доступен только владельцу, другая аутентифицированная учётная запись может прочитать его по идентификатору объекта.",
		"Confirm the intended sharing policy and enforce object ownership or explicit authorization on every object-level read.":             "Проверьте ожидаемую политику общего доступа и контролируйте владение объектом либо явное разрешение при каждом чтении объекта.",
		"module was explicitly excluded":                                          "Модуль явно исключён.",
		"active dependency is omitted by the passive preset":                      "Активная зависимость пропущена в пассивном профиле.",
		"scope max_hosts leaves no budget for discovered subdomains":              "Ограничение scope max_hosts не оставляет бюджета для обнаруженных поддоменов.",
		"email DNS policy checks require a domain target":                         "Проверки DNS-политики электронной почты требуют доменную цель.",
		"service API checks require one explicitly selected domain or IP address": "Проверки API сервисов требуют одну явно выбранную цель: домен или IP-адрес.",
		"task is no longer included in the current authorization scope":           "Задача больше не входит в текущую область разрешения.",
		"AXFR zone is outside the current authorization scope":                    "Зона AXFR находится за пределами текущей разрешённой области.",
		"AXFR zone is outside the authorized scope":                               "Зона AXFR находится за пределами разрешённой области.",
		"This profile currently runs scoped DNS/TLS/HTTP checks, adaptive GET route, SQLi-differential, and XSS-reflection checks, plus an inert marker on one eligible text field per safe POST form only when scope allows POST, the current run uses --allow-post, and an exact discovered route is supplied with --allow-post-route. Active ZAP rules, authenticated BOLA/BFLA, and non-web protocol-specific audits remain not tested.":                                                                                                                                                                                                                                                                                                                                                                                                                                                              "Профиль выполняет проверки DNS/TLS/HTTP в scope, адаптивное обнаружение маршрутов через GET, дифференциальные SQLi-пробы и проверки отражения XSS. Для безопасных POST-форм с подходящими текстовыми полями используется инертный маркер только при разрешении POST в scope, флаге --allow-post текущего запуска и точном подтверждении обнаруженного маршрута через --allow-post-route. Активные правила ZAP, аутентифицированные проверки BOLA/BFLA и профильные проверки не-веб сервисов пока не тестировались.",
		"This profile currently runs scoped DNS/TLS/HTTP checks, adaptive GET route, SQLi-differential, and XSS-reflection checks, plus an inert marker on one eligible text field per safe POST form only after read-only route discovery, when scope allows POST, and a resume supplies --allow-post and an exact discovered route through --allow-post-route. Active ZAP rules, authenticated BOLA/BFLA, and non-web protocol-specific audits remain not tested.":                                                                                                                                                                                                                                                                                                                                                                                                                                      "Профиль выполняет проверки DNS/TLS/HTTP в scope, адаптивное обнаружение маршрутов через GET, дифференциальные SQLi-пробы и проверки отражения XSS. Для безопасных POST-форм с подходящими текстовыми полями инертный маркер используется после read-only обнаружения и проверки маршрута, если POST разрешён в scope и при возобновлении переданы --allow-post и точный обнаруженный путь через --allow-post-route. Активные правила ZAP, аутентифицированные проверки BOLA/BFLA и профильные проверки не-веб сервисов пока не тестировались.",
		"This profile runs scoped DNS/TLS/HTTP checks, adaptive GET route discovery, and read-only SQLi/XSS checks; approved POST markers require separate scope and resume consent. When --auth-profile provides at least two supported same-role actors and discovery finds a supported OpenAPI GET collection/detail pair, PENTAGRA performs bounded cross-actor comparisons and reports only unverified BOLA candidates when an object absent from a peer collection returns the same identifier and canonical response. Ownership policy cannot be inferred. BFLA comparisons require explicit function_access rules and exact GET routes backed by scoped OpenAPI or safe same-origin crawler evidence; allowed-role success and denied-role success or explicit denial are rechecked; other functions remain not tested. Active ZAP rules and non-web protocol-specific audits remain not tested.": "Профиль выполняет проверки DNS/TLS/HTTP, адаптивное обнаружение маршрутов через GET и read-only SQLi/XSS. Одобренные POST-маркеры требуют отдельного разрешения scope и повторного согласия при возобновлении. Если --auth-profile содержит как минимум двух поддерживаемых учётных записей одной роли и обнаружена поддерживаемая OpenAPI GET-пара коллекции и объекта, PENTAGRA выполняет ограниченные сравнения между учётными записями и сообщает только неподтверждённые кандидаты BOLA, когда объект отсутствует в коллекции соседней учётной записи, но возвращается с тем же идентификатором и каноническим ответом. Политику владения нельзя вывести из ответов. Сравнения BFLA требуют явных правил function_access и точных GET-маршрутов из OpenAPI или безопасного same-origin crawler. Успешный ответ разрешённой роли и успешный ответ либо отказ 401/403/404 запрещённой роли перепроверяются; остальные функции не проверяются. Активные правила ZAP и профильные проверки не-веб протоколов пока не тестировались.",
		"No scoped HTTP service evidence was available; route discovery and parameter validation were not scheduled.":                             "Нет свидетельств доступного HTTP-сервиса в scope; обнаружение маршрутов и проверка параметров не запускались.",
		"Web parameter validation was not scheduled because no eligible safe GET parameters were found.":                                          "Проверка параметров не запускалась: безопасные параметры GET не обнаружены.",
		"Web parameter validation could not be planned because discovery controls were invalid.":                                                  "Проверку параметров не удалось спланировать: параметры обнаружения некорректны.",
		"Web parameter validation is partial because the candidate limit was reached.":                                                            "Проверка параметров выполнена частично: достигнут лимит кандидатов.",
		"Web parameter validation was denied by the authorized scope.":                                                                            "Проверка параметров запрещена текущей областью разрешения.",
		"Web POST marker validation was denied by the authorized scope.":                                                                          "Проверка POST-маркеров запрещена текущей областью разрешения.",
		"Web POST marker validation could not be planned because discovery controls were invalid.":                                                "Проверку POST-маркеров не удалось спланировать: параметры обнаружения некорректны.",
		"Discovered POST forms were not tested because this run did not include --allow-post and an exact --allow-post-route.":                    "Обнаруженные POST-формы не проверялись: в текущем запуске не были подтверждены --allow-post и точный путь через --allow-post-route.",
		"Discovered POST forms were not tested. Review the saved route inventory, then resume with --allow-post and an exact --allow-post-route.": "POST-формы не проверялись. Просмотрите сохранённый список маршрутов и возобновите аудит с --allow-post и точным путём через --allow-post-route.",
		"Previously planned POST marker tasks require fresh --allow-post and exact --allow-post-route approval before they can run.":              "Для выполнения ранее запланированных POST-маркеров требуется заново подтвердить --allow-post и точный маршрут через --allow-post-route.",
		"Web POST marker validation is partial because the form candidate limit was reached.":                                                     "Проверка POST-маркеров выполнена частично: достигнут лимит кандидатов форм.",
		"A plain POST marker may remain as a test record; its marker ID and outcome are recorded in evidence.":                                    "Обычный POST-маркер может остаться тестовой записью; его ID и результат сохранены в свидетельствах.",
		"Discovered POST forms were not tested because no exact --allow-post-route path was selected.":                                            "Обнаруженные POST-формы не проверялись: точный путь не был подтверждён через --allow-post-route.",
		"No approved POST route matched an eligible discovered form; no POST request was sent.":                                                   "Подтверждённый POST-маршрут не совпал с подходящей обнаруженной формой; POST-запрос не отправлялся.",
		"No completed scoped web route inventory was available; expected function-access rules were not tested.":                                  "Нет завершённого списка веб-маршрутов в разрешённой области; правила проверки доступа функций не проверялись.",
		"execution prerequisite was unavailable":                                                                                                  "Предварительное условие выполнения недоступно.",
		"required execution prerequisite was unavailable":                                                                                         "Обязательное предварительное условие выполнения недоступно.",
		"outside authorized scope": "За пределами разрешённой области.",
	}
	if translated, ok := translations[value]; ok {
		return translated
	}
	return value
}

func writeLocalizedListOrEmpty(out *strings.Builder, values []string, empty string, language ReportLanguage) {
	if len(values) == 0 {
		fmt.Fprintf(out, "%s\n\n", empty)
		return
	}
	for _, value := range values {
		fmt.Fprintf(out, "- %s\n", escapeMarkdown(localizedGeneratedText(value, language)))
	}
	out.WriteString("\n")
}

func formatEvidenceTime(value time.Time) string {
	if value.IsZero() {
		return "unknown"
	}
	return value.UTC().Format(time.RFC3339)
}

func localizedOptionalTime(value *time.Time, text markdownDictionary) string {
	if value == nil {
		return text["unknown"]
	}
	return value.UTC().Format(time.RFC3339)
}
