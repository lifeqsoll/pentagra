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

func TestCanonicalReportReplacesStaleGeneratedCoverageLimitation(t *testing.T) {
	input := Report{GeneratedAt: testTime(), Limitations: []string{
		"An upstream service was outside scope.", CoverageLimitation(CoveragePartial), CoverageLimitation(CoverageFull), CoverageLimitation(CoverageFull),
	}, ModuleExecutions: []ModuleExecution{{Checks: []CheckResult{
		{ID: "required", Required: true, Status: CheckCompleted},
		{ID: "optional", Status: CheckNotSupported},
	}}}}
	got := CanonicalizeReport(input)
	if got.Coverage.State != CoverageFull || got.Coverage.NotSupportedChecks != 1 || len(got.Limitations) != 2 ||
		got.Limitations[0] != input.Limitations[0] || got.Limitations[1] != CoverageLimitation(CoverageFull) {
		t.Fatalf("canonical report retained stale or duplicate coverage text: %#v, %#v", got.Coverage, got.Limitations)
	}
	if !strings.Contains(got.Limitations[1], "Optional checks may remain incomplete") {
		t.Fatalf("full coverage wording does not distinguish optional checks: %q", got.Limitations[1])
	}
}

func TestCanonicalWritersExposeUnknownCoverageWhenNoChecksAreDeclared(t *testing.T) {
	for _, test := range []struct {
		name       string
		executions []ModuleExecution
	}{
		{name: "execution without declared checks", executions: []ModuleExecution{{ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionCompleted}}},
		{name: "legacy report without execution metadata"},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := sampleReport()
			input.ModuleExecutions = test.executions
			var jsonOutput bytes.Buffer
			if err := WriteJSON(&jsonOutput, input); err != nil {
				t.Fatalf("WriteJSON(): %v", err)
			}
			var saved Report
			if err := json.Unmarshal(jsonOutput.Bytes(), &saved); err != nil {
				t.Fatalf("decode JSON report: %v", err)
			}
			if saved.Coverage == nil || saved.Coverage.State != CoverageUnknown || saved.Coverage.TotalChecks != 0 {
				t.Fatalf("canonical JSON coverage = %#v, want explicit unknown with no checks", saved.Coverage)
			}
			if len(saved.ModuleExecutions) == 1 && (saved.ModuleExecutions[0].Coverage == nil || saved.ModuleExecutions[0].Coverage.State != CoverageUnknown) {
				t.Fatalf("module coverage = %#v, want explicit unknown with no declared checks", saved.ModuleExecutions)
			}
			var markdownOutput bytes.Buffer
			if err := WriteMarkdown(&markdownOutput, input); err != nil {
				t.Fatalf("WriteMarkdown(): %v", err)
			}
			if !bytes.Contains(markdownOutput.Bytes(), []byte("Overall check coverage: **unknown**")) {
				t.Fatalf("Markdown did not disclose unknown coverage: %s", markdownOutput.String())
			}
		})
	}
}

func TestCanonicalWritersDeriveAllKnownCoverageFromCheckOutcomes(t *testing.T) {
	fixtures := []struct {
		name      string
		status    ExecutionStatus
		reason    string
		checks    []CheckResult
		wantState CoverageState
	}{
		{
			name: "full with optional check skipped", status: ExecutionCompleted,
			checks: []CheckResult{
				{ID: "http-root", Name: "Required root check", ModuleID: "http-analysis", Required: true, Status: CheckCompleted},
				{ID: "http-optional", Name: "Optional check", ModuleID: "http-analysis", Status: CheckSkipped, SkipReason: "not enabled by fixture"},
			}, wantState: CoverageFull,
		},
		{
			name: "partial after timeout", status: ExecutionPartial, reason: "one required check timed out",
			checks: []CheckResult{
				{ID: "http-root", Name: "Required root check", ModuleID: "http-analysis", Required: true, Status: CheckCompleted},
				{ID: "http-health", Name: "Required health check", ModuleID: "http-analysis", Required: true, Status: CheckTimedOut, ErrorCode: "deadline_exceeded"},
			}, wantState: CoveragePartial,
		},
		{
			name: "none after cancellation", status: ExecutionCancelled, reason: "cancelled before any required check completed",
			checks: []CheckResult{
				{ID: "http-root", Name: "Required root check", ModuleID: "http-analysis", Required: true, Status: CheckCancelled, ErrorCode: "cancelled"},
			}, wantState: CoverageNone,
		},
		{
			name: "failed parse with no completed checks", status: ExecutionFailedParse, reason: "adapter output could not be parsed",
			checks: []CheckResult{
				{ID: "http-root", Name: "Required root check", ModuleID: "http-analysis", Required: true, Status: CheckFailed, ErrorCode: string(ErrorOutputInvalid), ErrorMessage: "fixture output was malformed"},
			}, wantState: CoverageNone,
		},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			input := sampleReport()
			input.ExecutionStatus = fixture.status
			input.Coverage = &CoverageSummary{State: CoverageFull, TotalChecks: 1, RequiredChecks: 1, CompletedRequiredChecks: 1}
			input.ModuleExecutions = []ModuleExecution{{
				ID: "execution-http", ModuleID: "http-analysis", Status: fixture.status, Reason: fixture.reason, Checks: fixture.checks,
			}}
			var jsonOutput bytes.Buffer
			if err := WriteJSON(&jsonOutput, input); err != nil {
				t.Fatalf("WriteJSON(): %v", err)
			}
			var saved Report
			if err := json.Unmarshal(jsonOutput.Bytes(), &saved); err != nil {
				t.Fatalf("decode JSON report: %v", err)
			}
			if saved.Coverage == nil || saved.Coverage.State != fixture.wantState || len(saved.ModuleExecutions) != 1 || saved.ModuleExecutions[0].Coverage == nil || saved.ModuleExecutions[0].Coverage.State != fixture.wantState {
				t.Fatalf("JSON coverage disagrees with check outcomes: report=%#v modules=%#v want=%q", saved.Coverage, saved.ModuleExecutions, fixture.wantState)
			}
			if !strings.Contains(strings.Join(saved.Limitations, "\n"), CoverageLimitation(fixture.wantState)) {
				t.Fatalf("JSON limitations do not describe %s coverage: %#v", fixture.wantState, saved.Limitations)
			}
			var markdownOutput bytes.Buffer
			if err := WriteMarkdown(&markdownOutput, input); err != nil {
				t.Fatalf("WriteMarkdown(): %v", err)
			}
			if !bytes.Contains(markdownOutput.Bytes(), []byte("Overall check coverage: **"+string(fixture.wantState)+"**")) {
				t.Fatalf("Markdown coverage did not match check outcomes: %s", markdownOutput.String())
			}
			if !strings.Contains(markdownOutput.String(), escapeMarkdown(CoverageLimitation(fixture.wantState))) {
				t.Fatalf("Markdown limitations do not describe %s coverage: %s", fixture.wantState, markdownOutput.String())
			}
			for _, check := range fixture.checks {
				if !bytes.Contains(markdownOutput.Bytes(), []byte(escapeMarkdown(check.ID))) {
					t.Errorf("Markdown hid %s check %q", check.Status, check.ID)
				}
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
