package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scanner/adapters/nmap"
	"penta/internal/target"
)

func TestNmapBannerConfidenceSurvivesJSONAndSQLite(t *testing.T) {
	for _, test := range []struct {
		name                     string
		hosts                    []nmap.Host
		wantVersion              string
		wantClass                report.ConfidenceClass
		wantStatus               report.VerificationStatus
		wantReportEvidenceClass  report.ConfidenceClass
		wantReportEvidenceStatus report.VerificationStatus
		wantBanners              int
	}{
		{
			name: "false banner remains self reported",
			hosts: []nmap.Host{{Address: "127.0.0.1", State: "up", Ports: []nmap.Port{{
				Port: 8080, Protocol: "tcp", State: "open", Service: "http", Product: "PHP", Version: "7.4.33",
			}}}},
			wantVersion: "PHP 7.4.33", wantClass: report.ConfidenceSelfReported, wantStatus: report.VerificationUnverified,
			wantReportEvidenceClass: report.ConfidenceSelfReported, wantReportEvidenceStatus: report.VerificationUnverified, wantBanners: 1,
		},
		{
			name: "conflicting banners survive as conflict",
			hosts: []nmap.Host{
				{Address: "127.0.0.1", State: "up", Ports: []nmap.Port{{Port: 8080, Protocol: "tcp", State: "open", Service: "http", Product: "PHP", Version: "7.4.33"}}},
				{Address: "127.0.0.1", State: "up", Ports: []nmap.Port{{Port: 8080, Protocol: "tcp", State: "open", Service: "http", Product: "nginx", Version: "1.25.2"}}},
			},
			wantClass: report.ConfidenceUnknown, wantStatus: report.VerificationConflicted,
			wantReportEvidenceClass: report.ConfidenceUnknown, wantReportEvidenceStatus: report.VerificationConflicted, wantBanners: 2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			result := nmap.Normalize(scanner.Task{
				ModuleID: "network-service-audit", Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}, Port: 8080,
			}, test.hosts)
			if len(result.Assets) != 1 || len(result.Assets[0].Services) != 1 {
				t.Fatalf("normalized assets = %#v", result.Assets)
			}
			if len(result.Findings) != 0 {
				t.Fatalf("banner-only input created a finding: %#v", result.Findings)
			}
			service := result.Assets[0].Services[0]
			if service.Version != test.wantVersion || service.ConfidenceClass != test.wantClass || service.VerificationStatus != test.wantStatus {
				t.Fatalf("normalized service = %#v, want version=%q class=%q status=%q", service, test.wantVersion, test.wantClass, test.wantStatus)
			}
			bannerCount := 0
			for _, evidence := range result.Evidence {
				if evidence.ObservationType != "service_banner" {
					continue
				}
				bannerCount++
				if evidence.ConfidenceClass != report.ConfidenceSelfReported || evidence.VerificationStatus != report.VerificationUnverified {
					t.Errorf("normalized banner assessment = %#v", evidence)
				}
			}
			if bannerCount != test.wantBanners {
				t.Fatalf("normalized banner count = %d, want %d", bannerCount, test.wantBanners)
			}

			startedAt := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
			scan := ScanRecord{
				ID: "scan-banner-confidence", EngagementID: "eng-banner-confidence", EngagementName: "local fixture",
				ProfileID: "network-service-audit", Status: "running", ScopeYAML: "engagement:\n  name: local fixture\n  authorized: true\n",
				Targets: []string{"127.0.0.1"}, StartedAt: startedAt,
			}
			input := report.Report{
				ID: scan.ID, Title: "Synthetic banner assessment", GeneratedAt: startedAt,
				Scope:  report.AuditScope{Engagement: scan.EngagementName, Targets: scan.Targets},
				Assets: result.Assets, Evidence: result.Evidence, Findings: result.Findings, Relations: result.Relations,
			}
			var encoded bytes.Buffer
			if err := report.WriteJSON(&encoded, input); err != nil {
				t.Fatalf("WriteJSON(): %v", err)
			}
			var jsonReport report.Report
			if err := json.Unmarshal(encoded.Bytes(), &jsonReport); err != nil {
				t.Fatalf("decode JSON report: %v", err)
			}
			assertBannerReportAssessment(t, jsonReport, test.wantVersion, test.wantClass, test.wantStatus, test.wantReportEvidenceClass, test.wantReportEvidenceStatus, test.wantBanners)
			baseReport, currentReport := jsonReport, jsonReport
			baseReport.ID, currentReport.ID = "scan-banner-confidence-base", "scan-banner-confidence-current"
			currentReport.GeneratedAt = startedAt.Add(time.Hour)
			comparison, err := report.CompareReports(baseReport.ID, currentReport.ID, baseReport, currentReport)
			if err != nil {
				t.Fatalf("CompareReports(): %v", err)
			}
			serviceCompared := false
			for _, change := range comparison.Unchanged {
				if change.EntityType != "service" {
					continue
				}
				var compared report.Service
				if err := json.Unmarshal(change.After, &compared); err != nil {
					t.Fatalf("decode compared service: %v", err)
				}
				if compared.Version != test.wantVersion || compared.ConfidenceClass != test.wantClass || compared.VerificationStatus != test.wantStatus {
					t.Errorf("compared service = %#v, want version=%q class=%q status=%q", compared, test.wantVersion, test.wantClass, test.wantStatus)
				}
				serviceCompared = true
			}
			if !serviceCompared {
				t.Fatalf("comparison omitted unchanged service claim: %#v", comparison)
			}

			store, err := Open(filepath.Join(t.TempDir(), "penta.db"))
			if err != nil {
				t.Fatalf("Open(): %v", err)
			}
			defer store.Close()
			if err := store.CreateScan(ctx, scan); err != nil {
				t.Fatalf("CreateScan(): %v", err)
			}
			if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, input); err != nil {
				t.Fatalf("PersistScanReport(): %v", err)
			}
			stored, err := store.GetScanReport(ctx, scan.ID)
			if err != nil {
				t.Fatalf("GetScanReport(): %v", err)
			}
			assertBannerReportAssessment(t, stored, test.wantVersion, test.wantClass, test.wantStatus, test.wantReportEvidenceClass, test.wantReportEvidenceStatus, test.wantBanners)
			if err := store.ValidateGraphIntegrity(ctx); err != nil {
				t.Fatalf("ValidateGraphIntegrity(): %v", err)
			}
		})
	}
}

