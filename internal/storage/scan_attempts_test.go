package storage

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestScanAttemptHistoryAndTransitions(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	started := time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)
	if err := store.CreateScan(ctx, ScanRecord{
		ID: "scan-attempt-history", EngagementID: "eng-attempt-history", EngagementName: "local fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement:\n  authorized: true\n",
		Targets: []string{"127.0.0.1"}, ScopeReference: "sha256:fixture-scope", ConfigurationDigest: "fixture-config",
		SchemaVersion: "2", StartedAt: started,
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	firstTask := TaskRecord{
		ID: "task-attempt-history", ModuleID: "dns-inventory", Status: "failed_start",
		Reason: "local helper unavailable", ResultJSON: []byte(`{"retained":true}`), StartedAt: started, CompletedAt: started.Add(time.Second),
	}
	if err := store.UpsertTaskForAttempt(ctx, "scan-attempt-history", 1, firstTask, firstTask); err != nil {
		t.Fatalf("UpsertTaskForAttempt(first): %v", err)
	}
	if err := store.UpdateScanStatus(ctx, "scan-attempt-history", "partial", started.Add(time.Second), []byte(`{"attempt":1}`)); err != nil {
		t.Fatalf("UpdateScanStatus(partial): %v", err)
	}
	if err := store.UpdateScanStatus(ctx, "scan-attempt-history", "running", time.Time{}, nil); !errors.Is(err, ErrInvalidScanTransition) {
		t.Fatalf("terminal scan transitioned to running without a new attempt: %v", err)
	}
	attempt, err := store.BeginScanAttempt(ctx, "scan-attempt-history", "sha256:fixture-scope", "fixture-config-2", "2")
	if err != nil || attempt != 2 {
		t.Fatalf("BeginScanAttempt() = %d, %v; want attempt 2", attempt, err)
	}
	if _, err := store.BeginScanAttempt(ctx, "scan-attempt-history", "sha256:fixture-scope", "fixture-config-2", "2"); !errors.Is(err, ErrScanAlreadyRunning) {
		t.Fatalf("concurrent resume was not rejected: %v", err)
	}
	secondTask := TaskRecord{
		ID: "task-attempt-history", ModuleID: "dns-inventory", Status: "completed",
		ResultJSON: []byte(`{"retried":true}`),
	}
	currentTask := secondTask
	currentTask.ResultJSON = []byte(`{"retained":true,"retried":true}`)
	if err := store.UpsertTaskForAttempt(ctx, "scan-attempt-history", 2, currentTask, secondTask); err != nil {
		t.Fatalf("UpsertTaskForAttempt(second): %v", err)
	}
	var historyCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_attempt_tasks WHERE scan_id=? AND task_id=?`, "scan-attempt-history", "task-attempt-history").Scan(&historyCount); err != nil || historyCount != 2 {
		t.Fatalf("attempt task history rows=%d err=%v; want 2", historyCount, err)
	}
	if err := store.UpdateScanStatus(ctx, "scan-attempt-history", "completed", time.Now().UTC().Add(-time.Second), []byte(`{"attempt":2}`)); err == nil {
		t.Fatal("scan attempt accepted a completion time before its start")
	}
	if err := store.UpdateScanStatus(ctx, "scan-attempt-history", "completed", time.Now().UTC().Add(time.Second), []byte(`{"attempt":2}`)); err != nil {
		t.Fatalf("UpdateScanStatus(completed): %v", err)
	}
	attempts, err := store.ListScanAttempts(ctx, "scan-attempt-history")
	if err != nil || len(attempts) != 2 || attempts[0].Status != "partial" || attempts[1].Status != "completed" || attempts[1].ConfigurationDigest != "fixture-config-2" || attempts[1].SchemaVersion != "2" {
		t.Fatalf("ListScanAttempts() = %#v, %v", attempts, err)
	}
	current, err := store.GetScanTasks(ctx, "scan-attempt-history")
	if err != nil || len(current) != 1 || current[0].Status != "completed" {
		t.Fatalf("GetScanTasks() = %#v, %v", current, err)
	}
	if !bytes.Contains(current[0].ResultJSON, []byte(`"retained":true`)) {
		t.Fatalf("current checkpoint did not retain prior observations: %s", current[0].ResultJSON)
	}
	var historicalResult string
	if err := store.db.QueryRowContext(ctx, `SELECT result FROM scan_attempt_tasks WHERE scan_id=? AND attempt_number=2 AND task_id=?`, "scan-attempt-history", "task-attempt-history").Scan(&historicalResult); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(historicalResult, `"retained":true`) || !strings.Contains(historicalResult, `"retried":true`) {
		t.Fatalf("attempt history did not retain only the current attempt result: %s", historicalResult)
	}
}

func TestListScanAttemptsReadsMeasuredPersistenceAndFinalizationDurations(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "attempt-phases.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.CreateScan(ctx, ScanRecord{
		ID: "scan-attempt-phases", EngagementID: "eng-attempt-phases", EngagementName: "local fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement:\n  authorized: true\n",
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if err := store.UpdateScanStatus(ctx, "scan-attempt-phases", "partial", time.Now().UTC(), []byte(`{"status":"partial","persistence_duration_ns":1234,"finalization_duration_ns":5678}`)); err != nil {
		t.Fatalf("UpdateScanStatus(): %v", err)
	}
	attempts, err := store.ListScanAttempts(ctx, "scan-attempt-phases")
	if err != nil || len(attempts) != 1 || attempts[0].PersistenceDurationNS == nil || *attempts[0].PersistenceDurationNS != 1234 || attempts[0].FinalizationDurationNS == nil || *attempts[0].FinalizationDurationNS != 5678 {
		t.Fatalf("attempt timing metadata = %#v, %v", attempts, err)
	}
}

func TestScanStatusTransitionTable(t *testing.T) {
	tests := []struct {
		name, current, next, attempt string
		allowed                      bool
	}{
		{name: "running checkpoint", current: "running", next: "running", attempt: "running", allowed: true},
		{name: "running to completed", current: "running", next: "completed", attempt: "running", allowed: true},
		{name: "running to partial", current: "running", next: "partial", attempt: "running", allowed: true},
		{name: "partial terminal retry is idempotent", current: "partial", next: "partial", attempt: "partial", allowed: true},
		{name: "terminal back to running requires new attempt", current: "partial", next: "running", attempt: "partial"},
		{name: "completed cannot become failed", current: "completed", next: "failed", attempt: "completed"},
		{name: "attempt mismatch blocks transition", current: "running", next: "completed", attempt: "partial"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := canTransitionScanStatus(test.current, test.next, test.attempt); got != test.allowed {
				t.Fatalf("canTransitionScanStatus(%q, %q, %q) = %t; want %t", test.current, test.next, test.attempt, got, test.allowed)
			}
		})
	}
}

func TestUpdateScanStatusRollsBackBothRowsAfterAttemptFailure(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.CreateScan(ctx, ScanRecord{
		ID: "scan-attempt-atomic", EngagementID: "eng-attempt-atomic", EngagementName: "local fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement:\n  authorized: true\n",
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_attempt_status BEFORE UPDATE ON scan_attempts BEGIN SELECT RAISE(ABORT, 'synthetic attempt write failure'); END`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}
	if err := store.UpdateScanStatus(ctx, "scan-attempt-atomic", "partial", time.Now().UTC(), []byte(`{"status":"partial"}`)); err == nil {
		t.Fatal("UpdateScanStatus() ignored injected attempt write failure")
	}
	var scanStatus, attemptStatus string
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM scans WHERE id='scan-attempt-atomic'`).Scan(&scanStatus); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM scan_attempts WHERE scan_id='scan-attempt-atomic' AND attempt_number=1`).Scan(&attemptStatus); err != nil {
		t.Fatal(err)
	}
	if scanStatus != "running" || attemptStatus != "running" {
		t.Fatalf("partial transition was not atomic: scan=%q attempt=%q", scanStatus, attemptStatus)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fail_attempt_status`); err != nil {
		t.Fatalf("drop failure trigger: %v", err)
	}
	completedAt := time.Now().UTC()
	if err := store.UpdateScanStatus(ctx, "scan-attempt-atomic", "partial", completedAt, []byte(`{"status":"partial"}`)); err != nil {
		t.Fatalf("retry UpdateScanStatus(): %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM scans WHERE id='scan-attempt-atomic'`).Scan(&scanStatus); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM scan_attempts WHERE scan_id='scan-attempt-atomic' AND attempt_number=1`).Scan(&attemptStatus); err != nil {
		t.Fatal(err)
	}
	if scanStatus != "partial" || attemptStatus != "partial" {
		t.Fatalf("retry did not update both rows: scan=%q attempt=%q", scanStatus, attemptStatus)
	}
}

func TestUpsertTaskForAttemptRollsBackCheckpointAfterHistoryFailure(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.CreateScan(ctx, ScanRecord{
		ID: "scan-task-atomic", EngagementID: "eng-task-atomic", EngagementName: "local fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement:\n  authorized: true\n",
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_attempt_task BEFORE INSERT ON scan_attempt_tasks BEGIN SELECT RAISE(ABORT, 'synthetic task history failure'); END`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}
	task := TaskRecord{ID: "task-atomic", ModuleID: "dns-inventory", Status: "completed", ResultJSON: []byte(`{"synthetic":true}`)}
	if err := store.UpsertTaskForAttempt(ctx, "scan-task-atomic", 1, task, task); err == nil {
		t.Fatal("UpsertTaskForAttempt() ignored injected attempt-history failure")
	}
	var checkpointCount, attemptHistoryCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE scan_id=? AND id=?`, "scan-task-atomic", task.ID).Scan(&checkpointCount); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_attempt_tasks WHERE scan_id=? AND task_id=?`, "scan-task-atomic", task.ID).Scan(&attemptHistoryCount); err != nil {
		t.Fatal(err)
	}
	if checkpointCount != 0 || attemptHistoryCount != 0 {
		t.Fatalf("failed task write left partial rows: checkpoint=%d attempt history=%d", checkpointCount, attemptHistoryCount)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fail_attempt_task`); err != nil {
		t.Fatalf("drop failure trigger: %v", err)
	}
	if err := store.UpsertTaskForAttempt(ctx, "scan-task-atomic", 1, task, task); err != nil {
		t.Fatalf("retry UpsertTaskForAttempt(): %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE scan_id=? AND id=?`, "scan-task-atomic", task.ID).Scan(&checkpointCount); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_attempt_tasks WHERE scan_id=? AND task_id=?`, "scan-task-atomic", task.ID).Scan(&attemptHistoryCount); err != nil {
		t.Fatal(err)
	}
	if checkpointCount != 1 || attemptHistoryCount != 1 {
		t.Fatalf("retry did not persist both task rows: checkpoint=%d attempt history=%d", checkpointCount, attemptHistoryCount)
	}
}

func TestBeginScanAttemptRollsBackInsertedAttemptAfterScanUpdateFailure(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	started := time.Now().UTC()
	if err := store.CreateScan(ctx, ScanRecord{
		ID: "scan-resume-atomic", EngagementID: "eng-resume-atomic", EngagementName: "local fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement:\n  authorized: true\n", StartedAt: started,
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if err := store.UpdateScanStatus(ctx, "scan-resume-atomic", "partial", started.Add(time.Second), []byte(`{"status":"partial"}`)); err != nil {
		t.Fatalf("UpdateScanStatus(): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_resume_scan_update BEFORE UPDATE ON scans WHEN NEW.id='scan-resume-atomic' AND NEW.status='running' BEGIN SELECT RAISE(ABORT, 'synthetic scan update failure'); END`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}
	if _, err := store.BeginScanAttempt(ctx, "scan-resume-atomic", "scope-fixture", "config-fixture", "2"); err == nil {
		t.Fatal("BeginScanAttempt() ignored injected scan-row update failure")
	}
	var scanStatus string
	var attemptCount int
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM scans WHERE id=?`, "scan-resume-atomic").Scan(&scanStatus); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_attempts WHERE scan_id=?`, "scan-resume-atomic").Scan(&attemptCount); err != nil {
		t.Fatal(err)
	}
	if scanStatus != "partial" || attemptCount != 1 {
		t.Fatalf("failed resume left partial state: scan status=%q attempt rows=%d", scanStatus, attemptCount)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fail_resume_scan_update`); err != nil {
		t.Fatalf("drop failure trigger: %v", err)
	}
	attemptNumber, err := store.BeginScanAttempt(ctx, "scan-resume-atomic", "scope-fixture", "config-fixture", "2")
	if err != nil || attemptNumber != 2 {
		t.Fatalf("retry BeginScanAttempt()=%d, %v; want attempt 2", attemptNumber, err)
	}
}

func TestMigrationBackfillsLegacyScanAttempt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	if err := applyMigrations(db, schemaMigrations[:4]); err != nil {
		t.Fatalf("apply legacy migrations: %v", err)
	}
	started := "2026-12-01T10:00:00Z"
	completed := "2026-12-01T10:01:00Z"
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO engagements(id, name, authorized, created_at) VALUES ('eng-legacy-attempt', 'legacy', 1, ?)`, []any{started}},
		{`INSERT INTO scopes(id, engagement_id, scope_yaml, created_at) VALUES ('scope-legacy-attempt', 'eng-legacy-attempt', 'engagement: {}', ?)`, []any{started}},
		{`INSERT INTO scans(id, engagement_id, profile_id, status, preset, started_at, completed_at, summary, scope_id) VALUES ('scan-legacy-attempt', 'eng-legacy-attempt', 'dns-server', 'partial', 'passive', ?, ?, '{}', 'scope-legacy-attempt')`, []any{started, completed}},
	} {
		if _, err := db.Exec(statement.query, statement.args...); err != nil {
			t.Fatalf("seed legacy database: %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO tasks(id, scan_id, module_id, status, result) VALUES ('task-legacy-attempt', 'scan-legacy-attempt', 'dns-inventory', 'failed_start', '{"legacy":true}')`); err != nil {
		t.Fatalf("seed legacy task: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open() migrate legacy database: %v", err)
	}
	defer store.Close()
	attempts, err := store.ListScanAttempts(context.Background(), "scan-legacy-attempt")
	if err != nil || len(attempts) != 1 || attempts[0].AttemptNumber != 1 || attempts[0].Status != "partial" || attempts[0].SchemaVersion != "legacy" || attempts[0].CompletedAt == nil {
		t.Fatalf("legacy scan attempt backfill = %#v, %v", attempts, err)
	}
	var taskHistory int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM scan_attempt_tasks WHERE scan_id='scan-legacy-attempt' AND attempt_number=1`).Scan(&taskHistory); err != nil || taskHistory != 1 {
		t.Fatalf("legacy task history rows=%d err=%v; want one backfilled task", taskHistory, err)
	}
	var ownershipProtocol string
	if err := store.db.QueryRow(`SELECT ownership_protocol FROM scan_attempts WHERE scan_id='scan-legacy-attempt' AND attempt_number=1`).Scan(&ownershipProtocol); err != nil || ownershipProtocol != "legacy" {
		t.Fatalf("legacy ownership protocol=%q err=%v; want legacy", ownershipProtocol, err)
	}
}

func TestBeginScanAttemptDoesNotRecoverUnmarkedRunningAttempt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-running.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	if err := store.CreateScan(context.Background(), ScanRecord{
		ID: "scan-legacy-running", EngagementID: "eng-legacy-running", EngagementName: "legacy fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement: {authorized: true}",
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if _, err := store.db.ExecContext(context.Background(), `UPDATE scan_attempts SET ownership_protocol='legacy' WHERE scan_id=? AND attempt_number=1`, "scan-legacy-running"); err != nil {
		t.Fatalf("mark legacy ownership protocol: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatalf("reopen legacy scan: %v", err)
	}
	defer store.Close()
	if _, err := store.BeginScanAttempt(context.Background(), "scan-legacy-running", "sha256:scope", "config-v2", "2"); !errors.Is(err, ErrScanRecoveryUnsupported) {
		t.Fatalf("resume error=%v; want ErrScanRecoveryUnsupported for an unmarked running scan", err)
	}
	attempts, err := store.ListScanAttempts(context.Background(), "scan-legacy-running")
	if err != nil || len(attempts) != 1 || attempts[0].Status != "running" {
		t.Fatalf("unmarked attempt was modified: attempts=%#v err=%v", attempts, err)
	}
}

func TestGetScanTasksRejectsCorruptCheckpointEnvelope(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "corrupt.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.CreateScan(ctx, ScanRecord{
		ID: "scan-corrupt-envelope", EngagementID: "eng-corrupt-envelope", EngagementName: "fixture",
		ProfileID: "dns-server", Preset: "standard", Status: "running", ScopeYAML: "engagement: {authorized: true}",
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if err := store.UpsertTask(ctx, "scan-corrupt-envelope", TaskRecord{
		ID: "task-corrupt-envelope", ModuleID: "dns-inventory", Status: "completed", ResultJSON: []byte(`{"task_id":"task-corrupt-envelope","module_id":"dns-inventory","status":"completed"}`),
	}); err != nil {
		t.Fatalf("UpsertTask(): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE tasks SET result='not-json' WHERE id='task-corrupt-envelope'`); err != nil {
		t.Fatalf("corrupt checkpoint envelope: %v", err)
	}
	if _, err := store.GetScanTasks(ctx, "scan-corrupt-envelope"); err == nil {
		t.Fatal("GetScanTasks() silently accepted a corrupt checkpoint envelope")
	}
}
