package report

import (
	"fmt"
	"strings"
	"time"
)

type CheckStatus string

const (
	CheckPending      CheckStatus = "pending"
	CheckRunning      CheckStatus = "running"
	CheckCompleted    CheckStatus = "completed"
	CheckFailed       CheckStatus = "failed"
	CheckSkipped      CheckStatus = "skipped"
	CheckTimedOut     CheckStatus = "timed_out"
	CheckCancelled    CheckStatus = "cancelled"
	CheckNotSupported CheckStatus = "not_supported"
)

type CoverageState string

const (
	CoverageFull    CoverageState = "full"
	CoveragePartial CoverageState = "partial"
	CoverageNone    CoverageState = "none"
	CoverageUnknown CoverageState = "unknown"
)

// CheckResult records an individual declared check independently from its
// containing module's execution status.
type CheckResult struct {
	ID                 string      `json:"id"`
	Name               string      `json:"name"`
	ModuleID           string      `json:"module_id"`
	Required           bool        `json:"required"`
	ConfiguredBudgetMS int64       `json:"configured_budget_ms,omitempty"`
	Status             CheckStatus `json:"status"`
	StartedAt          *time.Time  `json:"started_at,omitempty"`
	FinishedAt         *time.Time  `json:"finished_at,omitempty"`
	EvidenceIDs        []string    `json:"evidence_ids,omitempty"`
	ErrorCode          string      `json:"error_code,omitempty"`
	ErrorMessage       string      `json:"error_message,omitempty"`
	SkipReason         string      `json:"skip_reason,omitempty"`
}

// CoverageSummary is derived from CheckResult values. A zero value is accepted
// for legacy reports and normalized to unknown by report sanitization.
type CoverageSummary struct {
	State                   CoverageState `json:"state"`
	TotalChecks             int           `json:"total_checks"`
	RequiredChecks          int           `json:"required_checks"`
	CompletedChecks         int           `json:"completed_checks"`
	CompletedRequiredChecks int           `json:"completed_required_checks"`
	FailedChecks            int           `json:"failed_checks"`
	TimedOutChecks          int           `json:"timed_out_checks"`
	CancelledChecks         int           `json:"cancelled_checks"`
	SkippedChecks           int           `json:"skipped_checks"`
	NotSupportedChecks      int           `json:"not_supported_checks"`
	PendingChecks           int           `json:"pending_checks"`
	EvidenceCount           int           `json:"evidence_count"`
}

// SummarizeCoverage derives coverage from completed required checks. Optional
// skipped checks remain visible in counts but do not reduce required coverage.
func SummarizeCoverage(checks []CheckResult) CoverageSummary {
	summary := CoverageSummary{State: CoverageUnknown, TotalChecks: len(checks)}
	if len(checks) == 0 {
		return summary
	}
	evidenceIDs := make(map[string]struct{})
	for _, check := range checks {
		if check.Required {
			summary.RequiredChecks++
		}
		for _, id := range check.EvidenceIDs {
			if strings.TrimSpace(id) != "" {
				evidenceIDs[id] = struct{}{}
			}
		}
		switch check.Status {
		case CheckCompleted:
			summary.CompletedChecks++
			if check.Required {
				summary.CompletedRequiredChecks++
			}
		case CheckFailed:
			summary.FailedChecks++
		case CheckTimedOut:
			summary.TimedOutChecks++
		case CheckCancelled:
			summary.CancelledChecks++
		case CheckSkipped:
			summary.SkippedChecks++
		case CheckNotSupported:
			summary.NotSupportedChecks++
		case CheckPending, CheckRunning:
			summary.PendingChecks++
		}
	}
	summary.EvidenceCount = len(evidenceIDs)
	if summary.RequiredChecks > 0 {
		switch {
		case summary.CompletedRequiredChecks == summary.RequiredChecks:
			summary.State = CoverageFull
		case summary.CompletedRequiredChecks > 0:
			summary.State = CoveragePartial
		default:
			summary.State = CoverageNone
		}
		return summary
	}
	switch {
	case summary.CompletedChecks == summary.TotalChecks:
		summary.State = CoverageFull
	case summary.CompletedChecks > 0:
		summary.State = CoveragePartial
	default:
		summary.State = CoverageNone
	}
	return summary
}

