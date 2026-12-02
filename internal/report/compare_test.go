package report

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCompareReportsReturnsStableAddedRemovedAndChangedEntities(t *testing.T) {
	before := Report{
		ID: "scan-older", GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Scope: AuditScope{Targets: []string{"app.example.test"}},
		Assets: []Asset{
			{ID: "host-1", Type: "host", Name: "app.example.test", Confidence: 1, EvidenceIDs: []string{"evidence-1"}, Services: []Service{{ID: "service-1", Port: 443, Protocol: "tcp", State: "open", Version: "1.0", Confidence: 0.9, EvidenceIDs: []string{"evidence-1"}}}},
			{ID: "asset-removed", Type: "certificate", Name: "old certificate", Confidence: 0.8},
		},
		Findings: []Finding{{ID: "finding-1", Title: "TLS policy", Description: "The endpoint negotiates a weak protocol.", Severity: "low", EvidenceIDs: []string{"evidence-1"}}},
		Evidence: []Evidence{
			{ID: "evidence-1", Kind: "tls", Summary: "TLS 1.2 observed", Content: "token=old-secret"},
			{ID: "evidence-removed", Kind: "http", Summary: "old header"},
		},
		Relations: []Relation{{ID: "relation-1", FromID: "host-1", ToID: "service-1", Type: RelationRuns, Source: "tls-audit", Confidence: 0.9, EvidenceIDs: []string{"evidence-1"}}},
	}
	after := Report{
		ID: "scan-newer", GeneratedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Scope: AuditScope{Targets: []string{"app.example.test", "api.example.test"}},
		Assets: []Asset{
			{ID: "host-1", Type: "host", Name: "app.example.test", Description: "updated inventory", Confidence: 1, EvidenceIDs: []string{"evidence-2"}, Services: []Service{{ID: "service-1", Port: 443, Protocol: "tcp", State: "open", Version: "2.0", Confidence: 0.95, EvidenceIDs: []string{"evidence-2"}}}},
			{ID: "asset-added", Type: "domain", Name: "api.example.test", Confidence: 0.9},
		},
		Findings: []Finding{{ID: "finding-1", Title: "TLS policy", Description: "The endpoint negotiates a weak protocol.", Severity: "high", EvidenceIDs: []string{"evidence-2"}}},
		Evidence: []Evidence{
			{ID: "evidence-1", Kind: "tls", Summary: "TLS 1.3 observed", Content: "token=new-secret"},
			{ID: "evidence-2", Kind: "tls", Summary: "TLS 1.3 cipher observation"},
		},
		Relations: []Relation{{ID: "relation-1", FromID: "host-1", ToID: "service-1", Type: RelationRuns, Source: "tls-audit", Confidence: 0.95, EvidenceIDs: []string{"evidence-2"}}},
	}

	baseContext := ScanContext{ProfileID: "web-application", Preset: "standard", Modules: []string{"tls-audit", "http-analysis"}}
	currentContext := ScanContext{ProfileID: "web-application", Preset: "deep", Modules: []string{"tls-audit", "http-analysis", "web-template-audit"}}
	first, err := CompareReportsWithContext("scan-older", "scan-newer", before, after, baseContext, currentContext)
	if err != nil {
		t.Fatalf("CompareReports(first): %v", err)
	}
	second, err := CompareReportsWithContext("scan-older", "scan-newer", before, after, baseContext, currentContext)
	if err != nil {
		t.Fatalf("CompareReports(second): %v", err)
	}
	firstJSON, _ := json.Marshal(first)
	secondJSON, _ := json.Marshal(second)
	if string(firstJSON) != string(secondJSON) {
		t.Fatalf("comparison ordering is not deterministic:\n%s\n%s", firstJSON, secondJSON)
	}
	if first.SchemaVersion != 1 || first.BaseScanID != "scan-older" || first.CurrentScanID != "scan-newer" {
		t.Fatalf("scan IDs not retained: %#v", first)
	}
	assertComparisonChange(t, first.Added, "asset", "asset-added")
	assertComparisonChange(t, first.Removed, "asset", "asset-removed")
	assertComparisonChange(t, first.Added, "evidence", "evidence-2")
	assertComparisonChange(t, first.Removed, "evidence", "evidence-removed")
	for _, item := range []struct{ kind, id string }{
		{"asset", "host-1"}, {"service", "service-1"}, {"finding", "finding-1"}, {"evidence", "evidence-1"}, {"relation", "relation-1"}, {"scope", "scope"}, {"scan_context", "scan_context"},
	} {
		assertComparisonChange(t, first.Changed, item.kind, item.id)
	}
	findingChange := findComparisonChange(first.Changed, "finding", "finding-1")
	if !equalStrings(findingChange.EvidenceAdded, []string{"evidence-2"}) || !equalStrings(findingChange.EvidenceRemoved, []string{"evidence-1"}) {
		t.Fatalf("finding evidence change semantics = added %v removed %v", findingChange.EvidenceAdded, findingChange.EvidenceRemoved)
	}
	encoded, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "old-secret") || strings.Contains(string(encoded), "new-secret") {
		t.Fatalf("comparison leaked secret-shaped evidence: %s", encoded)
	}
}

