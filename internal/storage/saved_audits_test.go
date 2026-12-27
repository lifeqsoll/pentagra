package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestListSavedAuditsReturnsIndependentRowsAndTaskProgress(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()

	firstStarted := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	secondStarted := firstStarted.Add(24 * time.Hour)
	createSavedAuditForTest(t, store, "scan-audit-first", "eng-audit", "Earlier engagement", "web-application", firstStarted, "https://operator:scope-secret@app.example.test/private?token=target-secret")
	createSavedAuditForTest(t, store, "scan-audit-second", "eng-audit", "Earlier engagement", "blackbox-full", secondStarted, "db.example.test")

	attemptStarted := secondStarted.Add(30 * time.Minute)
	attemptCompleted := attemptStarted.Add(5 * time.Minute)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO scan_attempts(scan_id, attempt_number, status, started_at, completed_at, scope_reference, configuration_digest, schema_version, ownership_protocol, summary) VALUES (?, 2, 'partial', ?, ?, '', '', 'v1', '', '{}')`, "scan-audit-second", formatTime(attemptStarted), formatTime(attemptCompleted)); err != nil {
		t.Fatalf("insert second attempt: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE scans SET status='partial' WHERE id=?`, "scan-audit-second"); err != nil {
		t.Fatalf("update second scan status: %v", err)
	}
	for _, task := range []TaskRecord{
		{ID: "task-audit-completed", ModuleID: "web", Status: "completed", StartedAt: attemptStarted, CompletedAt: attemptStarted.Add(time.Minute)},
		{ID: "task-audit-pending", ModuleID: "api", Status: "pending"},
		{ID: "task-audit-running", ModuleID: "tls", Status: "running", StartedAt: attemptStarted.Add(2 * time.Minute)},
		{ID: "task-audit-failed", ModuleID: "auth", Status: "failed_timeout", Reason: "request failed: api_key=fixture-secret", StartedAt: attemptStarted, CompletedAt: attemptCompleted, ResultJSON: json.RawMessage(`{"debug":"raw-task-output-secret"}`)},
		{ID: "task-audit-skipped", ModuleID: "optional", Status: "skipped_missing_tool"},
	} {
		if err := store.UpsertTask(ctx, "scan-audit-second", task); err != nil {
			t.Fatalf("UpsertTask(%s): %v", task.ID, err)
		}
	}

	rows, err := store.ListSavedAudits(ctx, 10)
	if err != nil {
		t.Fatalf("ListSavedAudits(): %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d saved audits, want 2 independent scan rows: %#v", len(rows), rows)
	}
	first, second := rows[0], rows[1]
	if first.ID != "scan-audit-second" || second.ID != "scan-audit-first" {
		t.Fatalf("rows are not ordered by most recent update: %#v", rows)
	}
	if first.EngagementID != "eng-audit" || first.EngagementName != "Earlier engagement" || first.ProfileID != "blackbox-full" || first.Status != "partial" {
		t.Fatalf("unexpected saved-audit identity fields: %#v", first)
	}
	if first.LatestAttemptNumber != 2 || first.LatestAttemptStatus != "partial" {
		t.Fatalf("latest attempt = %d/%q, want 2/partial", first.LatestAttemptNumber, first.LatestAttemptStatus)
	}
	if first.LastUpdatedAt.Before(attemptCompleted) || first.LastUpdatedAt.After(attemptCompleted.Add(time.Second)) {
		t.Fatalf("LastUpdatedAt=%s, want latest attempt/task update near %s", first.LastUpdatedAt, attemptCompleted)
	}
	counts := first.Tasks
	if counts.Total != 5 || counts.Pending != 1 || counts.Running != 1 || counts.Terminal != 3 || counts.Completed != 1 || counts.Failed != 1 || counts.Skipped != 1 {
		t.Fatalf("task counts = %#v, want total=5 pending=1 running=1 terminal=3 completed=1 failed=1 skipped=1", counts)
	}
	if len(first.Targets) != 1 || first.Targets[0] != "db.example.test" {
		t.Fatalf("second audit targets = %#v", first.Targets)
	}
	if len(second.Targets) != 1 || second.Targets[0] != "https://app.example.test" {
		t.Fatalf("first audit target should contain only normalized host, got %#v", second.Targets)
	}
	if second.TargetCount != 1 {
		t.Fatalf("first audit target count = %d, want 1", second.TargetCount)
	}
	if first.LastReason == "" || !strings.Contains(first.LastReason, "[REDACTED]") {
		t.Fatalf("latest reason was not safely redacted: %q", first.LastReason)
	}
	if len([]rune(first.LastReason)) > maxSavedAuditReason {
		t.Fatalf("last reason exceeded its short-display limit: %d runes", len([]rune(first.LastReason)))
	}
	encoded := fmt.Sprintf("%#v", rows)
	for _, secret := range []string{"scope-secret", "target-secret", "fixture-secret", "raw-task-output-secret", "private"} {
		if strings.Contains(encoded, secret) {
			t.Errorf("saved-audit row leaked %q: %s", secret, encoded)
		}
	}
}

