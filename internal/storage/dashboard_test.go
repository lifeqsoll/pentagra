package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
)

func TestGraphWhereKeepsSearchAndTypeFiltersParameterized(t *testing.T) {
	injected := `x%' OR 1=1 --`
	where, args := graphWhere(GraphQuery{Search: "  " + injected + "  ", Types: []string{"host", "finding' OR 1=1 --"}})
	want := "WHERE instr(lower(n.label), lower(?)) > 0 AND lower(n.type) IN (?,?)"
	if where != want || len(args) != 3 || args[0] != injected || args[1] != "host" || args[2] != "finding' OR 1=1 --" {
		t.Fatalf("graphWhere()=%q args=%#v, want parameterized filters %q", where, args, want)
	}
	if strings.Contains(where, injected) || strings.Contains(where, "finding'") {
		t.Fatalf("untrusted filter value was interpolated into SQL: %q", where)
	}
	if emptyWhere, emptyArgs := graphWhere(GraphQuery{}); emptyWhere != "" || len(emptyArgs) != 0 {
		t.Fatalf("empty graph query filters=%q/%#v, want empty", emptyWhere, emptyArgs)
	}
}

func TestDashboardReadsPersistedGraphAndRedactsEvidence(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	scan := ScanRecord{ID: "scan-dashboard-1", EngagementID: "eng-dashboard-1", EngagementName: "authorized", ProfileID: "web-application", Preset: "standard", Status: "completed", ScopeYAML: "engagement:\n  authorized: true\n", Targets: []string{"example.test"}, StartedAt: started, CompletedAt: started.Add(time.Minute)}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	reportValue := report.Report{
		ID: "dashboard-run", Title: "Dashboard fixture", GeneratedAt: started,
		Scope: report.AuditScope{Targets: []string{"example.test"}},
		Assets: []report.Asset{
			{ID: "domain-1", Type: "domain", Name: "example.test", Confidence: 1, EvidenceIDs: []string{"evidence-1"}},
			{ID: "ip-1", Type: "ip", Address: "192.0.2.8", Confidence: 1, EvidenceIDs: []string{"evidence-1"}},
			{ID: "host-1", Type: "host", Name: "example.test", Address: "192.0.2.8", Confidence: 1, EvidenceIDs: []string{"evidence-1"}, Services: []report.Service{{ID: "service-1", Port: 443, Protocol: "tcp", Name: "https", ConfidenceClass: report.ConfidenceSelfReported, ConfidenceRationale: "The banner may be spoofed.", VerificationStatus: report.VerificationUnverified, EvidenceIDs: []string{"evidence-1"}}}},
		},
		Evidence:  []report.Evidence{{ID: "evidence-1", Kind: "http-response", SourceTool: "fixture", CollectorID: "nmap", SourceType: report.EvidenceSourceSelfReported, ObservationType: "service_banner", ObservedValue: "PHP 7.4.33", Interpretation: "service claims PHP 7.4.33", ConfidenceClass: report.ConfidenceSelfReported, ConfidenceRationale: "The banner may be spoofed.", VerificationStatus: report.VerificationUnverified, Content: "Authorization: Bearer abcdefghijklmnop", CollectedAt: started}},
		Findings:  []report.Finding{{ID: "finding-1", Title: "Example finding", Description: "Fixture evidence confirms this configuration.", Rationale: "A test finding rationale.", Severity: "medium", Asset: "host-1", Service: "service-1", EvidenceID: "evidence-1", LifecycleEvidenceIDs: []string{"evidence-1"}, Status: report.FindingStatusUnderReview, Confidence: 0.9}},
		Relations: []report.Relation{{ID: "relation-1", FromID: "domain-1", ToID: "ip-1", Type: report.RelationResolvesTo, Source: "fixture", Confidence: 1, EvidenceIDs: []string{"evidence-1"}}},
	}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, reportValue); err != nil {
		t.Fatalf("PersistScanReport(): %v", err)
	}

	overview, err := store.GetDashboardOverview(ctx)
	if err != nil {
		t.Fatalf("GetDashboardOverview(): %v", err)
	}
	if overview.Assets != 4 || overview.Domains != 1 || overview.IPs != 1 || overview.Hosts != 1 || overview.Services != 1 || overview.Findings != 1 {
		t.Fatalf("unexpected overview counts: %+v", overview)
	}
	graph, err := store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
	if err != nil {
		t.Fatalf("GetDashboardGraph(): %v", err)
	}
	if len(graph.Nodes) != 6 || len(graph.Edges) < 2 {
		t.Fatalf("graph omitted persisted entities or evidence: nodes=%d edges=%d", len(graph.Nodes), len(graph.Edges))
	}
	if err := store.ValidateGraphIntegrity(ctx); err != nil {
		t.Fatalf("ValidateGraphIntegrity() rejected the persisted graph: %v", err)
	}
	var evidenceID string
	var serviceClass any
	for _, node := range graph.Nodes {
		if node.Confidence != nil {
			t.Errorf("dashboard exposed an uncalibrated numeric node confidence: %#v", node)
		}
		if node.Type == "evidence" {
			evidenceID = node.ID
		}
		if node.Type == "service" && node.Label == "https" {
			serviceClass = node.Metadata["confidence_class"]
		}
		if node.Type == "finding" {
			if node.Status != report.FindingStatusUnderReview || node.Metadata["classification"] != string(report.FindingPotentialIssue) {
				t.Fatalf("finding lifecycle/classification was not exposed to the Dashboard: %#v", node)
			}
			if refs, ok := node.Metadata["evidence_ids"].([]any); !ok || len(refs) != 1 {
				t.Fatalf("finding evidence references were not exposed to the Dashboard: %#v", node.Metadata["evidence_ids"])
			}
			if refs, ok := node.Metadata["lifecycle_evidence_ids"].([]any); !ok || len(refs) != 1 {
				t.Fatalf("finding lifecycle evidence was not exposed to the Dashboard: %#v", node.Metadata["lifecycle_evidence_ids"])
			}
		}
	}
	for _, edge := range graph.Edges {
		if edge.Confidence != nil {
			t.Errorf("dashboard exposed an uncalibrated numeric relation confidence: %#v", edge)
		}
	}
	if serviceClass != string(report.ConfidenceSelfReported) {
		t.Fatalf("service confidence classification was not persisted: %#v", serviceClass)
	}
	if evidenceID == "" {
		t.Fatal("graph has no evidence node")
	}
	evidence, err := store.GetDashboardEvidence(ctx, evidenceID)
	if err != nil {
		t.Fatalf("GetDashboardEvidence(): %v", err)
	}
	if strings.Contains(evidence.Content, "abcdefghijklmnop") || !strings.Contains(evidence.Content, "[REDACTED]") {
		t.Fatalf("evidence secret was not redacted: %q", evidence.Content)
	}
	if evidence.Metadata["collector_id"] != "nmap" || evidence.Metadata["source_type"] != report.EvidenceSourceSelfReported || evidence.Metadata["interpretation"] != "service claims PHP 7.4.33" {
		t.Fatalf("evidence provenance was not persisted for the Dashboard: %#v", evidence.Metadata)
	}
	scans, err := store.ListDashboardScans(ctx, 10)
	if err != nil || len(scans) != 1 || scans[0].ID != scan.ID || scans[0].Status != "completed" || scans[0].Engagement != scan.EngagementName {
		t.Fatalf("ListDashboardScans() = %#v, %v", scans, err)
	}
	timeline, err := store.ListDashboardTimeline(ctx, 100)
	if err != nil || len(timeline) < 3 {
		t.Fatalf("ListDashboardTimeline() omitted scan and entity events: %#v, %v", timeline, err)
	}
	foundFinding := false
	for _, event := range timeline {
		if event.Label == "Example finding" && event.EventType == "finding" {
			foundFinding = true
			if event.Timestamp == nil || !event.Timestamp.Equal(started) {
				t.Fatalf("finding timeline event lost its report observation time: %#v", event)
			}
		}
	}
	if !foundFinding {
		t.Fatalf("timeline omitted finding event: %#v", timeline)
	}
}

