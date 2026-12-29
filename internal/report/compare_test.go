package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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
		Relations:        []Relation{{ID: "relation-1", FromID: "host-1", ToID: "service-1", Type: RelationRuns, Source: "tls-audit", Confidence: 0.9, EvidenceIDs: []string{"evidence-1"}}},
		ModuleExecutions: fullCoverageExecutions(),
	}
	after := Report{
		ID: "scan-newer", GeneratedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Scope: AuditScope{Targets: []string{"app.example.test"}},
		Assets: []Asset{
			{ID: "host-1", Type: "host", Name: "app.example.test", Description: "updated inventory", Confidence: 1, EvidenceIDs: []string{"evidence-2"}, Services: []Service{{ID: "service-1", Port: 443, Protocol: "tcp", State: "open", Version: "2.0", Confidence: 0.95, EvidenceIDs: []string{"evidence-2"}}}},
			{ID: "asset-added", Type: "domain", Name: "api.example.test", Confidence: 0.9},
		},
		Findings: []Finding{{ID: "finding-1", Title: "TLS policy", Description: "The endpoint negotiates a weak protocol.", Severity: "high", EvidenceIDs: []string{"evidence-2"}}},
		Evidence: []Evidence{
			{ID: "evidence-1", Kind: "tls", Summary: "TLS 1.3 observed", Content: "token=new-secret"},
			{ID: "evidence-2", Kind: "tls", Summary: "TLS 1.3 cipher observation"},
		},
		Relations:        []Relation{{ID: "relation-1", FromID: "host-1", ToID: "service-1", Type: RelationRuns, Source: "tls-audit", Confidence: 0.95, EvidenceIDs: []string{"evidence-2"}}},
		ModuleExecutions: fullCoverageExecutions(),
	}

	baseContext := ScanContext{ProfileID: "web-application", Preset: "standard", Modules: []string{"tls-audit", "http-analysis"}}
	currentContext := baseContext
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
	if first.SchemaVersion != 2 || first.BaseScanID != "scan-older" || first.CurrentScanID != "scan-newer" {
		t.Fatalf("scan IDs not retained: %#v", first)
	}
	assertComparisonChange(t, first.Added, "asset", "asset-added")
	assertComparisonChange(t, first.Removed, "asset", "asset-removed")
	assertComparisonChange(t, first.Added, "evidence", "evidence-2")
	assertComparisonChange(t, first.Removed, "evidence", "evidence-removed")
	for _, item := range []struct{ kind, id string }{
		{"asset", "host-1"}, {"service", "service-1"}, {"finding", "finding-1"}, {"evidence", "evidence-1"}, {"relation", "relation-1"},
	} {
		assertComparisonChange(t, first.Changed, item.kind, item.id)
	}
	assertComparisonChange(t, first.Unchanged, "scope", "scope")
	assertComparisonChange(t, first.Unchanged, "scan_context", "scan_context")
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

func TestCanonicalizeEquivalentRelationsIgnoresSourceIDsOnlyWhenUnique(t *testing.T) {
	base := Report{Relations: []Relation{{
		ID: "source-relation-old", FromID: "host-1", ToID: "service-1", Type: RelationRuns,
		Source: "fixture", EvidenceIDs: []string{"evidence-b", "evidence-a"},
	}}}
	current := Report{Relations: []Relation{{
		ID: "source-relation-new", FromID: "host-1", ToID: "service-1", Type: RelationRuns,
		Source: "fixture", EvidenceIDs: []string{"evidence-a", "evidence-b"},
	}}}
	canonicalizeEquivalentRelations(&base, &current)
	if base.Relations[0].ID == "source-relation-old" || base.Relations[0].ID != current.Relations[0].ID {
		t.Fatalf("equivalent relations did not receive a shared canonical ID: %#v / %#v", base.Relations, current.Relations)
	}

	ambiguous := Report{Relations: []Relation{
		{ID: "duplicate-a", FromID: "host-1", ToID: "service-1", Type: RelationRuns, Source: "fixture"},
		{ID: "duplicate-b", FromID: "host-1", ToID: "service-1", Type: RelationRuns, Source: "fixture"},
	}}
	other := Report{Relations: []Relation{{ID: "single", FromID: "host-1", ToID: "service-1", Type: RelationRuns, Source: "fixture"}}}
	canonicalizeEquivalentRelations(&ambiguous, &other)
	if ambiguous.Relations[0].ID != "duplicate-a" || ambiguous.Relations[1].ID != "duplicate-b" || other.Relations[0].ID != "single" {
		t.Fatalf("ambiguous relation signatures were rewritten: %#v / %#v", ambiguous.Relations, other.Relations)
	}
}