func assertBannerReportAssessment(t *testing.T, value report.Report, wantVersion string, wantClass report.ConfidenceClass, wantStatus report.VerificationStatus, wantEvidenceClass report.ConfidenceClass, wantEvidenceStatus report.VerificationStatus, wantBanners int) {
	t.Helper()
	if len(value.Assets) != 1 || len(value.Assets[0].Services) != 1 {
		t.Fatalf("report assets = %#v", value.Assets)
	}
	service := value.Assets[0].Services[0]
	if service.Version != wantVersion || service.ConfidenceClass != wantClass || service.VerificationStatus != wantStatus || service.Confidence != 0 {
		t.Fatalf("report service = %#v, want version=%q class=%q status=%q and no numeric confidence", service, wantVersion, wantClass, wantStatus)
	}
	if len(value.Findings) != 0 {
		t.Fatalf("banner-only report contains findings: %#v", value.Findings)
	}
	bannerCount := 0
	for _, evidence := range value.Evidence {
		if evidence.ObservationType != "service_banner" {
			continue
		}
		bannerCount++
		if evidence.SourceType != report.EvidenceSourceSelfReported || evidence.CollectorID != "nmap" || evidence.ConfidenceClass != wantEvidenceClass || evidence.VerificationStatus != wantEvidenceStatus {
			t.Errorf("report banner evidence = %#v", evidence)
		}
	}
	if bannerCount != wantBanners {
		t.Fatalf("report banner count = %d, want %d", bannerCount, wantBanners)
	}
}

