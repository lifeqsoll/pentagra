package report

import (
	"strings"
	"testing"
)

func TestClassifyConfidenceRequiresIndependentEvidence(t *testing.T) {
	claim := "service claims PHP 7.4.33"
	cases := []struct {
		name     string
		evidence []Evidence
		want     ConfidenceClass
	}{
		{name: "no evidence is unknown", want: ConfidenceUnknown},
		{
			name:     "single banner is self reported",
			evidence: []Evidence{{CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, Interpretation: claim}},
			want:     ConfidenceSelfReported,
		},
		{
			name: "repeated same collector does not corroborate",
			evidence: []Evidence{
				{CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, Interpretation: claim},
				{CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, Interpretation: claim},
			},
			want: ConfidenceSelfReported,
		},
		{
			name: "repeated banner collectors do not corroborate",
			evidence: []Evidence{
				{CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, Interpretation: claim},
				{CollectorID: "http", SourceType: EvidenceSourceSelfReported, Interpretation: claim},
			},
			want: ConfidenceSelfReported,
		},
		{
			name:     "one indirect observation is inferred",
			evidence: []Evidence{{CollectorID: "probe-a", SourceType: "protocol_probe", Interpretation: claim}},
			want:     ConfidenceInferred,
		},
		{
			name: "independent evidence corroborates",
			evidence: []Evidence{
				{CollectorID: "probe-a", SourceType: "protocol_probe", Interpretation: claim},
				{CollectorID: "probe-b", SourceType: "package_metadata", Interpretation: claim},
			},
			want: ConfidenceCorroborated,
		},
		{
			name: "explicit verification wins",
			evidence: []Evidence{{
				ID: "verified-probe", SubjectID: "service-1", CollectorID: EvidenceCollectorRedisProbe,
				SourceType: "verification", ObservationType: "redis_ping_result", ObservedValue: "PONG",
				Interpretation: claim, VerificationStatus: VerificationVerified,
			}},
			want: ConfidenceVerified,
		},
		{
			name: "untrusted verification label is only inferred",
			evidence: []Evidence{{
				ID: "spoofed-verification", SubjectID: "service-1", CollectorID: "third-party",
				SourceType: "verification", ObservationType: "service_identity", ObservedValue: "nginx",
				Interpretation: claim, VerificationStatus: VerificationVerified,
			}},
			want: ConfidenceInferred,
		},
		{
			name:     "self-reported verification label is not verification",
			evidence: []Evidence{{CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, Interpretation: claim, VerificationStatus: VerificationVerified}},
			want:     ConfidenceSelfReported,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := ClassifyConfidence(test.evidence, claim); got != test.want {
				t.Fatalf("ClassifyConfidence() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestClassifyConfidenceTrustsPENTAGRAReadOnlySQLDifferential(t *testing.T) {
	claim := "Boolean SQL parameter probe produced a repeatable read-only true/false response differential."
	evidence := []Evidence{{
		ID: "sqli-differential-evidence", SubjectID: "route-fixture", CollectorID: EvidenceCollectorSQLDifferential,
		SourceType: "verification", ObservationType: "sql_boolean_differential", ObservedValue: "true_false_response_differential",
		Interpretation: claim, VerificationStatus: VerificationVerified,
	}}
	assessment := AssessConfidence(evidence, "route-fixture", "sql_boolean_differential", claim)
	if assessment.Class != ConfidenceVerified || assessment.VerificationStatus != VerificationVerified {
		t.Fatalf("SQL differential assessment = %#v, want verified confidence and status", assessment)
	}
}

func TestAssessConfidencePreservesConflicts(t *testing.T) {
	evidence := []Evidence{
		{SubjectID: "service-1", CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, ObservationType: "service_banner", ObservedValue: "PHP 7.4.33", Interpretation: "service claims PHP 7.4.33"},
		{SubjectID: "service-1", CollectorID: "http", SourceType: EvidenceSourceSelfReported, ObservationType: "service_banner", ObservedValue: "nginx 1.25.2", Interpretation: "service claims nginx 1.25.2"},
	}
	assessment := AssessConfidence(evidence, "service-1", "service_banner", "service claims PHP 7.4.33")
	if assessment.Class != ConfidenceUnknown || assessment.VerificationStatus != VerificationConflicted || assessment.Rationale == "" {
		t.Fatalf("conflicting observations assessment = %#v", assessment)
	}
}

func TestAssessConfidenceDistinguishesUnknownObservedAndVerifiedClaims(t *testing.T) {
	for _, test := range []struct {
		name             string
		evidence         []Evidence
		claim            string
		wantClass        ConfidenceClass
		wantVerification VerificationStatus
	}{
		{name: "blank claim is unknown", evidence: []Evidence{{SubjectID: "service-1", ObservationType: "identity", ObservedValue: "nginx"}}, wantClass: ConfidenceUnknown, wantVerification: VerificationUnknown},
		{name: "unmatched subject is unknown", evidence: []Evidence{{SubjectID: "service-2", ObservationType: "identity", ObservedValue: "nginx", Interpretation: "service is nginx"}}, claim: "service is nginx", wantClass: ConfidenceUnknown, wantVerification: VerificationUnknown},
		{name: "self reported is unverified", evidence: []Evidence{{SubjectID: "service-1", CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, ObservationType: "identity", ObservedValue: "nginx", Interpretation: "service is nginx"}}, claim: "service is nginx", wantClass: ConfidenceSelfReported, wantVerification: VerificationUnverified},
		{name: "trusted verification", evidence: []Evidence{{ID: "verified-evidence", SubjectID: "service-1", CollectorID: EvidenceCollectorFTPProbe, SourceType: "verification", ObservationType: "identity", ObservedValue: "accepted", Interpretation: "service accepted AUTH TLS"}}, claim: "service accepted AUTH TLS", wantClass: ConfidenceVerified, wantVerification: VerificationVerified},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := AssessConfidence(test.evidence, "service-1", "identity", test.claim)
			if got.Class != test.wantClass || got.VerificationStatus != test.wantVerification {
				t.Fatalf("AssessConfidence()=%#v, want class=%q status=%q", got, test.wantClass, test.wantVerification)
			}
		})
	}
}

func TestApplyConfidencePolicyDerivesClaimsFromLinkedEvidence(t *testing.T) {
	cases := []struct {
		name             string
		evidence         []Evidence
		wantClass        ConfidenceClass
		wantVerification VerificationStatus
	}{
		{
			name: "spoofable banner cannot claim verified",
			evidence: []Evidence{{
				ID: "banner", SubjectID: "service-1", CollectorID: "nmap", SourceType: EvidenceSourceSelfReported,
				ObservationType: "service_banner", ObservedValue: "PHP 7.4.33", Interpretation: "service claims PHP 7.4.33",
				ConfidenceClass: ConfidenceVerified, VerificationStatus: VerificationVerified,
			}},
			wantClass: ConfidenceSelfReported, wantVerification: VerificationUnverified,
		},
		{
			name: "contradictory banners are conflicted",
			evidence: []Evidence{
				{ID: "banner-a", SubjectID: "service-1", CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, ObservationType: "service_banner", ObservedValue: "PHP 7.4.33", Interpretation: "service claims PHP 7.4.33"},
				{ID: "banner-b", SubjectID: "service-1", CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, ObservationType: "service_banner", ObservedValue: "nginx 1.25.2", Interpretation: "service claims nginx 1.25.2"},
			},
			wantClass: ConfidenceUnknown, wantVerification: VerificationConflicted,
		},
		{
			name: "independent evidence corroborates",
			evidence: []Evidence{
				{ID: "probe-a", SubjectID: "service-1", CollectorID: "protocol-probe", SourceType: "protocol_probe", ObservationType: "service_identity", ObservedValue: "nginx", Interpretation: "service is nginx"},
				{ID: "probe-b", SubjectID: "service-1", CollectorID: "package-metadata", SourceType: "package_metadata", ObservationType: "service_identity", ObservedValue: "nginx", Interpretation: "service is nginx"},
			},
			wantClass: ConfidenceCorroborated, wantVerification: VerificationUnverified,
		},
		{
			name: "trusted explicit protocol verification",
			evidence: []Evidence{{
				ID: "redis-ping", SubjectID: "service-1", CollectorID: EvidenceCollectorRedisProbe,
				SourceType: "verification", ObservationType: "redis_ping_result", ObservedValue: "accepted",
				Interpretation: "Redis PING returned PONG", VerificationStatus: VerificationVerified,
			}},
			wantClass: ConfidenceVerified, wantVerification: VerificationVerified,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			asset := Asset{ID: "asset-1", Type: "host", EvidenceIDs: evidenceIDs(test.evidence), Confidence: 0.95, ConfidenceClass: ConfidenceVerified, VerificationStatus: VerificationVerified}
			asset.Services = []Service{{ID: "service-1", Port: 443, Protocol: "tcp", EvidenceIDs: evidenceIDs(test.evidence), Confidence: 0.99, ConfidenceClass: ConfidenceVerified, VerificationStatus: VerificationVerified}}
			evidence, assets, findings, relations := ApplyConfidencePolicy(test.evidence, []Asset{asset}, nil, nil)
			if len(assets) != 1 || len(assets[0].Services) != 1 {
				t.Fatalf("normalized assets = %#v", assets)
			}
			service := assets[0].Services[0]
			if service.ConfidenceClass != test.wantClass || service.VerificationStatus != test.wantVerification || service.Confidence != 0 {
				t.Fatalf("service assessment = %#v, want class %q/status %q", service, test.wantClass, test.wantVerification)
			}
			if len(findings) != 0 || len(relations) != 0 {
				t.Fatalf("policy unexpectedly added findings/relations: %#v / %#v", findings, relations)
			}
			if test.wantClass == ConfidenceSelfReported && (evidence[0].ConfidenceClass != ConfidenceSelfReported || evidence[0].VerificationStatus != VerificationUnverified) {
				t.Fatalf("self-reported evidence retained a stronger assessment: %#v", evidence[0])
			}
			if test.wantVerification == VerificationConflicted && (evidence[0].VerificationStatus != VerificationConflicted || evidence[1].VerificationStatus != VerificationConflicted) {
				t.Fatalf("conflicting evidence did not retain conflict status: %#v", evidence)
			}
		})
	}
}

func TestApplyConfidencePolicyClassifiesFindingEvidenceAndLifecycle(t *testing.T) {
	evidence := []Evidence{
		{ID: "banner", SubjectID: "service-1", CollectorID: "nmap", SourceType: EvidenceSourceSelfReported, ObservationType: "service_banner", ObservedValue: "PHP 7.4.33", Interpretation: "service claims PHP 7.4.33"},
		{ID: "redis-probe", SubjectID: "service-2", CollectorID: EvidenceCollectorRedisProbe, SourceType: "verification", ObservationType: "redis_ping_result", ObservedValue: "PONG", Interpretation: "Redis PING returned PONG"},
		{ID: "opaque", SubjectID: "service-3", CollectorID: "unknown-tool", SourceType: "tool_output"},
	}
	findings := []Finding{
		{ID: "information", Title: "Observed version disclosure", Severity: "informational", EvidenceID: "banner", Status: "open"},
		{ID: "potential", Title: "Potential banner issue", Severity: "low", EvidenceID: "banner"},
		{ID: "confirmed", Title: "Redis responds to PING", Severity: "low", EvidenceID: "redis-probe"},
		{ID: "insufficient", Title: "Uninterpretable output", Severity: "medium", EvidenceID: "opaque"},
		{ID: "false-positive", Title: "Reviewed report", Severity: "low", EvidenceID: "banner", Status: FindingStatusFalsePos, LifecycleRationale: "Reviewer confirmed this is expected service behavior."},
		{ID: "not-applicable", Title: "Excluded condition", Severity: "low", EvidenceID: "banner", Classification: FindingNotApplicable, LifecycleRationale: "The assessed endpoint does not serve this application role."},
	}
	_, _, got, _ := ApplyConfidencePolicy(evidence, nil, findings, nil)
	want := map[string]FindingClassification{
		"information":    FindingInformationalObservation,
		"potential":      FindingPotentialIssue,
		"confirmed":      FindingConfirmed,
		"insufficient":   FindingInsufficientEvidence,
		"false-positive": FindingFalsePositive,
		"not-applicable": FindingNotApplicable,
	}
	for _, finding := range got {
		if finding.Classification != want[finding.ID] {
			t.Errorf("finding %q classification=%q, want %q", finding.ID, finding.Classification, want[finding.ID])
		}
	}
	if got[0].Status != FindingStatusNew {
		t.Errorf("legacy open status normalized to %q, want %q", got[0].Status, FindingStatusNew)
	}
}

func TestApplyConfidencePolicyDoesNotCombineDifferentSubjects(t *testing.T) {
	evidence := []Evidence{
		{ID: "evidence-a", SubjectID: "service-a", CollectorID: "probe-a", SourceType: "protocol_probe", ObservationType: "service_identity", ObservedValue: "nginx", Interpretation: "service is nginx"},
		{ID: "evidence-b", SubjectID: "service-b", CollectorID: "probe-b", SourceType: "package_metadata", ObservationType: "service_identity", ObservedValue: "nginx", Interpretation: "service is nginx"},
	}
	_, assets, _, _ := ApplyConfidencePolicy(evidence, []Asset{{
		ID: "asset-1", Type: "host", Services: []Service{{ID: "service-a", Port: 443, Protocol: "tcp", EvidenceIDs: []string{"evidence-a", "evidence-b"}}},
	}}, nil, nil)
	if got := assets[0].Services[0].ConfidenceClass; got != ConfidenceInferred {
		t.Fatalf("evidence for different subjects raised confidence to %q", got)
	}
}

func TestApplyConfidencePolicyLeavesUnlinkedClaimsUnknown(t *testing.T) {
	asset := Asset{ID: "host-without-evidence", Type: "host", Confidence: 0.9, ConfidenceClass: ConfidenceVerified, VerificationStatus: VerificationVerified}
	asset.Services = []Service{{ID: "service-without-evidence", Port: 443, Protocol: "tcp", Confidence: 0.9, ConfidenceClass: ConfidenceVerified, VerificationStatus: VerificationVerified}}
	_, assets, _, _ := ApplyConfidencePolicy(nil, []Asset{asset}, nil, nil)
	if len(assets) != 1 || len(assets[0].Services) != 1 {
		t.Fatalf("normalized assets = %#v", assets)
	}
	if assets[0].Confidence != 0 || assets[0].ConfidenceClass != ConfidenceUnknown || assets[0].VerificationStatus != VerificationUnknown {
		t.Errorf("asset without evidence assessment = %#v", assets[0])
	}
	service := assets[0].Services[0]
	if service.Confidence != 0 || service.ConfidenceClass != ConfidenceUnknown || service.VerificationStatus != VerificationUnknown {
		t.Errorf("service without evidence assessment = %#v", service)
	}
}

func TestNormalizeAssessmentFillsOnlyMissingValues(t *testing.T) {
	for _, test := range []struct {
		name             string
		class            ConfidenceClass
		status           VerificationStatus
		wantClass        ConfidenceClass
		wantStatus       VerificationStatus
		wantRationaleSet bool
	}{
		{name: "unknown defaults", wantClass: ConfidenceUnknown, wantStatus: VerificationUnknown, wantRationaleSet: true},
		{name: "verified class defaults status", class: ConfidenceVerified, wantClass: ConfidenceVerified, wantStatus: VerificationVerified, wantRationaleSet: true},
		{name: "inferred class defaults status", class: ConfidenceInferred, wantClass: ConfidenceInferred, wantStatus: VerificationUnverified, wantRationaleSet: true},
		{name: "explicit status survives", class: ConfidenceSelfReported, status: VerificationConflicted, wantClass: ConfidenceSelfReported, wantStatus: VerificationConflicted, wantRationaleSet: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			class, status := test.class, test.status
			var rationale string
			normalizeAssessment(&class, &rationale, &status)
			if class != test.wantClass || status != test.wantStatus || (strings.TrimSpace(rationale) != "") != test.wantRationaleSet {
				t.Fatalf("normalized assessment=%q/%q/%q", class, status, rationale)
			}
		})
	}
}

func evidenceIDs(evidence []Evidence) []string {
	result := make([]string, 0, len(evidence))
	for _, item := range evidence {
		result = append(result, item.ID)
	}
	return result
}