func TestComparePreservesUpstreamConfidenceSeparateFromInternalConfidence(t *testing.T) {
	base := Report{
		ID: "scan-upstream-base", GeneratedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
		Scope: AuditScope{Targets: []string{"127.0.0.1"}},
		Evidence: []Evidence{{
			ID: "evidence-nmap-service", Kind: "nmap_service", SourceTool: "nmap", CollectorID: "nmap",
			SubjectID: "service-1", SourceType: EvidenceSourceSelfReported, ObservationType: "service_banner",
			ObservedValue: "PHP 7.4.33", Interpretation: "service claims PHP 7.4.33", UpstreamConfidence: "10",
		}},
	}
	current := base
	current.ID = "scan-upstream-current"
	current.GeneratedAt = base.GeneratedAt.Add(time.Hour)
	current.Evidence = append([]Evidence(nil), base.Evidence...)
	current.Evidence[0].UpstreamConfidence = "8"

	comparison, err := CompareReports(base.ID, current.ID, base, current)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	var change *ComparisonChange
	for index := range comparison.Changed {
		if comparison.Changed[index].EntityType == "evidence" && comparison.Changed[index].ID == "evidence-nmap-service" {
			change = &comparison.Changed[index]
			break
		}
	}
	if change == nil {
		t.Fatalf("upstream confidence change was not represented in evidence comparison: %#v", comparison)
	}
	for _, snapshot := range []struct {
		name string
		raw  json.RawMessage
		want string
	}{{"before", change.Before, "10"}, {"after", change.After, "8"}} {
		var evidence map[string]any
		if err := json.Unmarshal(snapshot.raw, &evidence); err != nil {
			t.Fatalf("decode %s evidence snapshot: %v", snapshot.name, err)
		}
		if evidence["upstream_confidence"] != snapshot.want || evidence["confidence_class"] != string(ConfidenceSelfReported) || evidence["verification_status"] != string(VerificationUnverified) {
			t.Errorf("%s snapshot conflated upstream/internal confidence: %#v", snapshot.name, evidence)
		}
	}
}

func TestCompareReportsDoesNotCallMissingPartialResultsRemoved(t *testing.T) {
	base := compareCoverageReport("coverage-base", CoverageFull, []Asset{{ID: "host-old", Type: "host", Name: "old"}, {ID: "host-same", Type: "host", Name: "same"}})
	current := compareCoverageReport("coverage-current", CoveragePartial, []Asset{{ID: "host-same", Type: "host", Name: "same"}, {ID: "host-new", Type: "host", Name: "new"}})
	context := ScanContext{ProfileID: "internal-network", Preset: "standard", Modules: []string{"http-analysis"}}
	comparison, err := CompareReportsWithContext(base.ID, current.ID, base, current, context, context)
	if err != nil {
		t.Fatalf("CompareReportsWithContext(): %v", err)
	}
	assertComparisonChange(t, comparison.NotObserved, "asset", "host-old")
	assertComparisonChange(t, comparison.Added, "asset", "host-new")
	assertComparisonChange(t, comparison.Unchanged, "asset", "host-same")
	if len(comparison.Removed) != 0 || len(comparison.Warnings) == 0 {
		t.Fatalf("partial comparison claimed removal or omitted a warning: %#v", comparison)
	}
}

func TestCompareReportsMarksAbsenceIndeterminateWhenDeclaredChecksDiffer(t *testing.T) {
	base := compareCoverageReport("plan-base", CoverageFull, []Asset{{ID: "host-old", Type: "host", Name: "old"}})
	current := compareCoverageReport("plan-current", CoverageFull, []Asset{{ID: "host-new", Type: "host", Name: "new"}})
	current.ModuleExecutions[0].Checks[1].ID = "http-metadata"
	context := ScanContext{Modules: []string{"http-analysis"}, Targets: []string{"127.0.0.1"}, Ports: []int{443}}

	comparison, err := CompareReportsWithContext(base.ID, current.ID, base, current, context, context)
	if err != nil {
		t.Fatal(err)
	}
	assertComparisonChange(t, comparison.Indeterminate, "asset", "host-old")
	assertComparisonChange(t, comparison.Indeterminate, "asset", "host-new")
	if len(comparison.Added) != 0 || len(comparison.Removed) != 0 || len(comparison.Warnings) == 0 {
		t.Fatalf("added=%d removed=%d warnings=%v", len(comparison.Added), len(comparison.Removed), comparison.Warnings)
	}
}

