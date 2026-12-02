package report

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestJSONRoundTripsStructuredReport(t *testing.T) {
	input := sampleReport()
	input.Reproducibility.AttemptNumber = 2
	input.Evidence[0].Content = "password: hunter2"
	input.Assets[0].Services[0].State = "open"
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	if strings.Contains(output.String(), "hunter2") || !strings.Contains(output.String(), "[REDACTED]") {
		t.Fatalf("JSON report leaked evidence secret: %s", output.String())
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if got.ID != input.ID || got.Scope.Engagement != input.Scope.Engagement || got.Reproducibility.AttemptNumber != 2 || len(got.Assets) != 1 || len(got.Findings) != 1 {
		t.Fatalf("round-tripped report = %#v", got)
	}
	if got.Assets[0].Services[0].State != "open" {
		t.Fatalf("service state did not round-trip: %q", got.Assets[0].Services[0].State)
	}
	if got.Evidence[0].Content != "password: [REDACTED]" {
		t.Fatalf("round-tripped evidence content = %q", got.Evidence[0].Content)
	}
	if input.Evidence[0].Content != "password: hunter2" {
		t.Fatal("WriteJSON() mutated its input report")
	}
}

func TestJSONPreservesAndRedactsExecutionWarnings(t *testing.T) {
	input := Report{GeneratedAt: testTime(), Warnings: []string{"Saved observations were not reused; token=private-warning-token"}}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	if strings.Contains(output.String(), "private-warning-token") || !strings.Contains(output.String(), "[REDACTED]") {
		t.Fatalf("JSON warning was not safely redacted: %s", output.String())
	}
	var decoded Report
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("Unmarshal(report): %v", err)
	}
	if len(decoded.Warnings) != 1 || !strings.Contains(decoded.Warnings[0], "[REDACTED]") {
		t.Fatalf("round-tripped warnings = %#v", decoded.Warnings)
	}
}

func TestJSONRedactsCookieAndSessionSecretsFromEvidence(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].Content = "Cookie: session=private-cookie-session; preference=dark"
	input.Evidence[0].Metadata = map[string]any{
		"set-cookie":  "auth_ticket=private-set-cookie",
		"session_id":  "private-session-id",
		"description": "synthetic fixture",
	}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	for _, secret := range []string{"private-cookie-session", "private-set-cookie", "private-session-id"} {
		if strings.Contains(output.String(), secret) {
			t.Errorf("JSON report leaked cookie/session secret %q: %s", secret, output.String())
		}
	}
	if !strings.Contains(output.String(), "synthetic fixture") {
		t.Fatalf("JSON redaction discarded benign evidence metadata: %s", output.String())
	}
}

func TestJSONWriterDeduplicatesSemanticFindingsAndRemapsReferences(t *testing.T) {
	input := sampleReport()
	duplicate := input.Findings[0]
	duplicate.ID = "finding-duplicate-source"
	duplicate.Title = " missing   HEADER "
	duplicate.EvidenceID = "evidence-2"
	duplicate.EvidenceIDs = []string{"evidence-2"}
	input.Findings = append(input.Findings, duplicate)
	input.Evidence = append(input.Evidence, Evidence{ID: "evidence-2", Kind: "http-metadata", Summary: "second synthetic observation", CollectedAt: testTime()})
	input.Relations = []Relation{
		{ID: "relation-first", FromID: "asset-1", ToID: "finding-1", Type: RelationFoundBy, Source: "http-analysis", EvidenceIDs: []string{"evidence-1"}},
		{ID: "relation-duplicate", FromID: "asset-1", ToID: "finding-duplicate-source", Type: RelationFoundBy, Source: "web-template-audit", EvidenceIDs: []string{"evidence-2"}},
	}
	input.RetestResults = append(input.RetestResults, RetestResult{FindingID: "finding-duplicate-source", Status: "passed"})

	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(report): %v", err)
	}
	if len(got.Findings) != 1 || got.Findings[0].ID != "finding-1" || len(got.Findings[0].EvidenceIDs) != 2 {
		t.Fatalf("semantic duplicate findings were not merged with stable identity and evidence: %#v", got.Findings)
	}
	if len(got.Relations) != 1 || got.Relations[0].ToID != "finding-1" || len(got.Relations[0].EvidenceIDs) != 2 {
		t.Fatalf("duplicate finding relations were not remapped and merged: %#v", got.Relations)
	}
	if len(got.RetestResults) != 2 || got.RetestResults[1].FindingID != "finding-1" {
		t.Fatalf("retest result was not remapped to the preserved finding ID: %#v", got.RetestResults)
	}
	if len(input.Findings) != 2 || len(input.Findings[1].EvidenceIDs) != 1 || input.Findings[1].EvidenceIDs[0] != "evidence-2" || input.Relations[1].ToID != "finding-duplicate-source" {
		t.Fatalf("WriteJSON() mutated caller-owned finding or relation slices: %#v %#v", input.Findings, input.Relations)
	}
}

