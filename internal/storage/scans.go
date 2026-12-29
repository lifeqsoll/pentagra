package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"penta/internal/report"
	"penta/internal/security"
)

type ScanRecord struct {
	ID                  string
	EngagementID        string
	EngagementName      string
	ProfileID           string
	Preset              string
	Status              string
	ScopeYAML           string
	Targets             []string
	Modules             []string
	PlanJSON            []byte
	ScopeReference      string
	ConfigurationDigest string
	SchemaVersion       string
	StartedAt           time.Time
	CompletedAt         time.Time
}

type ScanAttempt struct {
	ScanID                 string     `json:"scan_id"`
	AttemptNumber          int        `json:"attempt_number"`
	Status                 string     `json:"status"`
	StartedAt              time.Time  `json:"started_at"`
	CompletedAt            *time.Time `json:"completed_at,omitempty"`
	ScopeReference         string     `json:"scope_reference,omitempty"`
	ConfigurationDigest    string     `json:"configuration_digest,omitempty"`
	SchemaVersion          string     `json:"schema_version"`
	PersistenceDurationNS  *int64     `json:"persistence_duration_ns,omitempty"`
	FinalizationDurationNS *int64     `json:"finalization_duration_ns,omitempty"`
}

var (
	ErrScanAlreadyRunning      = errors.New("scan already has an active execution attempt")
	ErrScanRecoveryUnsupported = errors.New("interrupted scan cannot be safely recovered")
	ErrInvalidScanTransition   = errors.New("invalid scan status transition")
)

type TaskRecord struct {
	ID          string
	ModuleID    string
	Status      string
	Target      string
	Port        int
	Reason      string
	ResultJSON  json.RawMessage
	StartedAt   time.Time
	CompletedAt time.Time
}

type StoredScanTask struct {
	TaskRecord
	ScanID string
}

