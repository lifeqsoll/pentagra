package storage

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"penta/internal/report"
)

func syntheticStorageBenchmark(b *testing.B, assetCount int) (*Store, ScanRecord, report.Report) {
	b.Helper()
	store, err := Open(filepath.Join(b.TempDir(), "benchmark.db"))
	if err != nil {
		b.Fatalf("Open(): %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })
	started := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	scan := ScanRecord{
		ID: "scan-synthetic-benchmark", EngagementID: "eng-synthetic-benchmark", EngagementName: "synthetic lab",
		ProfileID: "web-application", Status: "completed",
		ScopeYAML: "engagement:\n  name: synthetic lab\n  authorized: true\n",
		Targets:   []string{"127.0.0.1"}, StartedAt: started,
	}
	if err := store.CreateScan(context.Background(), scan); err != nil {
		b.Fatalf("CreateScan(): %v", err)
	}
	input := report.Report{
		ID: scan.ID, Title: "Synthetic storage benchmark", GeneratedAt: started,
		Scope:  report.AuditScope{Engagement: scan.EngagementName, Targets: scan.Targets},
		Assets: make([]report.Asset, 0, assetCount), Evidence: make([]report.Evidence, 0, assetCount),
	}
	for index := 0; index < assetCount; index++ {
		assetID := fmt.Sprintf("host-%04d", index)
		evidenceID := fmt.Sprintf("evidence-%04d", index)
		input.Assets = append(input.Assets, report.Asset{
			ID: assetID, Type: "host", Name: assetID + ".invalid", Address: assetID + ".invalid",
			EvidenceIDs: []string{evidenceID},
		})
		input.Evidence = append(input.Evidence, report.Evidence{ID: evidenceID, Kind: "fixture", Summary: "synthetic graph benchmark evidence"})
	}
	return store, scan, input
}

func BenchmarkPersistSyntheticReport500Assets(b *testing.B) {
	store, scan, input := syntheticStorageBenchmark(b, 500)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, input); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateGraphIntegritySynthetic500Assets(b *testing.B) {
	store, scan, input := syntheticStorageBenchmark(b, 500)
	if err := store.PersistScanReport(context.Background(), scan.ID, scan.EngagementID, input); err != nil {
		b.Fatalf("PersistScanReport(): %v", err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := store.ValidateGraphIntegrity(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
