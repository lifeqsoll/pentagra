package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

type SessionStatus string

const (
	SessionRunning   SessionStatus = "running"
	SessionPaused    SessionStatus = "paused"
	SessionCompleted SessionStatus = "completed"
	SessionCancelled SessionStatus = "cancelled"
)

type Session struct {
	ID           string
	EngagementID string
	ScanID       string
	Status       SessionStatus
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (s *Store) CreateSession(ctx context.Context, session Session) error {
	if !stableIDPattern.MatchString(session.ID) {
		return fmt.Errorf("session ID must be a stable identifier")
	}
	if session.EngagementID != "" && !stableIDPattern.MatchString(session.EngagementID) {
		return fmt.Errorf("engagement ID must be a stable identifier")
	}
	if session.ScanID != "" && !stableIDPattern.MatchString(session.ScanID) {
		return fmt.Errorf("scan ID must be a stable identifier")
	}
	if !validSessionStatus(session.Status) {
		return fmt.Errorf("unsupported session status %q", session.Status)
	}
	now := time.Now().UTC()
	if session.CreatedAt.IsZero() {
		session.CreatedAt = now
	}
	if session.UpdatedAt.IsZero() {
		session.UpdatedAt = session.CreatedAt
	}
	if session.UpdatedAt.Before(session.CreatedAt) {
		return fmt.Errorf("session updated_at cannot be before created_at")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions(id, engagement_id, scan_id, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		session.ID, nullableString(session.EngagementID), nullableString(session.ScanID), string(session.Status), formatTime(session.CreatedAt), formatTime(session.UpdatedAt))
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	var session Session
	var engagementID, scanID sql.NullString
	var status, createdAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `SELECT id, engagement_id, scan_id, status, created_at, updated_at FROM sessions WHERE id = ?`, id).
		Scan(&session.ID, &engagementID, &scanID, &status, &createdAt, &updatedAt)
	if err != nil {
		return Session{}, err
	}
	session.EngagementID = engagementID.String
	session.ScanID = scanID.String
	session.Status = SessionStatus(status)
	if session.CreatedAt, err = parseTime(createdAt); err != nil {
		return Session{}, fmt.Errorf("parse session created_at: %w", err)
	}
	if session.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return Session{}, fmt.Errorf("parse session updated_at: %w", err)
	}
	return session, nil
}

func (s *Store) ListSessions(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, engagement_id, scan_id, status, created_at, updated_at FROM sessions ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	var sessions []Session
	for rows.Next() {
		var session Session
		var engagementID, scanID sql.NullString
		var status, createdAt, updatedAt string
		if err := rows.Scan(&session.ID, &engagementID, &scanID, &status, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		session.EngagementID = engagementID.String
		session.ScanID = scanID.String
		session.Status = SessionStatus(status)
		if session.CreatedAt, err = parseTime(createdAt); err != nil {
			return nil, fmt.Errorf("parse session created_at: %w", err)
		}
		if session.UpdatedAt, err = parseTime(updatedAt); err != nil {
			return nil, fmt.Errorf("parse session updated_at: %w", err)
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return sessions, nil
}

type ActionRecord struct {
	ID           string
	EngagementID string
	Action       string
	Target       string
	Result       string
	Timestamp    time.Time
}

const (
	ActionScopeCheck     = "scope_check"
	ActionScanStart      = "scan_start"
	ActionScanStop       = "scan_stop"
	ActionModuleStart    = "module_start"
	ActionModuleComplete = "module_complete"
	ActionModuleError    = "module_error"
	ResultAllowed        = "allowed"
	ResultDenied         = "denied"
	ResultSuccess        = "success"
	ResultFailure        = "failure"
)

func (s *Store) LogAction(ctx context.Context, record ActionRecord) error {
	if record.ID == "" {
		var err error
		record.ID, err = newID()
		if err != nil {
			return fmt.Errorf("generate action ID: %w", err)
		}
	} else if !stableIDPattern.MatchString(record.ID) {
		return fmt.Errorf("action ID must be a stable identifier")
	}
	if record.EngagementID != "" && !stableIDPattern.MatchString(record.EngagementID) {
		return fmt.Errorf("engagement ID must be a stable identifier")
	}
	if !validAction(record.Action) {
		return fmt.Errorf("unsupported audit action %q", record.Action)
	}
	if !validResult(record.Result) {
		return fmt.Errorf("unsupported audit result %q", record.Result)
	}
	target := ""
	var err error
	if record.Target != "" {
		target, err = normalizeLogTarget(record.Target)
		if err != nil {
			return fmt.Errorf("invalid audit target: %w", err)
		}
	}
	if record.Timestamp.IsZero() {
		record.Timestamp = time.Now().UTC()
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO audit_logs(id, engagement_id, action, target, result, timestamp) VALUES (?, ?, ?, ?, ?, ?)`,
		record.ID, nullableString(record.EngagementID), record.Action, target, record.Result, formatTime(record.Timestamp))
	if err != nil {
		return fmt.Errorf("write audit log: %w", err)
	}
	return nil
}

var stableIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func validSessionStatus(status SessionStatus) bool {
	switch status {
	case SessionRunning, SessionPaused, SessionCompleted, SessionCancelled:
		return true
	default:
		return false
	}
}

func validAction(action string) bool {
	switch action {
	case ActionScopeCheck, ActionScanStart, ActionScanStop, ActionModuleStart, ActionModuleComplete, ActionModuleError:
		return true
	default:
		return false
	}
}

func validResult(result string) bool {
	switch result {
	case ResultAllowed, ResultDenied, ResultSuccess, ResultFailure:
		return true
	default:
		return false
	}
}

func normalizeLogTarget(target string) (string, error) {
	if len(target) > 253 || strings.TrimSpace(target) != target || strings.ContainsAny(target, "/?#@ \t\r\n") {
		return "", errors.New("target must be a host or IP, not a URL or free-form value")
	}
	if addr, err := netip.ParseAddr(target); err == nil {
		return addr.Unmap().String(), nil
	}
	domain := strings.ToLower(strings.TrimSuffix(target, "."))
	if domain == "" {
		return "", errors.New("target must not be empty")
	}
	for _, label := range strings.Split(domain, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("target is not a valid host")
		}
		for _, char := range label {
			if !((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '-') {
				return "", errors.New("target is not a valid host")
			}
		}
	}
	return domain, nil
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func formatTime(value time.Time) string { return value.UTC().Format(time.RFC3339Nano) }

func parseTime(value string) (time.Time, error) { return time.Parse(time.RFC3339Nano, value) }

func newID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(raw[:])
	return encoded[:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:], nil
}
