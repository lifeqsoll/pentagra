package report

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ScanComparison describes normalized entity and evidence changes between two
// persisted scan reports. Generated timestamps and scan IDs are not compared.
type ScanComparison struct {
	SchemaVersion int                `json:"schema_version"`
	BaseScanID    string             `json:"base_scan_id"`
	CurrentScanID string             `json:"current_scan_id"`
	Added         []ComparisonChange `json:"added"`
	Removed       []ComparisonChange `json:"removed"`
	Changed       []ComparisonChange `json:"changed"`
	Unchanged     []ComparisonChange `json:"unchanged"`
	NotObserved   []ComparisonChange `json:"not_observed"`
	Indeterminate []ComparisonChange `json:"indeterminate"`
	Warnings      []string           `json:"warnings,omitempty"`
}

// ScanContext contains the profile, preset, and module selection saved with a
// scan. It lets consumers distinguish a changed target from a changed plan.
type ScanContext struct {
	ProfileID      string   `json:"profile_id,omitempty"`
	Preset         string   `json:"preset,omitempty"`
	Modules        []string `json:"modules,omitempty"`
	IncludeModules []string `json:"include_modules,omitempty"`
	ExcludeModules []string `json:"exclude_modules,omitempty"`
	Targets        []string `json:"targets,omitempty"`
	Ports          []int    `json:"ports,omitempty"`
	TaskSelection  []string `json:"task_selection,omitempty"`
}

// ComparisonChange contains sanitized entity snapshots and explicit evidence
// reference changes. Before is populated for removed/changed entities; After
// is populated for added/changed entities.
type ComparisonChange struct {
	EntityType      string          `json:"entity_type"`
	ID              string          `json:"id"`
	Name            string          `json:"name,omitempty"`
	EvidenceAdded   []string        `json:"evidence_added,omitempty"`
	EvidenceRemoved []string        `json:"evidence_removed,omitempty"`
	Before          json.RawMessage `json:"before,omitempty"`
	After           json.RawMessage `json:"after,omitempty"`
}

type comparisonEntity struct {
	entityType  string
	id          string
	name        string
	evidenceIDs []string
	content     []byte
}

// CompareReports compares stable report entities from older and newer scans.
// It sanitizes and validates both reports before producing deterministic diffs.
func CompareReports(baseScanID, currentScanID string, base, current Report) (ScanComparison, error) {
	return CompareReportsWithContext(baseScanID, currentScanID, base, current, ScanContext{}, ScanContext{})
}

