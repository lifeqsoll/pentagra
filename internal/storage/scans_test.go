package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"penta/internal/report"
)

func TestCreateScanRollsBackParentRowsAfterAttemptInsertFailure(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_initial_attempt BEFORE INSERT ON scan_attempts BEGIN SELECT RAISE(ABORT, 'synthetic initial attempt failure'); END`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}
	scan := ScanRecord{
		ID: "scan-create-atomic", EngagementID: "eng-create-atomic", EngagementName: "local fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement:\n  authorized: true\n",
		Targets: []string{"127.0.0.1"}, StartedAt: time.Now().UTC(),
	}
	if err := store.CreateScan(ctx, scan); err == nil {
		t.Fatal("CreateScan() ignored injected initial-attempt failure")
	}
	for _, table := range []string{"engagements", "scopes", "scans", "scan_attempts"} {
		var count int
		query := `SELECT COUNT(*) FROM ` + table
		if table == "engagements" {
			query += ` WHERE id=?`
		} else if table == "scopes" {
			query += ` WHERE id=?`
		} else if table == "scans" {
			query += ` WHERE id=?`
		} else {
			query += ` WHERE scan_id=?`
		}
		if err := store.db.QueryRowContext(ctx, query, map[string]string{"engagements": scan.EngagementID, "scopes": "scope-" + scan.ID, "scans": scan.ID, "scan_attempts": scan.ID}[table]).Scan(&count); err != nil {
			t.Fatalf("count %s after rollback: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("failed CreateScan left %d %s rows", count, table)
		}
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fail_initial_attempt`); err != nil {
		t.Fatalf("drop failure trigger: %v", err)
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("retry CreateScan(): %v", err)
	}
	var scanCount, attemptCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scans WHERE id=?`, scan.ID).Scan(&scanCount); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_attempts WHERE scan_id=?`, scan.ID).Scan(&attemptCount); err != nil {
		t.Fatal(err)
	}
	if scanCount != 1 || attemptCount != 1 {
		t.Fatalf("retry created inconsistent scan rows: scans=%d attempts=%d", scanCount, attemptCount)
	}
}

