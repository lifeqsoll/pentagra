package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
)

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
		ID: "run-1", Title: "local fixture", GeneratedAt: started, Scope: report.AuditScope{Targets: []string{"example.test"}},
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
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, report.Report{ID: "run-1", Title: "latest empty snapshot", GeneratedAt: started.Add(time.Minute)}); err != nil {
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