func TestCompareReportsRejectsEmptyOrSameScanIDs(t *testing.T) {
	valid := Report{GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	for _, ids := range [][2]string{{"", "scan-2"}, {"scan-1", ""}, {"scan-1", "scan-1"}} {
		if _, err := CompareReports(ids[0], ids[1], valid, valid); err == nil {
			t.Errorf("CompareReports(%q, %q) unexpectedly succeeded", ids[0], ids[1])
		}
	}
}

func TestCompareReportsDerivesStableLegacyIDsAndIgnoresOrderOnlyChanges(t *testing.T) {
	first := Report{
		ID: "legacy-base", GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Scope:    AuditScope{Targets: []string{"b.example.test", "a.example.test"}},
		Assets:   []Asset{{Type: "domain", Name: "a.example.test", Confidence: 0.9, EvidenceIDs: []string{"ev-2", "ev-1"}}},
		Evidence: []Evidence{{ID: "ev-2", Kind: "dns", Summary: "AAAA"}, {ID: "ev-1", Kind: "dns", Summary: "A"}},
	}
	second := Report{
		ID: "legacy-current", GeneratedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Scope:    AuditScope{Targets: []string{"a.example.test", "b.example.test"}},
		Assets:   []Asset{{Type: "domain", Name: "a.example.test", Confidence: 0.9, EvidenceIDs: []string{"ev-1", "ev-2"}}},
		Evidence: []Evidence{{ID: "ev-1", Kind: "dns", Summary: "A"}, {ID: "ev-2", Kind: "dns", Summary: "AAAA"}},
	}
	comparison, err := CompareReports("legacy-base", "legacy-current", first, second)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	if len(comparison.Added)+len(comparison.Removed)+len(comparison.Changed) != 0 {
		t.Fatalf("timestamps or order-only changes produced a diff: %#v", comparison)
	}
}

func TestCompareReportsIgnoresObservationCollectionTimestamps(t *testing.T) {
	base := Report{
		ID: "scan-base", GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Findings: []Finding{{ID: "finding-1", Title: "Observed condition", Description: "A fixture observation.", Severity: "low", EvidenceID: "evidence-1", FirstSeen: "2026-01-01T00:00:00Z", LastSeen: "2026-01-01T00:00:00Z"}},
		Evidence: []Evidence{{ID: "evidence-1", Kind: "http", Summary: "HEAD response observed", Content: `{"status":200,"collected_at":"2026-01-01T00:00:00Z"}`, SHA256: "digest-at-base", CollectedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}},
	}
	current := Report{
		ID: "scan-current", GeneratedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Findings: []Finding{{ID: "finding-1", Title: "Observed condition", Description: "A fixture observation.", EvidenceID: "evidence-1", Severity: "low", FirstSeen: "2026-01-02T00:00:00Z", LastSeen: "2026-01-02T00:00:00Z"}},
		Evidence: []Evidence{{ID: "evidence-1", Kind: "http", Summary: "HEAD response observed", Content: `{"status":200,"collected_at":"2026-01-02T00:00:00Z"}`, SHA256: "digest-at-current", CollectedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}},
	}
	comparison, err := CompareReports("scan-base", "scan-current", base, current)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	if len(comparison.Added)+len(comparison.Removed)+len(comparison.Changed) != 0 {
		t.Fatalf("collection timestamps created a change for identical observations: %#v", comparison)
	}
}

func TestCompareReportsIncludesEffectivePlanSelectionAndExclusions(t *testing.T) {
	base := Report{ID: "plan-base", GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Scope: AuditScope{Targets: []string{"https://app.example.test:443"}, Exclusions: []string{"port:8443"}}}
	current := Report{ID: "plan-current", GeneratedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), Scope: AuditScope{Targets: []string{"https://app.example.test:443"}, Exclusions: []string{"port:443"}}}
	baseContext := ScanContext{ProfileID: "web-application", Preset: "standard", Modules: []string{"http-analysis"}, IncludeModules: []string{"http-analysis"}, ExcludeModules: []string{"tls-audit"}, Targets: []string{"https://app.example.test:443"}, Ports: []int{443}, TaskSelection: []string{"http-analysis|https://app.example.test:443|443"}}
	currentContext := ScanContext{ProfileID: "web-application", Preset: "standard", Modules: []string{"http-analysis"}, IncludeModules: []string{"http-analysis"}, ExcludeModules: []string{"tls-audit"}, Targets: []string{"https://app.example.test:443"}, Ports: []int{8443}, TaskSelection: []string{"http-analysis|https://app.example.test:443|8443"}}
	comparison, err := CompareReportsWithContext("plan-base", "plan-current", base, current, baseContext, currentContext)
	if err != nil {
		t.Fatal(err)
	}
	assertComparisonChange(t, comparison.Changed, "scope", "scope")
	assertComparisonChange(t, comparison.Changed, "scan_context", "scan_context")
	change := findComparisonChange(comparison.Changed, "scan_context", "scan_context")
	var after ScanContext
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Ports) != 1 || after.Ports[0] != 8443 || len(after.TaskSelection) != 1 || !strings.Contains(after.TaskSelection[0], "8443") {
		t.Fatalf("comparison omitted effective plan selection: %#v", after)
	}
}