func TestCompareReportsMarksAbsenceIndeterminateWhenOptionalCoverageDiffers(t *testing.T) {
	base := compareCoverageReport("optional-base", CoverageFull, []Asset{{ID: "host-old", Type: "host", Name: "old"}})
	current := compareCoverageReport("optional-current", CoverageFull, nil)
	base.ModuleExecutions[0].Checks[1].Required = false
	optional := &current.ModuleExecutions[0].Checks[1]
	optional.Required = false
	optional.Status = CheckSkipped
	optional.SkipReason = "fixture check disabled"
	// Keep the totals equal while completing the optional check in a different execution.
	for _, input := range []*Report{&base, &current} {
		other := input.ModuleExecutions[0]
		other.ID = "module-http-other"
		other.Checks = append([]CheckResult(nil), other.Checks...)
		if input == &base {
			other.Checks[1].Status = CheckSkipped
			other.Checks[1].SkipReason = "fixture check disabled"
		} else {
			other.Checks[1].Status = CheckCompleted
			other.Checks[1].SkipReason = ""
		}
		input.ModuleExecutions = append(input.ModuleExecutions, other)
	}

	comparison, err := CompareReports(base.ID, current.ID, base, current)
	if err != nil {
		t.Fatal(err)
	}
	assertComparisonChange(t, comparison.Indeterminate, "asset", "host-old")
	if len(comparison.Removed) != 0 || len(comparison.Warnings) == 0 {
		t.Fatalf("removed=%d warnings=%v", len(comparison.Removed), comparison.Warnings)
	}
}

func TestCompareReportsTreatsReorderedChecksAsEquivalent(t *testing.T) {
	base := compareCoverageReport("reordered-base", CoverageFull, []Asset{{ID: "host-old", Type: "host", Name: "old"}})
	current := compareCoverageReport("reordered-current", CoverageFull, nil)
	execution := &current.ModuleExecutions[0]
	execution.Checks[0], execution.Checks[1] = execution.Checks[1], execution.Checks[0]

	comparison, err := CompareReports(base.ID, current.ID, base, current)
	if err != nil {
		t.Fatal(err)
	}
	assertComparisonChange(t, comparison.Removed, "asset", "host-old")
	if len(comparison.Warnings) != 0 {
		t.Fatalf("reordered checks produced comparability warnings: %v", comparison.Warnings)
	}
}

func TestCompareReportsMatchesEquivalentChecksAcrossScanScopedIDs(t *testing.T) {
	base := compareCoverageReport("stable-check-base", CoverageFull, []Asset{{ID: "host-old", Type: "host", Name: "old"}})
	current := compareCoverageReport("stable-check-current", CoverageFull, nil)
	base.ModuleExecutions[0].ID = "stable-check-base-module-http-dynamic"
	current.ModuleExecutions[0].ID = "stable-check-current-module-http-dynamic"
	for i, input := range []*Report{&base, &current} {
		input.Evidence = []Evidence{{ID: "root-route-evidence", Kind: "web_route_metadata", Summary: "Root route"}}
		input.ModuleExecutions = append(input.ModuleExecutions, ModuleExecution{
			ID: fmt.Sprintf("web-route-discovery-%d", i), ModuleID: "web-route-discovery", Status: ExecutionCompleted,
			Checks: []CheckResult{{
				ID: fmt.Sprintf("route-check-%d", i), Name: "GET /", ModuleID: "web-route-discovery",
				Status: CheckCompleted, Required: true, EvidenceIDs: []string{"root-route-evidence"},
			}},
		})
	}

	comparison, err := CompareReports(base.ID, current.ID, base, current)
	if err != nil {
		t.Fatal(err)
	}
	assertComparisonChange(t, comparison.Removed, "asset", "host-old")
	if len(comparison.Warnings) != 0 {
		t.Fatalf("equivalent checks with scan-scoped IDs produced warnings: %v", comparison.Warnings)
	}
}