func TestValidateGraphIntegrityAcceptsEmptyAndLargeSyntheticGraphs(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.ValidateGraphIntegrity(ctx); err != nil {
		t.Fatalf("empty graph should be valid: %v", err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx(): %v", err)
	}
	const nodeCount = 2500
	for index := 0; index < nodeCount; index++ {
		id := fmt.Sprintf("synthetic-node-%04d", index)
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_nodes(id, type, label) VALUES (?, 'synthetic', ?)`, id, id); err != nil {
			tx.Rollback()
			t.Fatalf("insert synthetic node %d: %v", index, err)
		}
	}
	for index := 0; index < nodeCount-1; index++ {
		id := fmt.Sprintf("synthetic-edge-%04d", index)
		source, target := fmt.Sprintf("synthetic-node-%04d", index), fmt.Sprintf("synthetic-node-%04d", index+1)
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_edges(id, source_id, target_id, type) VALUES (?, ?, ?, 'RELATED_TO')`, id, source, target); err != nil {
			tx.Rollback()
			t.Fatalf("insert synthetic edge %d: %v", index, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit(): %v", err)
	}
	if err := store.ValidateGraphIntegrity(ctx); err != nil {
		t.Fatalf("large valid synthetic graph should pass integrity check: %v", err)
	}
}

func TestValidateGraphIntegrityDetectsMissingGraphNodes(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatalf("disable foreign keys for synthetic corruption fixture: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO graph_edges(id, source_id, target_id, type) VALUES ('missing-node-edge', 'missing-source', 'missing-target', 'RELATED_TO')`); err != nil {
		t.Fatalf("insert missing-node fixture: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `PRAGMA foreign_keys=ON`); err != nil {
		t.Fatalf("restore foreign keys after synthetic corruption fixture: %v", err)
	}
	if err := store.ValidateGraphIntegrity(ctx); err == nil || !strings.Contains(err.Error(), "foreign key violation in graph_edges") {
		t.Fatalf("ValidateGraphIntegrity() error = %v, want graph edge FK violation", err)
	}
}

func TestValidateGraphIntegrityRejectsEvidenceEdgeToNonEvidenceNode(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	scan := ScanRecord{
		ID: "scan-invalid-evidence-edge", EngagementID: "eng-invalid-evidence-edge", EngagementName: "local fixture",
		ProfileID: "web-application", Preset: "passive", Status: "completed",
		ScopeYAML: "engagement:\n  authorized: true\n", Targets: []string{"127.0.0.1"},
		StartedAt: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	for _, node := range []struct{ id, kind string }{{"asset-node", "host"}, {"wrong-evidence-node", "host"}} {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO graph_nodes(id, scan_id, type, label) VALUES (?, ?, ?, ?)`, node.id, scan.ID, node.kind, node.id); err != nil {
			t.Fatalf("insert %s: %v", node.id, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO graph_edges(id, source_id, target_id, type) VALUES ('invalid-evidence-edge', 'asset-node', 'wrong-evidence-node', 'EVIDENCED_BY')`); err != nil {
		t.Fatalf("insert semantically invalid but foreign-key-valid edge: %v", err)
	}
	if err := store.ValidateGraphIntegrity(ctx); err == nil || !strings.Contains(err.Error(), "does not target evidence from the same scan") {
		t.Fatalf("ValidateGraphIntegrity() error = %v, want evidence target violation", err)
	}
}

func TestValidateGraphIntegrityRequiresEvidenceNodesAndRecordsToMatch(t *testing.T) {
	for _, fixture := range []struct {
		name       string
		insertSQL  string
		arguments  func(string) []any
		wantPhrase string
	}{
		{
			name:       "evidence node without record",
			insertSQL:  `INSERT INTO graph_nodes(id, scan_id, type, label) VALUES (?, ?, 'evidence', 'synthetic orphan')`,
			arguments:  func(scanID string) []any { return []any{"orphan-evidence-node", scanID} },
			wantPhrase: "has no matching evidence record",
		},
		{
			name:      "evidence record without node",
			insertSQL: `INSERT INTO evidence(id, scan_id, kind, content, created_at) VALUES (?, ?, 'fixture', 'synthetic', ?)`,
			arguments: func(scanID string) []any {
				return []any{"orphan-evidence-record", scanID, formatTime(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))}
			},
			wantPhrase: "has no matching graph node",
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
			if err != nil {
				t.Fatalf("Open(): %v", err)
			}
			defer store.Close()
			ctx := context.Background()
			scan := ScanRecord{
				ID: "scan-evidence-integrity", EngagementID: "eng-evidence-integrity", EngagementName: "fixture lab",
				ProfileID: "web-application", Status: "completed", ScopeYAML: "engagement:\n  authorized: true\n",
				Targets: []string{"127.0.0.1"}, StartedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
			}
			if err := store.CreateScan(ctx, scan); err != nil {
				t.Fatalf("CreateScan(): %v", err)
			}
			if _, err := store.db.ExecContext(ctx, fixture.insertSQL, fixture.arguments(scan.ID)...); err != nil {
				t.Fatalf("insert integrity fixture: %v", err)
			}
			if err := store.ValidateGraphIntegrity(ctx); err == nil || !strings.Contains(err.Error(), fixture.wantPhrase) {
				t.Fatalf("ValidateGraphIntegrity() error=%v, want %q", err, fixture.wantPhrase)
			}
		})
	}
}

func TestDashboardNotesValidateVersionAndLinkMetadata(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Database review", Content: "See [[PostgreSQL]] and [[Finding-001]].", Tags: []string{"database", "security"}})
	if err != nil {
		t.Fatalf("SaveDashboardNote(create): %v", err)
	}
	if note.ID == "" || len(note.Links) != 2 || len(note.Tags) != 2 {
		t.Fatalf("created note metadata is incomplete: %+v", note)
	}
	graph, err := store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
	if err != nil {
		t.Fatalf("GetDashboardGraph(): %v", err)
	}
	if len(graph.Nodes) != 3 || len(graph.Edges) != 2 {
		t.Fatalf("explicit note links were not added to the graph: nodes=%d edges=%d", len(graph.Nodes), len(graph.Edges))
	}
	if _, err := store.SaveDashboardNote(ctx, DashboardNote{ID: note.ID, Title: note.Title, Content: note.Content, Tags: note.Tags}); err != nil {
		t.Fatalf("SaveDashboardNote(unchanged autosave): %v", err)
	}
	history, err := store.GetDashboardNoteHistory(ctx, note.ID)
	if err != nil || len(history) != 1 {
		t.Fatalf("unchanged autosave should not add a history revision: %#v, %v", history, err)
	}
	updated, err := store.SaveDashboardNote(ctx, DashboardNote{ID: note.ID, Title: "Database review", Content: "Reviewed [[PostgreSQL]].", Tags: []string{"database"}})
	if err != nil {
		t.Fatalf("SaveDashboardNote(update): %v", err)
	}
	if updated.ID != note.ID || len(updated.Links) != 1 || len(updated.Tags) != 1 {
		t.Fatalf("updated note metadata is incorrect: %+v", updated)
	}
	history, err = store.GetDashboardNoteHistory(ctx, note.ID)
	if err != nil || len(history) != 2 {
		t.Fatalf("GetDashboardNoteHistory() = %#v, %v", history, err)
	}
	notes, err := store.ListDashboardNotes(ctx, "postgresql", 10)
	if err != nil || len(notes) != 1 || notes[0].ID != note.ID {
		t.Fatalf("ListDashboardNotes() = %#v, %v", notes, err)
	}
	if _, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "", Content: "missing title"}); err == nil {
		t.Fatal("SaveDashboardNote accepted an empty title")
	}
}