func TestJSONWriterDeduplicatesSemanticRelationshipsAndRejectsConflictingEntityIDs(t *testing.T) {
	input := sampleReport()
	input.Evidence = append(input.Evidence, Evidence{ID: "evidence-2", Kind: "http-metadata", Summary: "second independent fixture"})
	input.Relations = []Relation{
		{ID: "relation-first", FromID: "asset-1", ToID: "finding-1", Type: RelationFoundBy, Source: "http-analysis", EvidenceIDs: []string{"evidence-1"}},
		{ID: "relation-duplicate", FromID: "asset-1", ToID: "finding-1", Type: RelationFoundBy, Source: "web-template-audit", EvidenceIDs: []string{"evidence-2"}},
	}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(duplicate relationships): %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(report): %v", err)
	}
	if len(got.Relations) != 1 || got.Relations[0].ID != "relation-first" || len(got.Relations[0].EvidenceIDs) != 2 {
		t.Fatalf("equivalent semantic relationships were not merged with stable ID and evidence: %#v", got.Relations)
	}

	conflicting := sampleReport()
	duplicateAsset := conflicting.Assets[0]
	duplicateAsset.Type = "domain"
	duplicateAsset.Name = "conflicting entity attributes"
	conflicting.Assets = append(conflicting.Assets, duplicateAsset)
	output.Reset()
	if err := WriteJSON(&output, conflicting); err == nil || !strings.Contains(err.Error(), "assets[1].id is duplicated") {
		t.Fatalf("WriteJSON(conflicting entity ID) error = %v, want duplicate-ID validation", err)
	}
}

func TestJSONEvidenceDigestMatchesRedactedStoredContent(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].Content = "Cookie: session=private-digest-session; preference=dark"
	input.Evidence[0].SHA256 = strings.Repeat("0", 64)
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	want := sha256.Sum256([]byte(got.Evidence[0].Content))
	if got.Evidence[0].SHA256 != hex.EncodeToString(want[:]) {
		t.Fatalf("evidence digest = %q, want SHA-256 of redacted content %q", got.Evidence[0].SHA256, got.Evidence[0].Content)
	}
}

func TestJSONOmitsEvidenceDigestWithoutStoredContent(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].Content = ""
	input.Evidence[0].SHA256 = strings.Repeat("a", 64)
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if got.Evidence[0].SHA256 != "" {
		t.Fatalf("evidence digest without stored content = %q, want omitted", got.Evidence[0].SHA256)
	}
}