func TestListSavedAuditsOrdersAndAppliesLimit(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	base := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for index, id := range []string{"scan-order-one", "scan-order-two", "scan-order-three"} {
		createSavedAuditForTest(t, store, id, "eng-order", "ordering fixture", "dns-server", base.Add(time.Duration(index)*time.Hour), "192.0.2.1")
	}
	rows, err := store.ListSavedAudits(context.Background(), 2)
	if err != nil {
		t.Fatalf("ListSavedAudits(): %v", err)
	}
	if len(rows) != 2 || rows[0].ID != "scan-order-three" || rows[1].ID != "scan-order-two" {
		t.Fatalf("limited newest rows = %#v, want third then second", rows)
	}
}

func TestListSavedAuditsEmptyAndValidatesLimit(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	rows, err := store.ListSavedAudits(context.Background(), 1)
	if err != nil || len(rows) != 0 {
		t.Fatalf("empty ListSavedAudits() = %#v, %v; want empty rows and no error", rows, err)
	}
	for _, limit := range []int{0, -1, maxSavedAudits + 1} {
		if _, err := store.ListSavedAudits(context.Background(), limit); err == nil {
			t.Errorf("ListSavedAudits(limit=%d) succeeded; want validation error", limit)
		}
	}
}

func createSavedAuditForTest(t *testing.T, store *Store, scanID, engagementID, engagementName, profileID string, started time.Time, rawTarget string) {
	t.Helper()
	scan := ScanRecord{
		ID: scanID, EngagementID: engagementID, EngagementName: engagementName, ProfileID: profileID,
		Status: "running", ScopeYAML: "engagement:\n  authorized: true\n  note: scope-secret\n",
		Targets: []string{rawTarget}, StartedAt: started,
	}
	if err := store.CreateScan(context.Background(), scan); err != nil {
		t.Fatalf("CreateScan(%s): %v", scanID, err)
	}
}

func TestSavedAuditAttemptBoundaries(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	createSavedAuditForTest(t, db, "older", "eng", "Example", "linux-vps", now, "local")
	createSavedAuditForTest(t, db, "newer", "eng", "Example", "linux-vps", now.Add(time.Nanosecond), "local")
	rows, err := db.ListSavedAudits(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].ID != "newer" {
		t.Errorf("fractional ordering %v %v", rows, err)
	}
	if _, err := db.db.Exec(`INSERT INTO scan_reports(scan_id,report_json,updated_at) VALUES ('newer','{"coverage":{"state":"full"},"reproducibility":{"attempt_number":1}}',?)`, formatTime(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE scan_attempts SET status='completed' WHERE scan_id='newer'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`INSERT INTO scan_attempts(scan_id, attempt_number,status,started_at,scope_reference,configuration_digest,schema_version,ownership_protocol,summary) VALUES ('newer',2,'running',?,'','','v1','','{}')`, formatTime(now.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	for i, reason := range []string{"older", "cancelled https://example.test/personal?name=Alice"} {
		at := now.Add(2*time.Second + time.Duration(i))
		if err := db.UpsertTask(ctx, "newer", TaskRecord{ID: fmt.Sprintf("task-%d", 1-i), ModuleID: "inventory", Status: "cancelled", StartedAt: now, CompletedAt: at, Reason: reason}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err = db.ListSavedAudits(ctx, 1)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	snapshot, latest, err := db.SavedReportSnapshot(ctx, "newer")
	if err != nil || latest != 2 || snapshot.Reproducibility.AttemptNumber != 1 {
		t.Fatalf("wrong snapshot attempt %d/%d: %v", snapshot.Reproducibility.AttemptNumber, latest, err)
	}
	a := rows[0]
	if a.Coverage != "unknown" || a.Tasks.Cancelled != 2 || a.Tasks.Failed != 0 || !a.LastUpdatedAt.Equal(now.Add(2*time.Second+1)) || a.LastReason != "cancelled [REDACTED]" {
		t.Errorf("unexpected summary %+v", a)
	}
}

func TestSavedAuditHistoryPages(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	base := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	add := func(id string, at time.Time) {
		createSavedAuditForTest(t, db, id, "eng-history", "History", "web-application", at, "example.test")
	}
	add("old", base)
	add("b", base.Add(time.Nanosecond))
	add("a", base.Add(time.Nanosecond))
	add("new", base.Add(time.Second))
	first, err := db.SavedAuditPage(ctx, 2, nil)
	if err != nil || len(first.Rows) != 2 || first.Rows[0].ID != "new" || first.Rows[1].ID != "b" || first.Next == nil {
		t.Fatalf("first page: %+v %v", first, err)
	}
	add("later", base.Add(time.Hour))
	last, err := db.SavedAuditPage(ctx, 2, first.Next)
	if err != nil || len(last.Rows) != 2 || last.Rows[0].ID != "a" || last.Rows[1].ID != "old" || last.Next != nil {
		t.Fatalf("last page: %+v %v", last, err)
	}
}