// CompareReportsWithContext compares reports and their persisted scan plans.
func CompareReportsWithContext(baseScanID, currentScanID string, base, current Report, baseContext, currentContext ScanContext) (ScanComparison, error) {
	if strings.TrimSpace(baseScanID) == "" || strings.TrimSpace(currentScanID) == "" || baseScanID == currentScanID {
		return ScanComparison{}, fmt.Errorf("comparison requires two distinct scan IDs")
	}
	if base.ID != "" && base.ID != baseScanID {
		return ScanComparison{}, fmt.Errorf("base report ID does not match the requested scan ID")
	}
	if current.ID != "" && current.ID != currentScanID {
		return ScanComparison{}, fmt.Errorf("current report ID does not match the requested scan ID")
	}
	safeBase, err := sanitizedReport(base)
	if err != nil {
		return ScanComparison{}, fmt.Errorf("validate base report: %w", err)
	}
	safeCurrent, err := sanitizedReport(current)
	if err != nil {
		return ScanComparison{}, fmt.Errorf("validate current report: %w", err)
	}
	canonicalizeEquivalentObservations(&safeBase, &safeCurrent)
	baseEntities, err := comparisonEntities(safeBase, baseContext)
	if err != nil {
		return ScanComparison{}, err
	}
	currentEntities, err := comparisonEntities(safeCurrent, currentContext)
	if err != nil {
		return ScanComparison{}, err
	}
	comparison := ScanComparison{
		SchemaVersion: 2, BaseScanID: baseScanID, CurrentScanID: currentScanID,
		Added: []ComparisonChange{}, Removed: []ComparisonChange{}, Changed: []ComparisonChange{},
		Unchanged: []ComparisonChange{}, NotObserved: []ComparisonChange{}, Indeterminate: []ComparisonChange{},
	}
	sameScope, scopeUnknown := equivalentReportScope(safeBase, safeCurrent)
	samePlan := equivalentScanContext(baseContext, currentContext)
	sameChecks, sameOptionalCoverage := equivalentReportChecks(safeBase, safeCurrent)
	baseCoverage := coverageState(safeBase)
	currentCoverage := coverageState(safeCurrent)
	comparableAbsence := sameScope && samePlan && sameChecks && sameOptionalCoverage
	if latest := safeBase.Reproducibility.LatestAttemptNumber; latest > 0 {
		comparableAbsence = false
		comparison.Warnings = append(comparison.Warnings, fmt.Sprintf("The base report predates attempt %d; additions and removals cannot be established from these snapshots.", latest))
	}
	if latest := safeCurrent.Reproducibility.LatestAttemptNumber; latest > 0 {
		comparableAbsence = false
		comparison.Warnings = append(comparison.Warnings, fmt.Sprintf("The current report predates attempt %d; additions and removals cannot be established from these snapshots.", latest))
	}
	if scopeUnknown {
		comparison.Warnings = append(comparison.Warnings, "The resume scope is unknown in at least one report; additions and removals cannot be established from these snapshots.")
	} else if !sameScope {
		comparison.Warnings = append(comparison.Warnings, "Scope differs between scans; additions and removals may not be directly comparable.")
	}
	if !samePlan {
		comparison.Warnings = append(comparison.Warnings, "Scan plan differs between scans; results may cover different modules, targets, or ports.")
	}
	if !sameChecks {
		comparison.Warnings = append(comparison.Warnings, "Recorded checks differ between scans. Additions and removals are indeterminate.")
	} else if !sameOptionalCoverage {
		comparison.Warnings = append(comparison.Warnings, "Different optional checks completed in the two scans. Additions and removals are indeterminate.")
	}
	if baseCoverage != CoverageFull || currentCoverage != CoverageFull {
		comparison.Warnings = append(comparison.Warnings, fmt.Sprintf("Coverage is incomplete or unknown (base=%s, current=%s); absence is not treated as removal.", baseCoverage, currentCoverage))
	}
	keys := make(map[string]struct{}, len(baseEntities)+len(currentEntities))
	for key := range baseEntities {
		keys[key] = struct{}{}
	}
	for key := range currentEntities {
		keys[key] = struct{}{}
	}
	orderedKeys := make([]string, 0, len(keys))
	for key := range keys {
		orderedKeys = append(orderedKeys, key)
	}
	sort.Strings(orderedKeys)
	for _, key := range orderedKeys {
		before, existedBefore := baseEntities[key]
		after, existsAfter := currentEntities[key]
		switch {
		case !existedBefore:
			change := changeFor(nil, &after)
			if comparableAbsence && baseCoverage == CoverageFull {
				comparison.Added = append(comparison.Added, change)
			} else {
				comparison.Indeterminate = append(comparison.Indeterminate, change)
			}
		case !existsAfter:
			change := changeFor(&before, nil)
			switch {
			case !comparableAbsence || baseCoverage != CoverageFull:
				comparison.Indeterminate = append(comparison.Indeterminate, change)
			case currentCoverage != CoverageFull:
				comparison.NotObserved = append(comparison.NotObserved, change)
			default:
				comparison.Removed = append(comparison.Removed, change)
			}
		case !bytes.Equal(before.content, after.content):
			comparison.Changed = append(comparison.Changed, changeFor(&before, &after))
		default:
			comparison.Unchanged = append(comparison.Unchanged, changeFor(&before, &after))
		}
	}
	return comparison, nil
}

func coverageState(input Report) CoverageState {
	if input.Coverage != nil {
		return input.Coverage.State
	}
	return CoverageUnknown
}