func TestJSONPreservesEvidenceProvenanceAndRedactsClaimFields(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].CollectorID = "nmap"
	input.Evidence[0].SourceType = EvidenceSourceSelfReported
	input.Evidence[0].ObservationType = "service_banner"
	input.Evidence[0].ObservedValue = "password: hunter2"
	input.Evidence[0].Interpretation = "service claims password: hunter2"
	input.Evidence[0].ConfidenceClass = ConfidenceSelfReported
	input.Evidence[0].ConfidenceRationale = "token=secret-value"
	input.Evidence[0].VerificationStatus = VerificationUnverified
	input.Assets[0].ConfidenceClass = ConfidenceSelfReported
	input.Assets[0].ConfidenceRationale = "password: hunter2"
	input.Assets[0].VerificationStatus = VerificationUnverified
	input.Assets[0].Services[0].ConfidenceClass = ConfidenceSelfReported
	input.Assets[0].Services[0].ConfidenceRationale = "password: hunter2"
	input.Assets[0].Services[0].VerificationStatus = VerificationUnverified
	input.Findings[0].ConfidenceClass = ConfidenceInferred
	input.Findings[0].ConfidenceRationale = "token=secret-value"
	input.Findings[0].VerificationStatus = VerificationUnverified
	input.Relations = []Relation{{
		ID: "relation-1", FromID: "asset-1", ToID: "finding-1", Type: RelationExposes, Source: "nmap",
		ConfidenceClass: ConfidenceSelfReported, ConfidenceRationale: "password: hunter2",
		VerificationStatus: VerificationUnverified, EvidenceIDs: []string{"evidence-1"},
	}}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	if strings.Contains(output.String(), "hunter2") || strings.Contains(output.String(), "secret-value") {
		t.Fatalf("provenance/claim fields leaked a secret: %s", output.String())
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	evidence := got.Evidence[0]
	if evidence.CollectorID != "nmap" || evidence.SourceType != EvidenceSourceSelfReported || evidence.ObservationType != "service_banner" || evidence.ConfidenceClass != ConfidenceSelfReported || evidence.VerificationStatus != VerificationUnverified {
		t.Fatalf("evidence provenance did not round-trip: %#v", evidence)
	}
	if evidence.ObservedValue != "password: [REDACTED]" || evidence.Interpretation != "service claims password: [REDACTED]" || !strings.Contains(evidence.ConfidenceRationale, "may be spoofed") {
		t.Fatalf("evidence claim fields were not safely redacted: %#v", evidence)
	}
	service := got.Assets[0].Services[0]
	if service.ConfidenceClass != ConfidenceUnknown || service.VerificationStatus != VerificationUnknown || !strings.Contains(service.ConfidenceRationale, "not enough evidence") {
		t.Fatalf("service assessment did not round-trip safely: %#v", service)
	}
	if got.Assets[0].ConfidenceClass != ConfidenceSelfReported || got.Assets[0].VerificationStatus != VerificationUnverified || !strings.Contains(got.Assets[0].ConfidenceRationale, "may be spoofed") {
		t.Fatalf("asset assessment did not round-trip safely: %#v", got.Assets[0])
	}
	if got.Findings[0].ConfidenceClass != ConfidenceSelfReported || got.Findings[0].VerificationStatus != VerificationUnverified || !strings.Contains(got.Findings[0].ConfidenceRationale, "may be spoofed") {
		t.Fatalf("finding assessment was not derived from linked self-reported evidence: %#v", got.Findings[0])
	}
	if len(got.Relations) != 1 || got.Relations[0].ConfidenceClass != ConfidenceSelfReported || got.Relations[0].VerificationStatus != VerificationUnverified || !strings.Contains(got.Relations[0].ConfidenceRationale, "may be spoofed") {
		t.Fatalf("relation assessment did not round-trip safely: %#v", got.Relations)
	}
}

func TestJSONWriterDowngradesUnsupportedVerifiedClaims(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].ID = "banner-1"
	input.Evidence[0].SubjectID = "service-1"
	input.Evidence[0].CollectorID = "nmap"
	input.Evidence[0].SourceType = EvidenceSourceSelfReported
	input.Evidence[0].ObservationType = "service_banner"
	input.Evidence[0].ObservedValue = "PHP 7.4.33"
	input.Evidence[0].Interpretation = "service claims PHP 7.4.33"
	input.Evidence[0].ConfidenceClass = ConfidenceVerified
	input.Evidence[0].VerificationStatus = VerificationVerified
	input.Assets[0].EvidenceIDs = []string{"banner-1"}
	input.Assets[0].Services[0].ID = "service-1"
	input.Assets[0].Services[0].EvidenceIDs = []string{"banner-1"}
	input.Assets[0].Services[0].Version = "PHP 7.4.33"
	input.Assets[0].Services[0].ConfidenceClass = ConfidenceVerified
	input.Assets[0].Services[0].VerificationStatus = VerificationVerified
	input.Findings[0].EvidenceID = "banner-1"
	input.Findings[0].EvidenceIDs = []string{"banner-1"}
	input.Findings[0].ConfidenceClass = ConfidenceVerified
	input.Findings[0].VerificationStatus = VerificationVerified
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if got.Evidence[0].ConfidenceClass != ConfidenceSelfReported || got.Evidence[0].VerificationStatus != VerificationUnverified {
		t.Fatalf("writer trusted a self-reported verification label: %#v", got.Evidence[0])
	}
	if got.Assets[0].Services[0].ConfidenceClass != ConfidenceSelfReported || got.Assets[0].Services[0].VerificationStatus != VerificationUnverified {
		t.Fatalf("writer promoted a banner-derived service identity: %#v", got.Assets[0].Services[0])
	}
	if got.Findings[0].ConfidenceClass != ConfidenceSelfReported || got.Findings[0].VerificationStatus != VerificationUnverified {
		t.Fatalf("writer promoted a banner-only finding: %#v", got.Findings[0])
	}
}

