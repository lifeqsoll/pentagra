package app

import (
	"strings"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
)

// mergeTaskResults keeps observations from earlier authorized attempts while
// taking the latest execution status, timing, checks, and process outcome.
func mergeTaskResults(previous, current scanner.TaskResult) scanner.TaskResult {
	if current.Status == report.ExecutionDeniedScope || current.Status == report.ExecutionBlockedDependency {
		return current
	}
	var evidenceIDRemap map[string]string
	current.Evidence, evidenceIDRemap = mergeTaskEvidence(previous.Evidence, current.Evidence)
	remapTaskEvidenceReferences(&current, evidenceIDRemap)
	current.Assets = mergeTaskAssets(previous.Assets, current.Assets)
	previousFindings := append([]report.Finding(nil), previous.Findings...)
	currentFindings := append([]report.Finding(nil), current.Findings...)
	current.Findings = mergeTaskFindings(previous.Findings, current.Findings)
	findingIDRemap := findingReferenceRemap(previousFindings, currentFindings, current.Findings)
	current.Relations = mergeTaskRelations(
		remapRelationFindings(previous.Relations, findingIDRemap),
		remapRelationFindings(current.Relations, findingIDRemap),
	)
	current.ToolSnapshots = mergeTaskTools(previous.ToolSnapshots, current.ToolSnapshots)
	if len(current.ProcessExecutions) == 0 {
		current.ProcessExecutions = append([]report.ProcessExecution(nil), previous.ProcessExecutions...)
		if current.ParsingDuration == 0 {
			current.ParsingDuration = previous.ParsingDuration
		}
		if current.NormalizationDuration == 0 {
			current.NormalizationDuration = previous.NormalizationDuration
		}
	}
	if current.ModuleVersion == "" {
		current.ModuleVersion = previous.ModuleVersion
	}
	return current
}

func findingReferenceRemap(previous, current, merged []report.Finding) map[string]string {
	canonicalIDs := make(map[string]string, len(merged))
	for _, finding := range merged {
		canonicalIDs[findingKey(finding)] = finding.ID
	}
	remap := make(map[string]string)
	ambiguous := make(map[string]bool)
	for _, finding := range append(append([]report.Finding(nil), previous...), current...) {
		if finding.ID == "" || ambiguous[finding.ID] {
			continue
		}
		canonicalID := canonicalIDs[findingKey(finding)]
		if existing, exists := remap[finding.ID]; exists && existing != canonicalID {
			delete(remap, finding.ID)
			ambiguous[finding.ID] = true
			continue
		}
		if canonicalID != "" {
			remap[finding.ID] = canonicalID
		}
	}
	return remap
}

func remapRelationFindings(relations []report.Relation, remap map[string]string) []report.Relation {
	result := append([]report.Relation(nil), relations...)
	for index := range result {
		if canonicalID := remap[result[index].FromID]; canonicalID != "" {
			result[index].FromID = canonicalID
		}
		if canonicalID := remap[result[index].ToID]; canonicalID != "" {
			result[index].ToID = canonicalID
		}
	}
	return result
}

func mergeTaskEvidence(previous, current []report.Evidence) ([]report.Evidence, map[string]string) {
	merged := append([]report.Evidence(nil), previous...)
	indices := make(map[string]int, len(merged)+len(current))
	remap := make(map[string]string)
	for index, item := range merged {
		indices[evidenceKey(item)] = index
	}
	for _, item := range current {
		key := evidenceKey(item)
		if index, exists := indices[key]; exists {
			if item.ID != "" && !sameEvidenceObservation(merged[index], item) {
				originalID := item.ID
				item.ID = stableReportID("evidence-observation", originalID, item.Kind, item.SourceTool, item.CollectorID, item.ObservationType, item.ObservedValue, item.Interpretation, item.Content, item.Summary)
				remap[originalID] = item.ID
				indices[evidenceKey(item)] = len(merged)
				merged = append(merged, item)
				continue
			}
			merged[index] = item
			continue
		}
		indices[key] = len(merged)
		merged = append(merged, item)
	}
	return merged, remap
}

func sameEvidenceObservation(left, right report.Evidence) bool {
	return left.Kind == right.Kind && left.SourceTool == right.SourceTool && left.CollectorID == right.CollectorID &&
		left.SourceType == right.SourceType && left.ObservationType == right.ObservationType &&
		left.ObservedValue == right.ObservedValue && left.Interpretation == right.Interpretation &&
		left.Content == right.Content && left.Summary == right.Summary && left.SHA256 == right.SHA256
}

func remapTaskEvidenceReferences(task *scanner.TaskResult, remap map[string]string) {
	if task == nil || len(remap) == 0 {
		return
	}
	remapIDs := func(ids []string) []string {
		result := append([]string(nil), ids...)
		for index, id := range result {
			if replacement := remap[id]; replacement != "" {
				result[index] = replacement
			}
		}
		return result
	}
	for index := range task.Assets {
		task.Assets[index].EvidenceIDs = remapIDs(task.Assets[index].EvidenceIDs)
		for serviceIndex := range task.Assets[index].Services {
			task.Assets[index].Services[serviceIndex].EvidenceIDs = remapIDs(task.Assets[index].Services[serviceIndex].EvidenceIDs)
		}
	}
	for index := range task.Findings {
		if replacement := remap[task.Findings[index].EvidenceID]; replacement != "" {
			task.Findings[index].EvidenceID = replacement
		}
		task.Findings[index].EvidenceIDs = remapIDs(task.Findings[index].EvidenceIDs)
		task.Findings[index].LifecycleEvidenceIDs = remapIDs(task.Findings[index].LifecycleEvidenceIDs)
	}
	for index := range task.Relations {
		task.Relations[index].EvidenceIDs = remapIDs(task.Relations[index].EvidenceIDs)
	}
	for index := range task.Checks {
		task.Checks[index].EvidenceIDs = remapIDs(task.Checks[index].EvidenceIDs)
	}
}