func TestSaveDashboardNoteRollsBackRelatedRowsAfterInjectedEdgeFailure(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Original note", Content: "Original [[Old reference]].", Tags: []string{"baseline"}})
	if err != nil {
		t.Fatalf("SaveDashboardNote(original): %v", err)
	}
	triggerSQL := `CREATE TRIGGER fail_note_edge BEFORE INSERT ON graph_edges WHEN NEW.source_id='note-` + note.ID + `' BEGIN SELECT RAISE(ABORT, 'synthetic note edge failure'); END`
	if _, err := store.db.ExecContext(ctx, triggerSQL); err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}
	if _, err := store.SaveDashboardNote(ctx, DashboardNote{ID: note.ID, Title: "Replacement note", Content: "Replacement [[New reference]].", Tags: []string{"replacement"}}); err == nil {
		t.Fatal("SaveDashboardNote() succeeded despite the injected graph-edge failure")
	}
	saved, err := store.GetDashboardNote(ctx, note.ID)
	if err != nil || saved.Title != "Original note" || saved.Content != "Original [[Old reference]]." || len(saved.Tags) != 1 || saved.Tags[0] != "baseline" || len(saved.Links) != 1 || saved.Links[0] != "old reference" {
		t.Fatalf("failed note update changed the saved note: saved=%+v error=%v", saved, err)
	}
	history, err := store.GetDashboardNoteHistory(ctx, note.ID)
	if err != nil || len(history) != 1 || history[0].Title != "Original note" {
		t.Fatalf("failed note update changed history: history=%+v error=%v", history, err)
	}
	graph, err := store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
	if err != nil || len(graph.Nodes) != 2 || len(graph.Edges) != 1 {
		t.Fatalf("failed note update changed graph shape: nodes=%d edges=%d error=%v", len(graph.Nodes), len(graph.Edges), err)
	}
	labels := map[string]bool{}
	for _, node := range graph.Nodes {
		labels[node.Label] = true
	}
	if !labels["Original note"] || !labels["Old reference"] || labels["Replacement note"] || labels["New reference"] {
		t.Fatalf("failed note update changed graph labels: %+v", graph.Nodes)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fail_note_edge`); err != nil {
		t.Fatalf("remove failure trigger: %v", err)
	}
	updated, err := store.SaveDashboardNote(ctx, DashboardNote{ID: note.ID, Title: "Replacement note", Content: "Replacement [[New reference]].", Tags: []string{"replacement"}})
	if err != nil || updated.Title != "Replacement note" || len(updated.Tags) != 1 || updated.Tags[0] != "replacement" || len(updated.Links) != 1 || updated.Links[0] != "new reference" {
		t.Fatalf("retry did not persist replacement note: updated=%+v error=%v", updated, err)
	}
	history, err = store.GetDashboardNoteHistory(ctx, note.ID)
	if err != nil || len(history) != 2 || history[0].Title != "Replacement note" || history[0].Revision != 2 {
		t.Fatalf("retry did not persist exactly one history revision: history=%+v error=%v", history, err)
	}
	graph, err = store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
	if err != nil || len(graph.Nodes) != 2 || len(graph.Edges) != 1 {
		t.Fatalf("retry did not replace graph links: nodes=%d edges=%d error=%v", len(graph.Nodes), len(graph.Edges), err)
	}
}

func TestDashboardWikilinksResolveToCreatedNotesAndBacklinks(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	source, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Operations map", Content: "Review [[Database review]]."})
	if err != nil {
		t.Fatalf("SaveDashboardNote(source): %v", err)
	}
	target, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Database review", Content: "Audit notes."})
	if err != nil {
		t.Fatalf("SaveDashboardNote(target): %v", err)
	}
	graph, err := store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
	if err != nil {
		t.Fatalf("GetDashboardGraph(): %v", err)
	}
	if len(graph.Nodes) != 2 || len(graph.Edges) != 1 || graph.Edges[0].Type != "RELATED_TO" {
		t.Fatalf("resolved note link graph is incorrect: %+v", graph)
	}
	updatedTarget, err := store.GetDashboardNote(ctx, target.ID)
	if err != nil || len(updatedTarget.Backlinks) != 1 || updatedTarget.Backlinks[0] != source.Title {
		t.Fatalf("target note backlinks = %#v, %v", updatedTarget.Backlinks, err)
	}
}

func TestDeletingLinkedNotePreservesIncomingReference(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	source, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Operations map", Content: "Review [[Database review]]."})
	if err != nil {
		t.Fatalf("SaveDashboardNote(source): %v", err)
	}
	target, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Database review", Content: "Audit notes."})
	if err != nil {
		t.Fatalf("SaveDashboardNote(target): %v", err)
	}
	if err := store.DeleteDashboardNote(ctx, target.ID); err != nil {
		t.Fatalf("DeleteDashboardNote(): %v", err)
	}
	updatedSource, err := store.GetDashboardNote(ctx, source.ID)
	if err != nil || len(updatedSource.Links) != 1 || updatedSource.Links[0] != "Database review" {
		t.Fatalf("incoming link lost its target title: %+v, %v", updatedSource, err)
	}
	graph, err := store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
	if err != nil {
		t.Fatalf("GetDashboardGraph(): %v", err)
	}
	if len(graph.Nodes) != 2 || len(graph.Edges) != 1 || graph.Edges[0].Type != "RELATED_TO" {
		t.Fatalf("deleted note did not leave a single unresolved reference: %+v", graph)
	}
	if graph.Nodes[1].Type != "reference" && graph.Nodes[0].Type != "reference" {
		t.Fatalf("unresolved reference graph node is missing: %+v", graph.Nodes)
	}
}

func TestDeleteDashboardNoteRollsBackRelatedRowsAfterInjectedEdgeFailure(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	source, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Operations map", Content: "Review [[Database review]]."})
	if err != nil {
		t.Fatalf("SaveDashboardNote(source): %v", err)
	}
	target, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Database review", Content: "Audit notes."})
	if err != nil {
		t.Fatalf("SaveDashboardNote(target): %v", err)
	}
	triggerSQL := `CREATE TRIGGER fail_delete_note_edge BEFORE INSERT ON graph_edges WHEN NEW.source_id='note-` + source.ID + `' BEGIN SELECT RAISE(ABORT, 'synthetic delete edge failure'); END`
	if _, err := store.db.ExecContext(ctx, triggerSQL); err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}
	if err := store.DeleteDashboardNote(ctx, target.ID); err == nil {
		t.Fatal("DeleteDashboardNote() succeeded despite the injected incoming-edge failure")
	}
	if _, err := store.GetDashboardNote(ctx, target.ID); err != nil {
		t.Fatalf("failed deletion removed target note: %v", err)
	}
	updatedSource, err := store.GetDashboardNote(ctx, source.ID)
	if err != nil || len(updatedSource.Links) != 1 || updatedSource.Links[0] != "Database review" || len(updatedSource.Backlinks) != 0 {
		t.Fatalf("failed deletion changed source note links: source=%+v error=%v", updatedSource, err)
	}
	graph, err := store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
	if err != nil || len(graph.Nodes) != 2 || len(graph.Edges) != 1 {
		t.Fatalf("failed deletion changed graph: nodes=%d edges=%d error=%v", len(graph.Nodes), len(graph.Edges), err)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fail_delete_note_edge`); err != nil {
		t.Fatalf("remove failure trigger: %v", err)
	}
	if err := store.DeleteDashboardNote(ctx, target.ID); err != nil {
		t.Fatalf("retry DeleteDashboardNote(): %v", err)
	}
	if _, err := store.GetDashboardNote(ctx, target.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("retried deletion GetDashboardNote() error=%v, want sql.ErrNoRows", err)
	}
	updatedSource, err = store.GetDashboardNote(ctx, source.ID)
	if err != nil || len(updatedSource.Links) != 1 || updatedSource.Links[0] != "Database review" {
		t.Fatalf("retried deletion did not preserve incoming title: source=%+v error=%v", updatedSource, err)
	}
	graph, err = store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
	if err != nil || len(graph.Nodes) != 2 || len(graph.Edges) != 1 {
		t.Fatalf("retried deletion did not create one unresolved reference: nodes=%d edges=%d error=%v", len(graph.Nodes), len(graph.Edges), err)
	}
}