func TestJSONWriterRetainsTrustedProtocolVerification(t *testing.T) {
	input := sampleReport()
	input.Evidence[0] = Evidence{
		ID: "redis-ping", Kind: "redis_protocol_probe", CollectorID: EvidenceCollectorRedisProbe,
		SubjectID: "service-1", SourceType: "verification", ObservationType: "redis_ping_result",
		ObservedValue: "accepted", Interpretation: "Redis PING returned PONG",
		ConfidenceClass: ConfidenceInferred, VerificationStatus: VerificationUnverified,
	}
	input.Assets[0].EvidenceIDs = []string{"redis-ping"}
	input.Assets[0].Services[0].ID = "service-1"
	input.Assets[0].Services[0].EvidenceIDs = []string{"redis-ping"}
	input.Assets[0].Services[0].ConfidenceClass = ConfidenceSelfReported
	input.Assets[0].Services[0].VerificationStatus = VerificationUnverified
	input.Findings[0].EvidenceID = "redis-ping"
	input.Findings[0].EvidenceIDs = []string{"redis-ping"}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if got.Evidence[0].ConfidenceClass != ConfidenceVerified || got.Evidence[0].VerificationStatus != VerificationVerified {
		t.Fatalf("trusted protocol observation lost its derived verification: %#v", got.Evidence[0])
	}
	if got.Assets[0].Services[0].ConfidenceClass != ConfidenceVerified || got.Assets[0].Services[0].VerificationStatus != VerificationVerified {
		t.Fatalf("linked service did not inherit protocol verification: %#v", got.Assets[0].Services[0])
	}
}