func evidenceKey(item report.Evidence) string {
	if item.ID != "" {
		return "id:" + item.ID
	}
	return "id:" + stableReportID("evidence", item.Kind, item.SourceTool, item.Content, item.Summary)
}

func mergeTaskAssets(previous, current []report.Asset) []report.Asset {
	merged := append([]report.Asset(nil), previous...)
	indices := make(map[string]int, len(merged)+len(current))
	for index, item := range merged {
		indices[assetKey(item)] = index
	}
	for _, item := range current {
		key := assetKey(item)
		if index, exists := indices[key]; exists {
			item.EvidenceIDs = mergeStrings(merged[index].EvidenceIDs, item.EvidenceIDs)
			item.Services = mergeServices(merged[index].Services, item.Services)
			merged[index] = item
			continue
		}
		indices[key] = len(merged)
		merged = append(merged, item)
	}
	return merged
}

func assetKey(item report.Asset) string {
	if item.ID != "" {
		return "id:" + item.ID
	}
	return "id:" + stableReportID("asset", item.Type, item.Name, item.Address)
}

func mergeTaskFindings(previous, current []report.Finding) []report.Finding {
	merged := append([]report.Finding(nil), previous...)
	indices := make(map[string]int, len(merged)+len(current))
	for index, item := range merged {
		indices[findingKey(item)] = index
	}
	for _, item := range current {
		key := findingKey(item)
		if index, exists := indices[key]; exists {
			old := merged[index]
			if old.ID != "" {
				item.ID = old.ID
			}
			item.EvidenceIDs = mergeStrings(mergeStrings(old.EvidenceIDs, []string{old.EvidenceID}), mergeStrings(item.EvidenceIDs, []string{item.EvidenceID}))
			item.LifecycleEvidenceIDs = mergeStrings(old.LifecycleEvidenceIDs, item.LifecycleEvidenceIDs)
			item.References = mergeStrings(old.References, item.References)
			if item.EvidenceID == "" {
				item.EvidenceID = old.EvidenceID
			}
			item.FirstSeen = earlierReportTime(old.FirstSeen, item.FirstSeen)
			item.LastSeen = laterReportTime(old.LastSeen, item.LastSeen)
			merged[index] = item
			continue
		}
		indices[key] = len(merged)
		merged = append(merged, item)
	}
	return merged
}

func findingKey(item report.Finding) string {
	if identity := report.FindingIdentityKey(item); identity != "" {
		return "semantic:" + identity
	}
	asset := strings.TrimSpace(item.Asset)
	service := strings.TrimSpace(item.Service)
	if item.ID != "" {
		return "id:" + item.ID
	}
	return "semantic:" + strings.Join([]string{
		normalizeFindingText(item.Category), normalizeFindingText(item.Title), asset, service,
		strings.ToUpper(strings.TrimSpace(item.CVE)), strings.ToUpper(strings.TrimSpace(item.CWE)),
		normalizeFindingText(item.SourceTool),
	}, "\x00")
}

func normalizeFindingText(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(value))), " ")
}

func earlierReportTime(left, right string) string {
	return mergeReportTime(left, right, true)
}

func laterReportTime(left, right string) string {
	return mergeReportTime(left, right, false)
}

func mergeReportTime(left, right string, earliest bool) string {
	if left == "" {
		return right
	}
	if right == "" {
		return left
	}
	leftTime, leftErr := time.Parse(time.RFC3339Nano, left)
	rightTime, rightErr := time.Parse(time.RFC3339Nano, right)
	if leftErr != nil || rightErr != nil {
		return left
	}
	if earliest && rightTime.Before(leftTime) || !earliest && rightTime.After(leftTime) {
		return right
	}
	return left
}

func mergeTaskRelations(previous, current []report.Relation) []report.Relation {
	merged := append([]report.Relation(nil), previous...)
	indices := make(map[string]int, len(merged)+len(current))
	for index, item := range merged {
		indices[relationKey(item)] = index
	}
	for _, item := range current {
		key := relationKey(item)
		if index, exists := indices[key]; exists {
			old := merged[index]
			item.EvidenceIDs = mergeStrings(old.EvidenceIDs, item.EvidenceIDs)
			if old.ID != "" {
				item.ID = old.ID
			}
			if old.Source != "" {
				item.Source = old.Source
			}
			merged[index] = item
			continue
		}
		indices[key] = len(merged)
		merged = append(merged, item)
	}
	return merged
}

func relationKey(item report.Relation) string {
	if item.FromID != "" && item.ToID != "" && item.Type != "" {
		return "semantic:" + strings.Join([]string{item.FromID, item.ToID, string(item.Type)}, "\x00")
	}
	if item.ID != "" {
		return "id:" + item.ID
	}
	return "semantic:" + strings.Join([]string{item.FromID, item.ToID, string(item.Type)}, "\x00")
}

func mergeTaskTools(previous, current []report.ToolSnapshot) []report.ToolSnapshot {
	merged := append([]report.ToolSnapshot(nil), previous...)
	indices := make(map[string]int, len(merged)+len(current))
	for index, item := range merged {
		if item.ToolID != "" {
			indices[item.ToolID] = index
		}
	}
	for _, item := range current {
		if item.ToolID == "" {
			continue
		}
		if index, exists := indices[item.ToolID]; exists {
			merged[index] = item
			continue
		}
		indices[item.ToolID] = len(merged)
		merged = append(merged, item)
	}
	return merged
}