func TestCompareReportsDoesNotInferAbsenceFromOlderSnapshots(t *testing.T) {
	for _, side := range []string{"base", "current"} {
		t.Run(side, func(t *testing.T) {
			base := compareCoverageReport("older-base", CoverageFull, []Asset{{ID: "host-old", Type: "host", Name: "old"}})
			current := compareCoverageReport("older-current", CoverageFull, []Asset{{ID: "host-new", Type: "host", Name: "new"}})
			if side == "base" {
				base.Reproducibility.LatestAttemptNumber = 2
			} else {
				current.Reproducibility.LatestAttemptNumber = 2
			}
			comparison, err := CompareReports(base.ID, current.ID, base, current)
			if err != nil {
				t.Fatal(err)
			}
			assertComparisonChange(t, comparison.Indeterminate, "asset", "host-old")
			assertComparisonChange(t, comparison.Indeterminate, "asset", "host-new")
			if len(comparison.Added)+len(comparison.Removed) != 0 || !strings.Contains(strings.Join(comparison.Warnings, " "), "predates attempt 2") {
				t.Fatalf("older %s snapshot produced confident additions or removals: %#v", side, comparison)
			}
		})
	}
}

func TestCompareReportsTreatsLegacyUnknownCoverageAsIndeterminate(t *testing.T) {
	base := Report{
		ID: "legacy-base", GeneratedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
		Assets: []Asset{{ID: "host-old", Type: "host", Name: "old observation"}},
	}
	current := Report{ID: "legacy-current", GeneratedAt: base.GeneratedAt.Add(time.Hour)}
	comparison, err := CompareReportsWithContext(base.ID, current.ID, base, current, ScanContext{}, ScanContext{})
	if err != nil {
		t.Fatalf("CompareReportsWithContext(): %v", err)
	}
	assertComparisonChange(t, comparison.Indeterminate, "asset", "host-old")
	if len(comparison.Removed) != 0 || len(comparison.Warnings) == 0 || !strings.Contains(strings.Join(comparison.Warnings, "\n"), "base=unknown") {
		t.Fatalf("legacy unknown coverage produced a removal or no coverage warning: %#v", comparison)
	}
}

func TestCompareReportsMarksScopeMismatchesIndeterminate(t *testing.T) {
	base := compareCoverageReport("scope-base", CoverageFull, []Asset{{ID: "host-base", Type: "host", Name: "base"}})
	current := compareCoverageReport("scope-current", CoverageFull, []Asset{{ID: "host-current", Type: "host", Name: "current"}})
	base.Scope.Targets = []string{"127.0.0.1"}
	current.Scope.Targets = []string{"127.0.0.2"}
	context := ScanContext{ProfileID: "internal-network", Preset: "standard", Modules: []string{"http-analysis"}}
	comparison, err := CompareReportsWithContext(base.ID, current.ID, base, current, context, context)
	if err != nil {
		t.Fatalf("CompareReportsWithContext(): %v", err)
	}
	assertComparisonChange(t, comparison.Indeterminate, "asset", "host-base")
	assertComparisonChange(t, comparison.Indeterminate, "asset", "host-current")
	if len(comparison.Added) != 0 || len(comparison.Removed) != 0 || len(comparison.Warnings) == 0 {
		t.Fatalf("scope mismatch produced comparable additions/removals or no warning: %#v", comparison)
	}
}

func TestCompareReportsTreatsAuthorizedRestrictionChangesAsScopeChanges(t *testing.T) {
	base := compareCoverageReport("scope-policy-base", CoverageFull, []Asset{{ID: "host-local", Type: "host", Address: "127.0.0.1"}})
	current := compareCoverageReport("scope-policy-current", CoverageFull, []Asset{{ID: "host-local", Type: "host", Address: "127.0.0.1"}})
	base.Scope.Targets = []string{"127.0.0.1"}
	current.Scope.Targets = []string{"127.0.0.1"}
	base.Scope.Restrictions = &ScopeRestrictions{MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{80}}
	current.Scope.Restrictions = &ScopeRestrictions{MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{80}}
	comparison, err := CompareReports(base.ID, current.ID, base, current)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	if len(comparison.Added) != 0 || len(comparison.Removed) != 0 || len(comparison.Warnings) == 0 {
		t.Fatalf("restriction change was treated as directly comparable: %#v", comparison)
	}
}

func TestCompareReportsDoesNotInferRemovalFromLegacyResumedScope(t *testing.T) {
	for _, tc := range []struct {
		name, currentRef, warning string
	}{
		{"different reference", "sha256:scope-new", "Scope differs"},
		{"missing reference", "", "resume scope is unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := compareCoverageReport("older-scope", CoverageFull, []Asset{{ID: "host-old", Type: "host", Name: "old observation"}})
			current := compareCoverageReport("resumed-scope", CoverageFull, nil)
			base.Reproducibility = Reproducibility{AttemptNumber: 1, ScopeReference: "sha256:scope-original"}
			current.Reproducibility = Reproducibility{AttemptNumber: 2, ScopeReference: tc.currentRef}
			comparison, err := CompareReports(base.ID, current.ID, base, current)
			if err != nil {
				t.Fatal(err)
			}
			assertComparisonChange(t, comparison.Indeterminate, "asset", "host-old")
			if len(comparison.Removed) != 0 || !strings.Contains(strings.Join(comparison.Warnings, "\n"), tc.warning) {
				t.Fatalf("outcome ignored the incomplete resume scope: %#v", comparison)
			}
		})
	}
}

