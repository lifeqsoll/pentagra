package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"penta/internal/report"
)

type FindingHistory struct {
	FindingID   string                `json:"finding_id"`
	Status      string                `json:"status"`
	FirstSeen   string                `json:"first_seen,omitempty"`
	LastSeen    string                `json:"last_seen,omitempty"`
	EvidenceIDs []string              `json:"evidence_ids"`
	Events      []FindingHistoryEvent `json:"events"`
}

type FindingHistoryEvent struct {
	ScanID      string          `json:"scan_id"`
	Status      string          `json:"status"`
	FirstSeen   string          `json:"first_seen,omitempty"`
	LastSeen    string          `json:"last_seen,omitempty"`
	ObservedAt  string          `json:"observed_at,omitempty"`
	Snapshot    json.RawMessage `json:"snapshot"`
	EvidenceIDs []string        `json:"evidence_ids"`
}

func (store *Store) GetFindingHistory(ctx context.Context, engagementID, findingID string) (FindingHistory, error) {
	if !stableIDPattern.MatchString(engagementID) || !stableIDPattern.MatchString(findingID) {
		return FindingHistory{}, fmt.Errorf("engagement and finding IDs must be stable identifiers")
	}
	history := FindingHistory{FindingID: findingID, EvidenceIDs: []string{}, Events: []FindingHistoryEvent{}}
	if err := store.db.QueryRowContext(ctx, `SELECT status, COALESCE(first_seen,''), COALESCE(last_seen,'') FROM finding_identities WHERE id=? AND engagement_id=?`, findingID, engagementID).Scan(&history.Status, &history.FirstSeen, &history.LastSeen); err != nil {
		return FindingHistory{}, fmt.Errorf("read finding identity: %w", err)
	}
	evidenceRows, err := store.db.QueryContext(ctx, `SELECT e.evidence_id FROM finding_identity_evidence e JOIN finding_identities i ON i.id=e.identity_id WHERE i.id=? AND i.engagement_id=? ORDER BY e.evidence_id`, findingID, engagementID)
	if err != nil {
		return FindingHistory{}, fmt.Errorf("query finding identity evidence: %w", err)
	}
	for evidenceRows.Next() {
		var id string
		if err := evidenceRows.Scan(&id); err != nil {
			evidenceRows.Close()
			return FindingHistory{}, fmt.Errorf("read finding identity evidence: %w", err)
		}
		history.EvidenceIDs = append(history.EvidenceIDs, id)
	}
	if err := evidenceRows.Err(); err != nil {
		evidenceRows.Close()
		return FindingHistory{}, fmt.Errorf("iterate finding identity evidence: %w", err)
	}
	if err := evidenceRows.Close(); err != nil {
		return FindingHistory{}, fmt.Errorf("close finding identity evidence: %w", err)
	}
	rows, err := store.db.QueryContext(ctx, `SELECT id, scan_id, status, COALESCE(first_seen,''), COALESCE(last_seen,''), COALESCE(observed_at,''), snapshot_json FROM finding_history WHERE identity_id=? ORDER BY COALESCE(observed_at,''), scan_id`, findingID)
	if err != nil {
		return FindingHistory{}, fmt.Errorf("query finding history: %w", err)
	}
	defer rows.Close()
	type pendingEvent struct {
		historyID string
		event     FindingHistoryEvent
	}
	var pending []pendingEvent
	for rows.Next() {
		var historyID string
		var event FindingHistoryEvent
		var snapshot string
		if err := rows.Scan(&historyID, &event.ScanID, &event.Status, &event.FirstSeen, &event.LastSeen, &event.ObservedAt, &snapshot); err != nil {
			rows.Close()
			return FindingHistory{}, fmt.Errorf("read finding history: %w", err)
		}
		event.Snapshot = json.RawMessage(snapshot)
		pending = append(pending, pendingEvent{historyID: historyID, event: event})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return FindingHistory{}, fmt.Errorf("iterate finding history: %w", err)
	}
	if err := rows.Close(); err != nil {
		return FindingHistory{}, fmt.Errorf("close finding history: %w", err)
	}
	for _, pendingEvent := range pending {
		event := pendingEvent.event
		event.EvidenceIDs, err = store.findingHistoryEvidence(ctx, pendingEvent.historyID)
		if err != nil {
			return FindingHistory{}, err
		}
		history.Events = append(history.Events, event)
	}
	return history, nil
}

