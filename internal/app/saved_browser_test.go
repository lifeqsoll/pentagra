package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/storage"
)

func TestSavedBrowserReadsExistingWorkspace(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	ctx := context.Background()
	path := filepath.Join(root, ".local", "share", "penta", "penta.db")
	if rows, err := listSavedAudits(ctx, nil); err != nil || len(rows.Rows) != 0 {
		t.Fatal(rows, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("created database")
	}
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	for _, id := range []string{"scan-a", "scan-b"} {
		if err := db.CreateScan(ctx, storage.ScanRecord{ID: id, EngagementID: "eng-test", EngagementName: "Совместный проект", ProfileID: "linux-vps", Status: "running", ScopeYAML: "fixture", Targets: []string{"local"}, StartedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	input := report.Report{ID: "scan-a", GeneratedAt: now, ModuleExecutions: []report.ModuleExecution{{ID: "run", ModuleID: "inventory", Status: report.ExecutionPartial, Reason: "fixture incomplete", Checks: []report.CheckResult{
		{ID: "a", ModuleID: "inventory", Name: "A", Required: true, Status: report.CheckCompleted},
		{ID: "b", ModuleID: "inventory", Name: "B", Required: true, Status: report.CheckSkipped, SkipReason: "fixture"},
	}}}}
	if err := db.PersistScanReport(ctx, "scan-a", "eng-test", input); err != nil {
		t.Fatal(err)
	}
	rows, err := listSavedAudits(ctx, nil)
	if err != nil || len(rows.Rows) != 2 {
		t.Fatal(rows, err)
	}
	for _, row := range rows.Rows {
		if row.Coverage != map[string]string{"scan-a": "partial", "scan-b": "unknown"}[row.ID] {
			t.Fatal(row)
		}
	}
}

func TestSavedReportPreview(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	ctx := context.Background()
	db, err := storage.Open(filepath.Join(root, ".local", "share", "penta", "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	for _, id := range []string{"alpha", "beta"} {
		if err := db.CreateScan(ctx, storage.ScanRecord{ID: id, EngagementID: "eng-test", EngagementName: "local", ProfileID: "linux-vps", Status: "running", ScopeYAML: "fixture", Targets: []string{"local"}, StartedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.PersistScanReport(ctx, "alpha", "eng-test", report.Report{ID: "alpha", GeneratedAt: now, Title: "Example token=superprivate"}); err != nil {
		t.Fatal(err)
	}
	opts := report.MarkdownOptions{Variant: report.ReportVariantTechnical, Language: report.ReportLanguageAll}
	doc, err := readSavedReport(ctx, "alpha", opts)
	if err != nil || doc.Attempt != 1 || doc.Latest != 1 || !strings.Contains(doc.Markdown, "Технический отчёт") || !strings.Contains(doc.Markdown, "Technical Report") || strings.Contains(doc.Markdown, "superprivate") {
		t.Fatalf("unexpected report: %v %.140s", err, doc.Markdown)
	}
	if doc, err := readSavedReport(ctx, "beta", opts); err == nil || doc.Markdown != "" {
		t.Fatal("missing report was displayed")
	}
}