func TestCompareReportsTreatsEquivalentRecordedScopesAsComparable(t *testing.T) {
	base := compareCoverageReport("equivalent-base", CoverageFull, []Asset{{ID: "host-old", Type: "host", Name: "old observation"}})
	current := compareCoverageReport("equivalent-current", CoverageFull, nil)
	base.Scope.Grants = &ScopeGrants{DeclaredAuthorized: true, IPs: []string{"127.0.0.1", "127.0.0.2"}, ExpiresAt: "2099-01-02T03:00:00Z"}
	current.Scope.Grants = &ScopeGrants{DeclaredAuthorized: true, IPs: []string{"127.0.0.2", "127.0.0.1"}, ExpiresAt: "2099-01-02T04:00:00+01:00"}
	base.Scope.Restrictions = &ScopeRestrictions{Passive: true, AllowedPorts: []int{53}}
	current.Scope.Restrictions = &ScopeRestrictions{Passive: true, AllowedPorts: []int{53}}
	current.Scope.ResumeScope = &ScopeAuthorization{Grants: current.Scope.Grants, Restrictions: current.Scope.Restrictions}
	base.Reproducibility = Reproducibility{AttemptNumber: 1, ScopeReference: "sha256:original-order"}
	current.Reproducibility = Reproducibility{AttemptNumber: 2, ScopeReference: "sha256:different-order"}
	comparison, err := CompareReports(base.ID, current.ID, base, current)
	if err != nil {
		t.Fatal(err)
	}
	assertComparisonChange(t, comparison.Removed, "asset", "host-old")
	if len(comparison.Indeterminate) != 0 || len(comparison.Warnings) != 0 {
		t.Fatalf("equivalent scopes produced a discrepancy: %#v", comparison)
	}
	current.Scope.ResumeScope.Exclusions = []string{"ip:127.0.0.2"}
	comparison, err = CompareReports(base.ID, current.ID, base, current)
	if err != nil {
		t.Fatal(err)
	}
	assertComparisonChange(t, comparison.Indeterminate, "asset", "host-old")
	if len(comparison.Removed) != 0 || !strings.Contains(strings.Join(comparison.Warnings, "\n"), "Scope differs") {
		t.Fatal("an added exclusion in the resume scope was ignored")
	}
}

func TestCompareReportsComparesToolAndModuleVersionSnapshots(t *testing.T) {
	base := compareCoverageReport("versions-base", CoverageFull, nil)
	current := compareCoverageReport("versions-current", CoverageFull, nil)
	base.ToolVersions = map[string]string{"nmap": "7.95"}
	current.ToolVersions = map[string]string{"nmap": "7.96"}
	base.Reproducibility.ModuleVersions = map[string]string{"http-analysis": "1.0.0"}
	current.Reproducibility.ModuleVersions = map[string]string{"http-analysis": "1.0.1"}
	comparison, err := CompareReports(base.ID, current.ID, base, current)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	assertComparisonChange(t, comparison.Changed, "versions", "versions")
}