func TestUpdatingNoteAfterConcurrentDeleteDoesNotResurrectIt(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Race fixture", Content: "Original content"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteDashboardNote(ctx, note.ID); err != nil {
		t.Fatal(err)
	}
	_, err = store.SaveDashboardNote(ctx, DashboardNote{ID: note.ID, Title: "Race fixture", Content: "Late autosave"})
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("SaveDashboardNote() error = %v, want sql.ErrNoRows after delete", err)
	}
	if _, err := store.GetDashboardNote(ctx, note.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetDashboardNote() error = %v, deleted note was recreated", err)
	}
}

func TestDashboardNoteAttachmentsAreBoundedRedactedAndStoredInDatabase(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Attachment note"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	attachment, err := store.SaveDashboardAttachment(ctx, note.ID, "evidence.md", []byte("token=very-secret-value\nEvidence note."))
	if err != nil {
		t.Fatalf("SaveDashboardAttachment(): %v", err)
	}
	if attachment.ID == "" || attachment.Size == 0 || attachment.SHA256 == "" {
		t.Fatalf("attachment metadata is incomplete: %+v", attachment)
	}
	stored, err := store.GetDashboardAttachment(ctx, note.ID, attachment.ID)
	if err != nil {
		t.Fatalf("GetDashboardAttachment(): %v", err)
	}
	if strings.Contains(string(stored.Content), "very-secret-value") || !strings.Contains(string(stored.Content), "[REDACTED]") {
		t.Fatalf("text attachment secret was not redacted: %s", stored.Content)
	}
	listed, err := store.ListDashboardAttachments(ctx, note.ID)
	if err != nil || len(listed) != 1 || listed[0].ID != attachment.ID {
		t.Fatalf("ListDashboardAttachments() = %#v, %v", listed, err)
	}
	exportedNotes, err := store.ListDashboardNotesForExport(ctx)
	if err != nil || len(exportedNotes) != 1 || len(exportedNotes[0].Attachments) != 1 || string(exportedNotes[0].Attachments[0].Content) != string(stored.Content) {
		t.Fatalf("ListDashboardNotesForExport() omitted or changed the attachment: %#v, %v", exportedNotes, err)
	}
	if _, err := store.SaveDashboardAttachment(ctx, note.ID, "../../outside.txt", []byte("outside")); err == nil {
		t.Fatal("unsafe attachment filename was accepted")
	}
	if _, err := store.SaveDashboardAttachment(ctx, note.ID, "payload.exe", []byte("unsafe")); err == nil {
		t.Fatal("unsupported attachment type was accepted")
	}
	if err := store.DeleteDashboardAttachment(ctx, note.ID, attachment.ID); err != nil {
		t.Fatalf("DeleteDashboardAttachment(): %v", err)
	}
}

func TestStoredLegacyTextAttachmentsAreRedactedOnReadAndExport(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Legacy attachment"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	const secret = "fixture-legacy-attachment-secret"
	content := []byte("token=" + secret)
	const attachmentID = "attachment-legacy-text"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, attachmentID, note.ID, "legacy.txt", "text/plain; charset=utf-8", len(content), strings.Repeat("a", 64), content, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic legacy attachment: %v", err)
	}
	stored, err := store.GetDashboardAttachment(ctx, note.ID, attachmentID)
	if err != nil {
		t.Fatalf("GetDashboardAttachment(): %v", err)
	}
	if strings.Contains(string(stored.Content), secret) || !strings.Contains(string(stored.Content), "[REDACTED]") {
		t.Errorf("legacy text attachment was not redacted on read: %s", stored.Content)
	}
	exported, err := store.ListDashboardNotesForExport(ctx)
	if err != nil || len(exported) != 1 || len(exported[0].Attachments) != 1 {
		t.Fatalf("ListDashboardNotesForExport() = %#v, %v", exported, err)
	}
	if strings.Contains(string(exported[0].Attachments[0].Content), secret) || !strings.Contains(string(exported[0].Attachments[0].Content), "[REDACTED]") {
		t.Fatalf("legacy text attachment was not redacted for export: %s", exported[0].Attachments[0].Content)
	}
}

