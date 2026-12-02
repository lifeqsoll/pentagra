package storage

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
)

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
			{ID: "host-1", Type: "host", Name: "example.test", Address: "192.0.2.8", Confidence: 1, EvidenceIDs: []string{"evidence-1"}, Services: []report.Service{{ID: "service-1", Port: 443, Protocol: "tcp", Name: "https", Confidence: 1, EvidenceIDs: []string{"evidence-1"}}}},
		},
		Evidence:  []report.Evidence{{ID: "evidence-1", Kind: "http-response", SourceTool: "fixture", Content: "Authorization: Bearer abcdefghijklmnop", CollectedAt: started}},
		Findings:  []report.Finding{{ID: "finding-1", Title: "Example finding", Description: "Fixture evidence confirms this configuration.", Rationale: "A test finding rationale.", Severity: "medium", Asset: "host-1", Service: "service-1", EvidenceID: "evidence-1", Confidence: 0.9}},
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
	var evidenceID string
	for _, node := range graph.Nodes {
		if node.Type == "evidence" {
			evidenceID = node.ID
		}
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
	scans, err := store.ListDashboardScans(ctx, 10)
	if err != nil || len(scans) != 1 || scans[0].ID != scan.ID || scans[0].Status != "completed" {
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
		}
	}
	if !foundFinding {
		t.Fatalf("timeline omitted finding event: %#v", timeline)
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
