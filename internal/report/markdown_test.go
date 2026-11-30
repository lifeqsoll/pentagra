package report

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestMarkdownIncludesRequiredSections(t *testing.T) {
	var output bytes.Buffer
	if err := WriteMarkdown(&output, sampleReport()); err != nil {
		t.Fatalf("WriteMarkdown() error = %v", err)
	}
	for _, section := range []string{
		"Executive Summary", "Audit Scope", "Methodology", "Infrastructure Overview", "Asset Inventory",
		"Network Findings", "Web Findings", "API Findings", "Proxy / VPN Findings", "Database Findings",
		"PostgreSQL Findings", "Identity Findings", "Configuration Findings", "Vulnerability Assessment",
		"Risk Classification", "Evidence", "Recommendations", "Remediation Roadmap", "Retest Results",
		"Tool Versions", "Appendix",
	} {
		if !strings.Contains(output.String(), "## "+section) {
			t.Errorf("Markdown report is missing section %q", section)
		}
	}
}

func TestMarkdownEscapesEvidence(t *testing.T) {
	report := sampleReport()
	report.Evidence[0].Content = `<script>alert(1)</script> **bold** password: hunter2`
	var output bytes.Buffer
	if err := WriteMarkdown(&output, report); err != nil {
		t.Fatalf("WriteMarkdown() error = %v", err)
	}
	got := output.String()
	if strings.Contains(got, "<script>") || strings.Contains(got, "**bold**") || strings.Contains(got, "hunter2") {
		t.Fatalf("Markdown report contains unescaped or secret evidence: %q", got)
	}
	if !strings.Contains(got, "&lt;script&gt;") || !strings.Contains(got, `\*\*bold\*\*`) {
		t.Fatalf("Markdown report did not escape evidence: %q", got)
	}
}

func TestMarkdownShowsProvenanceRelationsAndModuleFailures(t *testing.T) {
	input := sampleReport()
	input.Assets[0].Services[0].State = "open"
	input.Relations = []Relation{{
		ID: "relation-1", FromID: "asset-1", ToID: "finding-1", Type: RelationExposes,
		Source: "nmap", Confidence: 0.9, EvidenceIDs: []string{"evidence-1"},
	}}
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "network-inventory", ToolID: "nmap", Status: ExecutionFailedExit,
		Reason: "nmap returned exit code 2", StartedAt: testTime(), CompletedAt: testTime().Add(time.Second),
	}}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown() error = %v", err)
	}
	got := output.String()
	for _, value := range []string{"## Module Execution", "## Relationships", "nmap", "failed\\_exit", "exit code 2", "The response omitted a security header", "relation\\-1", "443/tcp open https"} {
		if !strings.Contains(got, value) {
			t.Errorf("Markdown report omitted %q: %s", value, got)
		}
	}
}

func TestEmptyReportContainsNoFabricatedFinding(t *testing.T) {
	var output bytes.Buffer
	report := Report{GeneratedAt: sampleReport().GeneratedAt}
	if err := WriteMarkdown(&output, report); err != nil {
		t.Fatalf("WriteMarkdown() error = %v", err)
	}
	if !strings.Contains(output.String(), "No findings recorded.") {
		t.Fatalf("empty report does not say findings are absent: %q", output.String())
	}
	if len(report.Findings) != 0 || strings.Contains(output.String(), "Finding-") {
		t.Fatalf("empty report contains a fabricated finding: %#v", report.Findings)
	}
}

func sampleReport() Report {
	return Report{
		ID:                 "scan-2026-11-30-1",
		Title:              "Authorized web audit",
		Summary:            "One HTTPS endpoint was inventoried.",
		GeneratedAt:        testTime(),
		Scope:              AuditScope{Engagement: "lab", Targets: []string{"example.org"}},
		Methodology:        []string{"Passive DNS", "TLS handshake authorized on port 443"},
		Assets:             []Asset{{ID: "asset-1", Type: "website", Name: "Example", Address: "example.org", Source: "http-analysis", Confidence: 0.9, EvidenceIDs: []string{"evidence-1"}, Services: []Service{{Port: 443, Protocol: "tcp", Name: "https"}}}},
		Findings:           []Finding{{ID: "finding-1", Title: "Missing header", Category: "web", Severity: "low", Asset: "example.org", SourceTool: "http-analysis", Rationale: "The response omitted a security header.", EvidenceID: "evidence-1", EvidenceIDs: []string{"evidence-1"}, Confidence: 0.9, Status: "open"}},
		Evidence:           []Evidence{{ID: "evidence-1", Kind: "http-metadata", SourceTool: "penta", Content: "server: example", Summary: "HTTP response headers", CollectedAt: testTime()}},
		Recommendations:    []string{"Review the response security headers."},
		RemediationRoadmap: []RoadmapItem{{Priority: "low", Action: "Add the header after compatibility review."}},
		RetestResults:      []RetestResult{{FindingID: "finding-1", Status: "not-run"}},
		ToolVersions:       map[string]string{"penta": "dev"},
		Appendix:           []string{"Scope file: scope.yaml"},
	}
}

func testTime() time.Time {
	return time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
}