func TestWritersDiscardUncalibratedNumericConfidence(t *testing.T) {
	input := sampleReport()
	input.Assets[0].Confidence = 0.95
	input.Assets[0].Services[0].Confidence = 0.91
	input.Findings[0].Confidence = 0.87
	input.Relations = []Relation{{
		ID: "relation-1", FromID: "asset-1", ToID: "finding-1", Type: RelationExposes, Source: "nmap",
		Confidence: 0.89, EvidenceIDs: []string{"evidence-1"},
	}}
	var jsonOutput bytes.Buffer
	if err := WriteJSON(&jsonOutput, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var got Report
	if err := json.Unmarshal(jsonOutput.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if got.Assets[0].Confidence != 0 || got.Assets[0].Services[0].Confidence != 0 || got.Findings[0].Confidence != 0 || got.Relations[0].Confidence != 0 {
		t.Fatalf("JSON retained uncalibrated numeric confidence: %#v", got)
	}
	if got.Assets[0].ConfidenceClass != ConfidenceUnknown || got.Assets[0].VerificationStatus != VerificationUnknown || got.Findings[0].ConfidenceClass != ConfidenceUnknown {
		t.Fatalf("legacy scores were not normalized to unknown assessments: asset=%#v finding=%#v", got.Assets[0], got.Findings[0])
	}
	var markdownOutput bytes.Buffer
	if err := WriteMarkdown(&markdownOutput, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	if strings.Contains(markdownOutput.String(), "95%") || strings.Contains(markdownOutput.String(), "91%") || strings.Contains(markdownOutput.String(), "87%") {
		t.Fatalf("Markdown retained uncalibrated numeric confidence: %s", markdownOutput.String())
	}
}

func TestJSONOmitsUnknownEvidenceTimestamps(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].CollectedAt = time.Time{}
	input.ModuleExecutions = []ModuleExecution{{ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionCompleted}}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	if strings.Contains(output.String(), "0001-01-01T00:00:00Z") {
		t.Fatalf("JSON represented an unknown evidence timestamp as year 0001: %s", output.String())
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if !got.Evidence[0].CollectedAt.IsZero() {
		t.Fatalf("unknown evidence timestamp became %s", got.Evidence[0].CollectedAt)
	}
}

func TestJSONRoundTripsRelationVocabularyAndModuleExecutions(t *testing.T) {
	relationTypes := []RelationType{
		RelationExposes,
		RelationRuns,
		RelationConnectsTo,
		RelationResolvesTo,
		RelationHostedOn,
		RelationManagedBy,
		RelationDependsOn,
		RelationReverseProxiedBy,
		RelationTerminatesTLS,
	}
	wantRelationTypes := []string{
		"EXPOSES", "RUNS", "CONNECTS_TO", "RESOLVES_TO", "HOSTED_ON", "MANAGED_BY", "DEPENDS_ON", "REVERSE_PROXIED_BY", "TERMINATES_TLS",
	}
	for index, relationType := range relationTypes {
		if string(relationType) != wantRelationTypes[index] {
			t.Fatalf("relation vocabulary[%d] = %q, want %q", index, relationType, wantRelationTypes[index])
		}
	}
	report := sampleReport()
	report.Assets[0].Source = "nmap"
	report.Assets[0].Confidence = 0.95
	report.Assets[0].EvidenceIDs = []string{"evidence-1"}
	report.Findings[0].SourceTool = "nuclei"
	report.Findings[0].Rationale = "The scanner matched a known vulnerable configuration."
	report.Findings[0].EvidenceIDs = []string{"evidence-1"}
	for index, relationType := range relationTypes {
		report.Relations = append(report.Relations, Relation{
			ID: "relation-" + string(rune('1'+index)), FromID: "asset-1", ToID: "finding-1",
			Type: relationType, Source: "nmap", Confidence: 0.8, EvidenceIDs: []string{"evidence-1"},
		})
	}
	exitCode := 0
	processStarted := testTime()
	processFinished := processStarted.Add(50 * time.Millisecond)
	report.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "network-inventory", ToolID: "nmap", Status: ExecutionCompleted,
		StartedAt: testTime(), CompletedAt: testTime().Add(time.Second), ExitCode: &exitCode,
		Processes: []ProcessExecution{{ToolID: "nmap", ToolVersion: "7.95", Status: ExecutionCompleted, StartedAt: &processStarted, ProcessStartedAt: &processStarted, CompletedAt: &processFinished, OutputAvailable: true, ParsingStatus: "valid"}},
	}}
	var output bytes.Buffer
	if err := WriteJSON(&output, report); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if len(got.Relations) != len(relationTypes) || len(got.ModuleExecutions) != 1 {
		t.Fatalf("JSON report relations/executions = %d/%d", len(got.Relations), len(got.ModuleExecutions))
	}
	for index, relationType := range relationTypes {
		if got.Relations[index].Type != relationType {
			t.Errorf("relation[%d].type = %q, want %q", index, got.Relations[index].Type, relationType)
		}
	}
	if got.Assets[0].Source != "nmap" || got.Findings[0].Rationale == "" || got.ModuleExecutions[0].Status != ExecutionCompleted {
		t.Fatalf("report lost entity provenance or execution status: %#v", got)
	}
	if len(got.ModuleExecutions[0].Processes) != 1 || got.ModuleExecutions[0].Processes[0].ToolVersion != "7.95" || got.ModuleExecutions[0].Processes[0].ParsingStatus != "valid" {
		t.Fatalf("report lost external process metadata: %#v", got.ModuleExecutions[0].Processes)
	}
}

func TestProcessExecutionOmitsUnknownTimesAndRedactsMetadata(t *testing.T) {
	input := sampleReport()
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-process", ModuleID: "network-service-audit", Status: ExecutionFailedTimeout,
		Reason: "external process timed out", StartedAt: testTime(), CompletedAt: testTime().Add(time.Second), Processes: []ProcessExecution{{
			ToolID: "nmap", ToolVersion: "password: hidden", Status: ExecutionFailedTimeout,
			TerminationReason: "token=hidden", TimedOut: true, OutputAvailable: true, ParsingStatus: "partial",
		}},
	}}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	encoded := output.String()
	if strings.Contains(encoded, "0001-01-01") || strings.Contains(encoded, "hidden") || !strings.Contains(encoded, "partial") || !strings.Contains(encoded, "timed_out") {
		t.Fatalf("process metadata has a zero timestamp, secret, or missing outcome: %s", encoded)
	}
}