func assertComparisonChange(t *testing.T, items []ComparisonChange, kind, id string) {
	t.Helper()
	if change := findComparisonChange(items, kind, id); change == nil {
		t.Errorf("comparison is missing %s change %q: %#v", kind, id, items)
	}
}

func findComparisonChange(items []ComparisonChange, kind, id string) *ComparisonChange {
	for index := range items {
		if items[index].EntityType == kind && items[index].ID == id {
			return &items[index]
		}
	}
	return nil
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func TestCompareReportsIgnoresScanScopedEvidenceIDsForIdenticalObservations(t *testing.T) {
	base := Report{
		ID: "scan-base", GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Assets:   []Asset{{ID: "host-local", Type: "host", Name: "local", EvidenceIDs: []string{"evidence-scan-a"}}},
		Evidence: []Evidence{{ID: "evidence-scan-a", Kind: "local_inventory", SourceTool: "PENTAGRA local audit", Summary: "Local inventory completed", Content: `{"os":"linux","interfaces":[]}`}},
	}
	current := Report{
		ID: "scan-current", GeneratedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Assets:   []Asset{{ID: "host-local", Type: "host", Name: "local", EvidenceIDs: []string{"evidence-scan-b"}}},
		Evidence: []Evidence{{ID: "evidence-scan-b", Kind: "local_inventory", SourceTool: "PENTAGRA local audit", Summary: "Local inventory completed", Content: `{"os":"linux","interfaces":[]}`}},
	}
	comparison, err := CompareReports("scan-base", "scan-current", base, current)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	if len(comparison.Added)+len(comparison.Removed)+len(comparison.Changed) != 0 {
		t.Fatalf("scan-scoped evidence identifiers changed an identical observation: %#v", comparison)
	}
}