type checkIdentity struct {
	executionID string
	moduleID    string
	checkID     string
	required    bool
}

type checkCounts struct {
	total             int
	optionalCompleted int
}

func comparableChecks(input Report) map[checkIdentity]checkCounts {
	checks := make(map[checkIdentity]checkCounts)
	for _, execution := range input.ModuleExecutions {
		executionID := execution.ID
		if input.ID != "" {
			executionID = strings.TrimPrefix(executionID, input.ID+"-")
		}
		for _, check := range execution.Checks {
			id := checkIdentity{
				executionID: executionID, moduleID: execution.ModuleID,
				checkID: check.ID, required: check.Required,
			}
			// Completed route checks reference stable evidence for the origin and route.
			if execution.ModuleID == "web-route-discovery" && check.Required && check.Status == CheckCompleted && len(check.EvidenceIDs) > 0 {
				id.executionID = ""
				id.checkID = strings.Join(sortedCopy(check.EvidenceIDs), "\x00")
			}
			count := checks[id]
			count.total++
			if !check.Required && check.Status == CheckCompleted {
				count.optionalCompleted++
			}
			checks[id] = count
		}
	}
	return checks
}

func equivalentReportChecks(left, right Report) (sameChecks, sameOptionalCoverage bool) {
	leftChecks, rightChecks := comparableChecks(left), comparableChecks(right)
	if len(leftChecks) != len(rightChecks) {
		return false, false
	}
	sameOptionalCoverage = true
	for id, left := range leftChecks {
		right, exists := rightChecks[id]
		if !exists || left.total != right.total {
			return false, false
		}
		if left.optionalCompleted != right.optionalCompleted {
			sameOptionalCoverage = false
		}
	}
	return true, sameOptionalCoverage
}

func equivalentReportScope(left, right Report) (same, unknown bool) {
	if !equivalentJSON(scopeForComparison(left.Scope), scopeForComparison(right.Scope)) {
		return false, false
	}
	leftRef, rightRef := left.Reproducibility.ScopeReference, right.Reproducibility.ScopeReference
	missingResumeScope := resumeScopeMissing(left) || resumeScopeMissing(right)
	if missingResumeScope && (leftRef == "" || rightRef == "") {
		return false, true
	}
	if (missingResumeScope || left.Scope.Grants == nil || right.Scope.Grants == nil) && leftRef != "" && rightRef != "" {
		return leftRef == rightRef, false
	}
	return true, false
}

func resumeScopeMissing(input Report) bool {
	return input.Reproducibility.AttemptNumber > 1 && (input.Scope.ResumeScope == nil || input.Scope.ResumeScope.Grants == nil || input.Scope.ResumeScope.Restrictions == nil)
}

func scopeForComparison(input AuditScope) AuditScope {
	input.Targets = sortedCopy(input.Targets)
	input.Exclusions = sortedCopy(input.Exclusions)
	input.Grants = scopeGrantsForComparison(input.Grants)
	if input.ResumeScope != nil {
		resumed := *input.ResumeScope
		resumed.Exclusions = sortedCopy(resumed.Exclusions)
		resumed.Grants = scopeGrantsForComparison(resumed.Grants)
		original := ScopeAuthorization{Grants: input.Grants, Exclusions: input.Exclusions, Restrictions: input.Restrictions}
		if resumed.Grants != nil && resumed.Restrictions != nil && equivalentJSON(original, resumed) {
			input.ResumeScope = nil
		} else {
			input.ResumeScope = &resumed
		}
	}
	return input
}

func scopeGrantsForComparison(input *ScopeGrants) *ScopeGrants {
	if input == nil {
		return nil
	}
	grants := *input
	grants.ExactDomains = sortedCopy(input.ExactDomains)
	grants.WildcardDomains = sortedCopy(input.WildcardDomains)
	grants.IPs = sortedCopy(input.IPs)
	grants.CIDRs = sortedCopy(input.CIDRs)
	if expires, err := time.Parse(time.RFC3339, input.ExpiresAt); err == nil {
		grants.ExpiresAt = expires.UTC().Format(time.RFC3339Nano)
	}
	return &grants
}