func TestLegacyTextAttachmentRedactsWithMismatchedContentType(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Mismatched attachment metadata"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	const secret = "fixture-mismatched-attachment-secret"
	content := []byte("token=" + secret)
	const attachmentID = "attachment-mismatched-mime"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, attachmentID, note.ID, "legacy.txt", "application/octet-stream", len(content), strings.Repeat("a", 64), content, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic legacy attachment: %v", err)
	}
	stored, err := store.GetDashboardAttachment(ctx, note.ID, attachmentID)
	if err != nil {
		t.Fatalf("GetDashboardAttachment(): %v", err)
	}
	if strings.Contains(string(stored.Content), secret) {
		t.Errorf("GetDashboardAttachment() leaked credential from text filename with mismatched content type: %s", stored.Content)
	}
	exported, err := store.ListDashboardNotesForExport(ctx)
	if err != nil || len(exported) != 1 || len(exported[0].Attachments) != 1 {
		t.Fatalf("ListDashboardNotesForExport() = %#v, %v", exported, err)
	}
	if strings.Contains(string(exported[0].Attachments[0].Content), secret) {
		t.Errorf("ListDashboardNotesForExport() leaked credential from text filename with mismatched content type: %s", exported[0].Attachments[0].Content)
	}
}

func TestLegacyInvalidUTF8TextAttachmentStillRedactsCredentials(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Invalid UTF-8 attachment"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	const secret = "fixture-invalid-utf8-attachment-secret"
	content := append([]byte("token="+secret), 0xff)
	const attachmentID = "attachment-invalid-utf8-text"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, attachmentID, note.ID, "legacy.txt", "application/octet-stream", len(content), strings.Repeat("a", 64), content, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic invalid UTF-8 text attachment: %v", err)
	}
	stored, err := store.GetDashboardAttachment(ctx, note.ID, attachmentID)
	if err != nil {
		t.Fatalf("GetDashboardAttachment(): %v", err)
	}
	if strings.Contains(string(stored.Content), secret) || !strings.Contains(string(stored.Content), "[REDACTED]") {
		t.Errorf("GetDashboardAttachment() leaked credential from invalid UTF-8 text: %q", stored.Content)
	}
	exported, err := store.ListDashboardNotesForExport(ctx)
	if err != nil || len(exported) != 1 || len(exported[0].Attachments) != 1 {
		t.Fatalf("ListDashboardNotesForExport() = %#v, %v", exported, err)
	}
	if strings.Contains(string(exported[0].Attachments[0].Content), secret) || !strings.Contains(string(exported[0].Attachments[0].Content), "[REDACTED]") {
		t.Errorf("ListDashboardNotesForExport() leaked credential from invalid UTF-8 text: %q", exported[0].Attachments[0].Content)
	}
}

func TestTextAttachmentRedactionCannotExceedAttachmentLimit(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Near-limit attachment"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	const secretChunk = "token=a,"
	content := []byte(strings.Repeat(secretChunk, MaxDashboardAttachmentBytes/len(secretChunk)))
	if len(content) != MaxDashboardAttachmentBytes {
		t.Fatalf("synthetic attachment size = %d, want %d", len(content), MaxDashboardAttachmentBytes)
	}
	const attachmentID = "attachment-near-limit"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, attachmentID, note.ID, "large.txt", "text/plain; charset=utf-8", len(content), strings.Repeat("a", 64), content, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic near-limit attachment: %v", err)
	}
	if attachment, err := store.GetDashboardAttachment(ctx, note.ID, attachmentID); err == nil {
		t.Errorf("GetDashboardAttachment() returned redacted content of %d bytes; want fail-closed at %d", len(attachment.Content), MaxDashboardAttachmentBytes)
	}
	if notes, err := store.ListDashboardNotesForExport(ctx); err == nil {
		t.Fatalf("ListDashboardNotesForExport() returned redacted attachment of %d bytes; want fail-closed at %d", len(notes[0].Attachments[0].Content), MaxDashboardAttachmentBytes)
	}
}

func TestDashboardAttachmentExportRejectsOversizedLegacyBlob(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Oversized legacy attachment"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	content := make([]byte, MaxDashboardAttachmentBytes+1)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, "attachment-oversized", note.ID, "large.pdf", "application/pdf", MaxDashboardAttachmentBytes, strings.Repeat("a", 64), content, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic oversized legacy attachment: %v", err)
	}
	if _, err := store.GetDashboardAttachment(ctx, note.ID, "attachment-oversized"); err == nil {
		t.Fatal("GetDashboardAttachment() accepted an oversized legacy BLOB")
	}
	if _, err := store.ListDashboardNotesForExport(ctx); err == nil {
		t.Fatal("ListDashboardNotesForExport() accepted an oversized legacy BLOB")
	}
}

func TestStoredAttachmentReadsRejectSensitiveLegacyMIMEParameters(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Sensitive MIME parameter"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	const secret = "fixture-sensitive-mime-secret"
	content := []byte("legacy text")
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, "attachment-sensitive-mime", note.ID, "legacy.txt", "text/plain; charset=utf-8; token="+secret, len(content), strings.Repeat("a", 64), content, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic sensitive MIME metadata: %v", err)
	}
	if attachment, err := store.GetDashboardAttachment(ctx, note.ID, "attachment-sensitive-mime"); err == nil {
		t.Errorf("GetDashboardAttachment() accepted sensitive MIME parameter %q", attachment.ContentType)
	}
	if attachments, err := store.ListDashboardAttachments(ctx, note.ID); err == nil {
		t.Errorf("ListDashboardAttachments() returned sensitive MIME parameter: %#v", attachments)
	}
	if notes, err := store.ListDashboardNotesForExport(ctx); err == nil {
		t.Errorf("ListDashboardNotesForExport() returned sensitive MIME parameter: %#v", notes[0].Attachments)
	}
}

func TestStoredAttachmentReadsRejectInvalidLegacySHA256(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Invalid SHA fixture"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	content := []byte("legacy binary")
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, "attachment-invalid-sha", note.ID, "legacy.txt", "text/plain; charset=utf-8", len(content), strings.Repeat("z", 64), content, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic invalid SHA-256 metadata: %v", err)
	}
	if _, err := store.GetDashboardAttachment(ctx, note.ID, "attachment-invalid-sha"); err == nil {
		t.Error("GetDashboardAttachment() accepted non-hex SHA-256 metadata")
	}
	if _, err := store.ListDashboardAttachments(ctx, note.ID); err == nil {
		t.Error("ListDashboardAttachments() accepted non-hex SHA-256 metadata")
	}
	if _, err := store.ListDashboardNotesForExport(ctx); err == nil {
		t.Error("ListDashboardNotesForExport() accepted non-hex SHA-256 metadata")
	}
}