func TestEvidenceConfidenceSurvivesJSONCompareAndSQLite(t *testing.T) {
	tests := []struct {
		name             string
		evidence         []report.Evidence
		wantClass        report.ConfidenceClass
		wantStatus       report.VerificationStatus
		wantFindingClass report.FindingClassification
	}{
		{
			name: "repeated single source remains inferred",
			evidence: []report.Evidence{
				{ID: "repeat-a", Kind: "synthetic-probe", CollectorID: "fixture-probe", SubjectID: "service-confidence", SourceType: "protocol_observation", ObservationType: "service_identity", ObservedValue: "fixture-service", Interpretation: "service identifies as fixture-service"},
				{ID: "repeat-b", Kind: "synthetic-probe", CollectorID: "fixture-probe", SubjectID: "service-confidence", SourceType: "protocol_observation", ObservationType: "service_identity", ObservedValue: "fixture-service", Interpretation: "service identifies as fixture-service"},
			},
			wantClass: report.ConfidenceInferred, wantStatus: report.VerificationUnverified,
			wantFindingClass: report.FindingPotentialIssue,
		},
		{
			name: "independent sources corroborate",
			evidence: []report.Evidence{
				{ID: "independent-a", Kind: "synthetic-probe", CollectorID: "fixture-probe-a", SubjectID: "service-confidence", SourceType: "protocol_observation", ObservationType: "service_identity", ObservedValue: "fixture-service", Interpretation: "service identifies as fixture-service"},
				{ID: "independent-b", Kind: "synthetic-metadata", CollectorID: "fixture-probe-b", SubjectID: "service-confidence", SourceType: "package_metadata", ObservationType: "service_identity", ObservedValue: "fixture-service", Interpretation: "service identifies as fixture-service"},
			},
			wantClass: report.ConfidenceCorroborated, wantStatus: report.VerificationUnverified,
			wantFindingClass: report.FindingPotentialIssue,
		},
		{
			name: "explicit Redis protocol probe is verified",
			evidence: []report.Evidence{{
				ID: "redis-verified", Kind: "redis_protocol_probe", CollectorID: report.EvidenceCollectorRedisProbe,
				SubjectID: "service-confidence", SourceType: "verification", ObservationType: "redis_ping_result",
				ObservedValue: "accepted", Interpretation: "Redis PING returned PONG",
			}},
			wantClass: report.ConfidenceVerified, wantStatus: report.VerificationVerified,
			wantFindingClass: report.FindingConfirmed,
		},
		{
			name: "contradictory values remain conflicted",
			evidence: []report.Evidence{
				{ID: "conflict-a", Kind: "synthetic-probe", CollectorID: "fixture-probe-a", SubjectID: "service-confidence", SourceType: "protocol_observation", ObservationType: "service_identity", ObservedValue: "fixture-service-a", Interpretation: "service identifies as fixture-service-a"},
				{ID: "conflict-b", Kind: "synthetic-probe", CollectorID: "fixture-probe-b", SubjectID: "service-confidence", SourceType: "protocol_observation", ObservationType: "service_identity", ObservedValue: "fixture-service-b", Interpretation: "service identifies as fixture-service-b"},
			},
			wantClass: report.ConfidenceUnknown, wantStatus: report.VerificationConflicted,
			wantFindingClass: report.FindingInsufficientEvidence,
		},
	}

	store, err := Open(filepath.Join(t.TempDir(), "confidence-matrix.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	engagementID := "eng-confidence-matrix"
	startedAt := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			makeReport := func(suffix string, generatedAt time.Time) (ScanRecord, report.Report) {
				scanID := fmt.Sprintf("scan-confidence-%02d-%s", index, suffix)
				scan := ScanRecord{
					ID: scanID, EngagementID: engagementID, EngagementName: "synthetic local lab",
					ProfileID: "network-service-audit", Status: "running",
					ScopeYAML: "engagement:\n  name: synthetic local lab\n  authorized: true\n",
					Targets:   []string{"127.0.0.1"}, StartedAt: startedAt,
				}
				evidence := append([]report.Evidence(nil), test.evidence...)
				evidenceIDs := make([]string, 0, len(evidence))
				for evidenceIndex := range evidence {
					evidence[evidenceIndex].CollectedAt = generatedAt
					evidenceIDs = append(evidenceIDs, evidence[evidenceIndex].ID)
				}
				return scan, report.Report{
					ID: scanID, Title: "Synthetic confidence acceptance", GeneratedAt: generatedAt,
					Scope:           report.AuditScope{Engagement: scan.EngagementName, Targets: append([]string(nil), scan.Targets...)},
					ExecutionStatus: report.ExecutionCompleted,
					Assets: []report.Asset{{
						ID: "host-confidence", Type: "host", Name: "fixture.local", EvidenceIDs: evidenceIDs,
						Services: []report.Service{{ID: "service-confidence", Port: 6379, Protocol: "tcp", Name: "fixture", Version: "fixture-service", EvidenceIDs: evidenceIDs}},
					}},
					Evidence: evidence,
					Findings: []report.Finding{{
						ID: "fixture-confidence-finding", Title: "Synthetic evidence-backed issue",
						Description: "Synthetic finding used to verify confidence and severity remain separate.",
						Category:    "configuration", Severity: "high", Asset: "host-confidence", Service: "service-confidence",
						EvidenceIDs: evidenceIDs,
					}},
					Relations: []report.Relation{{
						ID: "relation-confidence", FromID: "service-confidence", ToID: "fixture-confidence-finding",
						Type: report.RelationExposes, Source: "synthetic-confidence-fixture", EvidenceIDs: evidenceIDs,
					}},
				}
			}

			baseScan, base := makeReport("base", startedAt)
			currentScan, current := makeReport("current", startedAt.Add(time.Hour))
			for _, scan := range []ScanRecord{baseScan, currentScan} {
				if err := store.CreateScan(ctx, scan); err != nil {
					t.Fatalf("CreateScan(%s): %v", scan.ID, err)
				}
			}

			var encoded bytes.Buffer
			if err := report.WriteJSON(&encoded, base); err != nil {
				t.Fatalf("WriteJSON(): %v", err)
			}
			var decoded report.Report
			if err := json.Unmarshal(encoded.Bytes(), &decoded); err != nil {
				t.Fatalf("decode JSON report: %v", err)
			}
			assertConfidenceReportState(t, decoded, test.wantClass, test.wantStatus, test.wantFindingClass)

			for _, item := range []struct {
				scan   ScanRecord
				report report.Report
			}{{baseScan, base}, {currentScan, current}} {
				if err := store.PersistScanReport(ctx, item.scan.ID, item.scan.EngagementID, item.report); err != nil {
					t.Fatalf("PersistScanReport(%s): %v", item.scan.ID, err)
				}
			}
			stored, err := store.GetScanReport(ctx, baseScan.ID)
			if err != nil {
				t.Fatalf("GetScanReport(): %v", err)
			}
			assertConfidenceReportState(t, stored, test.wantClass, test.wantStatus, test.wantFindingClass)

			comparison, err := report.CompareReports(baseScan.ID, currentScan.ID, base, current)
			if err != nil {
				t.Fatalf("CompareReports(): %v", err)
			}
			serviceCompared := false
			for _, change := range comparison.Unchanged {
				if change.EntityType != "service" || change.ID != "service-confidence" {
					continue
				}
				var service report.Service
				if err := json.Unmarshal(change.After, &service); err != nil {
					t.Fatalf("decode compared service: %v", err)
				}
				if service.ConfidenceClass != test.wantClass || service.VerificationStatus != test.wantStatus {
					t.Errorf("compared service assessment = %q/%q, want %q/%q", service.ConfidenceClass, service.VerificationStatus, test.wantClass, test.wantStatus)
				}
				serviceCompared = true
			}
			if !serviceCompared {
				t.Fatalf("comparison omitted unchanged confidence claim: %#v", comparison)
			}
			relationCompared := false
			for _, change := range comparison.Unchanged {
				if change.EntityType != "relation" || change.ID != "relation-confidence" {
					continue
				}
				var relation report.Relation
				if err := json.Unmarshal(change.After, &relation); err != nil {
					t.Fatalf("decode compared relation: %v", err)
				}
				if relation.ConfidenceClass != test.wantClass || relation.VerificationStatus != test.wantStatus {
					t.Errorf("compared relation assessment = %q/%q, want %q/%q", relation.ConfidenceClass, relation.VerificationStatus, test.wantClass, test.wantStatus)
				}
				relationCompared = true
			}
			if !relationCompared {
				t.Fatalf("comparison omitted unchanged confidence relation: %#v", comparison)
			}
			graph, err := store.GetDashboardGraph(ctx, GraphQuery{Limit: 100})
			if err != nil {
				t.Fatalf("GetDashboardGraph(): %v", err)
			}
			serviceInDashboard := false
			findingInDashboard := false
			for _, node := range graph.Nodes {
				if node.ScanID != baseScan.ID {
					continue
				}
				switch node.Type {
				case "service":
					if node.Metadata["confidence_class"] != string(test.wantClass) || node.Metadata["verification_status"] != string(test.wantStatus) {
						t.Errorf("Dashboard service metadata = %#v, want class/status %q/%q", node.Metadata, test.wantClass, test.wantStatus)
					}
					serviceInDashboard = true
				case "finding":
					if node.Metadata["confidence_class"] != string(test.wantClass) || node.Metadata["verification_status"] != string(test.wantStatus) || node.Severity != "high" {
						t.Errorf("Dashboard finding metadata/severity = %#v/%q, want class/status %q/%q and unchanged high severity", node.Metadata, node.Severity, test.wantClass, test.wantStatus)
					}
					findingInDashboard = true
				}
			}
			if !serviceInDashboard || !findingInDashboard {
				t.Fatalf("Dashboard graph omitted saved service/finding for %q: service=%t finding=%t", baseScan.ID, serviceInDashboard, findingInDashboard)
			}
			relationInDashboard := false
			serviceNodeID := scanScopedID(baseScan.ID, "asset:service-confidence")
			for _, edge := range graph.Edges {
				if edge.Source != serviceNodeID || edge.Type != string(report.RelationExposes) {
					continue
				}
				if edge.Metadata["confidence_class"] != string(test.wantClass) || edge.Metadata["verification_status"] != string(test.wantStatus) {
					t.Errorf("Dashboard relation metadata = %#v, want class/status %q/%q", edge.Metadata, test.wantClass, test.wantStatus)
				}
				relationInDashboard = true
			}
			if !relationInDashboard {
				t.Fatalf("Dashboard graph omitted saved confidence relation for %q", baseScan.ID)
			}
			if err := store.ValidateGraphIntegrity(ctx); err != nil {
				t.Fatalf("ValidateGraphIntegrity(): %v", err)
			}
		})
	}
}