func TestScanComparisonJSONGolden(t *testing.T) {
	comparison := ScanComparison{
		SchemaVersion: 2, BaseScanID: "base", CurrentScanID: "current",
		Added:         []ComparisonChange{{EntityType: "asset", ID: "asset-added", Name: "new host", EvidenceAdded: []string{"ev-new"}}},
		Removed:       []ComparisonChange{{EntityType: "asset", ID: "asset-removed", Name: "old host", EvidenceRemoved: []string{"ev-old"}}},
		Changed:       []ComparisonChange{{EntityType: "finding", ID: "finding-changed", Name: "TLS policy", EvidenceAdded: []string{"ev-current"}, EvidenceRemoved: []string{"ev-base"}, Before: json.RawMessage(`{"severity":"low"}`), After: json.RawMessage(`{"severity":"high"}`)}},
		Unchanged:     []ComparisonChange{{EntityType: "relation", ID: "relation-1", Name: "host runs service"}},
		NotObserved:   []ComparisonChange{{EntityType: "finding", ID: "finding-not-observed", Name: "partial result"}},
		Indeterminate: []ComparisonChange{{EntityType: "service", ID: "service-1", Name: "scope changed"}},
		Warnings:      []string{"Scope differs; current coverage is partial"},
	}
	encoded, err := json.Marshal(comparison)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema_version":2,"base_scan_id":"base","current_scan_id":"current","added":[{"entity_type":"asset","id":"asset-added","name":"new host","evidence_added":["ev-new"]}],"removed":[{"entity_type":"asset","id":"asset-removed","name":"old host","evidence_removed":["ev-old"]}],"changed":[{"entity_type":"finding","id":"finding-changed","name":"TLS policy","evidence_added":["ev-current"],"evidence_removed":["ev-base"],"before":{"severity":"low"},"after":{"severity":"high"}}],"unchanged":[{"entity_type":"relation","id":"relation-1","name":"host runs service"}],"not_observed":[{"entity_type":"finding","id":"finding-not-observed","name":"partial result"}],"indeterminate":[{"entity_type":"service","id":"service-1","name":"scope changed"}],"warnings":["Scope differs; current coverage is partial"]}`
	if string(encoded) != want {
		t.Fatalf("comparison JSON changed:\n got %s\nwant %s", encoded, want)
	}
}

func TestComparisonMarkdownGolden(t *testing.T) {
	comparison := ScanComparison{
		SchemaVersion: 2, BaseScanID: "base", CurrentScanID: "current",
		Added:         []ComparisonChange{{EntityType: "asset", ID: "asset-added", Name: "new host", EvidenceAdded: []string{"ev-new"}}},
		Removed:       []ComparisonChange{{EntityType: "asset", ID: "asset-removed", Name: "old host", EvidenceRemoved: []string{"ev-old"}}},
		Changed:       []ComparisonChange{{EntityType: "finding", ID: "finding-changed", Name: "TLS policy", EvidenceAdded: []string{"ev-current"}, EvidenceRemoved: []string{"ev-base"}}},
		Unchanged:     []ComparisonChange{{EntityType: "relation", ID: "relation-1", Name: "host runs service"}},
		NotObserved:   []ComparisonChange{{EntityType: "finding", ID: "finding-not-observed", Name: "partial result"}},
		Indeterminate: []ComparisonChange{{EntityType: "service", ID: "service-1", Name: "scope changed"}},
		Warnings:      []string{"Scope differs; current coverage is partial"},
	}
	var output bytes.Buffer
	if err := WriteComparisonMarkdown(&output, comparison); err != nil {
		t.Fatalf("WriteComparisonMarkdown(): %v", err)
	}
	want := "# Scan comparison\n\n" +
		"Base scan: `base`\n\nCurrent scan: `current`\n\nSchema version: 2\n\n" +
		"## Summary\n\n- Added: 1\n- Removed: 1\n- Changed: 1\n- Unchanged: 1\n- Not observed: 1\n- Indeterminate: 1\n\n" +
		"## Comparability warnings\n\n- Scope differs; current coverage is partial\n\n" +
		"## Added\n\n- **asset** `asset\\-added`: new host\n  - Evidence added: ev\\-new\n\n" +
		"## Removed\n\n- **asset** `asset\\-removed`: old host\n  - Evidence removed: ev\\-old\n\n" +
		"## Changed\n\n- **finding** `finding\\-changed`: TLS policy\n  - Evidence added: ev\\-current\n  - Evidence removed: ev\\-base\n\n" +
		"## Unchanged\n\n- **relation** `relation\\-1`: host runs service\n\n" +
		"## Not observed\n\n- **finding** `finding\\-not\\-observed`: partial result\n\n" +
		"## Indeterminate\n\n- **service** `service\\-1`: scope changed\n\n"
	if output.String() != want {
		t.Fatalf("comparison Markdown changed:\n got %q\nwant %q", output.String(), want)
	}
}

