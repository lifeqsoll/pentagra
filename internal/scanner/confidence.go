package scanner

import "penta/internal/report"

// applyConfidencePolicy is the final normalization boundary for adapter output.
// Legacy numeric scores are discarded because adapters have no calibrated
// probability model. Claims without an explicit evidence assessment remain
// unknown instead of inheriting an arbitrary score.
func applyConfidencePolicy(moduleID string, result ModuleResult) ModuleResult {
	for i := range result.Evidence {
		evidence := &result.Evidence[i]
		if evidence.CollectorID == "" {
			evidence.CollectorID = evidence.SourceTool
		}
		if evidence.CollectorID == "" {
			evidence.CollectorID = moduleID
		}
		if evidence.SourceType == "" {
			evidence.SourceType = "adapter_observation"
		}
		if evidence.ObservationType == "" {
			evidence.ObservationType = evidence.Kind
		}
	}
	result.Evidence, result.Assets, result.Findings, result.Relations = report.ApplyConfidencePolicy(result.Evidence, result.Assets, result.Findings, result.Relations)
	return result
}
