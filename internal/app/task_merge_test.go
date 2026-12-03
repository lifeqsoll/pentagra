package app

import (
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
)

func TestMergeTaskResultsRetainsUniquePriorObservationsAndLatestOutcome(t *testing.T) {
	previous := scanner.TaskResult{
		TaskID: "task-1", ModuleID: "dns-inventory", Status: report.ExecutionPartial,
		Evidence:  []report.Evidence{{ID: "evidence-1", Kind: "dns", Content: "old"}},
		Assets:    []report.Asset{{ID: "asset-1", Type: "host", Name: "localhost", EvidenceIDs: []string{"evidence-1"}}},
		Findings:  []report.Finding{{ID: "finding-1", Title: "Fixture issue", Severity: "low", EvidenceID: "evidence-1", EvidenceIDs: []string{"evidence-1"}}},
		Relations: []report.Relation{{ID: "relation-1", FromID: "asset-1", ToID: "finding-1", Type: report.RelationFoundBy, EvidenceIDs: []string{"evidence-1"}}},
		Checks:    []report.CheckResult{{ID: "check-1", Status: report.CheckTimedOut}},
	}
	current := scanner.TaskResult{
		TaskID: "task-1", ModuleID: "dns-inventory", Status: report.ExecutionCompleted,
		Evidence:  []report.Evidence{{ID: "evidence-2", Kind: "dns", Content: "new"}},
		Assets:    []report.Asset{{ID: "asset-1", Type: "host", Name: "localhost", EvidenceIDs: []string{"evidence-2"}}},
		Findings:  []report.Finding{{ID: "finding-1", Title: "Fixture issue", Severity: "low", EvidenceID: "evidence-2", EvidenceIDs: []string{"evidence-2"}}},
		Relations: []report.Relation{{ID: "relation-1", FromID: "asset-1", ToID: "finding-1", Type: report.RelationFoundBy, EvidenceIDs: []string{"evidence-2"}}},
		Checks:    []report.CheckResult{{ID: "check-1", Status: report.CheckCompleted}},
	}
	got := mergeTaskResults(previous, current)
	if got.Status != report.ExecutionCompleted || len(got.Checks) != 1 || got.Checks[0].Status != report.CheckCompleted {
		t.Fatalf("latest execution outcome was not retained: %#v", got)
	}
	if len(got.Evidence) != 2 || got.Evidence[0].Content != "old" || got.Evidence[1].Content != "new" {
		t.Fatalf("prior/current evidence were not merged: %#v", got.Evidence)
	}
	if len(got.Assets) != 1 || len(got.Assets[0].EvidenceIDs) != 2 {
		t.Fatalf("asset evidence links were not merged without duplicating the asset: %#v", got.Assets)
	}
	if len(got.Findings) != 1 || len(got.Findings[0].EvidenceIDs) != 2 || len(got.Relations) != 1 || len(got.Relations[0].EvidenceIDs) != 2 {
		t.Fatalf("finding or relation evidence links were not merged: findings=%#v relations=%#v", got.Findings, got.Relations)
	}
}

func TestMergeTaskResultsRetainsTimingWhenReusingPriorProcessOutcome(t *testing.T) {
	previous := scanner.TaskResult{
		TaskID: "task-process", ModuleID: "nmap", Status: report.ExecutionPartial,
		ParsingDuration: 125 * time.Microsecond, NormalizationDuration: 250 * time.Microsecond,
		ProcessExecutions: []report.ProcessExecution{{ToolID: "nmap", Status: report.ExecutionPartial, TerminationReason: "partial result"}},
	}
	current := scanner.TaskResult{TaskID: "task-process", ModuleID: "nmap", Status: report.ExecutionCompleted}
	got := mergeTaskResults(previous, current)
	if len(got.ProcessExecutions) != 1 || got.ParsingDuration != previous.ParsingDuration || got.NormalizationDuration != previous.NormalizationDuration {
		t.Fatalf("reused process outcome lost its phase timings: %#v", got)
	}
}

func TestMergeTaskResultsDropsPriorObservationsWhenCurrentScopeDenies(t *testing.T) {
	previous := scanner.TaskResult{TaskID: "task-1", ModuleID: "dns-inventory", Status: report.ExecutionCompleted, Evidence: []report.Evidence{{ID: "evidence-1", Kind: "dns"}}}
	current := scanner.TaskResult{TaskID: "task-1", ModuleID: "dns-inventory", Status: report.ExecutionDeniedScope, Reason: "outside current scope"}
	got := mergeTaskResults(previous, current)
	if got.Status != report.ExecutionDeniedScope || len(got.Evidence) != 0 {
		t.Fatalf("prior-scope evidence survived a current scope denial: %#v", got)
	}
}