func equivalentScanContext(left, right ScanContext) bool {
	left.Modules = sortedCopy(left.Modules)
	left.IncludeModules = sortedCopy(left.IncludeModules)
	left.ExcludeModules = sortedCopy(left.ExcludeModules)
	left.Targets = sortedCopy(left.Targets)
	left.TaskSelection = sortedCopy(left.TaskSelection)
	left.Ports = append([]int(nil), left.Ports...)
	sort.Ints(left.Ports)
	right.Modules = sortedCopy(right.Modules)
	right.IncludeModules = sortedCopy(right.IncludeModules)
	right.ExcludeModules = sortedCopy(right.ExcludeModules)
	right.Targets = sortedCopy(right.Targets)
	right.TaskSelection = sortedCopy(right.TaskSelection)
	right.Ports = append([]int(nil), right.Ports...)
	sort.Ints(right.Ports)
	return equivalentJSON(left, right)
}

func equivalentJSON(left, right any) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

// canonicalizeEquivalentObservations removes scan-specific IDs from otherwise
// identical evidence and relations before entity snapshots and their references
// are compared. It only canonicalizes unique matches in both reports, so
// duplicate observations remain distinct and changed observations retain their
// original identity and are reported as changes.
func canonicalizeEquivalentObservations(base, current *Report) {
	baseEvidence := evidenceFingerprints(*base)
	currentEvidence := evidenceFingerprints(*current)
	baseByFingerprint := make(map[string][]int, len(baseEvidence))
	currentByFingerprint := make(map[string][]int, len(currentEvidence))
	for index, fingerprint := range baseEvidence {
		baseByFingerprint[fingerprint] = append(baseByFingerprint[fingerprint], index)
	}
	for index, fingerprint := range currentEvidence {
		currentByFingerprint[fingerprint] = append(currentByFingerprint[fingerprint], index)
	}
	evidenceIDs := make(map[string]string)
	for fingerprint, baseIndexes := range baseByFingerprint {
		currentIndexes := currentByFingerprint[fingerprint]
		if len(baseIndexes) != 1 || len(currentIndexes) != 1 {
			continue
		}
		baseIndex, currentIndex := baseIndexes[0], currentIndexes[0]
		baseID, currentID := base.Evidence[baseIndex].ID, current.Evidence[currentIndex].ID
		if baseID == currentID {
			continue
		}
		canonicalID := "equivalent:" + fingerprint
		base.Evidence[baseIndex].ID = canonicalID
		current.Evidence[currentIndex].ID = canonicalID
		evidenceIDs[baseID] = canonicalID
		evidenceIDs[currentID] = canonicalID
	}
	if len(evidenceIDs) == 0 {
		return
	}
	for index := range base.Assets {
		base.Assets[index].EvidenceIDs = replaceEvidenceIDs(base.Assets[index].EvidenceIDs, evidenceIDs)
		for serviceIndex := range base.Assets[index].Services {
			base.Assets[index].Services[serviceIndex].EvidenceIDs = replaceEvidenceIDs(base.Assets[index].Services[serviceIndex].EvidenceIDs, evidenceIDs)
		}
	}
	for index := range current.Assets {
		current.Assets[index].EvidenceIDs = replaceEvidenceIDs(current.Assets[index].EvidenceIDs, evidenceIDs)
		for serviceIndex := range current.Assets[index].Services {
			current.Assets[index].Services[serviceIndex].EvidenceIDs = replaceEvidenceIDs(current.Assets[index].Services[serviceIndex].EvidenceIDs, evidenceIDs)
		}
	}
	for index := range base.Findings {
		base.Findings[index].EvidenceIDs = replaceEvidenceIDs(base.Findings[index].EvidenceIDs, evidenceIDs)
		base.Findings[index].EvidenceID = evidenceIDs[base.Findings[index].EvidenceID]
	}
	for index := range current.Findings {
		current.Findings[index].EvidenceIDs = replaceEvidenceIDs(current.Findings[index].EvidenceIDs, evidenceIDs)
		current.Findings[index].EvidenceID = evidenceIDs[current.Findings[index].EvidenceID]
	}
	for index := range base.Relations {
		base.Relations[index].EvidenceIDs = replaceEvidenceIDs(base.Relations[index].EvidenceIDs, evidenceIDs)
	}
	for index := range current.Relations {
		current.Relations[index].EvidenceIDs = replaceEvidenceIDs(current.Relations[index].EvidenceIDs, evidenceIDs)
	}
	canonicalizeEquivalentRelations(base, current)
}

