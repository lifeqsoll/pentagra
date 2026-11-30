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
		Assets:             []Asset{{ID: "asset-1", Type: "website", Name: "Example", Address: "example.org", Services: []Service{{Port: 443, Protocol: "tcp", Name: "https"}}}},
		Findings:           []Finding{{ID: "finding-1", Title: "Missing header", Category: "web", Severity: "low", Asset: "example.org", Confidence: 0.9, Status: "open"}},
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