func (store *Store) CreateScan(ctx context.Context, scan ScanRecord) error {
	if !stableIDPattern.MatchString(scan.ID) || !stableIDPattern.MatchString(scan.EngagementID) {
		return fmt.Errorf("scan and engagement IDs must be stable identifiers")
	}
	if strings.TrimSpace(scan.EngagementName) == "" || strings.TrimSpace(scan.ProfileID) == "" || scan.ScopeYAML == "" {
		return fmt.Errorf("scan engagement name, profile, and saved scope are required")
	}
	if len(scan.ScopeYAML) > 1<<20 || len(scan.PlanJSON) > 16<<20 {
		return fmt.Errorf("saved scan scope or plan exceeds the size limit")
	}
	if scan.Status == "" {
		scan.Status = "running"
	}
	if !validScanStatus(scan.Status) {
		return fmt.Errorf("unsupported scan status %q", scan.Status)
	}
	if scan.StartedAt.IsZero() {
		scan.StartedAt = time.Now().UTC()
	}
	if scan.CompletedAt.Before(scan.StartedAt) && !scan.CompletedAt.IsZero() {
		return fmt.Errorf("scan completed_at cannot precede started_at")
	}
	targetsJSON, err := json.Marshal(scan.Targets)
	if err != nil {
		return fmt.Errorf("encode scan targets")
	}
	modulesJSON, err := json.Marshal(scan.Modules)
	if err != nil {
		return fmt.Errorf("encode scan modules")
	}
	planJSON := bytes.TrimSpace(scan.PlanJSON)
	if len(planJSON) == 0 {
		planJSON = []byte("{}")
	}
	if !json.Valid(planJSON) {
		return fmt.Errorf("scan plan must be valid JSON")
	}
	lockHeld := false
	if scan.Status == "running" {
		acquired, err := store.acquireScanExecutionLock(scan.ID)
		if err != nil {
			return fmt.Errorf("acquire scan execution ownership: %w", err)
		}
		if !acquired {
			return ErrScanAlreadyRunning
		}
		lockHeld = true
	}
	committed := false
	defer func() {
		if lockHeld && !committed {
			_ = store.releaseScanExecutionLock(scan.ID)
		}
	}()
	scopeID := "scope-" + scan.ID
	metadata := []byte("{}")
	created := formatTime(scan.StartedAt)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin scan transaction: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO engagements(id, name, authorized, created_at, metadata) VALUES (?, ?, 1, ?, ?)`, scan.EngagementID, security.Redact(scan.EngagementName), created, string(metadata)); err != nil {
		return fmt.Errorf("create scan engagement: %w", err)
	}
	var authorized int
	if err := tx.QueryRowContext(ctx, `SELECT authorized FROM engagements WHERE id=?`, scan.EngagementID).Scan(&authorized); err != nil || authorized != 1 {
		return fmt.Errorf("scan engagement is not authorized")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO scopes(id, engagement_id, scope_yaml, created_at) VALUES (?, ?, ?, ?)`, scopeID, scan.EngagementID, scan.ScopeYAML, created); err != nil {
		return fmt.Errorf("save scan scope: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO scans(id, engagement_id, profile_id, status, preset, started_at, completed_at, summary, scope_id, targets_json, modules_json, plan_json) VALUES (?, ?, ?, ?, ?, ?, ?, '{}', ?, ?, ?, ?)`,
		scan.ID, scan.EngagementID, security.Redact(scan.ProfileID), security.Redact(scan.Status), security.Redact(scan.Preset), created, nullableTime(scan.CompletedAt), scopeID, string(targetsJSON), string(modulesJSON), security.Redact(string(planJSON))); err != nil {
		return fmt.Errorf("create scan row: %w", err)
	}
	schemaVersion := strings.TrimSpace(scan.SchemaVersion)
	if schemaVersion == "" {
		schemaVersion = "legacy"
	}
	ownershipProtocol := ""
	if lockHeld && store.path != "" {
		ownershipProtocol = scanLockProtocol()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO scan_attempts(scan_id, attempt_number, status, started_at, completed_at, scope_reference, configuration_digest, schema_version, ownership_protocol, summary) VALUES (?, 1, ?, ?, ?, ?, ?, ?, ?, '{}')`,
		scan.ID, scan.Status, created, nullableTime(scan.CompletedAt), security.Redact(scan.ScopeReference), security.Redact(scan.ConfigurationDigest), security.Redact(schemaVersion), ownershipProtocol); err != nil {
		return fmt.Errorf("create initial scan attempt: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit scan transaction: %w", err)
	}
	committed = true
	return nil
}

// BeginScanAttempt atomically moves a terminal scan into a new running
// attempt. A second concurrent resume cannot start while an attempt is active.
func (store *Store) BeginScanAttempt(ctx context.Context, scanID, scopeReference, configurationDigest, schemaVersion string) (int, error) {
	if !stableIDPattern.MatchString(scanID) || len(scopeReference) > 256 || len(configurationDigest) > 128 || strings.TrimSpace(schemaVersion) == "" || len(schemaVersion) > 64 {
		return 0, fmt.Errorf("scan attempt metadata is invalid")
	}
	lockHeld, err := store.acquireScanExecutionLock(scanID)
	if err != nil {
		return 0, fmt.Errorf("acquire scan execution ownership: %w", err)
	}
	if !lockHeld {
		return 0, ErrScanAlreadyRunning
	}
	keepLock := false
	defer func() {
		if !keepLock {
			_ = store.releaseScanExecutionLock(scanID)
		}
	}()
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin scan attempt: %w", err)
	}
	defer tx.Rollback()
	var scanStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM scans WHERE id=?`, scanID).Scan(&scanStatus); err != nil {
		return 0, fmt.Errorf("read scan before resume: %w", err)
	}
	var previousNumber int
	var previousStatus, previousOwnershipProtocol string
	if err := tx.QueryRowContext(ctx, `SELECT attempt_number, status, ownership_protocol FROM scan_attempts WHERE scan_id=? ORDER BY attempt_number DESC LIMIT 1`, scanID).Scan(&previousNumber, &previousStatus, &previousOwnershipProtocol); err != nil {
		return 0, fmt.Errorf("read previous scan attempt: %w", err)
	}
	if scanStatus == "running" || previousStatus == "running" {
		if store.path == "" || previousOwnershipProtocol != scanLockProtocol() {
			return 0, ErrScanRecoveryUnsupported
		}
		if scanStatus != "running" || previousStatus != "running" {
			return 0, ErrScanAlreadyRunning
		}
		recoveredAt := time.Now().UTC()
		recoverySummary := []byte(`{"status":"failed","reason":"previous process exited before finalization"}`)
		if _, err := tx.ExecContext(ctx, `UPDATE scan_attempts SET status='failed', completed_at=?, summary=? WHERE scan_id=? AND attempt_number=? AND status='running'`, formatTime(recoveredAt), string(recoverySummary), scanID, previousNumber); err != nil {
			return 0, fmt.Errorf("mark interrupted scan attempt failed: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE scans SET status='failed', completed_at=?, summary=? WHERE id=? AND status='running'`, formatTime(recoveredAt), string(recoverySummary), scanID); err != nil {
			return 0, fmt.Errorf("mark interrupted scan failed: %w", err)
		}
		scanStatus = "failed"
		previousStatus = "failed"
	}
	if scanStatus != previousStatus || !validTerminalScanStatus(scanStatus) {
		return 0, fmt.Errorf("%w: %s -> running", ErrInvalidScanTransition, scanStatus)
	}
	if err := archiveCurrentAttemptReport(ctx, tx, scanID, previousNumber); err != nil {
		return 0, fmt.Errorf("archive the previous attempt report: %w", err)
	}
	attemptNumber := previousNumber + 1
	startedAt := time.Now().UTC()
	ownershipProtocol := ""
	if store.path != "" {
		ownershipProtocol = scanLockProtocol()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO scan_attempts(scan_id, attempt_number, status, started_at, scope_reference, configuration_digest, schema_version, ownership_protocol, summary) VALUES (?, ?, 'running', ?, ?, ?, ?, ?, '{}')`,
		scanID, attemptNumber, formatTime(startedAt), security.Redact(scopeReference), security.Redact(configurationDigest), security.Redact(schemaVersion), ownershipProtocol); err != nil {
		return 0, fmt.Errorf("create scan attempt %d: %w", attemptNumber, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE scans SET status='running', completed_at=NULL, summary='{}' WHERE id=? AND status=?`, scanID, scanStatus); err != nil {
		return 0, fmt.Errorf("mark scan running for attempt %d: %w", attemptNumber, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit scan attempt %d: %w", attemptNumber, err)
	}
	keepLock = true
	return attemptNumber, nil
}

func (store *Store) ListScanAttempts(ctx context.Context, scanID string) ([]ScanAttempt, error) {
	return listScanAttempts(ctx, store.db, scanID)
}

func listScanAttempts(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, scanID string) ([]ScanAttempt, error) {
	if !stableIDPattern.MatchString(scanID) {
		return nil, sql.ErrNoRows
	}
	rows, err := queryer.QueryContext(ctx, `SELECT scan_id, attempt_number, status, started_at, completed_at, scope_reference, configuration_digest, schema_version, summary FROM scan_attempts WHERE scan_id=? ORDER BY attempt_number`, scanID)
	if err != nil {
		return nil, fmt.Errorf("list scan attempts: %w", err)
	}
	defer rows.Close()
	result := make([]ScanAttempt, 0)
	for rows.Next() {
		var attempt ScanAttempt
		var startedAt string
		var completedAt, summary sql.NullString
		if err := rows.Scan(&attempt.ScanID, &attempt.AttemptNumber, &attempt.Status, &startedAt, &completedAt, &attempt.ScopeReference, &attempt.ConfigurationDigest, &attempt.SchemaVersion, &summary); err != nil {
			return nil, fmt.Errorf("read scan attempt: %w", err)
		}
		if summary.Valid {
			var phases struct {
				PersistenceDurationNS  *int64 `json:"persistence_duration_ns"`
				FinalizationDurationNS *int64 `json:"finalization_duration_ns"`
			}
			if err := json.Unmarshal([]byte(summary.String), &phases); err != nil {
				return nil, fmt.Errorf("decode scan attempt phase durations: %w", err)
			}
			if phases.PersistenceDurationNS != nil && *phases.PersistenceDurationNS < 0 || phases.FinalizationDurationNS != nil && *phases.FinalizationDurationNS < 0 {
				return nil, fmt.Errorf("scan attempt phase durations cannot be negative")
			}
			attempt.PersistenceDurationNS = phases.PersistenceDurationNS
			attempt.FinalizationDurationNS = phases.FinalizationDurationNS
		}
		attempt.StartedAt, err = parseTime(startedAt)
		if err != nil {
			return nil, fmt.Errorf("parse scan attempt start: %w", err)
		}
		if completedAt.Valid {
			value, parseErr := parseTime(completedAt.String)
			if parseErr != nil {
				return nil, fmt.Errorf("parse scan attempt completion: %w", parseErr)
			}
			attempt.CompletedAt = &value
		}
		result = append(result, attempt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate scan attempts: %w", err)
	}
	if len(result) == 0 {
		return nil, sql.ErrNoRows
	}
	return result, nil
}

func (store *Store) UpdateScanPlan(ctx context.Context, scanID string, planJSON []byte) error {
	if !stableIDPattern.MatchString(scanID) || len(planJSON) > 16<<20 || !json.Valid(planJSON) {
		return fmt.Errorf("scan ID or plan JSON is invalid")
	}
	result, err := store.db.ExecContext(ctx, `UPDATE scans SET plan_json=? WHERE id=?`, security.Redact(string(planJSON)), scanID)
	if err != nil {
		return fmt.Errorf("update scan plan: %w", err)
	}
	if count, _ := result.RowsAffected(); count != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func (store *Store) GetScan(ctx context.Context, id string) (ScanRecord, error) {
	return getScan(ctx, store.db, id)
}

type scanQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getScan(ctx context.Context, queryer scanQueryer, id string) (ScanRecord, error) {
	var record ScanRecord
	var status, startedAt string
	var completedAt sql.NullString
	var targetsJSON, modulesJSON string
	err := queryer.QueryRowContext(ctx, `SELECT s.id, s.engagement_id, e.name, s.profile_id, s.preset, s.status, sc.scope_yaml, s.targets_json, s.modules_json, s.plan_json, s.started_at, s.completed_at FROM scans s JOIN engagements e ON e.id=s.engagement_id JOIN scopes sc ON sc.id=s.scope_id WHERE s.id=?`, id).
		Scan(&record.ID, &record.EngagementID, &record.EngagementName, &record.ProfileID, &record.Preset, &status, &record.ScopeYAML, &targetsJSON, &modulesJSON, &record.PlanJSON, &startedAt, &completedAt)
	if err != nil {
		return ScanRecord{}, err
	}
	record.Status = status
	if err := json.Unmarshal([]byte(targetsJSON), &record.Targets); err != nil {
		return ScanRecord{}, fmt.Errorf("decode saved scan targets")
	}
	if err := json.Unmarshal([]byte(modulesJSON), &record.Modules); err != nil {
		return ScanRecord{}, fmt.Errorf("decode saved scan modules")
	}
	if record.StartedAt, err = parseTime(startedAt); err != nil {
		return ScanRecord{}, fmt.Errorf("parse scan started_at: %w", err)
	}
	if completedAt.Valid {
		if record.CompletedAt, err = parseTime(completedAt.String); err != nil {
			return ScanRecord{}, fmt.Errorf("parse scan completed_at: %w", err)
		}
	}
	return record, nil
}

func (store *Store) UpsertTask(ctx context.Context, scanID string, task TaskRecord) error {
	content, startedAt, completedAt, err := encodeTaskRecord(scanID, task)
	if err != nil {
		return err
	}
	result, err := store.db.ExecContext(ctx, `INSERT INTO tasks(id, scan_id, module_id, status, started_at, completed_at, error, result) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET module_id=excluded.module_id, status=excluded.status, started_at=COALESCE(excluded.started_at, tasks.started_at), completed_at=excluded.completed_at, error=excluded.error, result=excluded.result WHERE tasks.scan_id=excluded.scan_id`,
		task.ID, scanID, security.Redact(task.ModuleID), security.Redact(task.Status), startedAt, completedAt, nullableString(security.Redact(task.Reason)), security.Redact(string(content)))
	if err != nil {
		return fmt.Errorf("upsert scan task: %w", err)
	}
	if count, _ := result.RowsAffected(); count == 0 {
		return fmt.Errorf("task ID already belongs to another scan")
	}
	return nil
}

// UpsertTaskForAttempt keeps the accumulated task checkpoint and the raw
// outcome for this attempt in one transaction.
func (store *Store) UpsertTaskForAttempt(ctx context.Context, scanID string, attemptNumber int, currentTask, attemptTask TaskRecord) error {
	content, startedAt, completedAt, err := encodeTaskRecord(scanID, currentTask)
	if err != nil {
		return err
	}
	attemptContent, attemptStartedAt, attemptCompletedAt, err := encodeTaskRecord(scanID, attemptTask)
	if err != nil {
		return err
	}
	if attemptNumber < 1 {
		return fmt.Errorf("scan attempt number must be positive")
	}
	if currentTask.ID != attemptTask.ID || currentTask.ModuleID != attemptTask.ModuleID {
		return fmt.Errorf("current and attempt task identifiers must match")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin scan task checkpoint: %w", err)
	}
	defer tx.Rollback()
	var attemptStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM scan_attempts WHERE scan_id=? AND attempt_number=?`, scanID, attemptNumber).Scan(&attemptStatus); err != nil {
		return fmt.Errorf("load scan attempt for task checkpoint: %w", err)
	}
	if attemptStatus != "running" {
		return fmt.Errorf("%w: cannot add task result to %s attempt", ErrInvalidScanTransition, attemptStatus)
	}
	arguments := []any{currentTask.ID, scanID, security.Redact(currentTask.ModuleID), security.Redact(currentTask.Status), startedAt, completedAt, nullableString(security.Redact(currentTask.Reason)), security.Redact(string(content))}
	current, err := tx.ExecContext(ctx, `INSERT INTO tasks(id, scan_id, module_id, status, started_at, completed_at, error, result) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET module_id=excluded.module_id, status=excluded.status, started_at=COALESCE(excluded.started_at, tasks.started_at), completed_at=excluded.completed_at, error=excluded.error, result=excluded.result WHERE tasks.scan_id=excluded.scan_id`, arguments...)
	if err != nil {
		return fmt.Errorf("upsert current scan task: %w", err)
	}
	if count, _ := current.RowsAffected(); count == 0 {
		return fmt.Errorf("task ID already belongs to another scan")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO scan_attempt_tasks(scan_id, attempt_number, task_id, module_id, status, started_at, completed_at, error, result) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(scan_id, attempt_number, task_id) DO UPDATE SET module_id=excluded.module_id, status=excluded.status, started_at=excluded.started_at, completed_at=excluded.completed_at, error=excluded.error, result=excluded.result`, scanID, attemptNumber, attemptTask.ID, security.Redact(attemptTask.ModuleID), security.Redact(attemptTask.Status), attemptStartedAt, attemptCompletedAt, nullableString(security.Redact(attemptTask.Reason)), security.Redact(string(attemptContent))); err != nil {
		return fmt.Errorf("save scan attempt task: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit scan task checkpoint: %w", err)
	}
	return nil
}

func encodeTaskRecord(scanID string, task TaskRecord) ([]byte, any, any, error) {
	if !stableIDPattern.MatchString(scanID) || !stableIDPattern.MatchString(task.ID) || strings.TrimSpace(task.ModuleID) == "" || strings.TrimSpace(task.Status) == "" {
		return nil, nil, nil, fmt.Errorf("scan task identifiers and status are required")
	}
	if len(task.ResultJSON) > 8<<20 {
		return nil, nil, nil, fmt.Errorf("scan task result exceeds the size limit")
	}
	resultJSON := bytes.TrimSpace(task.ResultJSON)
	if len(resultJSON) == 0 {
		resultJSON = []byte("{}")
	}
	if !json.Valid(resultJSON) {
		return nil, nil, nil, fmt.Errorf("scan task result must be valid JSON")
	}
	content, err := json.Marshal(struct {
		Target string          `json:"target,omitempty"`
		Port   int             `json:"port,omitempty"`
		Result json.RawMessage `json:"result"`
	}{security.Redact(task.Target), task.Port, json.RawMessage(security.Redact(string(resultJSON)))})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode scan task result")
	}
	startedAt, completedAt := nullableTime(task.StartedAt), nullableTime(task.CompletedAt)
	if !task.CompletedAt.IsZero() && !task.StartedAt.IsZero() && task.CompletedAt.Before(task.StartedAt) {
		return nil, nil, nil, fmt.Errorf("task completed_at cannot precede started_at")
	}
	return content, startedAt, completedAt, nil
}

func (store *Store) GetScanTasks(ctx context.Context, scanID string) ([]StoredScanTask, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT id, scan_id, module_id, status, started_at, completed_at, error, result FROM tasks WHERE scan_id=? ORDER BY id`, scanID)
	if err != nil {
		return nil, fmt.Errorf("list scan tasks: %w", err)
	}
	defer rows.Close()
	result := make([]StoredScanTask, 0)
	for rows.Next() {
		var item StoredScanTask
		var startedAt, completedAt, reason sql.NullString
		var resultJSON string
		if err := rows.Scan(&item.ID, &item.ScanID, &item.ModuleID, &item.Status, &startedAt, &completedAt, &reason, &resultJSON); err != nil {
			return nil, fmt.Errorf("read scan task: %w", err)
		}
		item.Reason = reason.String
		if startedAt.Valid {
			item.StartedAt, err = parseTime(startedAt.String)
			if err != nil {
				return nil, fmt.Errorf("parse task started_at: %w", err)
			}
		}
		if completedAt.Valid {
			item.CompletedAt, err = parseTime(completedAt.String)
			if err != nil {
				return nil, fmt.Errorf("parse task completed_at: %w", err)
			}
		}
		var payload struct {
			Target string          `json:"target"`
			Port   int             `json:"port"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal([]byte(resultJSON), &payload); err != nil {
			return nil, fmt.Errorf("decode scan task checkpoint envelope for %q: %w", item.ID, err)
		}
		if len(payload.Result) == 0 || !json.Valid(payload.Result) {
			return nil, fmt.Errorf("scan task checkpoint envelope for %q has no valid result", item.ID)
		}
		item.Target, item.Port, item.ResultJSON = payload.Target, payload.Port, payload.Result
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate scan tasks: %w", err)
	}
	return result, nil
}

func (store *Store) UpdateScanStatus(ctx context.Context, scanID, status string, completedAt time.Time, summaryJSON []byte) error {
	if !stableIDPattern.MatchString(scanID) || !validScanStatus(status) || len(summaryJSON) > 16<<20 || len(summaryJSON) > 0 && !json.Valid(summaryJSON) {
		return fmt.Errorf("scan status update is invalid")
	}
	if len(summaryJSON) == 0 {
		summaryJSON = []byte("{}")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin scan status update: %w", err)
	}
	defer tx.Rollback()
	var current string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM scans WHERE id=?`, scanID).Scan(&current); err != nil {
		return fmt.Errorf("read scan status: %w", err)
	}
	var attemptNumber int
	var attemptStatus string
	var attemptStartedText string
	if err := tx.QueryRowContext(ctx, `SELECT attempt_number, status, started_at FROM scan_attempts WHERE scan_id=? ORDER BY attempt_number DESC LIMIT 1`, scanID).Scan(&attemptNumber, &attemptStatus, &attemptStartedText); err != nil {
		return fmt.Errorf("read current scan attempt: %w", err)
	}
	attemptStarted, err := parseTime(attemptStartedText)
	if err != nil {
		return fmt.Errorf("parse current scan attempt start: %w", err)
	}
	if !canTransitionScanStatus(current, status, attemptStatus) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidScanTransition, current, status)
	}
	if status != "running" && !completedAt.IsZero() && completedAt.Before(attemptStarted) {
		return fmt.Errorf("scan attempt completion cannot precede its start")
	}
	result, err := tx.ExecContext(ctx, `UPDATE scans SET status=?, completed_at=?, summary=? WHERE id=? AND status=?`, status, nullableTime(completedAt), security.Redact(string(summaryJSON)), scanID, current)
	if err != nil {
		return fmt.Errorf("update scan status: %w", err)
	}
	if count, _ := result.RowsAffected(); count != 1 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, `UPDATE scan_attempts SET status=?, completed_at=?, summary=? WHERE scan_id=? AND attempt_number=? AND status=?`, status, nullableTime(completedAt), security.Redact(string(summaryJSON)), scanID, attemptNumber, attemptStatus); err != nil {
		return fmt.Errorf("update scan attempt status: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit scan status update: %w", err)
	}
	if status != "running" {
		return store.releaseScanExecutionLock(scanID)
	}
	return nil
}

func validTerminalScanStatus(status string) bool {
	return status == "paused" || status == "completed" || status == "partial" || status == "cancelled" || status == "failed"
}

func canTransitionScanStatus(current, next, attemptStatus string) bool {
	if current == "running" && attemptStatus == "running" {
		return next == "running" || validTerminalScanStatus(next)
	}
	return current == next && current != "running" && attemptStatus == current && validTerminalScanStatus(current)
}

func (store *Store) GetScanReport(ctx context.Context, scanID string) (report.Report, error) {
	var content string
	if err := store.db.QueryRowContext(ctx, `SELECT report_json FROM scan_reports WHERE scan_id=?`, scanID).Scan(&content); err != nil {
		return report.Report{}, err
	}
	return decodeSavedReport(content, scanID)
}

func (store *Store) SavedReportSnapshot(ctx context.Context, scanID string) (report.Report, int, error) {
	return savedReportSnapshot(ctx, store.db, scanID)
}

func savedReportSnapshot(ctx context.Context, queryer scanQueryer, scanID string) (report.Report, int, error) {
	var content string
	var latest int
	err := queryer.QueryRowContext(ctx, `SELECT report_json,
		COALESCE((SELECT MAX(attempt_number) FROM scan_attempts WHERE scan_id=r.scan_id),1)
		FROM scan_reports r WHERE r.scan_id=?`, scanID).Scan(&content, &latest)
	if err != nil {
		return report.Report{}, 0, err
	}
	doc, err := decodeSavedReport(content, scanID)
	return doc, latest, err
}

// GetScanReportWithFreshness reads the saved snapshot and annotates it when
// the same database read finds a newer attempt.
func (store *Store) GetScanReportWithFreshness(ctx context.Context, scanID string) (report.Report, error) {
	return scanReportWithFreshness(ctx, store.db, scanID)
}

func scanReportWithFreshness(ctx context.Context, queryer scanQueryer, scanID string) (report.Report, error) {
	doc, latest, err := savedReportSnapshot(ctx, queryer, scanID)
	if err != nil {
		return report.Report{}, err
	}
	doc.Reproducibility.LatestAttemptNumber = 0
	if latest > max(1, doc.Reproducibility.AttemptNumber) {
		doc.Reproducibility.LatestAttemptNumber = latest
	}
	return doc, nil
}

type SavedComparisonInput struct {
	Report report.Report
	Scan   ScanRecord
}

// SavedComparisonInputs reads both sides and their scan metadata from one
// SQLite snapshot, including the attempt numbers used to judge freshness.
func (store *Store) SavedComparisonInputs(ctx context.Context, baseID, currentID string) (base, current SavedComparisonInput, err error) {
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return base, current, err
	}
	defer tx.Rollback()
	for _, item := range []struct {
		id    string
		input *SavedComparisonInput
	}{{baseID, &base}, {currentID, &current}} {
		item.input.Report, err = scanReportWithFreshness(ctx, tx, item.id)
		if err != nil {
			return SavedComparisonInput{}, SavedComparisonInput{}, fmt.Errorf("read saved report %q: %w", item.id, err)
		}
		item.input.Scan, err = getScan(ctx, tx, item.id)
		if err != nil {
			return SavedComparisonInput{}, SavedComparisonInput{}, fmt.Errorf("read saved scan %q: %w", item.id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return SavedComparisonInput{}, SavedComparisonInput{}, err
	}
	return base, current, nil
}

func decodeSavedReport(content, scanID string) (report.Report, error) {
	var result report.Report
	if err := json.Unmarshal([]byte(content), &result); err != nil {
		return report.Report{}, fmt.Errorf("decode saved scan report")
	}
	if result.ID != "" && result.ID != scanID {
		return report.Report{}, fmt.Errorf("saved report ID does not match its scan")
	}
	return report.CanonicalizeReport(result), nil
}

func (store *Store) PersistScanReport(ctx context.Context, scanID, engagementID string, input report.Report) error {
	if !stableIDPattern.MatchString(scanID) || !stableIDPattern.MatchString(engagementID) {
		return fmt.Errorf("scan and engagement IDs must be stable identifiers")
	}
	if input.ID != "" && input.ID != scanID {
		return fmt.Errorf("report ID does not match its scan")
	}
	var encoded bytes.Buffer
	if err := report.WriteJSON(&encoded, input); err != nil {
		return fmt.Errorf("validate scan report: %w", err)
	}
	var clean report.Report
	if err := json.Unmarshal(encoded.Bytes(), &clean); err != nil {
		return fmt.Errorf("decode sanitized scan report")
	}
	now := clean.GeneratedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin report transaction: %w", err)
	}
	defer tx.Rollback()
	var actualEngagement string
	if err := tx.QueryRowContext(ctx, `SELECT engagement_id FROM scans WHERE id=?`, scanID).Scan(&actualEngagement); err != nil || actualEngagement != engagementID {
		return fmt.Errorf("scan engagement does not match report engagement")
	}
	if attempt := clean.Reproducibility.AttemptNumber; attempt > 0 {
		var latest int
		if err := tx.QueryRowContext(ctx, `SELECT MAX(attempt_number) FROM scan_attempts WHERE scan_id=?`, scanID).Scan(&latest); err != nil || latest != attempt {
			return fmt.Errorf("report attempt does not match the latest scan attempt")
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_nodes WHERE scan_id=?`, scanID); err != nil {
		return fmt.Errorf("replace prior scan graph nodes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM findings WHERE scan_id=?`, scanID); err != nil {
		return fmt.Errorf("replace prior scan findings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM evidence WHERE scan_id=?`, scanID); err != nil {
		return fmt.Errorf("replace prior scan evidence: %w", err)
	}
	entityIDs := make(map[string]string)
	evidenceIDs := make(map[string]string)
	hostIDs := make(map[string]string)
	for _, evidence := range clean.Evidence {
		evidenceIDs[evidence.ID] = scanScopedID(scanID, "evidence:"+evidence.ID)
	}
	for _, asset := range clean.Assets {
		originalID := asset.ID
		if originalID == "" {
			originalID = localEntityKey(asset.Type, asset.Name, asset.Address)
		}
		entityIDs[originalID] = scanScopedID(scanID, "asset:"+originalID)
		if asset.Type == "host" {
			hostIDs[originalID] = engagementScopedID(engagementID, "host:"+originalID)
		}
		for _, service := range asset.Services {
			serviceID := service.ID
			if serviceID == "" {
				serviceID = localEntityKey("service", originalID, service.Protocol, fmt.Sprint(service.Port))
			}
			entityIDs[serviceID] = scanScopedID(scanID, "asset:"+serviceID)
		}
	}
	for _, finding := range clean.Findings {
		entityIDs[finding.ID] = scanScopedID(scanID, "finding:"+finding.ID)
	}
	for _, evidence := range clean.Evidence {
		id := evidenceIDs[evidence.ID]
		if _, err := tx.ExecContext(ctx, `INSERT INTO evidence(id, scan_id, kind, source_tool, content, sha256, created_at) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET kind=excluded.kind, source_tool=excluded.source_tool, content=excluded.content, sha256=excluded.sha256, created_at=excluded.created_at WHERE evidence.scan_id=excluded.scan_id`,
			id, scanID, evidence.Kind, nullableString(evidence.SourceTool), nullableString(evidence.Content), nullableString(evidence.SHA256), formatTime(now)); err != nil {
			return fmt.Errorf("upsert report evidence: %w", err)
		}
		evidenceMetadata := jsonString(map[string]any{
			"kind": evidence.Kind, "source_tool": evidence.SourceTool, "summary": evidence.Summary, "sha256": evidence.SHA256,
			"redaction":    evidence.Redaction,
			"imported":     evidence.Imported,
			"collected_at": nullableTime(evidence.CollectedAt),
			"collector_id": evidence.CollectorID, "source_type": evidence.SourceType,
			"observation_type": evidence.ObservationType, "observed_value": evidence.ObservedValue,
			"interpretation": evidence.Interpretation, "upstream_confidence": evidence.UpstreamConfidence,
			"confidence_class":     evidence.ConfidenceClass,
			"confidence_rationale": evidence.ConfidenceRationale, "verification_status": evidence.VerificationStatus,
		})
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_nodes(id, project_id, scan_id, type, label, confidence, metadata, first_seen, last_seen) VALUES (?, NULL, ?, 'evidence', ?, NULL, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET type='evidence', label=excluded.label, confidence=NULL, metadata=excluded.metadata, last_seen=excluded.last_seen WHERE graph_nodes.scan_id=excluded.scan_id`,
			id, scanID, firstNonempty(evidence.Summary, evidence.Kind, "Evidence"), evidenceMetadata, formatTime(now), formatTime(now)); err != nil {
			return fmt.Errorf("upsert report evidence graph node: %w", err)
		}
		if err := resolveDashboardReferences(ctx, tx, firstNonempty(evidence.Summary, evidence.Kind, "Evidence"), id, "evidence", now); err != nil {
			return err
		}
	}
	for _, asset := range clean.Assets {
		originalID := asset.ID
		if originalID == "" {
			originalID = localEntityKey(asset.Type, asset.Name, asset.Address)
		}
		nodeID := entityIDs[originalID]
		metadata := jsonString(assessmentMetadata(asset.Metadata, asset.ConfidenceClass, asset.ConfidenceRationale, asset.VerificationStatus))
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_nodes(id, project_id, scan_id, type, label, confidence, metadata, first_seen, last_seen) VALUES (?, NULL, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET type=excluded.type, label=excluded.label, confidence=excluded.confidence, metadata=excluded.metadata, last_seen=excluded.last_seen WHERE graph_nodes.scan_id=excluded.scan_id`,
			nodeID, scanID, asset.Type, firstNonempty(asset.Name, asset.Address, asset.Type), nullableFloat(asset.Confidence), metadata, formatTime(now), formatTime(now)); err != nil {
			return fmt.Errorf("upsert report asset node: %w", err)
		}
		for _, label := range uniqueStrings([]string{asset.Name, asset.Address}) {
			if err := resolveDashboardReferences(ctx, tx, label, nodeID, asset.Type, now); err != nil {
				return err
			}
		}
		for _, evidenceID := range asset.EvidenceIDs {
			if err := upsertEvidenceGraphEdge(ctx, tx, scanID, nodeID, evidenceIDs[evidenceID], now, asset.Confidence); err != nil {
				return err
			}
		}
		if asset.Type == "host" {
			hostID := hostIDs[originalID]
			address := firstNonempty(asset.Address, asset.Name, "unknown")
			if _, err := tx.ExecContext(ctx, `INSERT INTO hosts(id, engagement_id, address, hostname, first_seen, last_seen, metadata) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(engagement_id, address) DO UPDATE SET hostname=excluded.hostname, last_seen=excluded.last_seen, metadata=excluded.metadata`,
				hostID, engagementID, address, nullableString(asset.Name), formatTime(now), formatTime(now), metadata); err != nil {
				return fmt.Errorf("upsert report host: %w", err)
			}
			if err := tx.QueryRowContext(ctx, `SELECT id FROM hosts WHERE engagement_id=? AND address=?`, engagementID, address).Scan(&hostID); err != nil {
				return fmt.Errorf("resolve persisted report host: %w", err)
			}
			for _, service := range asset.Services {
				serviceOriginalID := service.ID
				if serviceOriginalID == "" {
					serviceOriginalID = localEntityKey("service", originalID, service.Protocol, fmt.Sprint(service.Port))
				}
				serviceNodeID := entityIDs[serviceOriginalID]
				serviceMetadata := jsonString(assessmentMetadata(map[string]any{
					"state": service.State, "source": service.Source, "confidence": service.Confidence,
					"evidence_ids": scopedEvidenceIDs(scanID, service.EvidenceIDs),
				}, service.ConfidenceClass, service.ConfidenceRationale, service.VerificationStatus))
				if _, err := tx.ExecContext(ctx, `INSERT INTO graph_nodes(id, project_id, scan_id, type, label, confidence, metadata, first_seen, last_seen) VALUES (?, NULL, ?, 'service', ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET label=excluded.label, confidence=excluded.confidence, metadata=excluded.metadata, last_seen=excluded.last_seen WHERE graph_nodes.scan_id=excluded.scan_id`,
					serviceNodeID, scanID, firstNonempty(service.Name, fmt.Sprintf("%s/%d", service.Protocol, service.Port)), nullableFloat(service.Confidence), serviceMetadata, formatTime(now), formatTime(now)); err != nil {
					return fmt.Errorf("upsert report service node: %w", err)
				}
				if err := resolveDashboardReferences(ctx, tx, firstNonempty(service.Name, fmt.Sprintf("%s/%d", service.Protocol, service.Port)), serviceNodeID, "service", now); err != nil {
					return err
				}
				serviceID := engagementScopedID(engagementID, "service:"+originalID+":"+service.Protocol+":"+fmt.Sprint(service.Port))
				if _, err := tx.ExecContext(ctx, `INSERT INTO services(id, host_id, port, protocol, name, version, first_seen, last_seen, metadata) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(host_id, port, protocol) DO UPDATE SET name=excluded.name, version=excluded.version, last_seen=excluded.last_seen, metadata=excluded.metadata`,
					serviceID, hostID, service.Port, service.Protocol, nullableString(service.Name), nullableString(service.Version), formatTime(now), formatTime(now), serviceMetadata); err != nil {
					return fmt.Errorf("upsert report service: %w", err)
				}
				for _, evidenceID := range service.EvidenceIDs {
					if err := upsertEvidenceGraphEdge(ctx, tx, scanID, serviceNodeID, evidenceIDs[evidenceID], now, service.Confidence); err != nil {
						return err
					}
				}
			}
		}
	}
	for findingIndex := range clean.Findings {
		finding := clean.Findings[findingIndex]
		findingID := entityIDs[finding.ID]
		findingEvidenceIDs := append([]string(nil), finding.EvidenceIDs...)
		if finding.EvidenceID != "" {
			findingEvidenceIDs = append(findingEvidenceIDs, finding.EvidenceID)
		}
		historyEvidenceIDs := append(append([]string(nil), findingEvidenceIDs...), finding.LifecycleEvidenceIDs...)
		var persistedHistoryEvidence []string
		for _, evidenceID := range uniqueStrings(historyEvidenceIDs) {
			if persistedID := evidenceIDs[evidenceID]; persistedID != "" {
				persistedHistoryEvidence = append(persistedHistoryEvidence, persistedID)
			}
		}
		canonicalID, status, err := persistFindingHistory(ctx, tx, engagementID, scanID, finding, persistedHistoryEvidence, clean.GeneratedAt, now)
		if err != nil {
			return err
		}
		clean.Findings[findingIndex].Status = status
		metadata := jsonString(assessmentMetadata(map[string]any{
			"rationale": finding.Rationale, "category": finding.Category,
			"classification": finding.Classification, "lifecycle_rationale": finding.LifecycleRationale,
			"canonical_id": canonicalID,
			"remediation":  finding.Remediation, "evidence_ids": scopedEvidenceIDs(scanID, uniqueStrings(findingEvidenceIDs)),
			"lifecycle_evidence_ids": scopedEvidenceIDs(scanID, finding.LifecycleEvidenceIDs),
		}, finding.ConfidenceClass, finding.ConfidenceRationale, finding.VerificationStatus))
		firstSeen := optionalReportTimestamp(finding.FirstSeen)
		lastSeen := optionalReportTimestamp(finding.LastSeen)
		storedFirstSeen := findingHistoryTimestamp(finding.FirstSeen)
		storedLastSeen := findingHistoryTimestamp(finding.LastSeen)
		var cvss any
		if finding.CVSS != nil {
			cvss = *finding.CVSS
		}
		var evidenceID any
		if finding.EvidenceID != "" {
			evidenceID = evidenceIDs[finding.EvidenceID]
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_nodes(id, project_id, scan_id, type, label, confidence, metadata, first_seen, last_seen) VALUES (?, NULL, ?, 'finding', ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET label=excluded.label, confidence=excluded.confidence, metadata=excluded.metadata, last_seen=excluded.last_seen WHERE graph_nodes.scan_id=excluded.scan_id`,
			findingID, scanID, finding.Title, nullableFloat(finding.Confidence), metadata, firstSeen, lastSeen); err != nil {
			return fmt.Errorf("upsert finding graph node: %w", err)
		}
		if err := resolveDashboardReferences(ctx, tx, finding.Title, findingID, "finding", now); err != nil {
			return err
		}
		references := jsonString(finding.References)
		if _, err := tx.ExecContext(ctx, `INSERT INTO findings(id, scan_id, title, description, severity, cvss, cwe, cve, affected_asset, affected_service, evidence_id, source_tool, confidence, reproducibility, impact, remediation, references_json, first_seen, last_seen, status, canonical_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET title=excluded.title, description=excluded.description, severity=excluded.severity, cvss=excluded.cvss, cwe=excluded.cwe, cve=excluded.cve, affected_asset=excluded.affected_asset, affected_service=excluded.affected_service, evidence_id=excluded.evidence_id, source_tool=excluded.source_tool, confidence=excluded.confidence, reproducibility=excluded.reproducibility, impact=excluded.impact, remediation=excluded.remediation, references_json=excluded.references_json, last_seen=excluded.last_seen, status=excluded.status, canonical_id=excluded.canonical_id WHERE findings.scan_id=excluded.scan_id`,
			findingID, scanID, finding.Title, firstNonempty(finding.Description, finding.Title), finding.Severity, cvss, nullableString(finding.CWE), nullableString(finding.CVE), nullableString(entityIDs[finding.Asset]), nullableString(entityIDs[finding.Service]), evidenceID, nullableString(finding.SourceTool), nullableFloat(finding.Confidence), nullableString(finding.Reproducibility), nullableString(finding.Impact), nullableString(finding.Remediation), references, storedFirstSeen, storedLastSeen, status, nullableString(canonicalID)); err != nil {
			return fmt.Errorf("upsert report finding: %w", err)
		}
		for _, evidenceID := range uniqueStrings(findingEvidenceIDs) {
			if err := upsertEvidenceGraphEdge(ctx, tx, scanID, findingID, evidenceIDs[evidenceID], now, finding.Confidence); err != nil {
				return err
			}
		}
		for _, evidenceID := range uniqueStrings(finding.LifecycleEvidenceIDs) {
			if err := upsertEvidenceGraphEdge(ctx, tx, scanID, findingID, evidenceIDs[evidenceID], now, finding.Confidence); err != nil {
				return err
			}
		}
	}
	for _, relation := range clean.Relations {
		relationID := scanScopedID(scanID, "relation:"+relation.ID)
		var primaryEvidence any
		if len(relation.EvidenceIDs) > 0 {
			primaryEvidence = evidenceIDs[relation.EvidenceIDs[0]]
		}
		metadata := jsonString(assessmentMetadata(map[string]any{"source": relation.Source, "evidence_ids": scopedEvidenceIDs(scanID, relation.EvidenceIDs)}, relation.ConfidenceClass, relation.ConfidenceRationale, relation.VerificationStatus))
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_edges(id, source_id, target_id, type, evidence_id, confidence, first_seen, last_seen, metadata) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET source_id=excluded.source_id, target_id=excluded.target_id, type=excluded.type, evidence_id=excluded.evidence_id, confidence=excluded.confidence, last_seen=excluded.last_seen, metadata=excluded.metadata`,
			relationID, entityIDs[relation.FromID], entityIDs[relation.ToID], string(relation.Type), primaryEvidence, nullableFloat(relation.Confidence), formatTime(now), formatTime(now), metadata); err != nil {
			return fmt.Errorf("upsert report relation: %w", err)
		}
	}
	var finalReportJSON bytes.Buffer
	if err := report.WriteJSON(&finalReportJSON, clean); err != nil {
		return fmt.Errorf("validate lifecycle-enriched scan report: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO scan_reports(scan_id, report_json, updated_at) VALUES (?, ?, ?) ON CONFLICT(scan_id) DO UPDATE SET report_json=excluded.report_json, updated_at=excluded.updated_at`, scanID, finalReportJSON.String(), formatTime(now)); err != nil {
		return fmt.Errorf("save scan report: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit report transaction: %w", err)
	}
	return nil
}

func validScanStatus(status string) bool {
	switch status {
	case "running", "paused", "completed", "partial", "cancelled", "failed":
		return true
	default:
		return false
	}
}

func nullableTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return formatTime(value)
}

func nullableFloat(value float64) any {
	if value == 0 {
		return nil
	}
	return value
}

func assessmentMetadata(metadata map[string]any, class report.ConfidenceClass, rationale string, verification report.VerificationStatus) map[string]any {
	result := make(map[string]any, len(metadata)+3)
	for key, value := range metadata {
		result[key] = value
	}
	if class != "" {
		result["confidence_class"] = class
	}
	if rationale != "" {
		result["confidence_rationale"] = rationale
	}
	if verification != "" {
		result["verification_status"] = verification
	}
	return result
}

func jsonString(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return security.Redact(string(encoded))
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func scanScopedID(scanID, value string) string {
	return scanID + "-" + scopedDigest(value)
}

func engagementScopedID(engagementID, value string) string {
	return engagementID + "-" + scopedDigest(value)
}

func scopedDigest(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:12])
}

func localEntityKey(values ...string) string { return strings.Join(values, "|") }

func scopedEvidenceIDs(scanID string, ids []string) []string {
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		result = append(result, scanScopedID(scanID, "evidence:"+id))
	}
	return result
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func upsertEvidenceGraphEdge(ctx context.Context, tx *sql.Tx, scanID, sourceID, evidenceID string, seenAt time.Time, confidence float64) error {
	if sourceID == "" || evidenceID == "" {
		return errors.New("evidence graph edge requires existing entity IDs")
	}
	edgeID := scanScopedID(scanID, "evidenced-by:"+sourceID+":"+evidenceID)
	metadata := jsonString(map[string]any{"source": "report-evidence-reference"})
	if _, err := tx.ExecContext(ctx, `INSERT INTO graph_edges(id, source_id, target_id, type, confidence, first_seen, last_seen, metadata) VALUES (?, ?, ?, 'EVIDENCED_BY', ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET source_id=excluded.source_id, target_id=excluded.target_id, type=excluded.type, confidence=excluded.confidence, last_seen=excluded.last_seen, metadata=excluded.metadata`,
		edgeID, sourceID, evidenceID, nullableFloat(confidence), formatTime(seenAt), formatTime(seenAt), metadata); err != nil {
		return fmt.Errorf("upsert report evidence relation: %w", err)
	}
	return nil
}

func resolveDashboardReferences(ctx context.Context, tx *sql.Tx, label, targetNodeID, targetType string, seenAt time.Time) error {
	label = strings.TrimSpace(security.Redact(label))
	if label == "" || targetNodeID == "" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT note_id, target_type FROM note_links WHERE (target_type='reference' OR target_type=?) AND lower(target_id)=lower(?) ORDER BY note_id, target_type`, targetType, label)
	if err != nil {
		return fmt.Errorf("query matching note references: %w", err)
	}
	type noteReference struct {
		id       string
		typeName string
	}
	noteReferences := make([]noteReference, 0)
	for rows.Next() {
		var noteID string
		var linkType string
		if err := rows.Scan(&noteID, &linkType); err != nil {
			rows.Close()
			return fmt.Errorf("read matching note reference: %w", err)
		}
		noteReferences = append(noteReferences, noteReference{id: noteID, typeName: linkType})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate matching note references: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close matching note references: %w", err)
	}
	stubID := deterministicID("reference", strings.ToLower(label))
	metadata := jsonString(map[string]any{"source": "markdown-wikilink", "confidence_basis": "explicit user-authored link"})
	for _, reference := range noteReferences {
		sourceID := "note-" + reference.id
		if reference.typeName == "reference" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM graph_edges WHERE source_id=? AND target_id=?`, sourceID, stubID); err != nil {
				return fmt.Errorf("replace unresolved note edge: %w", err)
			}
		}
		edgeID := deterministicID("note-edge", reference.id+"\x00"+targetNodeID)
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_edges(id, source_id, target_id, type, confidence, first_seen, last_seen, metadata) VALUES (?, ?, ?, 'RELATED_TO', 1, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET source_id=excluded.source_id, target_id=excluded.target_id, last_seen=excluded.last_seen, metadata=excluded.metadata`, edgeID, sourceID, targetNodeID, formatTime(seenAt), formatTime(seenAt), metadata); err != nil {
			return fmt.Errorf("create resolved note relation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE note_links SET target_type=?, target_id=? WHERE note_id=? AND target_type=? AND lower(target_id)=lower(?)`, targetType, label, reference.id, reference.typeName, label); err != nil {
			return fmt.Errorf("update resolved note reference: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_nodes WHERE id=? AND type='reference' AND NOT EXISTS (SELECT 1 FROM note_links WHERE target_type='reference' AND lower(target_id)=lower(?))`, stubID, label); err != nil {
		return fmt.Errorf("remove resolved note reference node: %w", err)
	}
	return nil
}

func optionalReportTimestamp(value string) any {
	if value == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil
	}
	return formatTime(parsed)
}
