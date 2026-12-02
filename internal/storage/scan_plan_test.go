package storage

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpdateScanPlanValidatesRedactsAndPersists(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	scan := ScanRecord{
		ID: "scan-plan-update", EngagementID: "eng-plan-update", EngagementName: "fixture lab",
		ProfileID: "web-application", Status: "running",
		ScopeYAML: "engagement:\n  name: fixture lab\n  authorized: true\n",
		Targets:   []string{"127.0.0.1"}, StartedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	plan := []byte(`{"name":"synthetic plan","cookie":"plan-session-secret","max_parallel":1}`)
	if err := store.UpdateScanPlan(ctx, scan.ID, plan); err != nil {
		t.Fatalf("UpdateScanPlan(): %v", err)
	}
	saved, err := store.GetScan(ctx, scan.ID)
	if err != nil {
		t.Fatalf("GetScan(): %v", err)
	}
	if strings.Contains(string(saved.PlanJSON), "plan-session-secret") || !strings.Contains(string(saved.PlanJSON), "[REDACTED]") || !strings.Contains(string(saved.PlanJSON), `"max_parallel":1`) {
		t.Fatalf("saved plan did not preserve safe values and redact its cookie: %s", saved.PlanJSON)
	}

	for _, invalid := range []struct {
		name   string
		scanID string
		plan   []byte
	}{
		{name: "unstable scan ID", scanID: "bad/id", plan: []byte(`{}`)},
		{name: "malformed JSON", scanID: scan.ID, plan: []byte(`{"name":`)},
		{name: "oversized JSON", scanID: scan.ID, plan: []byte(strings.Repeat(" ", 16<<20+1))},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			if err := store.UpdateScanPlan(ctx, invalid.scanID, invalid.plan); err == nil {
				t.Fatal("UpdateScanPlan() accepted invalid input")
			}
		})
	}
	if err := store.UpdateScanPlan(ctx, "scan-plan-missing", []byte(`{}`)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("UpdateScanPlan() for missing scan error = %v, want sql.ErrNoRows", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.UpdateScanPlan(canceled, scan.ID, []byte(`{}`)); err == nil {
		t.Fatal("UpdateScanPlan() succeeded with a canceled context")
	}
}