func (store *Store) GetFindingHistoryByID(ctx context.Context, findingID string) (FindingHistory, error) {
	if !stableIDPattern.MatchString(findingID) {
		return FindingHistory{}, fmt.Errorf("finding ID must be a stable identifier")
	}
	var engagementID string
	if err := store.db.QueryRowContext(ctx, `SELECT engagement_id FROM finding_identities WHERE id=?`, findingID).Scan(&engagementID); err != nil {
		return FindingHistory{}, err
	}
	return store.GetFindingHistory(ctx, engagementID, findingID)
}

func (store *Store) findingHistoryEvidence(ctx context.Context, historyID string) ([]string, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT evidence_id FROM finding_history_evidence WHERE history_id=? ORDER BY evidence_id`, historyID)
	if err != nil {
		return nil, fmt.Errorf("query finding history evidence: %w", err)
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read finding history evidence: %w", err)
		}
		result = append(result, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate finding history evidence: %w", err)
	}
	return result, nil
}

func persistFindingHistory(ctx context.Context, tx *sql.Tx, engagementID, scanID string, finding report.Finding, evidenceIDs []string, reportGeneratedAt, now time.Time) (string, string, error) {
	identityKey := report.FindingIdentityKey(finding)
	canonicalID := report.StableFindingIdentityID(engagementID, finding)
	status := report.NormalizeFindingLifecycleStatus(finding.Status)
	if status == "" {
		status = report.FindingStatusNew
	}
	if identityKey == "" || canonicalID == "" {
		return "", status, nil
	}

	eventFirstSeen := findingHistoryTimestamp(finding.FirstSeen)
	eventLastSeen := findingHistoryTimestamp(finding.LastSeen)
	observedAt := ""
	if !reportGeneratedAt.IsZero() {
		observedAt = formatTime(reportGeneratedAt)
	}
	var previousStatus, previousFirstSeen, previousLastSeen, previousObservedAt string
	var previousScanID string
	lookupErr := tx.QueryRowContext(ctx, `SELECT status, COALESCE(first_seen,''), COALESCE(last_seen,''), COALESCE(latest_scan_id,''), COALESCE(latest_observed_at,'') FROM finding_identities WHERE id=? AND engagement_id=?`, canonicalID, engagementID).Scan(&previousStatus, &previousFirstSeen, &previousLastSeen, &previousScanID, &previousObservedAt)
	if lookupErr != nil && lookupErr != sql.ErrNoRows {
		return "", "", fmt.Errorf("read prior finding identity: %w", lookupErr)
	}
	identityStatus, identityLatestScan := status, scanID
	identityLatestObserved := observedAt
	if lookupErr == nil && parseStorageTimestamp(observedAt).After(parseStorageTimestamp(previousObservedAt)) {
		if status == report.FindingStatusNew {
			switch previousStatus {
			case report.FindingStatusResolved, report.FindingStatusNotObserved:
				status = report.FindingStatusReopened
			case report.FindingStatusFalsePos:
				status = report.FindingStatusUnderReview
			default:
				status = report.FindingStatusExisting
			}
		}
		identityStatus, identityLatestScan = status, scanID
	} else if lookupErr == nil {
		identityStatus, identityLatestScan = previousStatus, previousScanID
		identityLatestObserved = previousObservedAt
		if previousScanID == scanID && status == report.FindingStatusNew {
			status = previousStatus
		}
	}

	snapshot := finding
	snapshot.ID = canonicalID
	snapshot.Status = status
	snapshot.EvidenceID = ""
	snapshot.EvidenceIDs = nil
	snapshot.LifecycleEvidenceIDs = nil
	snapshot.FirstSeen = ""
	snapshot.LastSeen = ""
	snapshotJSON, err := json.Marshal(snapshot)
	if err != nil {
		return "", "", fmt.Errorf("encode finding history snapshot: %w", err)
	}

	identityFirstSeen := earliestStorageTimestamp(previousFirstSeen, eventFirstSeen)
	identityLastSeen := latestStorageTimestamp(previousLastSeen, eventLastSeen)
	if _, err := tx.ExecContext(ctx, `INSERT INTO finding_identities(id, engagement_id, identity_key, first_seen, last_seen, status, latest_scan_id, latest_observed_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(engagement_id, identity_key) DO UPDATE SET first_seen=excluded.first_seen, last_seen=excluded.last_seen, status=excluded.status, latest_scan_id=excluded.latest_scan_id, latest_observed_at=excluded.latest_observed_at, updated_at=excluded.updated_at WHERE finding_identities.id=excluded.id`, canonicalID, engagementID, identityKey, nullableString(identityFirstSeen), nullableString(identityLastSeen), identityStatus, identityLatestScan, nullableString(identityLatestObserved), formatTime(now)); err != nil {
		return "", "", fmt.Errorf("upsert finding identity: %w", err)
	}

	historyID := stableFindingHistoryID(canonicalID, scanID)
	if _, err := tx.ExecContext(ctx, `INSERT INTO finding_history(id, identity_id, scan_id, status, first_seen, last_seen, observed_at, snapshot_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(identity_id, scan_id) DO UPDATE SET status=excluded.status, first_seen=excluded.first_seen, last_seen=excluded.last_seen, observed_at=excluded.observed_at, snapshot_json=excluded.snapshot_json, created_at=excluded.created_at`, historyID, canonicalID, scanID, status, nullableString(eventFirstSeen), nullableString(eventLastSeen), nullableString(observedAt), string(snapshotJSON), formatTime(now)); err != nil {
		return "", "", fmt.Errorf("upsert finding history: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM finding_history_evidence WHERE history_id=?`, historyID); err != nil {
		return "", "", fmt.Errorf("replace finding history evidence: %w", err)
	}
	uniqueEvidenceIDs := append([]string(nil), evidenceIDs...)
	sort.Strings(uniqueEvidenceIDs)
	uniqueEvidenceIDs = uniqueStrings(uniqueEvidenceIDs)
	for _, evidenceID := range uniqueEvidenceIDs {
		if evidenceID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO finding_history_evidence(history_id, evidence_id) VALUES (?, ?)`, historyID, evidenceID); err != nil {
			return "", "", fmt.Errorf("link finding history evidence: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO finding_identity_evidence(identity_id, evidence_id) VALUES (?, ?)`, canonicalID, evidenceID); err != nil {
			return "", "", fmt.Errorf("link finding identity evidence: %w", err)
		}
	}
	return canonicalID, status, nil
}

func stableFindingHistoryID(canonicalID, scanID string) string {
	digest := sha256.Sum256([]byte(canonicalID + "\x00" + scanID))
	return "finding-history-" + hex.EncodeToString(digest[:])
}

func findingHistoryTimestamp(value string) string {
	if value == "" {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return ""
	}
	return formatTime(parsed)
}

func parseStorageTimestamp(value string) time.Time {
	parsed, _ := time.Parse(time.RFC3339Nano, value)
	return parsed
}

func earliestStorageTimestamp(left, right string) string {
	if left == "" {
		return right
	}
	if right == "" {
		return left
	}
	leftTime, leftErr := time.Parse(time.RFC3339Nano, left)
	rightTime, rightErr := time.Parse(time.RFC3339Nano, right)
	if leftErr == nil && rightErr == nil && rightTime.Before(leftTime) {
		return right
	}
	return left
}

func latestStorageTimestamp(left, right string) string {
	if left == "" {
		return right
	}
	if right == "" {
		return left
	}
	leftTime, leftErr := time.Parse(time.RFC3339Nano, left)
	rightTime, rightErr := time.Parse(time.RFC3339Nano, right)
	if leftErr == nil && rightErr == nil && rightTime.After(leftTime) {
		return right
	}
	return left
}