func TestStoredAttachmentListDoesNotExposeCredentialShapedLegacySHA256(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Credential-shaped hash fixture"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	const credential = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	content := []byte("ordinary attachment body")
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, "attachment-credential-hash", note.ID, "legacy.txt", "text/plain; charset=utf-8", len(content), credential, content, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic credential-shaped SHA-256 metadata: %v", err)
	}
	listed, err := store.ListDashboardAttachments(ctx, note.ID)
	if err != nil {
		t.Fatalf("ListDashboardAttachments(): %v", err)
	}
	if len(listed) != 1 || listed[0].SHA256 != "" {
		t.Fatalf("ListDashboardAttachments() exposed unverified digest %q; want empty digest", listed[0].SHA256)
	}
	read, err := store.GetDashboardAttachment(ctx, note.ID, "attachment-credential-hash")
	if err != nil {
		t.Fatalf("GetDashboardAttachment(): %v", err)
	}
	exported, err := store.ListDashboardNotesForExport(ctx)
	if err != nil {
		t.Fatalf("ListDashboardNotesForExport(): %v", err)
	}
	if len(exported) != 1 || len(exported[0].Attachments) != 1 {
		t.Fatalf("export returned unexpected attachments: %#v", exported)
	}
	for sink, digest := range map[string]string{"read": read.SHA256, "export": exported[0].Attachments[0].SHA256} {
		if digest == credential || len(digest) != 64 {
			t.Errorf("%s exposed stored digest %q instead of a recomputed SHA-256", sink, digest)
		}
	}
}

func TestDashboardAttachmentListsRejectExcessiveLegacyRowsBeforeReturning(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Attachment list cap"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	const attachmentCount = maxNoteExportFiles + 1
	for index := 0; index < attachmentCount; index++ {
		id := fmt.Sprintf("attachment-cap-%04d", index)
		filename := fmt.Sprintf("file-%04d.txt", index)
		if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, 1, ?, X'78', ?)`, id, note.ID, filename, "text/plain; charset=utf-8", strings.Repeat("a", 64), formatTime(time.Now().UTC())); err != nil {
			t.Fatalf("insert synthetic attachment %d: %v", index, err)
		}
	}
	if attachments, err := store.ListDashboardAttachments(ctx, note.ID); err == nil {
		t.Fatalf("ListDashboardAttachments() returned %d rows; want controlled limit error", len(attachments))
	}
	if _, err := store.ListDashboardNotesForExport(ctx); !errors.Is(err, ErrDashboardNoteExportLimit) {
		t.Fatalf("ListDashboardNotesForExport() error = %v, want ErrDashboardNoteExportLimit", err)
	}
}

func TestDashboardNoteExportRejectsRawAttachmentBytesAboveArchiveLimit(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Raw attachment archive cap"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	const attachmentCount = 7
	for index := 0; index < attachmentCount; index++ {
		id := fmt.Sprintf("attachment-bytes-%04d", index)
		filename := fmt.Sprintf("file-%04d.pdf", index)
		if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, zeroblob(?), ?)`, id, note.ID, filename, "application/pdf", MaxDashboardAttachmentBytes, strings.Repeat("a", 64), MaxDashboardAttachmentBytes, formatTime(time.Now().UTC())); err != nil {
			t.Fatalf("insert synthetic attachment %d: %v", index, err)
		}
	}
	if _, err := store.ListDashboardNotesForExport(ctx); !errors.Is(err, ErrDashboardNoteExportLimit) {
		t.Fatalf("ListDashboardNotesForExport() error = %v, want ErrDashboardNoteExportLimit", err)
	}
}

func TestDashboardNoteExportRejectsExcessiveLegacyTagsBeforeReturning(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Legacy export tag cap"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	for index := 0; index < 33; index++ {
		tag := fmt.Sprintf("legacy-tag-%02d", index)
		if _, err := store.db.ExecContext(ctx, `INSERT INTO note_tags(id, note_id, tag) VALUES (?, ?, ?)`, fmt.Sprintf("legacy-export-tag-%02d", index), note.ID, tag); err != nil {
			t.Fatalf("insert synthetic legacy tag %d: %v", index, err)
		}
	}
	if _, err := store.ListDashboardNotesForExport(ctx); !errors.Is(err, ErrDashboardNoteExportLimit) {
		t.Fatalf("ListDashboardNotesForExport() error = %v, want ErrDashboardNoteExportLimit", err)
	}
}

func TestSaveDashboardNoteRejectsOversizedRedactedContent(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	content := strings.Repeat("token=a,", maxNoteContentBytes/len("token=a,"))
	if len(content) != maxNoteContentBytes {
		t.Fatalf("synthetic note size = %d, want %d", len(content), maxNoteContentBytes)
	}
	if note, err := store.SaveDashboardNote(context.Background(), DashboardNote{Title: "Near-limit redacted note", Content: content}); err == nil {
		t.Fatalf("SaveDashboardNote() stored %d bytes after redaction; want fail-closed at %d", len(note.Content), maxNoteContentBytes)
	}
}

func TestDashboardNoteReadsRejectOversizedLegacyContent(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	content := strings.Repeat("x", maxNoteContentBytes+1)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO notes(id, title, content, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, "note-oversized-legacy", "Oversized legacy note", content, formatTime(time.Now().UTC()), formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic oversized legacy note: %v", err)
	}
	if _, err := store.GetDashboardNote(ctx, "note-oversized-legacy"); err == nil {
		t.Error("GetDashboardNote() accepted oversized legacy content")
	}
	if _, err := store.ListDashboardNotes(ctx, "", 1); err == nil {
		t.Error("ListDashboardNotes() accepted oversized legacy content")
	}
	if _, err := store.ListDashboardNotes(ctx, "Oversized", 1); err == nil {
		t.Error("ListDashboardNotes() silently omitted oversized matching legacy content")
	}
}

