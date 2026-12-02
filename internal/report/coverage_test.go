package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSummarizeCoverageUsesCompletedRequiredChecks(t *testing.T) {
	cases := []struct {
		name   string
		checks []CheckResult
		want   CoverageState
	}{
		{name: "no declared checks is unknown", want: CoverageUnknown},
		{name: "all required complete is full", checks: []CheckResult{
			{ID: "required-a", Required: true, Status: CheckCompleted},
			{ID: "optional-a", Required: false, Status: CheckSkipped},
		}, want: CoverageFull},
		{name: "some required complete is partial", checks: []CheckResult{
			{ID: "required-a", Required: true, Status: CheckCompleted},
			{ID: "required-b", Required: true, Status: CheckTimedOut},
		}, want: CoveragePartial},
		{name: "no required result is none", checks: []CheckResult{
			{ID: "required-a", Required: true, Status: CheckCancelled},
		}, want: CoverageNone},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := SummarizeCoverage(test.checks).State; got != test.want {
				t.Fatalf("coverage state = %q, want %q", got, test.want)
			}
		})
	}
}

func TestCompletedCheckCanRepresentNoFindingsWithoutEvidence(t *testing.T) {
	input := sampleReport()
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionCompleted,
		Checks: []CheckResult{{
			ID: "http-head-root", Name: "HEAD /", ModuleID: "http-analysis", Required: true,
			Status: CheckCompleted,
		}},
	}}
	if err := input.validate(); err != nil {
		t.Fatalf("validate() rejected a completed no-findings check with unknown evidence/time: %v", err)
	}
}

func TestCheckResultOmitsUnknownTimes(t *testing.T) {
	encoded, err := json.Marshal(CheckResult{ID: "http-head-root", Name: "HEAD /", ModuleID: "http-analysis", Status: CheckPending})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "0001-01-01") {
		t.Fatalf("unknown check times became year 0001: %s", encoded)
	}
	if strings.Contains(string(encoded), "started_at") || strings.Contains(string(encoded), "finished_at") {
		t.Fatalf("unknown check times should be absent: %s", encoded)
	}
}

func TestValidateCheckResultsEnforcesIdentifiersTimesOutcomesAndEvidence(t *testing.T) {
	started := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	finished := started.Add(time.Second)
	valid := CheckResult{ID: "http-root", Name: "Root response", ModuleID: "http-analysis", Required: true, Status: CheckCompleted, StartedAt: &started, FinishedAt: &finished, EvidenceIDs: []string{"evidence-1"}}
	unknownEvidence := map[string]struct{}{}
	knownEvidence := map[string]struct{}{"evidence-1": {}}
	zero := time.Time{}
	cases := []struct {
		name        string
		checks      []CheckResult
		evidenceIDs map[string]struct{}
		wantError   bool
	}{
		{name: "valid completed check", checks: []CheckResult{valid}, evidenceIDs: knownEvidence},
		{name: "invalid identifier", checks: []CheckResult{{ID: "bad/id", Name: "Check", ModuleID: "http-analysis", Status: CheckCompleted}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "missing name", checks: []CheckResult{{ID: "http-root", ModuleID: "http-analysis", Status: CheckCompleted}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "wrong module", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "tls-audit", Status: CheckCompleted}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "duplicate IDs", checks: []CheckResult{valid, valid}, evidenceIDs: knownEvidence, wantError: true},
		{name: "invalid status", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: "success"}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "negative budget", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: CheckCompleted, ConfiguredBudgetMS: -1}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "zero timestamp", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: CheckRunning, StartedAt: &zero}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "reversed timestamps", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: CheckRunning, StartedAt: &finished, FinishedAt: &started}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "skip needs reason", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: CheckSkipped}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "unsupported needs reason", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: CheckNotSupported}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "failure needs code", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: CheckFailed}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "timeout needs code", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: CheckTimedOut}}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "unknown evidence is rejected", checks: []CheckResult{valid}, evidenceIDs: unknownEvidence, wantError: true},
		{name: "skip with reason", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: CheckSkipped, SkipReason: "excluded by fixture"}}, evidenceIDs: unknownEvidence},
		{name: "failure with code", checks: []CheckResult{{ID: "http-root", Name: "Check", ModuleID: "http-analysis", Status: CheckFailed, ErrorCode: "output_invalid"}}, evidenceIDs: unknownEvidence},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			err := validateCheckResults("module_executions[0].checks", "http-analysis", test.checks, test.evidenceIDs)
			if (err != nil) != test.wantError {
				t.Fatalf("validateCheckResults() error=%v, wantError=%t", err, test.wantError)
			}
		})
	}
}

func TestJSONReportKeepsExecutionOutcomeSeparateFromCoverage(t *testing.T) {
	input := sampleReport()
	input.ExecutionStatus = ExecutionCancelled
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionCancelled, Reason: "scan cancelled",
		Checks: []CheckResult{{ID: "http-head-root", Name: "HEAD /", ModuleID: "http-analysis", Required: true, Status: CheckCancelled, ErrorCode: "cancelled"}},
	}}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var saved Report
	if err := json.Unmarshal(output.Bytes(), &saved); err != nil {
		t.Fatalf("decode JSON report: %v", err)
	}
	if saved.ExecutionStatus != ExecutionCancelled || saved.Coverage == nil || saved.Coverage.State != CoverageNone || saved.Coverage.CancelledChecks != 1 {
		t.Fatalf("JSON report conflated outcome and coverage: status=%q coverage=%#v", saved.ExecutionStatus, saved.Coverage)
	}
}
