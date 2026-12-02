package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/storage"
)

func TestCompareCommandReadsSavedReportsAndPrintsJSON(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	databasePath := filepath.Join(root, ".local", "share", "penta", "penta.db")
	if err := os.MkdirAll(filepath.Dir(databasePath), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for index, scanID := range []string{"scan-compare-old", "scan-compare-new"} {
		engagementID := "eng-compare-" + []string{"old", "new"}[index]
		preset := "standard"
		modules := []string{"http-analysis"}
		if index == 1 {
			preset = "deep"
			modules = append(modules, "tls-audit")
		}
		planJSON := []byte(`{"profile_id":"web-application","targets":[{"kind":"domain","host":"app.example.test","scheme":"https","port":443}],"include_modules":["http-analysis"],"exclude_modules":[],"ports":[443],"tasks":[{"module_id":"http-analysis","target":{"kind":"domain","host":"app.example.test","scheme":"https","port":443},"port":443}]}`)
		if index == 1 {
			planJSON = []byte(`{"profile_id":"web-application","targets":[{"kind":"domain","host":"app.example.test","scheme":"https","port":443}],"include_modules":["http-analysis","tls-audit"],"exclude_modules":[],"ports":[443,8443],"tasks":[{"module_id":"http-analysis","target":{"kind":"domain","host":"app.example.test","scheme":"https","port":443},"port":443},{"module_id":"tls-audit","target":{"kind":"domain","host":"app.example.test","scheme":"https","port":443},"port":8443}]}`)
		}
		if err := store.CreateScan(context.Background(), storage.ScanRecord{
			ID: scanID, EngagementID: engagementID, EngagementName: "authorized comparison fixture",
			ProfileID: "web-application", Preset: preset, Status: "completed",
			ScopeYAML: "engagement:\n  name: fixture\n  authorized: true\n", Targets: []string{"app.example.test"},
			Modules: modules, PlanJSON: planJSON, StartedAt: started.Add(time.Duration(index) * time.Hour),
		}); err != nil {
			t.Fatalf("CreateScan(%s): %v", scanID, err)
		}
		assets := []report.Asset{{ID: "host-1", Type: "host", Name: "app.example.test", Confidence: 1}}
		exclusions := []string{"port:8443"}
		if index == 0 {
			assets[0].Description = "older metadata"
		} else {
			exclusions = []string{"port:443"}
			assets[0].Description = "newer metadata"
			assets = append(assets, report.Asset{ID: "service-host", Type: "host", Name: "api.example.test", Confidence: 1})
		}
		if err := store.PersistScanReport(context.Background(), scanID, engagementID, report.Report{
			ID: scanID, Title: "Comparison fixture", GeneratedAt: started.Add(time.Duration(index) * time.Hour),
			Scope: report.AuditScope{Targets: []string{"app.example.test"}, Exclusions: exclusions}, Assets: assets,
		}); err != nil {
			t.Fatalf("PersistScanReport(%s): %v", scanID, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	command := newCompareCommand()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	artifactPath := filepath.Join("reports", "scan-comparison.json")
	command.SetArgs([]string{"scan-compare-old", "scan-compare-new", "--json", "--output", artifactPath})
	if err := command.Execute(); err != nil {
		t.Fatalf("compare command: %v; output=%s", err, output.String())
	}
	var comparison report.ScanComparison
	if err := json.Unmarshal(output.Bytes(), &comparison); err != nil {
		t.Fatalf("compare output is not JSON: %v: %s", err, output.String())
	}
	if comparison.BaseScanID != "scan-compare-old" || comparison.CurrentScanID != "scan-compare-new" || len(comparison.Added) != 0 || len(comparison.Indeterminate) != 1 || comparison.Indeterminate[0].ID != "service-host" || len(comparison.Changed) != 3 || !appHasComparisonChange(comparison.Changed, "asset", "host-1") || !appHasComparisonChange(comparison.Changed, "scope", "scope") || !appHasComparisonChange(comparison.Changed, "scan_context", "scan_context") || len(comparison.Warnings) == 0 {
		t.Fatalf("unexpected scan comparison: %#v", comparison)
	}
	var currentContext report.ScanContext
	contextChange := findAppComparisonChange(comparison.Changed, "scan_context", "scan_context")
	if contextChange == nil || json.Unmarshal(contextChange.After, &currentContext) != nil || len(currentContext.Ports) != 2 || len(currentContext.TaskSelection) != 2 || len(currentContext.Targets) != 1 || currentContext.Targets[0] != "https://app.example.test:443" {
		t.Fatalf("comparison omitted saved effective plan context: %#v / %#v", contextChange, currentContext)
	}
	artifact, err := os.ReadFile(filepath.Join(root, artifactPath))
	if err != nil {
		t.Fatalf("read comparison artifact: %v", err)
	}
	if !json.Valid(artifact) || !strings.Contains(string(artifact), "service-host") {
		t.Fatalf("comparison artifact is not valid JSON: %s", artifact)
	}
	info, err := os.Stat(filepath.Join(root, artifactPath))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("comparison artifact permissions = %04o, want 0600", got)
	}

	markdownCommand := newCompareCommand()
	var markdownOutput bytes.Buffer
	markdownCommand.SetOut(&markdownOutput)
	markdownCommand.SetErr(&markdownOutput)
	markdownCommand.SetArgs([]string{"scan-compare-old", "scan-compare-new", "--markdown"})
	if err := markdownCommand.Execute(); err != nil {
		t.Fatalf("Markdown compare command: %v; output=%s", err, markdownOutput.String())
	}
	if !strings.Contains(markdownOutput.String(), "## Comparability warnings") || !strings.Contains(markdownOutput.String(), "## Indeterminate") {
		t.Fatalf("Markdown comparison omitted comparability state: %s", markdownOutput.String())
	}

	conflictingFormats := newCompareCommand()
	conflictingFormats.SetArgs([]string{"scan-compare-old", "scan-compare-new", "--json", "--markdown"})
	if err := conflictingFormats.Execute(); err == nil || !strings.Contains(err.Error(), "cannot be used together") {
		t.Fatalf("conflicting compare formats were accepted: %v", err)
	}

	threshold := newCompareCommand()
	var thresholdOutput bytes.Buffer
	threshold.SetOut(&thresholdOutput)
	threshold.SetErr(&thresholdOutput)
	threshold.SetArgs([]string{"scan-compare-old", "scan-compare-new", "--fail-on-change"})
	err = threshold.Execute()
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "found changes") {
		t.Fatalf("--fail-on-change should return exit status 2: err=%v code=%d", err, ExitCode(err))
	}
}

func TestWriteComparisonTextEscapesTerminalControls(t *testing.T) {
	command := NewRootCommand("test")
	var output bytes.Buffer
	command.SetOut(&output)
	comparison := report.ScanComparison{
		SchemaVersion: 2,
		BaseScanID:    "scan-old",
		CurrentScanID: "scan-new",
		Added:         []report.ComparisonChange{{EntityType: "finding", ID: "finding-1", Name: "unsafe\x1b[2J"}},
		Warnings:      []string{"scope changed\x1b[2J"},
	}
	if err := writeComparisonText(command, comparison); err != nil {
		t.Fatalf("writeComparisonText(): %v", err)
	}
	got := output.String()
	if strings.ContainsRune(got, '\x1b') {
		t.Fatalf("comparison text contains a terminal control rune: %q", got)
	}
	for _, expected := range []string{`unsafe\u001B[2J`, `scope changed\u001B[2J`} {
		if !strings.Contains(got, expected) {
			t.Fatalf("comparison text did not visibly escape %q: %q", expected, got)
		}
	}
}

func appHasComparisonChange(items []report.ComparisonChange, kind, id string) bool {
	for _, item := range items {
		if item.EntityType == kind && item.ID == id {
			return true
		}
	}
	return false
}

func findAppComparisonChange(items []report.ComparisonChange, kind, id string) *report.ComparisonChange {
	for index := range items {
		if items[index].EntityType == kind && items[index].ID == id {
			return &items[index]
		}
	}
	return nil
}

func TestExitCodeDistinguishesThresholdFailureFromOtherErrors(t *testing.T) {
	if got := ExitCode(nil); got != 0 {
		t.Fatalf("ExitCode(nil) = %d, want 0", got)
	}
	if got := ExitCode(os.ErrNotExist); got != 1 {
		t.Fatalf("ExitCode(generic error) = %d, want 1", got)
	}
	if got := ExitCode(ComparisonChangesError{Added: 1}); got != 2 {
		t.Fatalf("ExitCode(comparison threshold) = %d, want 2", got)
	}
}

func TestCompareCommandDoesNotCreateMissingDatabase(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	command := newCompareCommand()
	command.SetArgs([]string{"scan-old", "scan-new"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "scan database") {
		t.Fatalf("compare without database should fail clearly, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".local", "share", "penta", "penta.db")); !os.IsNotExist(err) {
		t.Fatalf("comparison created a missing scan database: %v", err)
	}
}