func TestDashboardNoteHistoryRejectsOversizedLegacyContent(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "History fixture"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	content := strings.Repeat("x", maxNoteContentBytes+1)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_versions(note_id, revision, title, content, tags_json, updated_at) VALUES (?, ?, ?, ?, ?, ?)`, note.ID, 99, "Oversized history", content, "[]", formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic oversized note history: %v", err)
	}
	if history, err := store.GetDashboardNoteHistory(ctx, note.ID); err == nil {
		t.Fatalf("GetDashboardNoteHistory() returned %d rows with oversized content", len(history))
	}
}

func TestSaveDashboardNoteRejectsOversizedLegacyPreviousVersionFields(t *testing.T) {
	fixtures := []struct {
		name    string
		title   string
		content string
		tags    string
	}{
		{name: "title", title: strings.Repeat("t", maxNoteTitleBytes+1), content: "body", tags: "[]"},
		{name: "content", title: "title", content: strings.Repeat("c", maxNoteContentBytes+1), tags: "[]"},
		{name: "tags_json", title: "title", content: "body", tags: `[` + strings.Repeat(" ", (16<<10)+1) + `]`},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
			if err != nil {
				t.Fatalf("Open(): %v", err)
			}
			defer store.Close()
			ctx := context.Background()
			note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Version guard", Content: "before"})
			if err != nil {
				t.Fatalf("SaveDashboardNote(create): %v", err)
			}
			if _, err := store.db.ExecContext(ctx, `INSERT INTO note_versions(note_id, revision, title, content, tags_json, updated_at) VALUES (?, ?, ?, ?, ?, ?)`, note.ID, 99, fixture.title, fixture.content, fixture.tags, formatTime(time.Now().UTC())); err != nil {
				t.Fatalf("insert synthetic oversized history version: %v", err)
			}
			if _, err := store.SaveDashboardNote(ctx, DashboardNote{ID: note.ID, Title: "Version guard", Content: "after"}); err == nil {
				t.Fatal("SaveDashboardNote() accepted oversized fields from the latest legacy version")
			}
			var storedContent string
			if err := store.db.QueryRowContext(ctx, `SELECT content FROM notes WHERE id=?`, note.ID).Scan(&storedContent); err != nil {
				t.Fatalf("read note after rejected update: %v", err)
			}
			if storedContent != "before" {
				t.Fatalf("rejected update changed stored note content to %q", storedContent)
			}
		})
	}
}

func TestDashboardNoteHistoryRedactsLegacyTags(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Legacy history tags"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	const secret = "fixture-legacy-history-tag-secret"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_versions(note_id, revision, title, content, tags_json, updated_at) VALUES (?, ?, ?, ?, ?, ?)`, note.ID, 99, "History fixture", "body", `["token=`+secret+`"]`, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic legacy history tag: %v", err)
	}
	history, err := store.GetDashboardNoteHistory(ctx, note.ID)
	if err != nil || len(history) < 1 {
		t.Fatalf("GetDashboardNoteHistory() = %#v, %v", history, err)
	}
	for _, version := range history {
		if strings.Contains(strings.Join(version.Tags, ","), secret) {
			t.Fatalf("GetDashboardNoteHistory() leaked credential-shaped legacy tag: %#v", version.Tags)
		}
	}
}

func TestDashboardNoteHistoryCountsRedactedTextTowardAggregateLimit(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Expanded history"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	content := strings.Repeat("token=a,", (100<<10)/len("token=a,"))
	if len(content) != 100<<10 {
		t.Fatalf("synthetic note size = %d, want %d", len(content), 100<<10)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx(): %v", err)
	}
	for revision := 2; revision < 162; revision++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_versions(note_id, revision, title, content, tags_json, updated_at) VALUES (?, ?, ?, ?, ?, ?)`, note.ID, revision, "Expanded history", content, "[]", formatTime(time.Now().UTC())); err != nil {
			tx.Rollback()
			t.Fatalf("insert synthetic note history revision %d: %v", revision, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit(): %v", err)
	}
	if history, err := store.GetDashboardNoteHistory(ctx, note.ID); !errors.Is(err, ErrDashboardNoteExportLimit) {
		t.Fatalf("GetDashboardNoteHistory() returned %d rows, %v; want aggregate limit after redaction", len(history), err)
	}
}

func TestDashboardNoteEnrichmentRejectsOversizedLegacyTagSet(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Legacy tag count"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx(): %v", err)
	}
	for i := 0; i < 33; i++ {
		id := fmt.Sprintf("legacy-tag-%02d", i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_tags(id, note_id, tag) VALUES (?, ?, ?)`, id, note.ID, id); err != nil {
			tx.Rollback()
			t.Fatalf("insert synthetic tag %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit(): %v", err)
	}
	if _, err := store.GetDashboardNote(ctx, note.ID); err == nil {
		t.Fatal("GetDashboardNote() accepted more than 32 legacy tags")
	}
}

func TestDashboardNoteEnrichmentRejectsOversizedLegacyTagValue(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Legacy tag value"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_tags(id, note_id, tag) VALUES (?, ?, ?)`, "legacy-tag-long", note.ID, strings.Repeat("x", 65)); err != nil {
		t.Fatalf("insert synthetic oversized tag: %v", err)
	}
	if _, err := store.GetDashboardNote(ctx, note.ID); err == nil {
		t.Fatal("GetDashboardNote() accepted an oversized legacy tag")
	}
}

func TestDashboardNoteEnrichmentRejectsOversizedLegacyLinkValue(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Legacy link value"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_links(id, note_id, target_type, target_id, created_at) VALUES (?, ?, ?, ?, ?)`, "legacy-link-long", note.ID, "reference", strings.Repeat("x", maxNoteTitleBytes+1), formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic oversized link: %v", err)
	}
	if got, err := store.GetDashboardNote(ctx, note.ID); err == nil {
		t.Fatalf("GetDashboardNote() accepted an oversized legacy link: %#v", got.Links)
	}
}

func TestDashboardNoteEnrichmentRejectsExcessiveLegacyLinkCount(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	note, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Legacy link count"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx(): %v", err)
	}
	for i := 0; i < 1025; i++ {
		id := fmt.Sprintf("legacy-link-%04d", i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_links(id, note_id, target_type, target_id, created_at) VALUES (?, ?, ?, ?, ?)`, id, note.ID, "reference", fmt.Sprintf("ref-%04d", i), formatTime(time.Now().UTC())); err != nil {
			tx.Rollback()
			t.Fatalf("insert synthetic link %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit(): %v", err)
	}
	if got, err := store.GetDashboardNote(ctx, note.ID); err == nil {
		t.Fatalf("GetDashboardNote() accepted more than 1024 legacy links: %d", len(got.Links))
	}
}

func TestSaveDashboardNoteRejectsExcessiveLinkCountBeforePersistence(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	var content strings.Builder
	for i := 0; i < 1025; i++ {
		fmt.Fprintf(&content, "[[target-%04d]]\n", i)
	}
	if _, err := store.SaveDashboardNote(context.Background(), DashboardNote{Title: "Too many links", Content: content.String()}); err == nil {
		t.Fatal("SaveDashboardNote() accepted more than 1024 wiki links")
	}
	var count int
	if err := store.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM notes`).Scan(&count); err != nil {
		t.Fatalf("count persisted notes: %v", err)
	}
	if count != 0 {
		t.Fatalf("SaveDashboardNote() returned an error after persisting %d notes", count)
	}
}

func TestDashboardNoteEnrichmentRejectsOversizedLegacyBacklinkValue(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	target, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Backlink target"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	sourceID := "note-oversized-source"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO notes(id, title, content, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, sourceID, strings.Repeat("x", maxNoteTitleBytes+1), "", formatTime(time.Now().UTC()), formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic source note: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_links(id, note_id, target_type, target_id, created_at) VALUES (?, ?, ?, ?, ?)`, "legacy-backlink-long", sourceID, "reference", target.Title, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert synthetic backlink: %v", err)
	}
	if _, err := store.GetDashboardNote(ctx, target.ID); err == nil {
		t.Fatal("GetDashboardNote() accepted an oversized legacy backlink title")
	}
}

