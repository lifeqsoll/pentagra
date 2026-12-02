package scanner

import (
	"testing"

	"penta/internal/report"
)

func TestScannerConfidencePolicyOverridesAdapterLabels(t *testing.T) {
	result := ModuleResult{
		Evidence: []report.Evidence{{
			ID: "banner-1", SubjectID: "service-1", CollectorID: "nmap",
			SourceType: report.EvidenceSourceSelfReported, ObservationType: "service_banner",
			ObservedValue: "PHP 7.4.33", Interpretation: "service claims PHP 7.4.33",
			ConfidenceClass: report.ConfidenceVerified, VerificationStatus: report.VerificationVerified,
		}},
		Assets: []report.Asset{{ID: "asset-1", Type: "host", Services: []report.Service{{
			ID: "service-1", Port: 443, Protocol: "tcp", Version: "PHP 7.4.33",
			EvidenceIDs: []string{"banner-1"}, ConfidenceClass: report.ConfidenceVerified,
			VerificationStatus: report.VerificationVerified,
		}}}},
	}
	got := applyConfidencePolicy("nmap", result)
	if got.Evidence[0].ConfidenceClass != report.ConfidenceSelfReported || got.Evidence[0].VerificationStatus != report.VerificationUnverified {
		t.Fatalf("evidence retained adapter-supplied verification: %#v", got.Evidence[0])
	}
	service := got.Assets[0].Services[0]
	if service.ConfidenceClass != report.ConfidenceSelfReported || service.VerificationStatus != report.VerificationUnverified || service.Confidence != 0 {
		t.Fatalf("service retained unsupported identity confidence: %#v", service)
	}
}