func evidenceFingerprints(input Report) []string {
	result := make([]string, len(input.Evidence))
	for index, evidence := range input.Evidence {
		evidence.ID = ""
		evidence.CollectedAt = time.Time{}
		evidence.SHA256 = ""
		if evidence.Content != "" {
			evidence.Content = normalizeObservationContent(evidence.Content)
		}
		evidence.Metadata = normalizeObservationMap(evidence.Metadata)
		encoded, _ := json.Marshal(evidence)
		digest := sha256.Sum256(encoded)
		result[index] = hex.EncodeToString(digest[:])
	}
	return result
}

func replaceEvidenceIDs(values []string, replacements map[string]string) []string {
	result := make([]string, len(values))
	for index, value := range values {
		if replacement, ok := replacements[value]; ok {
			value = replacement
		}
		result[index] = value
	}
	return uniqueSortedStrings(result)
}

func canonicalizeEquivalentRelations(base, current *Report) {
	baseBySignature := make(map[string][]int, len(base.Relations))
	currentBySignature := make(map[string][]int, len(current.Relations))
	signature := func(relation Relation) string {
		relation.ID = ""
		relation.EvidenceIDs = uniqueSortedStrings(relation.EvidenceIDs)
		encoded, _ := json.Marshal(relation)
		return string(encoded)
	}
	for index, relation := range base.Relations {
		baseBySignature[signature(relation)] = append(baseBySignature[signature(relation)], index)
	}
	for index, relation := range current.Relations {
		currentBySignature[signature(relation)] = append(currentBySignature[signature(relation)], index)
	}
	for key, baseIndexes := range baseBySignature {
		currentIndexes := currentBySignature[key]
		if len(baseIndexes) != 1 || len(currentIndexes) != 1 {
			continue
		}
		baseIndex, currentIndex := baseIndexes[0], currentIndexes[0]
		if base.Relations[baseIndex].ID == current.Relations[currentIndex].ID {
			continue
		}
		canonicalID := derivedComparisonID("relation", key)
		base.Relations[baseIndex].ID = canonicalID
		current.Relations[currentIndex].ID = canonicalID
	}
}

func sanitizedReport(input Report) (Report, error) {
	var encoded bytes.Buffer
	if err := WriteJSON(&encoded, input); err != nil {
		return Report{}, err
	}
	var result Report
	if err := json.Unmarshal(encoded.Bytes(), &result); err != nil {
		return Report{}, fmt.Errorf("decode sanitized report")
	}
	return result, nil
}