func assertConfidenceReportState(t *testing.T, value report.Report, wantClass report.ConfidenceClass, wantStatus report.VerificationStatus, wantFindingClass report.FindingClassification) {
	t.Helper()
	if len(value.Assets) != 1 || len(value.Assets[0].Services) != 1 {
		t.Fatalf("confidence report assets = %#v", value.Assets)
	}
	service := value.Assets[0].Services[0]
	if service.ConfidenceClass != wantClass || service.VerificationStatus != wantStatus || service.Confidence != 0 {
		t.Errorf("service assessment = %q/%q (%.2f), want %q/%q and no numeric score", service.ConfidenceClass, service.VerificationStatus, service.Confidence, wantClass, wantStatus)
	}
	if len(value.Findings) != 1 {
		t.Fatalf("confidence report findings = %#v", value.Findings)
	}
	finding := value.Findings[0]
	if finding.ConfidenceClass != wantClass || finding.VerificationStatus != wantStatus || finding.Classification != wantFindingClass {
		t.Errorf("finding assessment = %q/%q/%q, want %q/%q/%q", finding.ConfidenceClass, finding.VerificationStatus, finding.Classification, wantClass, wantStatus, wantFindingClass)
	}
	if finding.Severity != "high" {
		t.Errorf("evidence policy changed independent severity to %q", finding.Severity)
	}
	if finding.Confidence != 0 {
		t.Errorf("finding retained unsupported numeric confidence %.2f", finding.Confidence)
	}
	if len(value.Relations) != 1 {
		t.Fatalf("confidence report relations = %#v", value.Relations)
	}
	relation := value.Relations[0]
	if relation.ConfidenceClass != wantClass || relation.VerificationStatus != wantStatus || relation.Confidence != 0 {
		t.Errorf("relation assessment = %q/%q/%.2f, want %q/%q and no numeric score", relation.ConfidenceClass, relation.VerificationStatus, relation.Confidence, wantClass, wantStatus)
	}
	for _, evidence := range value.Evidence {
		if evidence.ConfidenceClass != wantClass || evidence.VerificationStatus != wantStatus {
			t.Errorf("evidence %q assessment = %q/%q, want %q/%q", evidence.ID, evidence.ConfidenceClass, evidence.VerificationStatus, wantClass, wantStatus)
		}
	}
}
