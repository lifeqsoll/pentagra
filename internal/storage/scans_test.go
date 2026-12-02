package storage

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"penta/internal/report"
)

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
	for iteration := 0; iteration < 2; iteration++ {
		if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, reportValue); err != nil {
			t.Fatalf("PersistScanReport(%d): %v", iteration, err)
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