func comparisonEntities(input Report, context ScanContext) (map[string]comparisonEntity, error) {
	entities := make(map[string]comparisonEntity)
	add := func(entity comparisonEntity, value any) error {
		encoded, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("encode %s comparison entity: %w", entity.entityType, err)
		}
		entity.content = encoded
		key := entity.entityType + "\x00" + entity.id
		if _, exists := entities[key]; exists {
			return fmt.Errorf("report contains duplicate %s comparison identifier %q", entity.entityType, entity.id)
		}
		entities[key] = entity
		return nil
	}
	for _, asset := range input.Assets {
		services := append([]Service(nil), asset.Services...)
		asset.Services = nil
		asset.EvidenceIDs = uniqueSortedStrings(asset.EvidenceIDs)
		id := asset.ID
		if id == "" {
			id = derivedComparisonID("asset", asset.Type, asset.Name, asset.Address)
		}
		if err := add(comparisonEntity{entityType: "asset", id: id, name: comparisonFirstNonempty(asset.Name, asset.Address), evidenceIDs: asset.EvidenceIDs}, asset); err != nil {
			return nil, err
		}
		for _, service := range services {
			service.EvidenceIDs = uniqueSortedStrings(service.EvidenceIDs)
			serviceID := service.ID
			if serviceID == "" {
				serviceID = derivedComparisonID("service", id, service.Protocol, fmt.Sprint(service.Port))
			}
			name := comparisonFirstNonempty(service.Name, fmt.Sprintf("%s/%d", service.Protocol, service.Port))
			if err := add(comparisonEntity{entityType: "service", id: serviceID, name: name, evidenceIDs: service.EvidenceIDs}, service); err != nil {
				return nil, err
			}
		}
	}
	for _, finding := range input.Findings {
		finding.FirstSeen = ""
		finding.LastSeen = ""
		finding.EvidenceIDs = uniqueSortedStrings(finding.EvidenceIDs)
		id := finding.ID
		if id == "" {
			id = comparisonFindingID(finding)
		}
		evidenceIDs := append([]string(nil), finding.EvidenceIDs...)
		if finding.EvidenceID != "" {
			evidenceIDs = append(evidenceIDs, finding.EvidenceID)
		}
		if err := add(comparisonEntity{entityType: "finding", id: id, name: finding.Title, evidenceIDs: evidenceIDs}, finding); err != nil {
			return nil, err
		}
	}
	for _, evidence := range input.Evidence {
		evidence.CollectedAt = time.Time{}
		if evidence.Content != "" {
			evidence.Content = normalizeObservationContent(evidence.Content)
			evidence.SHA256 = ""
		}
		evidence.Metadata = normalizeObservationMap(evidence.Metadata)
		id := evidence.ID
		if id == "" {
			id = derivedComparisonID("evidence", evidence.Kind, evidence.SourceTool, evidence.Summary)
		}
		if err := add(comparisonEntity{entityType: "evidence", id: id, name: comparisonFirstNonempty(evidence.Summary, evidence.Kind)}, evidence); err != nil {
			return nil, err
		}
	}
	for _, relation := range input.Relations {
		relation.EvidenceIDs = uniqueSortedStrings(relation.EvidenceIDs)
		id := relation.ID
		if id == "" {
			id = derivedComparisonID("relation", relation.FromID, string(relation.Type), relation.ToID, relation.Source)
		}
		name := fmt.Sprintf("%s %s %s", relation.FromID, relation.Type, relation.ToID)
		if err := add(comparisonEntity{entityType: "relation", id: id, name: name, evidenceIDs: relation.EvidenceIDs}, relation); err != nil {
			return nil, err
		}
	}
	coverage := input.Coverage
	if coverage == nil {
		coverage = &CoverageSummary{State: CoverageUnknown}
	}
	if err := add(comparisonEntity{entityType: "coverage", id: "coverage", name: string(coverage.State)}, coverage); err != nil {
		return nil, err
	}
	if err := add(comparisonEntity{entityType: "execution", id: "execution", name: string(input.ExecutionStatus)}, input.ExecutionStatus); err != nil {
		return nil, err
	}
	tools := append([]ToolSnapshot(nil), input.Tools...)
	sort.Slice(tools, func(i, j int) bool { return tools[i].ToolID < tools[j].ToolID })
	versions := struct {
		ToolVersions   map[string]string `json:"tool_versions,omitempty"`
		Tools          []ToolSnapshot    `json:"tools,omitempty"`
		ModuleVersions map[string]string `json:"module_versions,omitempty"`
	}{input.ToolVersions, tools, input.Reproducibility.ModuleVersions}
	if err := add(comparisonEntity{entityType: "versions", id: "versions", name: "tool and module versions"}, versions); err != nil {
		return nil, err
	}
	scopeValue := input.Scope
	scopeValue.Targets = sortedCopy(scopeValue.Targets)
	scopeValue.Exclusions = sortedCopy(scopeValue.Exclusions)
	if err := add(comparisonEntity{entityType: "scope", id: "scope", name: scopeValue.Engagement}, scopeValue); err != nil {
		return nil, err
	}
	context.Modules = sortedCopy(context.Modules)
	context.IncludeModules = sortedCopy(context.IncludeModules)
	context.ExcludeModules = sortedCopy(context.ExcludeModules)
	context.Targets = sortedCopy(context.Targets)
	context.TaskSelection = sortedCopy(context.TaskSelection)
	context.Ports = append([]int(nil), context.Ports...)
	sort.Ints(context.Ports)
	if err := add(comparisonEntity{entityType: "scan_context", id: "scan_context", name: context.ProfileID}, context); err != nil {
		return nil, err
	}
	return entities, nil
}

