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
