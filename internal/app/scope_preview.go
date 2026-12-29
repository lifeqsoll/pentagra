package app

import (
	"io"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
)

func writeScanScopePreview(out io.Writer, plan scanner.Plan, safeScope string, runBudget time.Duration) error {
	plan.ScopeReference = scopeReference(safeScope)
	if plan.ScopeRestrictions != nil {
		plan.ScopeRestrictions = cloneScopeRestrictions(plan.ScopeRestrictions)
		plan.ScopeRestrictions.PostConsent = plan.PostConsentGranted
	}
	return writeJSON(out, struct {
		scanner.Plan
		ScopePreview          *report.ScopeGrants `json:"scope_preview"`
		RunBudget             time.Duration       `json:"run_budget_ns,omitempty"`
		AdaptiveWorkUnplanned bool                `json:"adaptive_work_unplanned,omitempty"`
	}{
		Plan: plan, ScopePreview: plan.ScopeGrants, RunBudget: runBudget,
		AdaptiveWorkUnplanned: plan.ProfileID == "blackbox-full",
	})
}