func comparisonFindingID(finding Finding) string {
	if identityKey := FindingIdentityKey(finding); identityKey != "" {
		return stableReportFindingID(identityKey)
	}
	return derivedComparisonID(
		"finding", normalizeFindingIdentityText(finding.Category), normalizeFindingIdentityText(finding.Title),
		strings.TrimSpace(finding.Asset), strings.TrimSpace(finding.Service),
		strings.ToUpper(strings.TrimSpace(finding.CVE)), strings.ToUpper(strings.TrimSpace(finding.CWE)),
		normalizeFindingIdentityText(finding.SourceTool),
	)
}

func normalizeObservationContent(content string) string {
	var value any
	if err := json.Unmarshal([]byte(content), &value); err != nil {
		return content
	}
	normalized, err := json.Marshal(normalizeObservationValue(value))
	if err != nil {
		return content
	}
	return string(normalized)
}

func normalizeObservationMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	value := normalizeObservationValue(input)
	normalized, _ := value.(map[string]any)
	return normalized
}

func normalizeObservationValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		for key, child := range typed {
			switch strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key)) {
			case "collectedat", "generatedat", "timestamp":
				continue
			}
			normalized[key] = normalizeObservationValue(child)
		}
		return normalized
	case []any:
		normalized := make([]any, len(typed))
		for index, child := range typed {
			normalized[index] = normalizeObservationValue(child)
		}
		return normalized
	default:
		return value
	}
}

func changeFor(before, after *comparisonEntity) ComparisonChange {
	var base, current *comparisonEntity
	if before != nil {
		base = before
	}
	if after != nil {
		current = after
	}
	entity := current
	if entity == nil {
		entity = base
	}
	change := ComparisonChange{EntityType: entity.entityType, ID: entity.id, Name: entity.name}
	if base != nil {
		change.Before = append(json.RawMessage(nil), base.content...)
	}
	if current != nil {
		change.After = append(json.RawMessage(nil), current.content...)
	}
	if base != nil && current != nil {
		baseEvidence := make(map[string]struct{}, len(base.evidenceIDs))
		currentEvidence := make(map[string]struct{}, len(current.evidenceIDs))
		for _, id := range base.evidenceIDs {
			baseEvidence[id] = struct{}{}
		}
		for _, id := range current.evidenceIDs {
			currentEvidence[id] = struct{}{}
		}
		for id := range currentEvidence {
			if _, exists := baseEvidence[id]; !exists {
				change.EvidenceAdded = append(change.EvidenceAdded, id)
			}
		}
		for id := range baseEvidence {
			if _, exists := currentEvidence[id]; !exists {
				change.EvidenceRemoved = append(change.EvidenceRemoved, id)
			}
		}
		sort.Strings(change.EvidenceAdded)
		sort.Strings(change.EvidenceRemoved)
	} else if base == nil && current != nil {
		change.EvidenceAdded = uniqueSortedStrings(current.evidenceIDs)
	} else if base != nil && current == nil {
		change.EvidenceRemoved = uniqueSortedStrings(base.evidenceIDs)
	}
	return change
}

func uniqueSortedStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func derivedComparisonID(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "derived:" + hex.EncodeToString(digest[:12])
}

func sortedCopy(values []string) []string {
	result := append([]string(nil), values...)
	sort.Strings(result)
	return result
}

func comparisonFirstNonempty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
