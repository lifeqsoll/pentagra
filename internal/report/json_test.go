package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestJSONRoundTripsStructuredReport(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].Content = "password: hunter2"
	input.Assets[0].Services[0].State = "open"
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	if strings.Contains(output.String(), "hunter2") || !strings.Contains(output.String(), "[REDACTED]") {
		t.Fatalf("JSON report leaked evidence secret: %s", output.String())
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if got.ID != input.ID || got.Scope.Engagement != input.Scope.Engagement || len(got.Assets) != 1 || len(got.Findings) != 1 {
		t.Fatalf("round-tripped report = %#v", got)
	}
	if got.Assets[0].Services[0].State != "open" {
		t.Fatalf("service state did not round-trip: %q", got.Assets[0].Services[0].State)
	}
	if got.Evidence[0].Content != "password: [REDACTED]" {
		t.Fatalf("round-tripped evidence content = %q", got.Evidence[0].Content)
	}
	if input.Evidence[0].Content != "password: hunter2" {
		t.Fatal("WriteJSON() mutated its input report")
	}
}

func TestJSONRoundTripsRelationVocabularyAndModuleExecutions(t *testing.T) {
	relationTypes := []RelationType{
		RelationExposes,
		RelationRuns,
		RelationConnectsTo,
		RelationResolvesTo,
		RelationHostedOn,
		RelationManagedBy,
		RelationDependsOn,
		RelationReverseProxiedBy,
		RelationTerminatesTLS,
	}
	wantRelationTypes := []string{
		"EXPOSES", "RUNS", "CONNECTS_TO", "RESOLVES_TO", "HOSTED_ON", "MANAGED_BY", "DEPENDS_ON", "REVERSE_PROXIED_BY", "TERMINATES_TLS",
	}
	for index, relationType := range relationTypes {
		if string(relationType) != wantRelationTypes[index] {
			t.Fatalf("relation vocabulary[%d] = %q, want %q", index, relationType, wantRelationTypes[index])
		}
	}
	report := sampleReport()
	report.Assets[0].Source = "nmap"
	report.Assets[0].Confidence = 0.95
	report.Assets[0].EvidenceIDs = []string{"evidence-1"}
	report.Findings[0].SourceTool = "nuclei"
	report.Findings[0].Rationale = "The scanner matched a known vulnerable configuration."
	report.Findings[0].EvidenceIDs = []string{"evidence-1"}
	for index, relationType := range relationTypes {
		report.Relations = append(report.Relations, Relation{
			ID: "relation-" + string(rune('1'+index)), FromID: "asset-1", ToID: "finding-1",
			Type: relationType, Source: "nmap", Confidence: 0.8, EvidenceIDs: []string{"evidence-1"},
		})
	}
	exitCode := 0
	report.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "network-inventory", ToolID: "nmap", Status: ExecutionCompleted,
		StartedAt: testTime(), CompletedAt: testTime().Add(time.Second), ExitCode: &exitCode,
	}}
	var output bytes.Buffer
	if err := WriteJSON(&output, report); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if len(got.Relations) != len(relationTypes) || len(got.ModuleExecutions) != 1 {
		t.Fatalf("JSON report relations/executions = %d/%d", len(got.Relations), len(got.ModuleExecutions))
	}
	for index, relationType := range relationTypes {
		if got.Relations[index].Type != relationType {
			t.Errorf("relation[%d].type = %q, want %q", index, got.Relations[index].Type, relationType)
		}
	}
	if got.Assets[0].Source != "nmap" || got.Findings[0].Rationale == "" || got.ModuleExecutions[0].Status != ExecutionCompleted {
		t.Fatalf("report lost entity provenance or execution status: %#v", got)
	}
}

func TestJSONRejectsInvalidRelationsAndMissingEvidenceReferences(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Report)
	}{
		{name: "unknown relation type", mutate: func(r *Report) {
			r.Relations = []Relation{{ID: "rel-1", FromID: "asset-1", ToID: "finding-1", Type: "INVENTED", Confidence: 0.5}}
		}},
		{name: "confidence out of range", mutate: func(r *Report) {
			r.Relations = []Relation{{ID: "rel-1", FromID: "asset-1", ToID: "finding-1", Type: RelationExposes, Confidence: 1.1}}
		}},
		{name: "unknown evidence reference", mutate: func(r *Report) {
			r.Findings[0].EvidenceIDs = []string{"missing-evidence"}
		}},
		{name: "unknown relation endpoint", mutate: func(r *Report) {
			r.Relations = []Relation{{ID: "rel-1", FromID: "missing-asset", ToID: "finding-1", Type: RelationExposes, EvidenceIDs: []string{"evidence-1"}}}
		}},
		{name: "unknown execution status", mutate: func(r *Report) {
			r.ModuleExecutions = []ModuleExecution{{ID: "execution-1", ModuleID: "http-analysis", Status: "invented", Reason: "must reject"}}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := sampleReport()
			test.mutate(&input)
			if err := WriteJSON(&bytes.Buffer{}, input); err == nil {
				t.Fatal("WriteJSON() accepted invalid relation or evidence reference")
			}
		})
	}
}

func TestJSONRejectsInvalidAssetConfidenceAndIncompleteExecution(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Report)
	}{
		{name: "asset confidence out of range", mutate: func(r *Report) { r.Assets[0].Confidence = 1.01 }},
		{name: "failed execution requires reason", mutate: func(r *Report) {
			r.ModuleExecutions = []ModuleExecution{{ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionFailedExit}}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := sampleReport()
			test.mutate(&input)
			if err := WriteJSON(&bytes.Buffer{}, input); err == nil {
				t.Fatal("WriteJSON() accepted invalid asset or execution data")
			}
		})
	}
}

func TestJSONAcceptsOutputLimitExecutionStatus(t *testing.T) {
	input := sampleReport()
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionFailedOutputLimit,
		Reason: "tool output exceeded the configured byte limit",
	}}
	if err := WriteJSON(&bytes.Buffer{}, input); err != nil {
		t.Fatalf("WriteJSON() rejected output-limit status: %v", err)
	}
}

func TestJSONAcceptsPartialAndConfigurationSkippedExecutionStatuses(t *testing.T) {
	for _, status := range []ExecutionStatus{ExecutionPartial, ExecutionSkippedConfiguration} {
		input := sampleReport()
		input.ModuleExecutions = []ModuleExecution{{
			ID: "execution-1", ModuleID: "postgres-inventory", Status: status,
			Reason: "catalog results are partial or explicit credentials are unavailable",
		}}
		if err := WriteJSON(&bytes.Buffer{}, input); err != nil {
			t.Errorf("WriteJSON() rejected status %q: %v", status, err)
		}
	}
}
