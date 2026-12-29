package storage

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"penta/internal/report"
)

func TestAttemptReportSurvivesUpgradeAndArchivesAtomically(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	store := &Store{db: db}
	defer store.Close()
	if err := applyMigrations(db, schemaMigrations[:7]); err != nil {
		t.Fatal(err)
	}
	scan := ScanRecord{ID: "scan-reports-v7", EngagementID: "eng-reports-v7", EngagementName: "Report fixture", ProfileID: "local", Status: "paused", ScopeYAML: "fixture", StartedAt: time.Now().UTC()}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	first := report.Report{ID: scan.ID, GeneratedAt: scan.StartedAt, Title: "Before upgrade", Reproducibility: report.Reproducibility{AttemptNumber: 1}}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, first); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.GetScanAttemptReport(ctx, scan.ID, 1); err != nil || saved.Title != first.Title {
		t.Fatalf("read current attempt from v7 schema = %q, %v", saved.Title, err)
	}
	if entries, err := store.ListAttemptReports(ctx, scan.ID); err != nil || len(entries) != 1 || entries[0].AttemptNumber != 1 || entries[0].Report != "current" {
		t.Fatalf("list reports before v8 = %#v, %v", entries, err)
	}
	if err := applyMigrations(db, schemaMigrations); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER fail_attempt BEFORE INSERT ON scan_attempts BEGIN SELECT RAISE(ABORT, 'fixture attempt failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginScanAttempt(ctx, scan.ID, "scope", "config", report.ReportSchemaVersion); err == nil {
		t.Fatal("begin attempt ignored injected failure")
	}
	var archived int
	if err := db.QueryRow(`SELECT COUNT(*) FROM scan_attempt_reports`).Scan(&archived); err != nil || archived != 0 {
		t.Fatalf("failed transaction left %d archive rows, error %v", archived, err)
	}
	if _, err := db.Exec(`DROP TRIGGER fail_attempt`); err != nil {
		t.Fatal(err)
	}
	if attempt, err := store.BeginScanAttempt(ctx, scan.ID, "scope", "config", report.ReportSchemaVersion); err != nil || attempt != 2 {
		t.Fatalf("retry begin attempt = %d, %v", attempt, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM scan_attempt_reports WHERE scan_id=? AND attempt_number=1`, scan.ID).Scan(&archived); err != nil || archived != 1 {
		t.Fatalf("expected one previous snapshot, got %d, error %v", archived, err)
	}
	if entries, err := store.ListAttemptReports(ctx, scan.ID); err != nil || len(entries) != 2 || entries[0].Report != "archived" || entries[1].Report != "missing" {
		t.Fatalf("list archived and missing reports = %#v, %v", entries, err)
	}
}
