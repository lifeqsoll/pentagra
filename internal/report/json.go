package report

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/security"
)

func WriteJSON(w io.Writer, report Report) error {
	if w == nil {
		return fmt.Errorf("JSON report writer must not be nil")
	}
	if err := report.validate(); err != nil {
		return fmt.Errorf("invalid report: %w", err)
	}
	safe := CanonicalizeReport(report)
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

// CanonicalizeReport applies the shared redaction, confidence, and derived
// coverage policy used by public report outputs. It stamps the current output
// schema version and an explicit unknown PENTAGRA version when unavailable. It
// intentionally does not validate the report, so legacy stored reports can be
// normalized on read and then handled by their caller's normal validation path.
func CanonicalizeReport(report Report) Report {
	return sanitize(report)
}

func sanitize(report Report) Report {
	report.SchemaVersion = ReportSchemaVersion
	report.Evidence = redactSensitiveEvidencePayloads(report.Evidence, report.SensitiveEvidence)
	report.Evidence, report.Assets, report.Findings, report.Relations = ApplyConfidencePolicy(report.Evidence, report.Assets, report.Findings, report.Relations)
	report.Coverage = AggregateCoverage(report.ModuleExecutions)
	if report.Continuation != nil {
		continuation := *report.Continuation
		report.Continuation = &continuation
	}
	limitations := redactStrings(report.Limitations)
	report.Limitations = limitations[:0]
	for _, limitation := range limitations {
		switch limitation {
		case CoverageLimitation(CoverageFull), CoverageLimitation(CoveragePartial), CoverageLimitation(CoverageNone), CoverageLimitation(CoverageUnknown),
			"Full coverage applies only to checks declared in this report and does not establish system-wide security.":
			continue
		}
		report.Limitations = append(report.Limitations, limitation)
	}
	report.Limitations = append(report.Limitations, CoverageLimitation(report.Coverage.State))
	report.ID = security.Redact(report.ID)
	report.Title = security.Redact(report.Title)
	report.Summary = security.Redact(report.Summary)
	report.Scope.Engagement = security.Redact(report.Scope.Engagement)
	report.Scope.Targets = redactStrings(report.Scope.Targets)
	report.Scope.Exclusions = redactStrings(report.Scope.Exclusions)
	report.Scope.Restrictions = sanitizeScopeRestrictions(report.Scope.Restrictions)
	report.Scope.Grants = sanitizeScopeGrants(report.Scope.Grants)
	if resumed := report.Scope.ResumeScope; resumed != nil {
		report.Scope.ResumeScope = &ScopeAuthorization{
			Grants: sanitizeScopeGrants(resumed.Grants), Exclusions: redactStrings(resumed.Exclusions),
			Restrictions: sanitizeScopeRestrictions(resumed.Restrictions),
		}
	}
	report.Methodology = redactStrings(report.Methodology)
	report.Recommendations = redactStrings(report.Recommendations)
	report.Appendix = redactStrings(report.Appendix)
	report.Warnings = redactStrings(report.Warnings)
	if report.ToolVersions != nil {
		redactedVersions := security.RedactMap(stringMapAsAny(report.ToolVersions))
		report.ToolVersions = make(map[string]string, len(redactedVersions))
		for key, value := range redactedVersions {
			if text, ok := value.(string); ok {
				report.ToolVersions[security.Redact(key)] = text
			}
		}
	}
	if report.ToolVersions == nil {
		report.ToolVersions = make(map[string]string)
	}
	if strings.TrimSpace(report.ToolVersions["penta"]) == "" {
		report.ToolVersions["penta"] = "unknown"
	}
	report.Tools = append([]ToolSnapshot(nil), report.Tools...)
	for i := range report.Tools {
		report.Tools[i].ToolID = security.Redact(report.Tools[i].ToolID)
		report.Tools[i].DisplayName = security.Redact(report.Tools[i].DisplayName)
		report.Tools[i].DetectedVersion = security.Redact(report.Tools[i].DetectedVersion)
		report.Tools[i].VersionDetectionStatus = security.Redact(report.Tools[i].VersionDetectionStatus)
		report.Tools[i].Availability = security.Redact(report.Tools[i].Availability)
		report.Tools[i].DetectionError = security.Redact(report.Tools[i].DetectionError)
		report.Tools[i].UsageStatus = security.Redact(report.Tools[i].UsageStatus)
	}
	report.Reproducibility.EngagementID = security.Redact(report.Reproducibility.EngagementID)
	report.Reproducibility.ScopeReference = security.Redact(report.Reproducibility.ScopeReference)
	report.Reproducibility.ProfileReference = security.Redact(report.Reproducibility.ProfileReference)
	report.Reproducibility.ConfigurationDigest = security.Redact(report.Reproducibility.ConfigurationDigest)
	report.Reproducibility.ModuleVersions = redactVersions(report.Reproducibility.ModuleVersions)
	report.Reproducibility.ExecutionStartedAt = cloneTimePointer(report.Reproducibility.ExecutionStartedAt)
	report.Reproducibility.ExecutionCompletedAt = cloneTimePointer(report.Reproducibility.ExecutionCompletedAt)
	report.Assets = append([]Asset(nil), report.Assets...)
	for i := range report.Assets {
		asset := &report.Assets[i]
		asset.Confidence = 0
		normalizeAssessment(&asset.ConfidenceClass, &asset.ConfidenceRationale, &asset.VerificationStatus)
		asset.ID = security.Redact(asset.ID)
		asset.Type = security.Redact(asset.Type)
		asset.Name = security.Redact(asset.Name)
		asset.Address = security.Redact(asset.Address)
		asset.Description = security.Redact(asset.Description)
		asset.Source = security.Redact(asset.Source)
		asset.ConfidenceClass = ConfidenceClass(security.Redact(string(asset.ConfidenceClass)))
		asset.ConfidenceRationale = security.Redact(asset.ConfidenceRationale)
		asset.VerificationStatus = VerificationStatus(security.Redact(string(asset.VerificationStatus)))
		asset.EvidenceIDs = redactStrings(asset.EvidenceIDs)
		asset.Services = append([]Service(nil), asset.Services...)
		for j := range asset.Services {
			asset.Services[j].Confidence = 0
			normalizeAssessment(&asset.Services[j].ConfidenceClass, &asset.Services[j].ConfidenceRationale, &asset.Services[j].VerificationStatus)
			asset.Services[j].ID = security.Redact(asset.Services[j].ID)
			asset.Services[j].Protocol = security.Redact(asset.Services[j].Protocol)
			asset.Services[j].State = security.Redact(asset.Services[j].State)
			asset.Services[j].Name = security.Redact(asset.Services[j].Name)
			asset.Services[j].Version = security.Redact(asset.Services[j].Version)
			asset.Services[j].Source = security.Redact(asset.Services[j].Source)
			asset.Services[j].ConfidenceClass = ConfidenceClass(security.Redact(string(asset.Services[j].ConfidenceClass)))
			asset.Services[j].ConfidenceRationale = security.Redact(asset.Services[j].ConfidenceRationale)
			asset.Services[j].VerificationStatus = VerificationStatus(security.Redact(string(asset.Services[j].VerificationStatus)))
			asset.Services[j].EvidenceIDs = redactStrings(asset.Services[j].EvidenceIDs)
		}
		asset.Metadata = security.RedactMap(asset.Metadata)
	}
	report.Findings = append([]Finding(nil), report.Findings...)
	for i := range report.Findings {
		finding := &report.Findings[i]
		finding.Confidence = 0
		normalizeAssessment(&finding.ConfidenceClass, &finding.ConfidenceRationale, &finding.VerificationStatus)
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
		finding.ConfidenceClass = ConfidenceClass(security.Redact(string(finding.ConfidenceClass)))
		finding.ConfidenceRationale = security.Redact(finding.ConfidenceRationale)
		finding.VerificationStatus = VerificationStatus(security.Redact(string(finding.VerificationStatus)))
		finding.Reproducibility = security.Redact(finding.Reproducibility)
		finding.Impact = security.Redact(finding.Impact)
		finding.Remediation = security.Redact(finding.Remediation)
		finding.Classification = FindingClassification(security.Redact(string(finding.Classification)))
		finding.References = redactStrings(finding.References)
		finding.LifecycleEvidenceIDs = redactStrings(finding.LifecycleEvidenceIDs)
		finding.FirstSeen = security.Redact(finding.FirstSeen)
		finding.LastSeen = security.Redact(finding.LastSeen)
		finding.Status = security.Redact(finding.Status)
		finding.LifecycleRationale = security.Redact(finding.LifecycleRationale)
	}
	report.Relations = append([]Relation(nil), report.Relations...)
	for i := range report.Relations {
		relation := &report.Relations[i]
		relation.Confidence = 0
		normalizeAssessment(&relation.ConfidenceClass, &relation.ConfidenceRationale, &relation.VerificationStatus)
		relation.ID = security.Redact(relation.ID)
		relation.FromID = security.Redact(relation.FromID)
		relation.ToID = security.Redact(relation.ToID)
		relation.Type = RelationType(security.Redact(string(relation.Type)))
		relation.Source = security.Redact(relation.Source)
		relation.ConfidenceClass = ConfidenceClass(security.Redact(string(relation.ConfidenceClass)))
		relation.ConfidenceRationale = security.Redact(relation.ConfidenceRationale)
		relation.VerificationStatus = VerificationStatus(security.Redact(string(relation.VerificationStatus)))
		relation.EvidenceIDs = redactStrings(relation.EvidenceIDs)
	}
	report.ModuleExecutions = append([]ModuleExecution(nil), report.ModuleExecutions...)
	for i := range report.ModuleExecutions {
		execution := &report.ModuleExecutions[i]
		execution.ID = security.Redact(execution.ID)
		execution.ModuleID = security.Redact(execution.ModuleID)
		execution.ToolID = security.Redact(execution.ToolID)
		execution.ModuleVersion = security.Redact(execution.ModuleVersion)
		execution.Status = ExecutionStatus(security.Redact(string(execution.Status)))
		execution.Reason = security.Redact(execution.Reason)
		if execution.Failure != nil {
			execution.Failure = NewExecutionFailure(
				execution.Failure.Code,
				execution.Failure.Component,
				execution.Failure.Message,
				execution.Failure.Retryable,
				execution.Failure.Cause,
			)
		}
		if execution.ExitCode != nil {
			code := *execution.ExitCode
			execution.ExitCode = &code
		}
		execution.Processes = append([]ProcessExecution(nil), execution.Processes...)
		for j := range execution.Processes {
			process := &execution.Processes[j]
			process.ToolID = security.Redact(process.ToolID)
			process.ToolName = security.Redact(process.ToolName)
			process.ToolVersion = security.Redact(process.ToolVersion)
			process.VersionDetectionStatus = security.Redact(process.VersionDetectionStatus)
			process.Availability = security.Redact(process.Availability)
			process.DetectionError = security.Redact(process.DetectionError)
			process.UsageStatus = security.Redact(process.UsageStatus)
			process.Status = ExecutionStatus(security.Redact(string(process.Status)))
			process.TerminationReason = security.Redact(process.TerminationReason)
			process.ParsingStatus = security.Redact(process.ParsingStatus)
			process.StartedAt = cloneTimePointer(process.StartedAt)
			process.ProcessStartedAt = cloneTimePointer(process.ProcessStartedAt)
			process.CompletedAt = cloneTimePointer(process.CompletedAt)
			if process.ExitCode != nil {
				code := *process.ExitCode
				process.ExitCode = &code
			}
		}
		execution.Checks = append([]CheckResult(nil), execution.Checks...)
		for j := range execution.Checks {
			check := &execution.Checks[j]
			check.ID = security.Redact(check.ID)
			check.Name = security.Redact(check.Name)
			check.ModuleID = security.Redact(check.ModuleID)
			check.EvidenceIDs = redactStrings(check.EvidenceIDs)
			check.ErrorCode = security.Redact(check.ErrorCode)
			check.ErrorMessage = security.Redact(check.ErrorMessage)
			check.SkipReason = security.Redact(check.SkipReason)
			check.StartedAt = cloneTimePointer(check.StartedAt)
			check.FinishedAt = cloneTimePointer(check.FinishedAt)
		}
		coverage := SummarizeCoverage(execution.Checks)
		execution.Coverage = &coverage
	}
	reservedEvidenceIDs := make(map[string]struct{}, len(report.Evidence))
	for _, evidence := range report.Evidence {
		reservedEvidenceIDs[security.Redact(evidence.ID)] = struct{}{}
	}
	generatedEvidenceIDs := make(map[string]struct{})
	importedEvidenceIDRemap := make(map[string]string)
	report.Evidence = append([]Evidence(nil), report.Evidence...)
	for i := range report.Evidence {
		evidence := &report.Evidence[i]
		normalizeAssessment(&evidence.ConfidenceClass, &evidence.ConfidenceRationale, &evidence.VerificationStatus)
		evidence.ID = security.Redact(evidence.ID)
		if evidence.Imported {
			if sanitizedID := omitImportedRouteText(evidence.ID); sanitizedID != evidence.ID {
				newID := safeImportedEvidenceID(evidence.ID, reservedEvidenceIDs, generatedEvidenceIDs)
				importedEvidenceIDRemap[evidence.ID] = newID
				evidence.ID = newID
			}
		}
		evidence.Kind = security.Redact(evidence.Kind)
		evidence.SourceTool = security.Redact(evidence.SourceTool)
		evidence.CollectorID = security.Redact(evidence.CollectorID)
		evidence.SubjectID = security.Redact(evidence.SubjectID)
		evidence.SourceType = security.Redact(evidence.SourceType)
		evidence.ObservationType = security.Redact(evidence.ObservationType)
		evidence.ObservedValue = security.Redact(evidence.ObservedValue)
		evidence.Interpretation = security.Redact(evidence.Interpretation)
		evidence.UpstreamConfidence = security.Redact(evidence.UpstreamConfidence)
		evidence.ConfidenceClass = ConfidenceClass(security.Redact(string(evidence.ConfidenceClass)))
		evidence.ConfidenceRationale = security.Redact(evidence.ConfidenceRationale)
		evidence.VerificationStatus = VerificationStatus(security.Redact(string(evidence.VerificationStatus)))
		evidence.Summary = security.Redact(evidence.Summary)
		evidence.Content = security.Redact(evidence.Content)
		if evidence.Imported {
			evidence.SubjectID = omitImportedRouteText(evidence.SubjectID)
			evidence.ObservedValue = omitImportedRouteText(evidence.ObservedValue)
			evidence.Interpretation = omitImportedRouteText(evidence.Interpretation)
			evidence.UpstreamConfidence = omitImportedRouteText(evidence.UpstreamConfidence)
			evidence.ConfidenceRationale = omitImportedRouteText(evidence.ConfidenceRationale)
			evidence.Summary = omitImportedRouteText(evidence.Summary)
			evidence.Content = omitImportedRouteText(evidence.Content)
		}
		evidence.Redaction = EvidenceRedaction{Applied: true, Policy: EvidenceRedactionPolicyV1}
		if evidence.Content == "" {
			evidence.SHA256 = ""
		} else {
			digest := sha256.Sum256([]byte(evidence.Content))
			evidence.SHA256 = hex.EncodeToString(digest[:])
		}
		evidence.Metadata = security.RedactMap(evidence.Metadata)
		if evidence.Imported {
			evidence.Metadata = omitImportedRouteMetadata(evidence.Metadata)
		}
	}
	report.SensitiveEvidence = append([]SensitiveEvidenceSummary(nil), report.SensitiveEvidence...)
	for i := range report.SensitiveEvidence {
		summary := &report.SensitiveEvidence[i]
		summary.EvidenceID = security.Redact(summary.EvidenceID)
		summary.ModuleID = security.Redact(summary.ModuleID)
		summary.Experiment = security.Redact(summary.Experiment)
		summary.URL = sensitiveEvidenceOrigin(summary.URL)
		summary.Field = security.Redact(summary.Field)
		summary.Category = security.Redact(summary.Category)
		summary.Severity = security.Redact(summary.Severity)
		summary.Recommendation = security.Redact(summary.Recommendation)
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
	remapImportedEvidenceReferences(&report, importedEvidenceIDRemap)
	canonicalFindings, findingIDRemap := canonicalizeFindings(report.Findings)
	report.Findings = canonicalFindings
	report.Relations = canonicalizeRelations(report.Relations, findingIDRemap)
	for i := range report.RetestResults {
		if canonicalID := findingIDRemap[report.RetestResults[i].FindingID]; canonicalID != "" {
			report.RetestResults[i].FindingID = canonicalID
		}
	}
	report.Evidence, report.Assets, report.Findings, report.Relations = ApplyConfidencePolicy(report.Evidence, report.Assets, report.Findings, report.Relations)
	return report
}

func omitImportedRouteMetadata(metadata map[string]any) map[string]any {
	if metadata == nil {
		return nil
	}
	result := make(map[string]any, len(metadata))
	for key := range metadata {
		if importedRouteMetadataKey(key) {
			continue
		}
		result[key] = omitImportedRouteMetadataValue(metadata[key])
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func importedRouteMetadataKey(key string) bool {
	normalized := strings.ToLower(strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(key))
	if normalized == "" {
		return false
	}
	for _, aggregateSuffix := range []string{"count", "total", "limit", "budget", "depth", "index", "number", "size"} {
		if strings.HasSuffix(normalized, aggregateSuffix) {
			return false
		}
	}
	if normalized == "request" || normalized == "requests" || normalized == "reproductionnotes" {
		return true
	}
	for _, locationToken := range []string{"route", "path", "url", "uri", "endpoint", "location", "href", "link"} {
		if strings.Contains(normalized, locationToken) {
			return true
		}
	}
	return false
}

var (
	importedHTTPURLPattern   = regexp.MustCompile(`(?i)(?:https?://|//)[^\s<>"']+`)
	importedRoutePathPattern = regexp.MustCompile(`(^|[\s(:\[{=])(/(?:[A-Za-z0-9._~%!$&'()*+,;=:@-]+/?)+(?:[?#][^\s<>"']*)?)`)
)

func omitImportedRouteText(value string) string {
	value = importedHTTPURLPattern.ReplaceAllStringFunc(value, func(raw string) string {
		location, err := url.Parse(raw)
		if err != nil || location.Hostname() == "" || (location.Scheme != "" && location.Scheme != "http" && location.Scheme != "https") {
			return "[URL REDACTED]"
		}
		origin := security.Redact("//" + location.Host)
		if location.Scheme != "" {
			origin = security.Redact(location.Scheme + "://" + location.Host)
		}
		if location.Path == "" && location.RawQuery == "" && location.Fragment == "" {
			return origin
		}
		return origin + " [ROUTE REDACTED]"
	})
	return importedRoutePathPattern.ReplaceAllString(value, "$1[ROUTE REDACTED]")
}

func safeImportedEvidenceID(value string, reserved, generated map[string]struct{}) string {
	digest := sha256.Sum256([]byte(value))
	base := "imported-evidence-" + hex.EncodeToString(digest[:])
	for suffix := 0; ; suffix++ {
		candidate := base
		if suffix > 0 {
			candidate = fmt.Sprintf("%s-%d", base, suffix)
		}
		_, reservedCollision := reserved[candidate]
		_, generatedCollision := generated[candidate]
		if !reservedCollision && !generatedCollision {
			generated[candidate] = struct{}{}
			return candidate
		}
	}
}

func remapImportedEvidenceReferences(input *Report, remap map[string]string) {
	if input == nil || len(remap) == 0 {
		return
	}
	remapReference := func(value string) string {
		if replacement := remap[value]; replacement != "" {
			return replacement
		}
		return value
	}
	remapReferences := func(values []string) {
		for index := range values {
			values[index] = remapReference(values[index])
		}
	}
	for index := range input.Assets {
		remapReferences(input.Assets[index].EvidenceIDs)
		for serviceIndex := range input.Assets[index].Services {
			remapReferences(input.Assets[index].Services[serviceIndex].EvidenceIDs)
		}
	}
	for index := range input.Findings {
		input.Findings[index].EvidenceID = remapReference(input.Findings[index].EvidenceID)
		remapReferences(input.Findings[index].EvidenceIDs)
		remapReferences(input.Findings[index].LifecycleEvidenceIDs)
	}
	for index := range input.Relations {
		remapReferences(input.Relations[index].EvidenceIDs)
	}
	for index := range input.ModuleExecutions {
		for checkIndex := range input.ModuleExecutions[index].Checks {
			remapReferences(input.ModuleExecutions[index].Checks[checkIndex].EvidenceIDs)
		}
	}
	for index := range input.SensitiveEvidence {
		input.SensitiveEvidence[index].EvidenceID = remapReference(input.SensitiveEvidence[index].EvidenceID)
	}
}

func omitImportedRouteMetadataValue(value any) any {
	switch typed := value.(type) {
	case string:
		return omitImportedRouteText(typed)
	case map[string]any:
		return omitImportedRouteMetadata(typed)
	case map[string]string:
		result := make(map[string]string, len(typed))
		for key, item := range typed {
			if !importedRouteMetadataKey(key) {
				result[key] = omitImportedRouteText(item)
			}
		}
		if len(result) == 0 {
			return nil
		}
		return result
	case []string:
		result := make([]string, len(typed))
		for index, item := range typed {
			result[index] = omitImportedRouteText(item)
		}
		return result
	case []any:
		result := make([]any, len(typed))
		for index, item := range typed {
			result[index] = omitImportedRouteMetadataValue(item)
		}
		return result
	case []map[string]any:
		result := make([]map[string]any, len(typed))
		for index, item := range typed {
			result[index] = omitImportedRouteMetadata(item)
		}
		return result
	case []map[string]string:
		result := make([]map[string]string, len(typed))
		for index, item := range typed {
			cleaned, _ := omitImportedRouteMetadataValue(item).(map[string]string)
			result[index] = cleaned
		}
		return result
	default:
		return value
	}
}

func sanitizeScopeGrants(input *ScopeGrants) *ScopeGrants {
	if input == nil {
		return nil
	}
	result := *input
	result.ExactDomains = redactStrings(input.ExactDomains)
	result.WildcardDomains = redactStrings(input.WildcardDomains)
	result.IPs = redactStrings(input.IPs)
	result.CIDRs = redactStrings(input.CIDRs)
	result.ExpiresAt = security.Redact(input.ExpiresAt)
	return &result
}

func sanitizeScopeRestrictions(input *ScopeRestrictions) *ScopeRestrictions {
	if input == nil {
		return nil
	}
	result := *input
	result.AllowedPorts = append([]int(nil), input.AllowedPorts...)
	sort.Ints(result.AllowedPorts)
	result.AllowedMethods = redactStrings(input.AllowedMethods)
	result.AllowedCategories = redactStrings(input.AllowedCategories)
	sort.Strings(result.AllowedMethods)
	sort.Strings(result.AllowedCategories)
	result.TimeWindows = append([]ScopeTimeWindow(nil), input.TimeWindows...)
	for index := range result.TimeWindows {
		result.TimeWindows[index].Start = security.Redact(result.TimeWindows[index].Start)
		result.TimeWindows[index].End = security.Redact(result.TimeWindows[index].End)
	}
	sort.Slice(result.TimeWindows, func(i, j int) bool {
		if result.TimeWindows[i].Start != result.TimeWindows[j].Start {
			return result.TimeWindows[i].Start < result.TimeWindows[j].Start
		}
		return result.TimeWindows[i].End < result.TimeWindows[j].End
	})
	return &result
}

func redactVersions(input map[string]string) map[string]string {
	if input == nil {
		return nil
	}
	redacted := security.RedactMap(stringMapAsAny(input))
	result := make(map[string]string, len(redacted))
	for key, value := range redacted {
		if text, ok := value.(string); ok {
			result[security.Redact(key)] = text
		}
	}
	return result
}

func cloneTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := value.UTC()
	return &copy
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

var evidenceLabel = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,80}$`)

func redactSensitiveEvidencePayloads(evidence []Evidence, summaries []SensitiveEvidenceSummary) []Evidence {
	sensitiveIDs := make(map[string]bool, len(summaries))
	for _, summary := range summaries {
		sensitiveIDs[summary.EvidenceID] = true
	}
	var copied bool
	for i, item := range evidence {
		if !sensitiveIDs[item.ID] && !strings.EqualFold(strings.TrimSpace(item.Kind), "secret_observation") {
			continue
		}
		if !copied {
			evidence = append([]Evidence(nil), evidence...)
			copied = true
		}
		item.SubjectID = ""
		item.Content = ""
		item.ObservedValue = ""
		item.Summary = ""
		item.Interpretation = ""
		item.UpstreamConfidence = ""
		item.Metadata = sensitiveEvidenceMetadata(item.Metadata)
		evidence[i] = item
	}
	return evidence
}

func sensitiveEvidenceOrigin(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	location, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || location.Hostname() == "" || (location.Scheme != "http" && location.Scheme != "https") {
		return "[REDACTED]"
	}
	return security.Redact(location.Scheme+"://"+location.Host) + "/[REDACTED]"
}

func sensitiveEvidenceMetadata(metadata map[string]any) map[string]any {
	safe := make(map[string]any)
	for _, key := range []string{"method", "probe_class", "parameter"} {
		value, ok := metadata[key].(string)
		if !ok {
			continue
		}
		switch key {
		case "method":
			switch value {
			case "GET", "HEAD", "POST", "OPTIONS", "PUT", "PATCH", "DELETE", "TRACE", "CONNECT":
			default:
				continue
			}
		default:
			if !evidenceLabel.MatchString(value) {
				continue
			}
		}
		safe[key] = value
	}
	if response, ok := metadata["response_summary"].(string); ok {
		code, _, _ := strings.Cut(response, " ")
		if n, err := strconv.Atoi(code); err == nil && len(code) == 3 && http.StatusText(n) != "" {
			safe["response_summary"] = code + " " + http.StatusText(n)
		}
	}
	if len(safe) == 0 {
		return nil
	}
	return safe
}
