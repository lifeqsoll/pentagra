package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
)

func TestPersistScanReportMaintainsCrossScanFindingHistory(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	firstSeen := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	lastSeen := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	firstScan := ScanRecord{ID: "scan-finding-history-one", EngagementID: "eng-finding-history", EngagementName: "fixture lab", ProfileID: "web-application", Status: "completed", ScopeYAML: "engagement:\n  name: fixture lab\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: firstSeen}
	secondScan := ScanRecord{ID: "scan-finding-history-two", EngagementID: firstScan.EngagementID, EngagementName: firstScan.EngagementName, ProfileID: "web-application", Status: "completed", ScopeYAML: firstScan.ScopeYAML, Targets: firstScan.Targets, StartedAt: lastSeen}
	for _, scan := range []ScanRecord{firstScan, secondScan} {
		if err := store.CreateScan(ctx, scan); err != nil {
			t.Fatalf("CreateScan(%s): %v", scan.ID, err)
		}
	}
	firstReport := report.Report{
		ID: firstScan.ID, Title: "Synthetic first observation", GeneratedAt: firstSeen,
		Assets:   []report.Asset{{ID: "host-fixture", Type: "host", Name: "fixture.local"}},
		Evidence: []report.Evidence{{ID: "evidence-history-one", Kind: "fixture", Summary: "first synthetic observation", Content: "state one"}},
		Findings: []report.Finding{{ID: "source-finding-one", Title: "Fixture configuration issue", Description: "Synthetic finding for history verification.", Category: "configuration", Severity: "medium", Asset: "host-fixture", EvidenceID: "evidence-history-one", FirstSeen: firstSeen.Format(time.RFC3339), LastSeen: firstSeen.Format(time.RFC3339)}},
	}
	secondReport := report.Report{
		ID: secondScan.ID, Title: "Synthetic repeat observation", GeneratedAt: lastSeen,
		Assets:   []report.Asset{{ID: "host-fixture", Type: "host", Name: "fixture.local"}},
		Evidence: []report.Evidence{{ID: "evidence-history-two", Kind: "fixture", Summary: "second synthetic observation", Content: "state two"}},
		Findings: []report.Finding{{ID: "source-finding-two", Title: " fixture configuration issue ", Description: "Synthetic finding for history verification.", Category: "Configuration", Severity: "high", Asset: "host-fixture", EvidenceID: "evidence-history-two", LastSeen: lastSeen.Format(time.RFC3339)}},
	}
	for _, item := range []struct {
		scan   ScanRecord
		report report.Report
	}{{firstScan, firstReport}, {secondScan, secondReport}, {secondScan, secondReport}} {
		if err := store.PersistScanReport(ctx, item.scan.ID, item.scan.EngagementID, item.report); err != nil {
			t.Fatalf("PersistScanReport(%s): %v", item.scan.ID, err)
		}
	}
	canonicalID := report.StableFindingIdentityID(firstScan.EngagementID, firstReport.Findings[0])
	var identityCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM finding_identities WHERE id=?`, canonicalID).Scan(&identityCount); err != nil || identityCount != 1 {
		t.Fatalf("finding identity count=%d err=%v", identityCount, err)
	}
	var status, first, last string
	if err := store.db.QueryRowContext(ctx, `SELECT status, first_seen, last_seen FROM finding_identities WHERE id=?`, canonicalID).Scan(&status, &first, &last); err != nil {
		t.Fatalf("read finding identity: %v", err)
	}
	var eventStates string
	if err := store.db.QueryRowContext(ctx, `SELECT group_concat(status || ':' || scan_id || ':' || observed_at, '|') FROM finding_history WHERE identity_id=?`, canonicalID).Scan(&eventStates); err != nil {
		t.Fatalf("read finding history states: %v", err)
	}
	if status != report.FindingStatusExisting || first != firstSeen.Format(time.RFC3339Nano) || last != lastSeen.Format(time.RFC3339Nano) {
		t.Fatalf("finding lifecycle/timestamps = %q/%q/%q; events=%q", status, first, last, eventStates)
	}
	savedSecondReport, err := store.GetScanReport(ctx, secondScan.ID)
	if err != nil || len(savedSecondReport.Findings) != 1 || savedSecondReport.Findings[0].Status != report.FindingStatusExisting {
		t.Fatalf("saved report lifecycle does not match finding identity history: %#v err=%v", savedSecondReport.Findings, err)
	}
	var historyCount, evidenceCount, linkedFindingCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM finding_history WHERE identity_id=?`, canonicalID).Scan(&historyCount); err != nil {
		t.Fatalf("count finding history: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM finding_identity_evidence WHERE identity_id=?`, canonicalID).Scan(&evidenceCount); err != nil {
		t.Fatalf("count identity evidence: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM findings WHERE canonical_id=?`, canonicalID).Scan(&linkedFindingCount); err != nil {
		t.Fatalf("count per-scan finding links: %v", err)
	}
	if historyCount != 2 || evidenceCount != 2 || linkedFindingCount != 2 {
		t.Fatalf("history/evidence/per-scan links=%d/%d/%d, want 2/2/2", historyCount, evidenceCount, linkedFindingCount)
	}
	history, err := store.GetFindingHistory(ctx, firstScan.EngagementID, canonicalID)
	if err != nil || history.FindingID != canonicalID || len(history.Events) != 2 || len(history.EvidenceIDs) != 2 {
		t.Fatalf("GetFindingHistory()=%#v, err=%v", history, err)
	}
	byID, err := store.GetFindingHistoryByID(ctx, canonicalID)
	if err != nil || byID.FindingID != history.FindingID || byID.Status != history.Status || len(byID.Events) != len(history.Events) || len(byID.EvidenceIDs) != len(history.EvidenceIDs) {
		t.Fatalf("GetFindingHistoryByID()=%#v, err=%v; scoped result=%#v", byID, err, history)
	}
	if _, err := store.GetFindingHistoryByID(ctx, "invalid/finding-id"); err == nil {
		t.Fatal("GetFindingHistoryByID() accepted an unstable ID")
	}
	if _, err := store.GetFindingHistoryByID(ctx, "finding-history-absent"); err == nil {
		t.Fatal("GetFindingHistoryByID() succeeded for an unknown finding")
	}
	for _, event := range history.Events {
		var snapshot report.Finding
		if err := json.Unmarshal(event.Snapshot, &snapshot); err != nil || snapshot.ID != canonicalID {
			t.Fatalf("history snapshot did not preserve canonical identity: %#v err=%v", event, err)
		}
	}
	if err := store.ValidateGraphIntegrity(ctx); err != nil {
		t.Fatalf("finding history persistence broke graph/evidence referential integrity: %v", err)
	}
}

func TestFindingLifecycleRequiresEvidenceAndReopensOnNewObservation(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	times := []time.Time{
		time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC),
	}
	engagementID := "eng-finding-lifecycle"
	for index, at := range times {
		scan := ScanRecord{ID: []string{"scan-finding-lifecycle-one", "scan-finding-lifecycle-two", "scan-finding-lifecycle-three", "scan-finding-lifecycle-partial"}[index], EngagementID: engagementID, EngagementName: "fixture lab", ProfileID: "web-application", Status: "completed", ScopeYAML: "engagement:\n  name: fixture lab\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: at}
		if err := store.CreateScan(ctx, scan); err != nil {
			t.Fatalf("CreateScan(%s): %v", scan.ID, err)
		}
	}
	makeReport := func(index int, finding *report.Finding) report.Report {
		id := []string{"scan-finding-lifecycle-one", "scan-finding-lifecycle-two", "scan-finding-lifecycle-three", "scan-finding-lifecycle-partial"}[index]
		result := report.Report{ID: id, Title: "Synthetic lifecycle report", GeneratedAt: times[index], ExecutionStatus: report.ExecutionCompleted}
		if finding != nil {
			item := *finding
			result.Assets = []report.Asset{{ID: "host-lifecycle", Type: "host", Name: "fixture.local"}}
			result.Evidence = []report.Evidence{{ID: item.EvidenceID, Kind: "fixture", Summary: "synthetic lifecycle evidence", Content: item.EvidenceID}}
			result.Findings = []report.Finding{item}
		}
		return result
	}
	base := report.Finding{ID: "finding-lifecycle", Title: "Fixture lifecycle issue", Description: "Synthetic lifecycle test finding.", Category: "configuration", Severity: "medium", Asset: "host-lifecycle", EvidenceID: "evidence-lifecycle-one", FirstSeen: times[0].Format(time.RFC3339), LastSeen: times[0].Format(time.RFC3339)}
	if err := store.PersistScanReport(ctx, "scan-finding-lifecycle-one", engagementID, makeReport(0, &base)); err != nil {
		t.Fatalf("persist new finding: %v", err)
	}
	resolved := base
	resolved.EvidenceID = "evidence-lifecycle-two"
	resolved.Status = report.FindingStatusResolved
	resolved.LifecycleRationale = "A controlled retest confirmed the fixture condition is absent."
	resolved.LifecycleEvidenceIDs = []string{"evidence-lifecycle-two"}
	if err := store.PersistScanReport(ctx, "scan-finding-lifecycle-two", engagementID, makeReport(1, &resolved)); err != nil {
		t.Fatalf("persist evidence-backed resolution: %v", err)
	}
	reopened := base
	reopened.EvidenceID = "evidence-lifecycle-three"
	reopened.LastSeen = times[2].Format(time.RFC3339)
	if err := store.PersistScanReport(ctx, "scan-finding-lifecycle-three", engagementID, makeReport(2, &reopened)); err != nil {
		t.Fatalf("persist re-observed finding: %v", err)
	}
	partial := makeReport(3, nil)
	partial.ExecutionStatus = report.ExecutionPartial
	if err := store.PersistScanReport(ctx, "scan-finding-lifecycle-partial", engagementID, partial); err != nil {
		t.Fatalf("persist partial scan without a finding: %v", err)
	}
	canonicalID := report.StableFindingIdentityID(engagementID, base)
	history, err := store.GetFindingHistory(ctx, engagementID, canonicalID)
	if err != nil {
		t.Fatalf("GetFindingHistory(): %v", err)
	}
	if history.Status != report.FindingStatusReopened || history.FirstSeen != times[0].Format(time.RFC3339Nano) || history.LastSeen != times[2].Format(time.RFC3339Nano) {
		t.Fatalf("lifecycle identity=%#v; partial absence must not resolve it", history)
	}
	if len(history.Events) != 3 || history.Events[0].Status != report.FindingStatusNew || history.Events[1].Status != report.FindingStatusResolved || history.Events[2].Status != report.FindingStatusReopened {
		t.Fatalf("lifecycle history did not retain new/resolved/reopened transitions: %#v", history.Events)
	}
}

func TestFindingHistoryPersistenceRollsBackWithEvidenceLinkFailure(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	started := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	scan := ScanRecord{ID: "scan-finding-history-rollback", EngagementID: "eng-finding-history-rollback", EngagementName: "fixture lab", ProfileID: "web-application", Status: "running", ScopeYAML: "engagement:\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: started}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_finding_identity_evidence BEFORE INSERT ON finding_identity_evidence BEGIN SELECT RAISE(ABORT, 'injected history link failure'); END`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}
	finding := report.Finding{ID: "finding-rollback", Title: "Synthetic rollback finding", Description: "Atomic persistence fixture.", Category: "configuration", Severity: "low", Asset: "host-rollback", EvidenceID: "evidence-rollback"}
	err = store.PersistScanReport(ctx, scan.ID, scan.EngagementID, report.Report{
		ID: scan.ID, Title: "Synthetic rollback report", GeneratedAt: started,
		Assets:   []report.Asset{{ID: "host-rollback", Type: "host", Name: "fixture.local"}},
		Evidence: []report.Evidence{{ID: "evidence-rollback", Kind: "fixture", Summary: "rollback evidence", Content: "synthetic"}},
		Findings: []report.Finding{finding},
	})
	if err == nil {
		t.Fatal("PersistScanReport() succeeded despite injected finding-history evidence failure")
	}
	canonicalID := report.StableFindingIdentityID(scan.EngagementID, finding)
	for _, query := range []struct {
		name string
		sql  string
	}{
		{"finding identity", `SELECT COUNT(*) FROM finding_identities WHERE id=?`},
		{"finding history", `SELECT COUNT(*) FROM finding_history WHERE identity_id=?`},
		{"finding evidence", `SELECT COUNT(*) FROM finding_identity_evidence WHERE identity_id=?`},
		{"per-scan finding", `SELECT COUNT(*) FROM findings WHERE scan_id=?`},
		{"report", `SELECT COUNT(*) FROM scan_reports WHERE scan_id=?`},
	} {
		argument := any(canonicalID)
		if strings.Contains(query.name, "per-scan") || query.name == "report" {
			argument = scan.ID
		}
		var count int
		if err := store.db.QueryRowContext(ctx, query.sql, argument).Scan(&count); err != nil || count != 0 {
			t.Fatalf("failed report transaction left %s rows: count=%d err=%v", query.name, count, err)
		}
	}
}

func TestFindingHistoryKeepsUnknownSeenTimesAbsent(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	generatedAt := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	scan := ScanRecord{ID: "scan-finding-unknown-times", EngagementID: "eng-finding-unknown-times", EngagementName: "fixture lab", ProfileID: "web-application", Status: "completed", ScopeYAML: "engagement:\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: generatedAt}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	finding := report.Finding{ID: "finding-unknown-times", Title: "Synthetic unknown-time finding", Description: "Observation times are intentionally absent.", Category: "configuration", Severity: "low", Asset: "host-unknown-times", EvidenceID: "evidence-unknown-times"}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, report.Report{
		ID: scan.ID, Title: "Synthetic unknown-time report", GeneratedAt: generatedAt,
		Assets:   []report.Asset{{ID: "host-unknown-times", Type: "host", Name: "fixture.local"}},
		Evidence: []report.Evidence{{ID: "evidence-unknown-times", Kind: "fixture", Summary: "synthetic observation"}},
		Findings: []report.Finding{finding},
	}); err != nil {
		t.Fatalf("PersistScanReport(): %v", err)
	}
	canonicalID := report.StableFindingIdentityID(scan.EngagementID, finding)
	var identityFirst, identityLast sql.NullString
	if err := store.db.QueryRowContext(ctx, `SELECT first_seen, last_seen FROM finding_identities WHERE id=?`, canonicalID).Scan(&identityFirst, &identityLast); err != nil {
		t.Fatalf("read finding identity timestamps: %v", err)
	}
	var graphFirst, graphLast sql.NullString
	if err := store.db.QueryRowContext(ctx, `SELECT first_seen, last_seen FROM graph_nodes WHERE scan_id=? AND type='finding'`, scan.ID).Scan(&graphFirst, &graphLast); err != nil {
		t.Fatalf("read finding graph timestamps: %v", err)
	}
	var storedFirst, storedLast string
	if err := store.db.QueryRowContext(ctx, `SELECT first_seen, last_seen FROM findings WHERE scan_id=?`, scan.ID).Scan(&storedFirst, &storedLast); err != nil {
		t.Fatalf("read normalized finding timestamps: %v", err)
	}
	history, err := store.GetFindingHistory(ctx, scan.EngagementID, canonicalID)
	if err != nil || history.FirstSeen != "" || history.LastSeen != "" || len(history.Events) != 1 || history.Events[0].FirstSeen != "" || history.Events[0].LastSeen != "" {
		t.Fatalf("history invented missing seen times: %#v err=%v", history, err)
	}
	if identityFirst.Valid || identityLast.Valid || graphFirst.Valid || graphLast.Valid {
		t.Fatalf("storage substituted report time for unknown finding observation time: identity=%#v/%#v graph=%#v/%#v", identityFirst, identityLast, graphFirst, graphLast)
	}
	if storedFirst != "" || storedLast != "" {
		t.Fatalf("normalized finding row substituted report time for unknown observation time: %q/%q", storedFirst, storedLast)
	}
}