func TestSavedComparisonInputsUseOneDatabaseSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "penta.db")
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	for _, id := range []string{"base", "current"} {
		scan := ScanRecord{ID: id, EngagementID: "eng-" + id, EngagementName: "fixture", ProfileID: "fixture", Preset: "generation-0", Status: "completed", ScopeYAML: "engagement:\n  authorized: true\n", StartedAt: now}
		if err := writer.CreateScan(ctx, scan); err != nil {
			t.Fatal(err)
		}
		if err := writer.PersistScanReport(ctx, id, scan.EngagementID, report.Report{ID: id, Title: scan.Preset, GeneratedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	updated := make(chan error, 1)
	go func() {
		for i := 1; i <= 40; i++ {
			value := fmt.Sprintf("generation-%d", i)
			err := func() error {
				tx, err := writer.db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if _, err := tx.ExecContext(ctx, `UPDATE scans SET preset=?`, value); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE scan_reports SET report_json=json_set(report_json,'$.title',?)`, value); err != nil {
					return err
				}
				return tx.Commit()
			}()
			if err != nil {
				updated <- err
				return
			}
		}
		updated <- nil
	}()
	for i := 0; i < 40; i++ {
		base, current, err := reader.SavedComparisonInputs(ctx, "base", "current")
		if err != nil {
			t.Error(err)
			break
		}
		if base.Scan.Preset != base.Report.Title || current.Scan.Preset != current.Report.Title || base.Report.Title != current.Report.Title {
			t.Errorf("comparison mixed revisions: %q/%q and %q/%q", base.Scan.Preset, base.Report.Title, current.Scan.Preset, current.Report.Title)
			break
		}
	}
	if err := <-updated; err != nil {
		t.Fatal(err)
	}
}

func TestPersistScanReportOmitsUnknownEvidenceTimestampFromJSONAndSQLite(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	scan := ScanRecord{
		ID: "scan-unknown-evidence-time", EngagementID: "eng-unknown-evidence-time", EngagementName: "local fixture",
		ProfileID: "web-application", Preset: "standard", Status: "running",
		ScopeYAML: "engagement:\n  name: local fixture\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	input := report.Report{
		ID: scan.ID, Title: "Fixture", GeneratedAt: scan.StartedAt, Scope: report.AuditScope{Engagement: scan.EngagementName, Targets: scan.Targets},
		Evidence: []report.Evidence{{ID: "evidence-1", Kind: "fixture", Summary: "synthetic observation"}},
	}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, input); err != nil {
		t.Fatalf("PersistScanReport(): %v", err)
	}
	var storedJSON string
	if err := store.db.QueryRowContext(ctx, `SELECT report_json FROM scan_reports WHERE scan_id=?`, scan.ID).Scan(&storedJSON); err != nil {
		t.Fatalf("read stored report: %v", err)
	}
	if strings.Contains(storedJSON, "0001-01-01T00:00:00Z") {
		t.Fatalf("SQLite report JSON contains a fabricated evidence timestamp: %s", storedJSON)
	}
	saved, err := store.GetScanReport(ctx, scan.ID)
	if err != nil || len(saved.Evidence) != 1 || !saved.Evidence[0].CollectedAt.IsZero() {
		t.Fatalf("GetScanReport() evidence time = %#v, error=%v", saved.Evidence, err)
	}
	var metadata string
	if err := store.db.QueryRowContext(ctx, `SELECT metadata FROM graph_nodes WHERE scan_id=? AND type='evidence'`, scan.ID).Scan(&metadata); err != nil {
		t.Fatalf("read evidence metadata: %v", err)
	}
	if strings.Contains(metadata, "0001-01-01T00:00:00Z") || !strings.Contains(metadata, `"collected_at":null`) {
		t.Fatalf("SQLite evidence metadata does not preserve unknown time explicitly: %s", metadata)
	}
}

func TestScanReportCannotBeReadOrWrittenUnderAnotherScanID(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	scan := ScanRecord{ID: "scan-fixture", EngagementID: "eng-fixture", EngagementName: "fixture", ProfileID: "fixture", Status: "completed", ScopeYAML: "engagement:\n  authorized: true\n", StartedAt: now}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	legacy := report.Report{GeneratedAt: now, Title: "Legacy snapshot"}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, legacy); err != nil {
		t.Fatal(err)
	}
	wrong := report.Report{ID: "other-scan", GeneratedAt: now, Title: "Other engagement"}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, wrong); err == nil {
		t.Error("accepted a report from another scan")
	}
	if saved, err := store.GetScanReport(ctx, scan.ID); err != nil || saved.Title != legacy.Title {
		t.Errorf("rejected replacement did not preserve the legacy report: title=%q err=%v", saved.Title, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE scan_reports SET report_json=json_set(report_json,'$.id',?) WHERE scan_id=?`, wrong.ID, scan.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetScanReport(ctx, scan.ID); err == nil {
		t.Error("returned a saved report with a different scan ID")
	}
	if _, err := store.GetScanReportWithFreshness(ctx, scan.ID); err == nil {
		t.Error("returned an export snapshot with a different scan ID")
	}
	if _, _, err := store.SavedComparisonInputs(ctx, scan.ID, scan.ID); err == nil {
		t.Error("returned comparison inputs with a different scan ID")
	}
}

func TestGetScanReportNormalizesLegacyUnknownCoverageAndLimitations(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	started := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	scan := ScanRecord{
		ID: "scan-legacy-coverage", EngagementID: "eng-legacy-coverage", EngagementName: "local fixture",
		ProfileID: "web-application", Status: "failed", ScopeYAML: "engagement:\n  authorized: true\n", StartedAt: started,
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	legacy := report.Report{ID: scan.ID, Title: "Legacy report", GeneratedAt: started, ExecutionStatus: report.ExecutionFailedExit}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, legacy); err != nil {
		t.Fatalf("PersistScanReport(): %v", err)
	}
	legacyJSON, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal pre-coverage report fixture: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE scan_reports SET report_json=? WHERE scan_id=?`, string(legacyJSON), scan.ID); err != nil {
		t.Fatalf("restore legacy report JSON without coverage metadata: %v", err)
	}
	saved, err := store.GetScanReport(ctx, scan.ID)
	if err != nil || saved.SchemaVersion != report.ReportSchemaVersion || saved.ToolVersions["penta"] != "unknown" || saved.Coverage == nil || saved.Coverage.State != report.CoverageUnknown || len(saved.Limitations) == 0 {
		t.Fatalf("legacy report was not normalized to explicit unknown coverage/limitations: report=%#v error=%v", saved, err)
	}
}

func TestPersistScanReportPreservesUpstreamConfidenceInJSONAndGraphMetadata(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	scan := ScanRecord{
		ID: "scan-upstream-confidence", EngagementID: "eng-upstream-confidence", EngagementName: "synthetic lab",
		ProfileID: "web-application", Preset: "passive", Status: "running",
		ScopeYAML: "engagement:\n  name: synthetic lab\n  authorized: true\n", Targets: []string{"127.0.0.1"},
		StartedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	var input report.Report
	const raw = `{"generated_at":"2026-12-03T10:00:00Z","evidence":[{"id":"evidence-nmap-confidence","kind":"nmap_service","source_tool":"nmap","collector_id":"nmap","subject_id":"service-1","source_type":"nmap_service_probe","observation_type":"service_identification","observed_value":"http","interpretation":"Nmap identified service as http","upstream_confidence":"10"}]}`
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		t.Fatalf("decode report fixture: %v", err)
	}
	input.ID = scan.ID
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, input); err != nil {
		t.Fatalf("PersistScanReport(): %v", err)
	}
	var reportJSON, graphJSON string
	if err := store.db.QueryRowContext(ctx, `SELECT report_json FROM scan_reports WHERE scan_id=?`, scan.ID).Scan(&reportJSON); err != nil {
		t.Fatalf("read saved report JSON: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT metadata FROM graph_nodes WHERE scan_id=? AND type='evidence'`, scan.ID).Scan(&graphJSON); err != nil {
		t.Fatalf("read evidence graph metadata: %v", err)
	}
	var reportFields struct {
		Evidence []map[string]any `json:"evidence"`
	}
	if err := json.Unmarshal([]byte(reportJSON), &reportFields); err != nil || len(reportFields.Evidence) != 1 || reportFields.Evidence[0]["upstream_confidence"] != "10" {
		t.Fatalf("saved report lost raw upstream confidence: fields=%#v error=%v", reportFields, err)
	}
	var graphFields map[string]any
	if err := json.Unmarshal([]byte(graphJSON), &graphFields); err != nil || graphFields["upstream_confidence"] != "10" {
		t.Fatalf("saved graph metadata lost raw upstream confidence: fields=%#v error=%v", graphFields, err)
	}
}

func TestPersistScanReportUsesStableFallbackIDsWithoutSourceIDs(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	scan := ScanRecord{
		ID: "scan-fallback-entity-ids", EngagementID: "eng-fallback-entity-ids", EngagementName: "fixture lab",
		ProfileID: "web-application", Status: "running",
		ScopeYAML: "engagement:\n  name: fixture lab\n  authorized: true\n",
		Targets:   []string{"127.0.0.1"}, StartedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	input := report.Report{
		ID: scan.ID, Title: "Synthetic fallback identity fixture", GeneratedAt: scan.StartedAt,
		Assets: []report.Asset{{
			Type: "host", Name: "fixture.local", Address: "127.0.0.1",
			Services: []report.Service{{Protocol: "tcp", Port: 443, Name: "https"}},
		}},
	}
	assetIdentity := localEntityKey("host", "fixture.local", "127.0.0.1")
	serviceIdentity := localEntityKey("service", assetIdentity, "tcp", "443")
	wantHostID := scanScopedID(scan.ID, "asset:"+assetIdentity)
	wantServiceID := scanScopedID(scan.ID, "asset:"+serviceIdentity)
	for iteration := 0; iteration < 2; iteration++ {
		if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, input); err != nil {
			t.Fatalf("PersistScanReport(%d): %v", iteration, err)
		}
		var hostID, serviceID string
		if err := store.db.QueryRowContext(ctx, `SELECT id FROM graph_nodes WHERE scan_id=? AND type='host'`, scan.ID).Scan(&hostID); err != nil {
			t.Fatalf("read fallback host node ID: %v", err)
		}
		if err := store.db.QueryRowContext(ctx, `SELECT id FROM graph_nodes WHERE scan_id=? AND type='service'`, scan.ID).Scan(&serviceID); err != nil {
			t.Fatalf("read fallback service node ID: %v", err)
		}
		if hostID != wantHostID || serviceID != wantServiceID {
			t.Fatalf("fallback entity IDs host/service=%q/%q, want %q/%q", hostID, serviceID, wantHostID, wantServiceID)
		}
	}
}

func TestPersistScanReportRedactsCookieAndSessionSecretsAcrossStorageViews(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	scan := ScanRecord{
		ID: "scan-redaction-fixture", EngagementID: "eng-redaction-fixture", EngagementName: "local fixture",
		ProfileID: "web-application", Preset: "passive", Status: "running",
		ScopeYAML: "engagement:\n  name: local fixture\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	input := report.Report{
		ID: scan.ID, Title: "Synthetic redaction report", GeneratedAt: scan.StartedAt,
		Scope: report.AuditScope{Engagement: scan.EngagementName, Targets: scan.Targets},
		Evidence: []report.Evidence{{
			ID: "evidence-redaction-fixture", Kind: "http_headers", Summary: "Synthetic response headers",
			Content:  "Cookie: session=private-storage-cookie; preference=dark",
			Metadata: map[string]any{"session_id": "private-storage-session", "content_type": "text/plain"},
		}},
	}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, input); err != nil {
		t.Fatalf("PersistScanReport(): %v", err)
	}
	var evidenceID string
	if err := store.db.QueryRowContext(ctx, `SELECT id FROM evidence WHERE scan_id=?`, scan.ID).Scan(&evidenceID); err != nil {
		t.Fatalf("read persisted evidence ID: %v", err)
	}
	var persisted []string
	for _, query := range []string{
		`SELECT report_json FROM scan_reports WHERE scan_id=?`,
		`SELECT content FROM evidence WHERE scan_id=?`,
		`SELECT metadata FROM graph_nodes WHERE scan_id=? AND type='evidence'`,
	} {
		var value string
		if err := store.db.QueryRowContext(ctx, query, scan.ID).Scan(&value); err != nil {
			t.Fatalf("read persisted redaction surface: %v", err)
		}
		persisted = append(persisted, value)
	}
	evidence, err := store.GetDashboardEvidence(ctx, evidenceID)
	if err != nil {
		t.Fatalf("GetDashboardEvidence(): %v", err)
	}
	wantDigest := sha256.Sum256([]byte(evidence.Content))
	expectedDigest := hex.EncodeToString(wantDigest[:])
	if evidence.SHA256 != expectedDigest {
		t.Fatalf("stored evidence digest = %q, want SHA-256 of stored redacted content %q", evidence.SHA256, evidence.Content)
	}
	var savedReport report.Report
	if err := json.Unmarshal([]byte(persisted[0]), &savedReport); err != nil || len(savedReport.Evidence) != 1 || savedReport.Evidence[0].SHA256 != expectedDigest {
		t.Fatalf("saved report digest does not match sanitized evidence: report=%#v error=%v", savedReport.Evidence, err)
	}
	var graphMetadata map[string]any
	if err := json.Unmarshal([]byte(persisted[2]), &graphMetadata); err != nil || graphMetadata["sha256"] != expectedDigest {
		t.Fatalf("saved evidence graph digest = %#v, want %q (error=%v)", graphMetadata["sha256"], expectedDigest, err)
	}
	redaction, ok := graphMetadata["redaction"].(map[string]any)
	if !ok || redaction["applied"] != true || redaction["policy"] != "credential-redaction-v1" {
		t.Fatalf("saved evidence redaction metadata = %#v, want applied credential-redaction-v1 policy", graphMetadata["redaction"])
	}
	apiRedaction, ok := evidence.Metadata["redaction"].(map[string]any)
	if !ok || apiRedaction["applied"] != true || apiRedaction["policy"] != "credential-redaction-v1" {
		t.Fatalf("Dashboard evidence redaction metadata = %#v, want applied credential-redaction-v1 policy", evidence.Metadata["redaction"])
	}
	view, err := json.Marshal(evidence)
	if err != nil {
		t.Fatalf("marshal Dashboard evidence: %v", err)
	}
	persisted = append(persisted, string(view))
	for _, value := range persisted {
		for _, secret := range []string{"private-storage-cookie", "private-storage-session"} {
			if strings.Contains(value, secret) {
				t.Errorf("persisted report/storage/API view leaked %q: %s", secret, value)
			}
		}
	}
	if !strings.Contains(string(view), "Synthetic response headers") {
		t.Fatalf("Dashboard evidence view lost benign evidence summary: %s", view)
	}
}

func TestMultipleScansRetainOneEngagementIdentity(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	const engagementID = "eng-shared-lab"
	const engagementName = "PENTAGRA loopback test lab — аудит"
	for index, profile := range []string{"dns-server", "web-application"} {
		scan := ScanRecord{
			ID: []string{"scan-engagement-one", "scan-engagement-two"}[index], EngagementID: engagementID, EngagementName: engagementName,
			ProfileID: profile, Preset: "passive", Status: "completed", ScopeYAML: "engagement:\n  authorized: true\n",
			Targets: []string{"127.0.0.1"}, StartedAt: time.Date(2026, 12, 2, index, 0, 0, 0, time.UTC),
		}
		if err := store.CreateScan(ctx, scan); err != nil {
			t.Fatalf("CreateScan(%s): %v", scan.ID, err)
		}
		saved, err := store.GetScan(ctx, scan.ID)
		if err != nil || saved.EngagementID != engagementID || saved.EngagementName != engagementName || saved.ProfileID != profile {
			t.Fatalf("GetScan(%s) lost engagement/profile identity: %#v, %v", scan.ID, saved, err)
		}
	}
	scans, err := store.ListDashboardScans(ctx, 10)
	if err != nil {
		t.Fatalf("ListDashboardScans(): %v", err)
	}
	got := []string{scans[0].Engagement + "/" + scans[0].Profile, scans[1].Engagement + "/" + scans[1].Profile}
	want := []string{engagementName + "/web-application", engagementName + "/dns-server"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dashboard scans = %v, want %v", got, want)
	}
}

func TestScanTaskAndReportUpsertsAreIdempotentWithinScan(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	scan := ScanRecord{
		ID: "scan-acceptance-1", EngagementID: "eng-acceptance-1", EngagementName: "authorized test",
		ProfileID: "web-application", Preset: "standard", Status: "running",
		ScopeYAML: "engagement:\n  name: authorized test\n  authorized: true\n", Targets: []string{"example.test"},
		Modules: []string{"dns-inventory"}, PlanJSON: []byte(`{"profile_id":"web-application"}`), StartedAt: started,
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if err := store.UpsertTask(ctx, "scan-acceptance-1", TaskRecord{ID: "dns-inventory-task-1", ModuleID: "dns-inventory", Status: "failed_timeout", Target: "example.test", Reason: "retryable timeout", ResultJSON: json.RawMessage(`{"observed":false}`)}); err != nil {
		t.Fatalf("UpsertTask(first): %v", err)
	}
	if err := store.UpsertTask(ctx, "scan-acceptance-1", TaskRecord{ID: "dns-inventory-task-1", ModuleID: "dns-inventory", Status: "completed", Target: "example.test", ResultJSON: json.RawMessage(`{"observed":true}`)}); err != nil {
		t.Fatalf("UpsertTask(resume): %v", err)
	}

	reportValue := report.Report{
		ID: scan.ID, Title: "local fixture", GeneratedAt: started, Scope: report.AuditScope{Targets: []string{"example.test"}},
		Assets:    []report.Asset{{ID: "host-1", Type: "host", Name: "example.test", Address: "192.0.2.4", Confidence: 1, EvidenceIDs: []string{"evidence-1"}, Services: []report.Service{{ID: "service-1", Port: 443, Protocol: "tcp", Confidence: 1, EvidenceIDs: []string{"evidence-1"}}}}},
		Evidence:  []report.Evidence{{ID: "evidence-1", Kind: "test", Content: "sanitized evidence", CollectedAt: started}},
		Findings:  []report.Finding{{ID: "finding-1", Title: "test finding", Description: "fixture evidence supports the test finding", Severity: "low", Asset: "host-1", Service: "service-1", EvidenceID: "evidence-1", Confidence: 0.9}},
		Relations: []report.Relation{{ID: "relation-1", FromID: "host-1", ToID: "service-1", Type: report.RelationExposes, Source: "test", Confidence: 1, EvidenceIDs: []string{"evidence-1"}}},
	}
	readGraphIDs := func(query string) []string {
		rows, err := store.db.QueryContext(ctx, query, scan.ID)
		if err != nil {
			t.Fatalf("query graph IDs: %v", err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("read graph ID: %v", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate graph IDs: %v", err)
		}
		return ids
	}
	var firstNodeIDs, firstEdgeIDs []string
	for iteration := 0; iteration < 2; iteration++ {
		if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, reportValue); err != nil {
			t.Fatalf("PersistScanReport(%d): %v", iteration, err)
		}
		nodeIDs := readGraphIDs(`SELECT id FROM graph_nodes WHERE scan_id=? ORDER BY id`)
		edgeIDs := readGraphIDs(`SELECT e.id FROM graph_edges e JOIN graph_nodes n ON n.id=e.source_id WHERE n.scan_id=? ORDER BY e.id`)
		if iteration == 0 {
			firstNodeIDs, firstEdgeIDs = nodeIDs, edgeIDs
		} else if !reflect.DeepEqual(nodeIDs, firstNodeIDs) || !reflect.DeepEqual(edgeIDs, firstEdgeIDs) {
			t.Fatalf("equivalent report import changed stable graph IDs: nodes %v -> %v, edges %v -> %v", firstNodeIDs, nodeIDs, firstEdgeIDs, edgeIDs)
		}
	}
	var tasks, nodes, edges, evidence, findings, reports int
	for _, query := range []struct {
		sql  string
		into *int
	}{
		{`SELECT COUNT(*) FROM tasks WHERE scan_id=?`, &tasks},
		{`SELECT COUNT(*) FROM graph_nodes WHERE scan_id=?`, &nodes},
		{`SELECT COUNT(*) FROM graph_edges e JOIN graph_nodes n ON n.id=e.source_id WHERE n.scan_id=?`, &edges},
		{`SELECT COUNT(*) FROM evidence WHERE scan_id=?`, &evidence},
		{`SELECT COUNT(*) FROM findings WHERE scan_id=?`, &findings},
		{`SELECT COUNT(*) FROM scan_reports WHERE scan_id=?`, &reports},
	} {
		if err := store.db.QueryRowContext(ctx, query.sql, scan.ID).Scan(query.into); err != nil {
			t.Fatalf("count rows: %v", err)
		}
	}
	if tasks != 1 || nodes != 4 || edges != 4 || evidence != 1 || findings != 1 || reports != 1 {
		t.Fatalf("upsert counts tasks/nodes/edges/evidence/findings/reports = %d/%d/%d/%d/%d/%d", tasks, nodes, edges, evidence, findings, reports)
	}
	if err := store.ValidateGraphIntegrity(ctx); err != nil {
		t.Fatalf("idempotent repeated report import left an invalid graph: %v", err)
	}
	updated := reportValue
	updated.Assets = append([]report.Asset(nil), reportValue.Assets...)
	updated.Assets[0].Name = "updated fixture host"
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, updated); err != nil {
		t.Fatalf("PersistScanReport(updated attributes): %v", err)
	}
	var updatedHostID, updatedHostLabel string
	if err := store.db.QueryRowContext(ctx, `SELECT id, label FROM graph_nodes WHERE scan_id=? AND type='host'`, scan.ID).Scan(&updatedHostID, &updatedHostLabel); err != nil {
		t.Fatalf("read updated host node: %v", err)
	}
	if updatedHostID != scanScopedID(scan.ID, "asset:host-1") || updatedHostLabel != "updated fixture host" {
		t.Fatalf("report update did not preserve the stable node ID and replace its label: id=%q label=%q", updatedHostID, updatedHostLabel)
	}
	storedTasks, err := store.GetScanTasks(ctx, scan.ID)
	if err != nil || len(storedTasks) != 1 || storedTasks[0].Status != "completed" {
		t.Fatalf("GetScanTasks() = %#v, %v", storedTasks, err)
	}
	storedScan, err := store.GetScan(ctx, scan.ID)
	if err != nil || storedScan.ScopeYAML != scan.ScopeYAML || string(storedScan.PlanJSON) != string(scan.PlanJSON) {
		t.Fatalf("GetScan() scope/plan not preserved: %#v, %v", storedScan, err)
	}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, report.Report{ID: scan.ID, Title: "latest empty snapshot", GeneratedAt: started.Add(time.Minute)}); err != nil {
		t.Fatalf("PersistScanReport(empty snapshot): %v", err)
	}
	for _, query := range []struct {
		sql string
		n   *int
	}{
		{`SELECT COUNT(*) FROM graph_nodes WHERE scan_id=?`, &nodes},
		{`SELECT COUNT(*) FROM graph_edges e JOIN graph_nodes n ON n.id=e.source_id WHERE n.scan_id=?`, &edges},
		{`SELECT COUNT(*) FROM evidence WHERE scan_id=?`, &evidence},
		{`SELECT COUNT(*) FROM findings WHERE scan_id=?`, &findings},
	} {
		if err := store.db.QueryRowContext(ctx, query.sql, scan.ID).Scan(query.n); err != nil {
			t.Fatalf("count replaced snapshot rows: %v", err)
		}
	}
	if nodes != 0 || edges != 0 || evidence != 0 || findings != 0 {
		t.Fatalf("empty replacement snapshot retained graph state nodes/edges/evidence/findings = %d/%d/%d/%d", nodes, edges, evidence, findings)
	}
}

func TestPersistScanReportRollsBackGraphAndEvidenceAfterInjectedWriteFailure(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	started := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	scan := ScanRecord{
		ID: "scan-report-rollback", EngagementID: "eng-report-rollback", EngagementName: "local fixture",
		ProfileID: "web-application", Preset: "standard", Status: "running",
		ScopeYAML: "engagement:\n  name: local fixture\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: started,
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	old := report.Report{
		ID: scan.ID, Title: "prior snapshot", GeneratedAt: started,
		Scope:    scanReportScope(scan),
		Assets:   []report.Asset{{ID: "asset-old", Type: "host", Name: "fixture host", EvidenceIDs: []string{"evidence-old"}}},
		Evidence: []report.Evidence{{ID: "evidence-old", Kind: "fixture", Summary: "prior evidence"}},
	}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, old); err != nil {
		t.Fatalf("PersistScanReport(prior): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_fixture_graph_node BEFORE INSERT ON graph_nodes WHEN NEW.scan_id='scan-report-rollback' BEGIN SELECT RAISE(ABORT, 'fixture write failure'); END`); err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}
	newer := report.Report{
		ID: scan.ID, Title: "replacement snapshot", GeneratedAt: started.Add(time.Minute),
		Scope:    scanReportScope(scan),
		Assets:   []report.Asset{{ID: "asset-new", Type: "host", Name: "replacement host", EvidenceIDs: []string{"evidence-new"}}},
		Evidence: []report.Evidence{{ID: "evidence-new", Kind: "fixture", Summary: "replacement evidence"}},
	}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, newer); err == nil {
		t.Fatal("PersistScanReport() succeeded despite the injected graph-node failure")
	}
	saved, err := store.GetScanReport(ctx, scan.ID)
	if err != nil || saved.Title != "prior snapshot" || len(saved.Assets) != 1 || saved.Assets[0].ID != "asset-old" || len(saved.Evidence) != 1 || saved.Evidence[0].ID != "evidence-old" {
		t.Fatalf("failed report replacement was not rolled back: saved=%#v error=%v", saved, err)
	}
	var nodes, evidence int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM graph_nodes WHERE scan_id=?`, scan.ID).Scan(&nodes); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM evidence WHERE scan_id=?`, scan.ID).Scan(&evidence); err != nil {
		t.Fatal(err)
	}
	if nodes != 2 || evidence != 1 {
		t.Fatalf("failed report replacement changed row counts: graph nodes=%d evidence=%d", nodes, evidence)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fail_fixture_graph_node`); err != nil {
		t.Fatalf("remove injected failure: %v", err)
	}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, newer); err != nil {
		t.Fatalf("retry report replacement after rollback: %v", err)
	}
	saved, err = store.GetScanReport(ctx, scan.ID)
	if err != nil || saved.Title != "replacement snapshot" || len(saved.Assets) != 1 || saved.Assets[0].ID != "asset-new" || len(saved.Evidence) != 1 || saved.Evidence[0].ID != "evidence-new" {
		t.Fatalf("retry did not persist replacement snapshot: saved=%#v error=%v", saved, err)
	}
}

func TestConcurrentReadReportWhilePersistingSnapshots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "penta.db")
	writer, err := Open(path)
	if err != nil {
		t.Fatalf("Open(writer): %v", err)
	}
	defer writer.Close()
	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly(): %v", err)
	}
	defer reader.Close()
	ctx := context.Background()
	startedAt := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	scan := ScanRecord{
		ID: "scan-concurrent-report-read", EngagementID: "eng-concurrent-report-read", EngagementName: "local fixture",
		ProfileID: "web-application", Status: "running", ScopeYAML: "engagement:\n  name: local fixture\n  authorized: true\n",
		Targets: []string{"127.0.0.1"}, StartedAt: startedAt,
	}
	if err := writer.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	makeReport := func(revision int) report.Report {
		return report.Report{
			ID: scan.ID, Title: fmt.Sprintf("revision %d", revision), GeneratedAt: startedAt.Add(time.Duration(revision) * time.Second),
			Scope:    scanReportScope(scan),
			Assets:   []report.Asset{{ID: fmt.Sprintf("asset-%d", revision), Type: "host", Name: "fixture host", EvidenceIDs: []string{fmt.Sprintf("evidence-%d", revision)}}},
			Evidence: []report.Evidence{{ID: fmt.Sprintf("evidence-%d", revision), Kind: "fixture", Summary: fmt.Sprintf("revision %d", revision)}},
		}
	}
	if err := writer.PersistScanReport(ctx, scan.ID, scan.EngagementID, makeReport(0)); err != nil {
		t.Fatalf("PersistScanReport(initial): %v", err)
	}

	const readerCount, readsPerReader, writes = 3, 40, 12
	start := make(chan struct{})
	errorsFound := make(chan error, readerCount+1)
	var activeWrite atomic.Bool
	var writerDone atomic.Bool
	var overlappingReads atomic.Int64
	var group sync.WaitGroup
	group.Add(1)
	go func() {
		defer group.Done()
		<-start
		activeWrite.Store(true)
		for revision := 1; revision <= writes; revision++ {
			if err := writer.PersistScanReport(ctx, scan.ID, scan.EngagementID, makeReport(revision)); err != nil {
				errorsFound <- fmt.Errorf("persist revision %d: %w", revision, err)
				activeWrite.Store(false)
				writerDone.Store(true)
				return
			}
		}
		activeWrite.Store(false)
		writerDone.Store(true)
	}()
	for readerIndex := 0; readerIndex < readerCount; readerIndex++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			for index := 0; index < readsPerReader; index++ {
				snapshot, err := reader.GetScanReport(ctx, scan.ID)
				if err != nil {
					errorsFound <- fmt.Errorf("read report snapshot: %w", err)
					return
				}
				var revision int
				if _, err := fmt.Sscanf(snapshot.Title, "revision %d", &revision); err != nil || revision < 0 || revision > writes ||
					len(snapshot.Assets) != 1 || snapshot.Assets[0].ID != fmt.Sprintf("asset-%d", revision) ||
					len(snapshot.Evidence) != 1 || snapshot.Evidence[0].ID != fmt.Sprintf("evidence-%d", revision) ||
					len(snapshot.Assets[0].EvidenceIDs) != 1 || snapshot.Assets[0].EvidenceIDs[0] != snapshot.Evidence[0].ID {
					errorsFound <- fmt.Errorf("read inconsistent snapshot: %#v", snapshot)
					return
				}
				if activeWrite.Load() && !writerDone.Load() {
					overlappingReads.Add(1)
				}
			}
		}()
	}
	close(start)
	group.Wait()
	close(errorsFound)
	for err := range errorsFound {
		t.Error(err)
	}
	if overlappingReads.Load() == 0 {
		t.Fatal("no report read overlapped the active report replacement sequence")
	}
	final, err := reader.GetScanReport(ctx, scan.ID)
	if err != nil || final.Title != fmt.Sprintf("revision %d", writes) {
		t.Fatalf("final report snapshot = %#v, error=%v", final, err)
	}
}

func scanReportScope(scan ScanRecord) report.AuditScope {
	return report.AuditScope{Engagement: scan.EngagementName, Targets: scan.Targets}
}

func TestReplacingIdenticalReportPreservesResolvedNoteGraphLinks(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	started := time.Now().UTC()
	scan := ScanRecord{
		ID: "scan-note-relink-1", EngagementID: "eng-note-relink-1", EngagementName: "authorized test",
		ProfileID: "web-application", Preset: "standard", Status: "running",
		ScopeYAML: "engagement:\n  name: authorized test\n  authorized: true\n", Targets: []string{"example.test"},
		Modules: []string{"dns-inventory"}, PlanJSON: []byte(`{"profile_id":"web-application"}`), StartedAt: started,
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Operations", Content: "See [[example.test]]."})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	reportValue := report.Report{
		ID: scan.ID, Title: "fixture", GeneratedAt: started,
		Assets: []report.Asset{{ID: "domain-example", Type: "domain", Name: "example.test", Confidence: 1}},
	}
	for iteration := 0; iteration < 2; iteration++ {
		if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, reportValue); err != nil {
			t.Fatalf("PersistScanReport(%d): %v", iteration, err)
		}
	}
	graph, err := store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
	if err != nil {
		t.Fatalf("GetDashboardGraph(): %v", err)
	}
	if len(graph.Edges) != 1 || graph.Edges[0].Source != "note-"+note.ID || graph.Edges[0].Target == "" {
		t.Fatalf("resolved note edge was lost after identical report replacement: %#v", graph.Edges)
	}
}

func TestUpdateScanStatusAcceptsPartialOutcome(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	scan := ScanRecord{
		ID: "scan-partial-status-1", EngagementID: "eng-partial-status-1", EngagementName: "authorized test",
		ProfileID: "postgresql", Status: "running", ScopeYAML: "engagement:\n  authorized: true\n",
		StartedAt: started,
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if err := store.UpdateScanStatus(ctx, scan.ID, "partial", started.Add(time.Minute), []byte(`{"incomplete_modules":1}`)); err != nil {
		t.Fatalf("UpdateScanStatus(partial): %v", err)
	}
	stored, err := store.GetScan(ctx, scan.ID)
	if err != nil {
		t.Fatalf("GetScan(): %v", err)
	}
	if stored.Status != "partial" {
		t.Fatalf("stored scan status = %q, want partial", stored.Status)
	}
}
