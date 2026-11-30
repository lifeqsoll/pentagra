package report

import (
	"encoding/json"
	"fmt"
	"io"

	"penta/internal/security"
)

func WriteJSON(w io.Writer, report Report) error {
	if w == nil {
		return fmt.Errorf("JSON report writer must not be nil")
	}
	safe := sanitize(report)
	if err := safe.validate(); err != nil {
		return fmt.Errorf("invalid report: %w", err)
	}
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(true)
	if err := encoder.Encode(safe); err != nil {
		return fmt.Errorf("encode JSON report: %w", err)
	}
	return nil
}

func sanitize(report Report) Report {
	report.ID = security.Redact(report.ID)
	report.Title = security.Redact(report.Title)
	report.Summary = security.Redact(report.Summary)
	report.Scope.Engagement = security.Redact(report.Scope.Engagement)
	report.Scope.Targets = redactStrings(report.Scope.Targets)
	report.Scope.Exclusions = redactStrings(report.Scope.Exclusions)
	report.Methodology = redactStrings(report.Methodology)
	report.Recommendations = redactStrings(report.Recommendations)
	report.Appendix = redactStrings(report.Appendix)
	if report.ToolVersions != nil {
		redactedVersions := security.RedactMap(stringMapAsAny(report.ToolVersions))
		report.ToolVersions = make(map[string]string, len(redactedVersions))
		for key, value := range redactedVersions {
			if text, ok := value.(string); ok {
				report.ToolVersions[security.Redact(key)] = text
			}
		}
	}
	report.Assets = append([]Asset(nil), report.Assets...)
	for i := range report.Assets {
		asset := &report.Assets[i]
		asset.ID = security.Redact(asset.ID)
		asset.Type = security.Redact(asset.Type)
		asset.Name = security.Redact(asset.Name)
		asset.Address = security.Redact(asset.Address)
		asset.Description = security.Redact(asset.Description)
		asset.Source = security.Redact(asset.Source)
		asset.EvidenceIDs = redactStrings(asset.EvidenceIDs)
		asset.Services = append([]Service(nil), asset.Services...)
		for j := range asset.Services {
			asset.Services[j].ID = security.Redact(asset.Services[j].ID)
			asset.Services[j].Protocol = security.Redact(asset.Services[j].Protocol)
			asset.Services[j].State = security.Redact(asset.Services[j].State)
			asset.Services[j].Name = security.Redact(asset.Services[j].Name)
			asset.Services[j].Version = security.Redact(asset.Services[j].Version)
			asset.Services[j].Source = security.Redact(asset.Services[j].Source)
			asset.Services[j].EvidenceIDs = redactStrings(asset.Services[j].EvidenceIDs)
		}
		asset.Metadata = security.RedactMap(asset.Metadata)
	}
	report.Findings = append([]Finding(nil), report.Findings...)
	for i := range report.Findings {
		finding := &report.Findings[i]
		finding.ID = security.Redact(finding.ID)
		finding.Title = security.Redact(finding.Title)
		finding.Description = security.Redact(finding.Description)
		finding.Rationale = security.Redact(finding.Rationale)
		finding.Category = security.Redact(finding.Category)
		finding.Severity = security.Redact(finding.Severity)
		finding.CWE = security.Redact(finding.CWE)
		finding.CVE = security.Redact(finding.CVE)
		finding.Asset = security.Redact(finding.Asset)
		finding.Service = security.Redact(finding.Service)
		finding.EvidenceID = security.Redact(finding.EvidenceID)
		finding.EvidenceIDs = redactStrings(finding.EvidenceIDs)
		finding.SourceTool = security.Redact(finding.SourceTool)
		finding.Reproducibility = security.Redact(finding.Reproducibility)
		finding.Impact = security.Redact(finding.Impact)
		finding.Remediation = security.Redact(finding.Remediation)
		finding.References = redactStrings(finding.References)
		finding.FirstSeen = security.Redact(finding.FirstSeen)
		finding.LastSeen = security.Redact(finding.LastSeen)
		finding.Status = security.Redact(finding.Status)
	}
	report.Relations = append([]Relation(nil), report.Relations...)
	for i := range report.Relations {
		relation := &report.Relations[i]
		relation.ID = security.Redact(relation.ID)
		relation.FromID = security.Redact(relation.FromID)
		relation.ToID = security.Redact(relation.ToID)
		relation.Type = RelationType(security.Redact(string(relation.Type)))
		relation.Source = security.Redact(relation.Source)
		relation.EvidenceIDs = redactStrings(relation.EvidenceIDs)
	}
	report.ModuleExecutions = append([]ModuleExecution(nil), report.ModuleExecutions...)
	for i := range report.ModuleExecutions {
		execution := &report.ModuleExecutions[i]
		execution.ID = security.Redact(execution.ID)
		execution.ModuleID = security.Redact(execution.ModuleID)
		execution.ToolID = security.Redact(execution.ToolID)
		execution.Status = ExecutionStatus(security.Redact(string(execution.Status)))
		execution.Reason = security.Redact(execution.Reason)
		if execution.ExitCode != nil {
			code := *execution.ExitCode
			execution.ExitCode = &code
		}
	}
	report.Evidence = append([]Evidence(nil), report.Evidence...)
	for i := range report.Evidence {
		evidence := &report.Evidence[i]
		evidence.ID = security.Redact(evidence.ID)
		evidence.Kind = security.Redact(evidence.Kind)
		evidence.SourceTool = security.Redact(evidence.SourceTool)
		evidence.Summary = security.Redact(evidence.Summary)
		evidence.Content = security.Redact(evidence.Content)
		evidence.SHA256 = security.Redact(evidence.SHA256)
		evidence.Metadata = security.RedactMap(evidence.Metadata)
	}
	report.RemediationRoadmap = append([]RoadmapItem(nil), report.RemediationRoadmap...)
	for i := range report.RemediationRoadmap {
		report.RemediationRoadmap[i].Priority = security.Redact(report.RemediationRoadmap[i].Priority)
		report.RemediationRoadmap[i].Action = security.Redact(report.RemediationRoadmap[i].Action)
		report.RemediationRoadmap[i].Owner = security.Redact(report.RemediationRoadmap[i].Owner)
		report.RemediationRoadmap[i].DueDate = security.Redact(report.RemediationRoadmap[i].DueDate)
	}
	report.RetestResults = append([]RetestResult(nil), report.RetestResults...)
	for i := range report.RetestResults {
		report.RetestResults[i].FindingID = security.Redact(report.RetestResults[i].FindingID)
		report.RetestResults[i].Status = security.Redact(report.RetestResults[i].Status)
		report.RetestResults[i].Notes = security.Redact(report.RetestResults[i].Notes)
	}
	return report
}

func redactStrings(values []string) []string {
	if values == nil {
		return nil
	}
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = security.Redact(value)
	}
	return result
}

func stringMapAsAny(input map[string]string) map[string]any {
	result := make(map[string]any, len(input))
	for key, value := range input {
		result[key] = value
	}
	return result
}