func TestJSONRejectsInvalidRelationsAndMissingEvidenceReferences(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Report)
	}{
		{name: "unknown relation type", mutate: func(r *Report) {
			r.Relations = []Relation{{ID: "rel-1", FromID: "asset-1", ToID: "finding-1", Type: "INVENTED", Confidence: 0.5}}
		}},
		{name: "confidence out of range", mutate: func(r *Report) {
			r.Relations = []Relation{{ID: "rel-1", FromID: "asset-1", ToID: "finding-1", Type: RelationExposes, Confidence: 1.1}}
		}},
		{name: "unknown evidence reference", mutate: func(r *Report) {
			r.Findings[0].EvidenceIDs = []string{"missing-evidence"}
		}},
		{name: "unknown relation endpoint", mutate: func(r *Report) {
			r.Relations = []Relation{{ID: "rel-1", FromID: "missing-asset", ToID: "finding-1", Type: RelationExposes, EvidenceIDs: []string{"evidence-1"}}}
		}},
		{name: "unknown execution status", mutate: func(r *Report) {
			r.ModuleExecutions = []ModuleExecution{{ID: "execution-1", ModuleID: "http-analysis", Status: "invented", Reason: "must reject"}}
		}},
		{name: "unknown evidence confidence class", mutate: func(r *Report) {
			r.Evidence[0].ConfidenceClass = "certain"
		}},
		{name: "unknown evidence verification status", mutate: func(r *Report) {
			r.Evidence[0].VerificationStatus = "confirmed-ish"
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := sampleReport()
			test.mutate(&input)
			if err := WriteJSON(&bytes.Buffer{}, input); err == nil {
				t.Fatal("WriteJSON() accepted invalid relation or evidence reference")
			}
		})
	}
}

func TestJSONRejectsInvalidAssetConfidenceAndIncompleteExecution(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Report)
	}{
		{name: "asset confidence out of range", mutate: func(r *Report) { r.Assets[0].Confidence = 1.01 }},
		{name: "failed execution requires reason", mutate: func(r *Report) {
			r.ModuleExecutions = []ModuleExecution{{ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionFailedExit}}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := sampleReport()
			test.mutate(&input)
			if err := WriteJSON(&bytes.Buffer{}, input); err == nil {
				t.Fatal("WriteJSON() accepted invalid asset or execution data")
			}
		})
	}
}

func TestJSONRejectsUnsupportedCVEAndCVSSValues(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Report)
	}{
		{name: "malformed CVE", mutate: func(r *Report) { r.Findings[0].CVE = "CVE-2024-12" }},
		{name: "malformed CWE", mutate: func(r *Report) { r.Findings[0].CWE = "CWE-unknown" }},
		{name: "CVSS below range", mutate: func(r *Report) { value := -0.1; r.Findings[0].CVSS = &value }},
		{name: "CVSS above range", mutate: func(r *Report) { value := 10.1; r.Findings[0].CVSS = &value }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := sampleReport()
			test.mutate(&input)
			if err := WriteJSON(&bytes.Buffer{}, input); err == nil {
				t.Fatal("WriteJSON() accepted an unsupported CVE/CWE/CVSS value")
			}
		})
	}
}

func TestJSONAcceptsOutputLimitExecutionStatus(t *testing.T) {
	input := sampleReport()
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionFailedOutputLimit,
		Reason: "tool output exceeded the configured byte limit",
	}}
	if err := WriteJSON(&bytes.Buffer{}, input); err != nil {
		t.Fatalf("WriteJSON() rejected output-limit status: %v", err)
	}
}

func TestJSONAcceptsPartialAndConfigurationSkippedExecutionStatuses(t *testing.T) {
	for _, status := range []ExecutionStatus{ExecutionPartial, ExecutionSkippedConfiguration} {
		input := sampleReport()
		input.ModuleExecutions = []ModuleExecution{{
			ID: "execution-1", ModuleID: "postgres-inventory", Status: status,
			Reason: "catalog results are partial or explicit credentials are unavailable",
		}}
		if err := WriteJSON(&bytes.Buffer{}, input); err != nil {
			t.Errorf("WriteJSON() rejected status %q: %v", status, err)
		}
	}
}