// AggregateCoverage derives one report-level summary. It returns an explicit
// unknown state when legacy or current executions declare no check plan.
func AggregateCoverage(executions []ModuleExecution) *CoverageSummary {
	var checks []CheckResult
	for _, execution := range executions {
		checks = append(checks, execution.Checks...)
	}
	if len(checks) == 0 {
		unknown := SummarizeCoverage(nil)
		return &unknown
	}
	summary := SummarizeCoverage(checks)
	return &summary
}

// CoverageLimitation describes the limits implied by the canonical coverage
// state without turning an absence of findings into a security conclusion.
func CoverageLimitation(state CoverageState) string {
	switch state {
	case CoverageFull:
		return "Full coverage applies to the required checks, or to all declared checks when none are required. Optional checks may remain incomplete. This does not establish system-wide security."
	case CoveragePartial:
		return "Coverage is partial; absence of findings does not establish that no issues exist."
	case CoverageNone:
		return "No required checks completed; absence of findings does not establish that no issues exist."
	default:
		return "Per-check coverage is unknown; absence of findings does not establish that no issues exist."
	}
}

func validCheckStatus(status CheckStatus) bool {
	switch status {
	case CheckPending, CheckRunning, CheckCompleted, CheckFailed, CheckSkipped, CheckTimedOut, CheckCancelled, CheckNotSupported:
		return true
	default:
		return false
	}
}

func validateCoverageSummary(path string, summary *CoverageSummary) error {
	if summary == nil {
		return nil
	}
	if summary.State != CoverageFull && summary.State != CoveragePartial && summary.State != CoverageNone && summary.State != CoverageUnknown {
		return fmt.Errorf("%s.state is invalid", path)
	}
	counts := []int{summary.TotalChecks, summary.RequiredChecks, summary.CompletedChecks, summary.CompletedRequiredChecks,
		summary.FailedChecks, summary.TimedOutChecks, summary.CancelledChecks, summary.SkippedChecks,
		summary.NotSupportedChecks, summary.PendingChecks, summary.EvidenceCount}
	for _, count := range counts {
		if count < 0 {
			return fmt.Errorf("%s counts cannot be negative", path)
		}
	}
	if summary.RequiredChecks > summary.TotalChecks || summary.CompletedChecks > summary.TotalChecks ||
		summary.CompletedRequiredChecks > summary.RequiredChecks || summary.EvidenceCount > 1<<20 {
		return fmt.Errorf("%s counts are inconsistent", path)
	}
	return nil
}

func validateCheckResults(path, moduleID string, checks []CheckResult, evidenceIDs map[string]struct{}) error {
	seen := make(map[string]struct{}, len(checks))
	for index, check := range checks {
		checkPath := fmt.Sprintf("%s[%d]", path, index)
		if !toolIDPattern.MatchString(check.ID) || strings.TrimSpace(check.Name) == "" || check.ModuleID != moduleID {
			return fmt.Errorf("%s requires a stable ID, name, and matching module ID", checkPath)
		}
		if _, exists := seen[check.ID]; exists {
			return fmt.Errorf("%s.id is duplicated", checkPath)
		}
		seen[check.ID] = struct{}{}
		if !validCheckStatus(check.Status) {
			return fmt.Errorf("%s.status is invalid", checkPath)
		}
		if check.ConfiguredBudgetMS < 0 {
			return fmt.Errorf("%s.configured_budget_ms cannot be negative", checkPath)
		}
		if check.StartedAt != nil && check.StartedAt.IsZero() || check.FinishedAt != nil && check.FinishedAt.IsZero() {
			return fmt.Errorf("%s timestamps cannot be zero", checkPath)
		}
		if check.StartedAt != nil && check.FinishedAt != nil && check.FinishedAt.Before(*check.StartedAt) {
			return fmt.Errorf("%s.finished_at cannot precede started_at", checkPath)
		}
		// A completed check can legitimately confirm that no findings were
		// produced. Evidence references and timestamps remain optional when the
		// adapter does not retain them.
		if (check.Status == CheckSkipped || check.Status == CheckNotSupported) && strings.TrimSpace(check.SkipReason) == "" {
			return fmt.Errorf("%s requires skip_reason for status %q", checkPath, check.Status)
		}
		if (check.Status == CheckFailed || check.Status == CheckTimedOut || check.Status == CheckCancelled) && strings.TrimSpace(check.ErrorCode) == "" {
			return fmt.Errorf("%s requires error_code for status %q", checkPath, check.Status)
		}
		if err := validateEvidenceReferences(checkPath+".evidence_ids", check.EvidenceIDs, evidenceIDs, false); err != nil {
			return err
		}
	}
	return nil
}
