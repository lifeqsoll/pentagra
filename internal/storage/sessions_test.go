package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestSessionCreateGetAndList(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()

	created := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	session := Session{ID: "session-1", EngagementID: "engagement-1", Status: SessionPaused, CreatedAt: created, UpdatedAt: created}
	if err := store.CreateSession(context.Background(), session); err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}
	got, err := store.GetSession(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("GetSession() error = %v", err)
	}
	if got.ID != session.ID || got.EngagementID != session.EngagementID || got.Status != SessionPaused || !got.CreatedAt.Equal(created) {
		t.Fatalf("GetSession() = %+v, want %+v", got, session)
	}
	if err := store.CreateSession(context.Background(), Session{ID: "session-2", Status: SessionRunning, CreatedAt: created.Add(time.Minute), UpdatedAt: created.Add(time.Minute)}); err != nil {
		t.Fatalf("CreateSession(second) error = %v", err)
	}
	listed, err := store.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("ListSessions() error = %v", err)
	}
	if len(listed) != 2 || listed[0].ID != "session-1" || listed[1].ID != "session-2" {
		t.Fatalf("ListSessions() = %#v, want stable chronological order", listed)
	}
}

func TestActionLogPersists(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()

	when := time.Date(2026, 11, 30, 10, 15, 0, 0, time.UTC)
	record := ActionRecord{Action: ActionScopeCheck, Target: "example.org", Result: ResultDenied, Timestamp: when}
	if err := store.LogAction(context.Background(), record); err != nil {
		t.Fatalf("LogAction() error = %v", err)
	}
	var action, target, result string
	var timestamp string
	if err := store.db.QueryRow(`SELECT action, target, result, timestamp FROM audit_logs`).Scan(&action, &target, &result, &timestamp); err != nil {
		t.Fatalf("read action log: %v", err)
	}
	if action != ActionScopeCheck || target != "example.org" || result != ResultDenied {
		t.Fatalf("stored action = %q, target = %q, result = %q", action, target, result)
	}
	parsed, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil || !parsed.Equal(when) {
		t.Fatalf("stored timestamp = %q, parsed=%v, err=%v", timestamp, parsed, err)
	}
}

func TestActionLogRejectsURLTargets(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()
	record := ActionRecord{Action: ActionScopeCheck, Target: "https://example.org/?token=secret", Result: ResultDenied}
	if err := store.LogAction(context.Background(), record); err == nil {
		t.Fatal("LogAction() accepted a URL that could contain credentials")
	}
}