func TestMergeTaskResultsPreservesConflictingEvidenceWithReusedID(t *testing.T) {
	previous := scanner.TaskResult{
		TaskID: "task-conflict", ModuleID: "dns-inventory", Status: report.ExecutionPartial,
		Evidence: []report.Evidence{{ID: "reused-evidence", Kind: "dns", ObservedValue: "192.0.2.1", Summary: "old observation"}},
		Assets:   []report.Asset{{ID: "asset-conflict", Type: "ip", Address: "192.0.2.1", EvidenceIDs: []string{"reused-evidence"}}},
	}
	current := scanner.TaskResult{
		TaskID: "task-conflict", ModuleID: "dns-inventory", Status: report.ExecutionCompleted,
		Evidence: []report.Evidence{{ID: "reused-evidence", Kind: "dns", ObservedValue: "192.0.2.2", Summary: "new conflicting observation"}},
		Assets:   []report.Asset{{ID: "asset-conflict", Type: "ip", Address: "192.0.2.2", EvidenceIDs: []string{"reused-evidence"}}},
	}
	got := mergeTaskResults(previous, current)
	if len(got.Evidence) != 2 || got.Evidence[0].ID == got.Evidence[1].ID || got.Evidence[0].ObservedValue != "192.0.2.1" || got.Evidence[1].ObservedValue != "192.0.2.2" {
		t.Fatalf("conflicting observations were not retained distinctly: %#v", got.Evidence)
	}
	if len(got.Assets) != 1 || len(got.Assets[0].EvidenceIDs) != 2 || got.Assets[0].EvidenceIDs[1] != got.Evidence[1].ID {
		t.Fatalf("conflicting evidence reference was not remapped: %#v", got.Assets)
	}
}

func TestMergeTaskResultsDeduplicatesFindingsBySemanticIdentity(t *testing.T) {
	previous := scanner.TaskResult{Findings: []report.Finding{{
		ID: "source-finding-old", Title: "Weak TLS Policy", Category: "web", Severity: "medium",
		Asset: "asset-web-1", EvidenceID: "evidence-old", EvidenceIDs: []string{"evidence-old"},
		FirstSeen: "2026-01-01T00:00:00Z", LastSeen: "2026-01-01T00:00:00Z",
	}}, Relations: []report.Relation{{ID: "relation-old", FromID: "asset-web-1", ToID: "source-finding-old", Type: report.RelationFoundBy, EvidenceIDs: []string{"evidence-old"}}}}
	current := scanner.TaskResult{Findings: []report.Finding{{
		ID: "source-finding-new", Title: " weak   tls policy ", Category: "WEB", Severity: "high",
		Asset: "asset-web-1", EvidenceID: "evidence-new", EvidenceIDs: []string{"evidence-new"},
		FirstSeen: "2026-01-02T00:00:00Z", LastSeen: "2026-01-03T00:00:00Z",
	}}, Relations: []report.Relation{{ID: "relation-new", FromID: "asset-web-1", ToID: "source-finding-new", Type: report.RelationFoundBy, EvidenceIDs: []string{"evidence-new"}}}}

	got := mergeTaskResults(previous, current)
	if len(got.Findings) != 1 {
		t.Fatalf("semantically identical findings were not deduplicated: %#v", got.Findings)
	}
	finding := got.Findings[0]
	if finding.ID != "source-finding-old" || len(finding.EvidenceIDs) != 2 || finding.FirstSeen != "2026-01-01T00:00:00Z" || finding.LastSeen != "2026-01-03T00:00:00Z" {
		t.Fatalf("repeat detection did not preserve identity, evidence, or seen timestamps: %#v", finding)
	}
	if len(got.Relations) != 1 || got.Relations[0].ToID != "source-finding-old" || len(got.Relations[0].EvidenceIDs) != 2 {
		t.Fatalf("repeat detection left duplicate or stale finding relationships: %#v", got.Relations)
	}
}

func TestMergeTaskResultsKeepsDistinctFindingsForSameAsset(t *testing.T) {
	previous := scanner.TaskResult{Findings: []report.Finding{{
		ID: "reused-finding-id", Title: "Known dependency issue", Category: "dependency", Severity: "high", Asset: "asset-1", CVE: "CVE-2024-1000",
	}}}
	current := scanner.TaskResult{Findings: []report.Finding{{
		ID: "reused-finding-id", Title: "Known dependency issue", Category: "dependency", Severity: "high", Asset: "asset-1", CVE: "CVE-2024-2000",
	}}}

	got := mergeTaskResults(previous, current)
	if len(got.Findings) != 2 {
		t.Fatalf("distinct confirmed observations were collapsed: %#v", got.Findings)
	}
}