func TestComparisonMarkdownCoversAllStatesAndWriterValidation(t *testing.T) {
	for _, invalid := range []ScanComparison{
		{SchemaVersion: 1, BaseScanID: "base", CurrentScanID: "current"},
		{SchemaVersion: 2, BaseScanID: "", CurrentScanID: "current"},
		{SchemaVersion: 2, BaseScanID: "same", CurrentScanID: "same"},
	} {
		if err := WriteComparisonMarkdown(&bytes.Buffer{}, invalid); err == nil {
			t.Fatalf("WriteComparisonMarkdown() accepted invalid comparison header: %#v", invalid)
		}
	}
	if err := WriteComparisonMarkdown(nil, ScanComparison{}); err == nil {
		t.Fatal("WriteComparisonMarkdown() accepted a nil writer")
	}
	if err := WriteComparisonMarkdown(comparisonFailWriter{}, ScanComparison{SchemaVersion: 2, BaseScanID: "base", CurrentScanID: "current"}); err == nil {
		t.Fatal("WriteComparisonMarkdown() hid a writer failure")
	}

	comparison := ScanComparison{
		SchemaVersion: 2, BaseScanID: "base", CurrentScanID: "current",
		Added:         []ComparisonChange{{EntityType: "asset", ID: "asset-added", Name: "fixture", EvidenceAdded: []string{"evidence-new"}}},
		Removed:       []ComparisonChange{{EntityType: "finding", ID: "finding-removed", Name: "old", EvidenceRemoved: []string{"evidence-old"}}},
		Changed:       []ComparisonChange{{EntityType: "service", ID: "service-changed", Name: "https", EvidenceAdded: []string{"new"}, EvidenceRemoved: []string{"old"}}},
		Unchanged:     []ComparisonChange{{EntityType: "scope", ID: "scope", Name: "fixture"}},
		NotObserved:   []ComparisonChange{{EntityType: "finding", ID: "finding-not-observed", Name: "partial"}},
		Indeterminate: []ComparisonChange{{EntityType: "asset", ID: "asset-uncertain", Name: "scope changed"}},
	}
	var output bytes.Buffer
	if err := WriteComparisonMarkdown(&output, comparison); err != nil {
		t.Fatalf("WriteComparisonMarkdown(): %v", err)
	}
	for _, expected := range []string{
		"## Comparability warnings\n\nNone.", `Evidence added: evidence\-new`, `Evidence removed: evidence\-old`,
		"Evidence added: new", "Evidence removed: old", "## Added", "## Removed", "## Changed", "## Unchanged", "## Not observed", "## Indeterminate",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("comparison Markdown omitted %q", expected)
		}
	}
}

type comparisonFailWriter struct{}