func TestDashboardNoteEnrichmentRejectsExcessiveLegacyBacklinkCount(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	target, err := store.SaveDashboardNote(ctx, DashboardNote{Title: "Backlink count target"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx(): %v", err)
	}
	for i := 0; i < 1025; i++ {
		noteID := fmt.Sprintf("source-%04d", i)
		linkID := fmt.Sprintf("legacy-backlink-%04d", i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes(id, title, content, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, noteID, fmt.Sprintf("Source %04d", i), "", formatTime(time.Now().UTC()), formatTime(time.Now().UTC())); err != nil {
			tx.Rollback()
			t.Fatalf("insert synthetic source note %d: %v", i, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_links(id, note_id, target_type, target_id, created_at) VALUES (?, ?, ?, ?, ?)`, linkID, noteID, "reference", target.Title, formatTime(time.Now().UTC())); err != nil {
			tx.Rollback()
			t.Fatalf("insert synthetic backlink %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit(): %v", err)
	}
	if _, err := store.GetDashboardNote(ctx, target.ID); err == nil {
		t.Fatal("GetDashboardNote() accepted more than 1024 legacy backlinks")
	}
}

func TestDashboardNoteExportCountsRedactedTextTowardArchiveLimit(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	const noteCount = 256
	content := strings.Repeat("token=a,", (64<<10)/len("token=a,"))
	if len(content) != 64<<10 {
		t.Fatalf("synthetic note size = %d, want %d", len(content), 64<<10)
	}
	for i := 0; i < noteCount; i++ {
		id := fmt.Sprintf("note-export-%03d", i)
		if _, err := store.db.ExecContext(ctx, `INSERT INTO notes(id, title, content, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, id, "Export fixture", content, formatTime(time.Now().UTC()), formatTime(time.Now().UTC())); err != nil {
			t.Fatalf("insert synthetic note %d: %v", i, err)
		}
	}
	if notes, err := store.ListDashboardNotesForExport(ctx); !errors.Is(err, ErrDashboardNoteExportLimit) {
		t.Fatalf("ListDashboardNotesForExport() returned %d notes, %v; want ErrDashboardNoteExportLimit after redaction", len(notes), err)
	}
}

func TestDashboardNoteExportRejectsRawNoteBytesAboveArchiveLimit(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	content := strings.Repeat("x", maxNoteContentBytes)
	for index := 0; index < 129; index++ {
		id := fmt.Sprintf("raw-note-%04d", index)
		timestamp := formatTime(time.Now().UTC())
		if _, err := store.db.ExecContext(ctx, `INSERT INTO notes(id, title, content, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, id, "Raw aggregate note", content, timestamp, timestamp); err != nil {
			t.Fatalf("insert synthetic raw note %d: %v", index, err)
		}
	}
	if _, err := store.ListDashboardNotesForExport(ctx); !errors.Is(err, ErrDashboardNoteExportLimit) || !strings.Contains(err.Error(), "raw note bytes") {
		t.Fatalf("ListDashboardNotesForExport() error = %v, want raw note byte preflight limit", err)
	}
}

func TestDashboardMasksLegacySensitiveEvidence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	scan := ScanRecord{ID: "legacy-scan", EngagementID: "legacy-eng", EngagementName: "fixture", ProfileID: "web-application", Preset: "standard", Status: "completed", ScopeYAML: "engagement:\n  authorized: true\n", Targets: []string{"example.test"}, StartedAt: now}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	input := report.Report{ID: scan.ID, GeneratedAt: now, Evidence: []report.Evidence{
		{ID: "linked", Kind: "http"}, {ID: "unlinked", Kind: "secret_observation"}, {ID: "public", Kind: "http", Content: "public content", Summary: "visible"},
	}, SensitiveEvidence: []report.SensitiveEvidenceSummary{{
		EvidenceID: "linked", ModuleID: "fixture", Experiment: "form", Field: "password", Category: "credential", Severity: "high", FingerprintSHA256: strings.Repeat("b", 64), Recommendation: "Rotate.",
	}}}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, input); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	const raw = "opaqueLegacyValue"
	for _, key := range []string{"linked", "unlinked"} {
		id := scanScopedID(scan.ID, "evidence:"+key)
		if _, err := store.db.ExecContext(ctx, "UPDATE evidence SET content=?, sha256='old-digest' WHERE id=?", raw, id); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, "UPDATE graph_nodes SET label=?, metadata=json_object('summary',?) WHERE id=?", raw, raw, id); err != nil {
			t.Fatal(err)
		}
		item, err := reader.GetDashboardEvidence(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if item.Content != "" || item.SHA256 != "" || strings.Contains(fmt.Sprint(item.Metadata), raw) {
			t.Errorf("legacy %s detail exposed sensitive data", key)
		}
	}
	var retained int
	if err := store.db.QueryRowContext(ctx, "SELECT count(*) FROM evidence WHERE content=?", raw).Scan(&retained); err != nil || retained != 2 {
		t.Fatalf("read changed legacy rows: count=%d err=%v", retained, err)
	}
	ordinary, err := reader.GetDashboardEvidence(ctx, scanScopedID(scan.ID, "evidence:public"))
	if err != nil || ordinary.Content != "public content" {
		t.Fatalf("ordinary evidence lost: %v", err)
	}
	graph, err := reader.GetDashboardGraph(ctx, GraphQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(graph.Nodes) != 3 || strings.Contains(fmt.Sprint(graph.Nodes), raw) {
		t.Error("graph lost nodes or exposed sensitive data")
	}
	matches, err := reader.GetDashboardGraph(ctx, GraphQuery{Search: raw, Limit: 10})
	if err != nil || len(matches.Nodes) != 0 {
		t.Errorf("search matched hidden labels: %v", err)
	}
	events, err := reader.ListDashboardTimeline(ctx, 100)
	if err != nil || strings.Contains(fmt.Sprint(events), raw) {
		t.Errorf("timeline exposed sensitive labels: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE scan_reports SET report_json='broken' WHERE scan_id=?", scan.ID); err != nil {
		t.Fatal(err)
	}
	item, err := reader.GetDashboardEvidence(ctx, scanScopedID(scan.ID, "evidence:linked"))
	if err != nil || item.Content != "" {
		t.Errorf("invalid report should hide evidence without breaking detail: %v", err)
	}
	graph, err = reader.GetDashboardGraph(ctx, GraphQuery{Limit: 10})
	if err != nil || len(graph.Nodes) != 3 || strings.Contains(fmt.Sprint(graph.Nodes), raw) {
		t.Errorf("invalid report should hide evidence without breaking graph: %v", err)
	}
}
