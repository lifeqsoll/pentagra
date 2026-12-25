package app

import (
	"strings"
	"testing"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/storage"
)

func TestDecodeStoredTaskResultRejectsCorruptCheckpointMetadata(t *testing.T) {
	expected := scanner.Task{ID: "task-1", ModuleID: "dns-inventory"}
	tests := []struct {
		name   string
		status string
		result string
	}{
		{name: "malformed JSON", status: "completed", result: `{"task_id":`},
		{name: "null result", status: "completed", result: `null`},
		{name: "wrong task ID", status: "completed", result: `{"task_id":"other","module_id":"dns-inventory","status":"completed"}`},
		{name: "wrong module", status: "completed", result: `{"task_id":"task-1","module_id":"http-analysis","status":"completed"}`},
		{name: "wrong status", status: "completed", result: `{"task_id":"task-1","module_id":"dns-inventory","status":"failed_exit"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stored := storage.StoredScanTask{TaskRecord: storage.TaskRecord{
				ID: "task-1", ModuleID: "dns-inventory", Status: test.status, ResultJSON: []byte(test.result),
			}}
			_, _, err := decodeStoredTaskResult(stored, expected)
			if err == nil {
				t.Fatal("corrupt checkpoint was accepted")
			}
		})
	}
}

func TestDecodeStoredTaskResultAllowsMissingLegacyResult(t *testing.T) {
	stored := storage.StoredScanTask{TaskRecord: storage.TaskRecord{ID: "task-1", ModuleID: "dns-inventory", Status: "completed"}}
	result, available, err := decodeStoredTaskResult(stored, scanner.Task{ID: "task-1", ModuleID: "dns-inventory"})
	if err != nil || available || result.TaskID != "" {
		t.Fatalf("missing legacy result = %#v, available=%t, error=%v", result, available, err)
	}
}

func TestReportValidationRejectsDanglingReferencesInResumeCheckpoint(t *testing.T) {
	checkpoint := scanner.TaskResult{
		TaskID: "task-1", ModuleID: "dns-inventory", Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "asset-1", Type: "host", EvidenceIDs: []string{"missing-evidence"}}},
	}
	input := buildScanReport("scan-checkpoint", "dns-server", scanner.Plan{
		Tasks: []scanner.Task{{ID: "task-1", ModuleID: "dns-inventory"}},
	}, map[string]scanner.TaskResult{"task-1": checkpoint})
	err := input.Validate()
	if err == nil || !strings.Contains(err.Error(), "unknown evidence") {
		t.Fatalf("corrupt checkpoint graph validation = %v", err)
	}
}

func TestMayReuseTaskCheckpointRequiresCompatibleConfigAndCurrentAuthorization(t *testing.T) {
	for _, test := range []struct {
		name                   string
		compatible, authorized bool
		want                   bool
	}{
		{name: "matching configuration and scope", compatible: true, authorized: true, want: true},
		{name: "configuration changed", authorized: true},
		{name: "current scope denies", compatible: true},
		{name: "both changed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := mayReuseTaskCheckpoint(test.compatible, test.authorized)
			if got != test.want {
				t.Fatalf("mayReuseTaskCheckpoint() = %t; want %t", got, test.want)
			}
		})
	}
}

func TestCheckpointConfigurationCompatibilityUsesSavedReportForLegacyPlan(t *testing.T) {
	current := scanner.Plan{
		ProfileID: "dns-server", ScopeReference: "sha256:current-scope",
		ModuleVersions: map[string]string{"dns-inventory": "0.1.0"},
		Tasks:          []scanner.Task{{ID: "task-1", ModuleID: "dns-inventory", ModuleVersion: "0.1.0"}},
	}
	legacy := current
	legacy.ModuleVersions = nil
	legacy.Tasks = []scanner.Task{{ID: "task-1", ModuleID: "dns-inventory"}}
	saved := report.Report{Reproducibility: report.Reproducibility{ConfigurationDigest: scanConfigurationDigest(current)}}
	if !checkpointConfigurationCompatible(legacy, current, &saved) {
		t.Fatal("saved report digest did not preserve compatibility for a legacy plan missing derived module versions")
	}
	changed := current
	changed.Ports = []int{443}
	if checkpointConfigurationCompatible(legacy, changed, &saved) {
		t.Fatal("changed effective plan reused the saved report digest")
	}
	if checkpointConfigurationCompatible(legacy, current, nil) {
		t.Fatal("legacy plan without a saved digest was treated as compatible despite missing metadata")
	}
}

func TestCheckpointConfigurationIgnoresPerRunPOSTConsentChange(t *testing.T) {
	base := scanner.Plan{
		ProfileID: "web-application", ScopeReference: "sha256:scope",
		Tasks: []scanner.Task{{ID: "task-1", ModuleID: "http-analysis", ModuleVersion: "1.0.0"}},
	}
	confirmed := base
	confirmed.PostConsentGranted = true
	if scanConfigurationDigest(base) != scanConfigurationDigest(confirmed) {
		t.Fatal("changing per-run POST consent invalidated unrelated completed task checkpoints")
	}
}

func TestCheckpointSchemaCompatibilityRequiresCurrentSchemaEvidence(t *testing.T) {
	current := report.Report{ToolVersions: map[string]string{"report_schema": report.ReportSchemaVersion}}
	previous := report.Report{ToolVersions: map[string]string{"report_schema": "1"}}
	unknown := report.Report{ToolVersions: map[string]string{"report_schema": "unknown"}}
	for _, test := range []struct {
		name    string
		attempt string
		report  *report.Report
		want    bool
	}{
		{name: "current attempt and report", attempt: report.ReportSchemaVersion, report: &current, want: true},
		{name: "legacy attempt with current report", attempt: "legacy", report: &current, want: true},
		{name: "unknown attempt with current report", attempt: "unknown", report: &current, want: true},
		{name: "old attempt schema", attempt: "1", report: &current},
		{name: "old report schema", attempt: report.ReportSchemaVersion, report: &previous},
		{name: "no schema evidence", attempt: "legacy", report: nil},
		{name: "unknown report schema", attempt: "legacy", report: &unknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := checkpointSchemaCompatible(test.attempt, test.report); got != test.want {
				t.Fatalf("checkpointSchemaCompatible(%q, %#v) = %t; want %t", test.attempt, test.report, got, test.want)
			}
		})
	}
}

func TestBuildScanReportCarriesResumeWarnings(t *testing.T) {
	warning := "Saved observations were not reused after a configuration change."
	result := buildScanReport("scan-warning", "dns-server", scanner.Plan{Warnings: []string{warning}}, nil)
	if len(result.Warnings) != 1 || result.Warnings[0] != warning {
		t.Fatalf("scan report warnings = %#v", result.Warnings)
	}
}