func (comparisonFailWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func compareCoverageReport(id string, coverage CoverageState, assets []Asset) Report {
	checks := []CheckResult{
		{ID: "http-root", Name: "Root response", ModuleID: "http-analysis", Required: true, Status: CheckCompleted},
		{ID: "http-paths", Name: "Fixed paths", ModuleID: "http-analysis", Required: true, Status: CheckCompleted},
	}
	moduleStatus := ExecutionCompleted
	moduleReason := ""
	if coverage == CoveragePartial {
		checks[1].Status = CheckTimedOut
		checks[1].ErrorCode = "deadline_exceeded"
		moduleStatus = ExecutionPartial
		moduleReason = "fixture timeout after root check"
	}
	return Report{
		ID: id, GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Scope: AuditScope{Engagement: "local fixture", Targets: []string{"127.0.0.1"}}, Assets: assets,
		ModuleExecutions: []ModuleExecution{{ID: "module-http", ModuleID: "http-analysis", Status: moduleStatus, Reason: moduleReason, Checks: checks}},
	}
}

func fullCoverageExecutions() []ModuleExecution {
	return []ModuleExecution{{
		ID: "module-fixture", ModuleID: "fixture", Status: ExecutionCompleted,
		Checks: []CheckResult{{ID: "fixture-task", Name: "Fixture check", ModuleID: "fixture", Required: true, Status: CheckCompleted}},
	}}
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

func TestCompareReportsKeepsLegacyFindingsWithDifferentCVEsDistinct(t *testing.T) {
	makeReport := func(id, evidenceSuffix string) Report {
		return Report{
			ID: id, GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Findings: []Finding{
				{Title: "Outdated component", Category: "web", Severity: "low", Description: "First fixture finding.", CVE: "CVE-2024-1111", SourceTool: "fixture-tool", EvidenceID: "evidence-1-" + evidenceSuffix},
				{Title: "Outdated component", Category: "web", Severity: "low", Description: "Second fixture finding.", CVE: "CVE-2024-2222", SourceTool: "fixture-tool", EvidenceID: "evidence-2-" + evidenceSuffix},
			},
			Evidence: []Evidence{
				{ID: "evidence-1-" + evidenceSuffix, Kind: "fixture", SourceTool: "fixture-tool", Summary: "CVE-2024-1111 observed"},
				{ID: "evidence-2-" + evidenceSuffix, Kind: "fixture", SourceTool: "fixture-tool", Summary: "CVE-2024-2222 observed"},
			},
		}
	}
	base := makeReport("legacy-cve-base", "base")
	current := makeReport("legacy-cve-current", "current")
	comparison, err := CompareReports(base.ID, current.ID, base, current)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	var unchangedFindings int
	for _, change := range comparison.Unchanged {
		if change.EntityType == "finding" {
			unchangedFindings++
		}
	}
	if unchangedFindings != 2 {
		t.Fatalf("comparison retained %d unchanged findings, want 2: %#v", unchangedFindings, comparison)
	}
}

func TestCompareReportsIgnoresObservationCollectionTimestamps(t *testing.T) {
	base := Report{
		ID: "scan-base", GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Findings: []Finding{{ID: "finding-1", Title: "Observed condition", Description: "A fixture observation.", Severity: "low", EvidenceID: "evidence-1", FirstSeen: "2026-01-01T00:00:00Z", LastSeen: "2026-01-01T00:00:00Z"}},
		Evidence: []Evidence{{ID: "evidence-1", Kind: "http", Summary: "HEAD response observed", Content: `{"status":200,"collected_at":"2026-01-01T00:00:00Z"}`, SHA256: "digest-at-base", CollectedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Metadata: map[string]any{"generated_at": "2026-01-01T00:00:00Z", "details": map[string]any{"collected-at": "2026-01-01T00:00:00Z", "value": "same"}, "samples": []any{map[string]any{"timestamp": "2026-01-01T00:00:00Z", "value": "same"}}}}},
	}
	current := Report{
		ID: "scan-current", GeneratedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Findings: []Finding{{ID: "finding-1", Title: "Observed condition", Description: "A fixture observation.", EvidenceID: "evidence-1", Severity: "low", FirstSeen: "2026-01-02T00:00:00Z", LastSeen: "2026-01-02T00:00:00Z"}},
		Evidence: []Evidence{{ID: "evidence-1", Kind: "http", Summary: "HEAD response observed", Content: `{"status":200,"collected_at":"2026-01-02T00:00:00Z"}`, SHA256: "digest-at-current", CollectedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), Metadata: map[string]any{"generated_at": "2026-01-02T00:00:00Z", "details": map[string]any{"collected-at": "2026-01-02T00:00:00Z", "value": "same"}, "samples": []any{map[string]any{"timestamp": "2026-01-02T00:00:00Z", "value": "same"}}}}},
	}
	comparison, err := CompareReports("scan-base", "scan-current", base, current)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	if len(comparison.Added)+len(comparison.Removed)+len(comparison.Changed) != 0 {
		t.Fatalf("collection timestamps created a change for identical observations: %#v", comparison)
	}
}

func TestCompareOutputOmitsUnknownEvidenceTimestamps(t *testing.T) {
	base := Report{
		ID: "scan-base", GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Evidence: []Evidence{{ID: "evidence-1", Kind: "http", Summary: "before"}},
	}
	current := Report{
		ID: "scan-current", GeneratedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Evidence: []Evidence{{ID: "evidence-1", Kind: "http", Summary: "after"}},
	}
	comparison, err := CompareReports("scan-base", "scan-current", base, current)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	encoded, err := json.Marshal(comparison)
	if err != nil {
		t.Fatalf("Marshal(comparison): %v", err)
	}
	if strings.Contains(string(encoded), "0001-01-01T00:00:00Z") {
		t.Fatalf("comparison serialized an unknown evidence timestamp as year 0001: %s", encoded)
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

func TestCompareReportsPreservesEngagementMetadata(t *testing.T) {
	base := Report{ID: "engagement-base", GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Scope: AuditScope{Engagement: "Engagement A", Targets: []string{"127.0.0.1"}}}
	current := Report{ID: "engagement-current", GeneratedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), Scope: AuditScope{Engagement: "Engagement B", Targets: []string{"127.0.0.1"}}}
	comparison, err := CompareReports("engagement-base", "engagement-current", base, current)
	if err != nil {
		t.Fatalf("CompareReports(): %v", err)
	}
	change := findComparisonChange(comparison.Changed, "scope", "scope")
	if change == nil {
		t.Fatalf("comparison omitted engagement metadata change: %#v", comparison)
	}
	var before, after AuditScope
	if err := json.Unmarshal(change.Before, &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatal(err)
	}
	if before.Engagement != base.Scope.Engagement || after.Engagement != current.Scope.Engagement {
		t.Fatalf("compare engagement before/after = %q/%q, want %q/%q", before.Engagement, after.Engagement, base.Scope.Engagement, current.Scope.Engagement)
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
