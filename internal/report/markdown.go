package report

import (
	"fmt"
	"io"
	"sort"
	"strings"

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
	safe := sanitize(report)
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
			writeToolVersions(&out, safe.ToolVersions)
		case "Module Execution":
			writeModuleExecutions(&out, safe.ModuleExecutions)
		case "Relationships":
			writeRelations(&out, safe.Relations)
		case "Appendix":
			writeListOrEmpty(&out, safe.Appendix, "No appendix items recorded.")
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
	if len(scope.Targets) == 0 && len(scope.Exclusions) == 0 {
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
			services = append(services, strings.Join(parts, " "))
		}
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n", escapeMarkdown(asset.Type), escapeMarkdown(asset.Name), escapeMarkdown(asset.Address), escapeMarkdown(strings.Join(services, ", ")), escapeMarkdown(asset.Source), confidenceText(asset.Confidence), escapeMarkdown(strings.Join(asset.EvidenceIDs, ", ")))
	}
	out.WriteString("\n")
}

func writeFindings(out *strings.Builder, findings []Finding) {
	if len(findings) == 0 {
		out.WriteString("No findings recorded.\n\n")
		return
	}
	out.WriteString("| ID | Title | Severity | Affected asset | Status |\n|---|---|---|---|---|\n")
	for _, finding := range findings {
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s |\n", escapeMarkdown(finding.ID), escapeMarkdown(finding.Title), escapeMarkdown(finding.Severity), escapeMarkdown(finding.Asset), escapeMarkdown(finding.Status))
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
		return
	}
	out.WriteString("| Module | Tool | Status | Exit | Duration | Reason |\n|---|---|---|---:|---:|---|\n")
	for _, execution := range executions {
		exitCode := ""
		if execution.ExitCode != nil {
			exitCode = fmt.Sprint(*execution.ExitCode)
		}
		fmt.Fprintf(out, "| %s | %s | %s | %s | %d ms | %s |\n",
			escapeMarkdown(execution.ModuleID), escapeMarkdown(execution.ToolID), escapeMarkdown(string(execution.Status)),
			escapeMarkdown(exitCode), execution.DurationMS, escapeMarkdown(execution.Reason))
	}
	out.WriteString("\n")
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
			escapeMarkdown(relation.Source), confidenceText(relation.Confidence), escapeMarkdown(strings.Join(relation.EvidenceIDs, ", ")))
	}
	out.WriteString("\n")
}

func confidenceText(confidence float64) string {
	if confidence == 0 {
		return "unknown"
	}
	return fmt.Sprintf("%.0f%%", confidence*100)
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
		out.WriteString("\n")
	}
	out.WriteString("\n")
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

func writeToolVersions(out *strings.Builder, versions map[string]string) {
	if len(versions) == 0 {
		out.WriteString("No tool versions recorded.\n\n")
		return
	}
	tools := make([]string, 0, len(versions))
	for name := range versions {
		tools = append(tools, name)
	}
	sort.Strings(tools)
	for _, name := range tools {
		fmt.Fprintf(out, "- %s: %s\n", escapeMarkdown(name), escapeMarkdown(versions[name]))
	}
	out.WriteString("\n")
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
			out.WriteRune(char)
		}
	}
	return out.String()
}
