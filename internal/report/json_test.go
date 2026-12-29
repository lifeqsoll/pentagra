package report

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"penta/internal/scope"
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

func TestJSONPreservesSensitiveEvidenceFingerprintWithoutRawSecrets(t *testing.T) {
	input := Report{
		GeneratedAt: testTime(),
		Evidence:    []Evidence{{ID: "evidence-secret-1", Kind: "secret_observation", SourceTool: "fixture-http"}},
		SensitiveEvidence: []SensitiveEvidenceSummary{{
			EvidenceID: "evidence-secret-1", ModuleID: "http-analysis", Experiment: "http-form-check",
			URL: "https://app.example.test/login?token=private-json-token", Field: "password", Category: "credential exposure", Severity: "high",
			FingerprintSHA256: strings.Repeat("b", 64), Recommendation: "Rotate the exposed credential.",
		}},
	}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	if strings.Contains(output.String(), "private-json-token") || !strings.Contains(output.String(), strings.Repeat("b", 64)) {
		t.Fatalf("JSON report leaked a URL token or omitted its safe fingerprint: %s", output.String())
	}
	var decoded Report
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("decode canonical report: %v", err)
	}
	if len(decoded.SensitiveEvidence) != 1 || decoded.SensitiveEvidence[0].EvidenceID != "evidence-secret-1" || decoded.SensitiveEvidence[0].FingerprintSHA256 != strings.Repeat("b", 64) {
		t.Fatalf("sensitive evidence summary was not preserved: %#v", decoded.SensitiveEvidence)
	}
	if !strings.Contains(decoded.SensitiveEvidence[0].URL, "[REDACTED]") {
		t.Fatalf("sensitive evidence URL was not sanitized: %#v", decoded.SensitiveEvidence[0])
	}
}

func TestCanonicalJSONIncludesReportSchemaVersionAndUnknownAppVersion(t *testing.T) {
	input := Report{GeneratedAt: testTime()}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("decode canonical report: %v", err)
	}
	var schemaVersion string
	if err := json.Unmarshal(decoded["schema_version"], &schemaVersion); err != nil || schemaVersion != ReportSchemaVersion {
		t.Fatalf("schema_version = %q, decode error = %v; want %q", schemaVersion, err, ReportSchemaVersion)
	}
	var versions map[string]string
	if err := json.Unmarshal(decoded["tool_versions"], &versions); err != nil || versions["penta"] != "unknown" {
		t.Fatalf("unknown PENTAGRA version snapshot = %#v, decode error = %v", versions, err)
	}
}

func TestCanonicalReportCarriesSection24Fields(t *testing.T) {
	input := sampleReport()
	started := testTime()
	finished := started.Add(2 * time.Second)
	input.ExecutionStatus = ExecutionPartial
	input.Scope.Restrictions = &ScopeRestrictions{Passive: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD"}, AllowedCategories: []string{"http"}}
	input.Reproducibility = Reproducibility{
		EngagementID: "eng-section24", AttemptNumber: 2, ScopeReference: "sha256:fixture-scope",
		ProfileReference: "web-application", ConfigurationDigest: strings.Repeat("a", 64),
		ExecutionStartedAt: &started, ExecutionCompletedAt: &finished,
	}
	input.Warnings = []string{"One optional module was not selected."}
	input.Limitations = []string{"Only the synthetic loopback fixture was assessed."}
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-http", ModuleID: "http-analysis", ModuleVersion: "0.1.0", ToolID: "httpx",
		Status: ExecutionPartial, Reason: "one required check timed out",
		Failure:   &ExecutionFailure{Code: ErrorDeadlineExceeded, Component: "http-analysis", Message: "check deadline elapsed", Retryable: true},
		StartedAt: started, CompletedAt: finished,
		Checks: []CheckResult{
			{ID: "http-root", Name: "HEAD /", ModuleID: "http-analysis", Required: true, Status: CheckCompleted, EvidenceIDs: []string{"evidence-1"}},
			{ID: "http-health", Name: "HEAD /health", ModuleID: "http-analysis", Required: true, Status: CheckTimedOut, ErrorCode: string(ErrorDeadlineExceeded), ErrorMessage: "check deadline elapsed"},
		},
	}}

	var jsonOutput bytes.Buffer
	if err := WriteJSON(&jsonOutput, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var saved Report
	if err := json.Unmarshal(jsonOutput.Bytes(), &saved); err != nil {
		t.Fatalf("decode canonical report: %v", err)
	}
	if saved.SchemaVersion != ReportSchemaVersion || saved.ID != input.ID || saved.GeneratedAt.IsZero() || saved.Scope.Engagement != "lab" || saved.Scope.Restrictions == nil || saved.Reproducibility.EngagementID != "eng-section24" || saved.Reproducibility.ProfileReference != "web-application" {
		t.Fatalf("canonical report omitted schema, scan, engagement, or authorized-scope metadata: %#v", saved)
	}
	if saved.ToolVersions["penta"] != "dev" || saved.ExecutionStatus != ExecutionPartial || saved.Coverage == nil || saved.Coverage.State != CoveragePartial {
		t.Fatalf("canonical report omitted version or outcome/coverage metadata: %#v", saved)
	}
	if len(saved.ModuleExecutions) != 1 || saved.ModuleExecutions[0].Failure == nil || saved.ModuleExecutions[0].Failure.Code != ErrorDeadlineExceeded || len(saved.Assets[0].Services) != 1 || len(saved.Findings) != 1 || len(saved.Evidence) != 1 {
		t.Fatalf("canonical report omitted module issues, assets/services, findings, or evidence: %#v", saved)
	}
	if len(saved.Limitations) < 2 || len(saved.Warnings) != 1 || len(saved.Recommendations) == 0 || len(saved.RemediationRoadmap) == 0 {
		t.Fatalf("canonical report omitted limitations, execution warnings, or remediation summary fields: %#v", saved)
	}

	var markdownOutput bytes.Buffer
	if err := WriteMarkdown(&markdownOutput, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	for _, expected := range []string{
		"Report schema: " + ReportSchemaVersion, "Engagement: lab", "Overall check coverage:",
		"http-analysis", "evidence-1", "Limitations:", "Only the synthetic loopback fixture was assessed",
		"Recommendations", "Remediation Roadmap", "penta: dev",
	} {
		if !strings.Contains(markdownOutput.String(), escapeMarkdown(expected)) {
			t.Errorf("Markdown omitted canonical report field %q: %s", expected, markdownOutput.String())
		}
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

func TestJSONPreservesSanitizedLimitationsAndAddsCoverageLimit(t *testing.T) {
	var input Report
	const raw = `{"generated_at":"2026-12-03T10:00:00Z","limitations":["Synthetic limitation token=private-limit-token"]}`
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		t.Fatalf("decode limitations fixture: %v", err)
	}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	if strings.Contains(output.String(), "private-limit-token") {
		t.Fatalf("JSON report leaked a limitation secret: %s", output.String())
	}
	var decoded struct {
		Limitations []string        `json:"limitations"`
		Coverage    CoverageSummary `json:"coverage"`
	}
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("decode canonical report: %v", err)
	}
	if len(decoded.Limitations) < 2 || !strings.Contains(decoded.Limitations[0], "[REDACTED]") || decoded.Coverage.State != CoverageUnknown {
		t.Fatalf("canonical limitations/coverage = %#v / %#v", decoded.Limitations, decoded.Coverage)
	}
	if !strings.Contains(strings.Join(decoded.Limitations, "\n"), "does not establish that no issues exist") {
		t.Fatalf("unknown coverage limitation does not prevent a false assurance: %#v", decoded.Limitations)
	}
}

func TestJSONCanonicalizesScopeRestrictionsWithoutMutatingInput(t *testing.T) {
	input := Report{GeneratedAt: testTime(), Scope: AuditScope{Restrictions: &ScopeRestrictions{
		Passive: true, MaxRate: 5, MaxConcurrency: 2, MaxHosts: 16,
		AllowedPorts: []int{443, 80}, AllowedMethods: []string{"HEAD", "GET"},
		AllowedCategories: []string{"tls", "http"},
		TimeWindows:       []ScopeTimeWindow{{Start: "17:00", End: "19:00"}, {Start: "09:00", End: "12:00"}},
	}}}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON report: %v", err)
	}
	got := decoded.Scope.Restrictions
	if got == nil || got.MaxRate != 5 || len(got.AllowedPorts) != 2 || got.AllowedPorts[0] != 80 || got.AllowedPorts[1] != 443 ||
		len(got.AllowedMethods) != 2 || got.AllowedMethods[0] != "GET" || got.AllowedMethods[1] != "HEAD" ||
		len(got.AllowedCategories) != 2 || got.AllowedCategories[0] != "http" || got.AllowedCategories[1] != "tls" ||
		len(got.TimeWindows) != 2 || got.TimeWindows[0].Start != "09:00" {
		t.Fatalf("decoded scope restrictions = %#v", got)
	}
	if input.Scope.Restrictions.AllowedPorts[0] != 443 || input.Scope.Restrictions.AllowedMethods[0] != "HEAD" || input.Scope.Restrictions.TimeWindows[0].Start != "17:00" {
		t.Fatal("WriteJSON() mutated its input scope policy")
	}
}

func TestScopeRestrictionsSnapshotPOSTAndSubdomainPermissions(t *testing.T) {
	restrictions := ScopeRestrictionsFromPolicy(scope.Policy{SubdomainDiscovery: true, AllowPost: true})
	if restrictions == nil || !restrictions.SubdomainDiscovery || !restrictions.AllowPost || restrictions.PostConsent {
		t.Fatalf("scope report restrictions = %#v; POST consent must remain a separate per-run value", restrictions)
	}
	var output bytes.Buffer
	if err := WriteJSON(&output, Report{GeneratedAt: testTime(), Scope: AuditScope{Restrictions: restrictions}}); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("decode canonical report: %v", err)
	}
	var scopeData map[string]json.RawMessage
	if err := json.Unmarshal(decoded["scope"], &scopeData); err != nil {
		t.Fatalf("decode report scope: %v", err)
	}
	var policy map[string]json.RawMessage
	if err := json.Unmarshal(scopeData["restrictions"], &policy); err != nil {
		t.Fatalf("decode scope restrictions: %v", err)
	}
	for key, want := range map[string]bool{"subdomain_discovery": true, "allow_post": true, "post_consent": false} {
		var got bool
		value, exists := policy[key]
		if exists {
			err := json.Unmarshal(value, &got)
			if err != nil {
				t.Fatalf("decode scope.%s: %v", key, err)
			}
		}
		if !exists || got != want {
			t.Errorf("scope.%s = %t (present=%t), want %t", key, got, exists, want)
		}
	}
}

func TestJSONRejectsInvalidScopeRestrictions(t *testing.T) {
	for _, restrictions := range []*ScopeRestrictions{
		{MaxRate: 1001, MaxConcurrency: 1, MaxHosts: 1},
		{MaxRate: 1, MaxConcurrency: 65, MaxHosts: 1},
		{MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{0}},
		{MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedMethods: []string{""}},
	} {
		if err := WriteJSON(&bytes.Buffer{}, Report{GeneratedAt: testTime(), Scope: AuditScope{Restrictions: restrictions}}); err == nil {
			t.Errorf("WriteJSON() accepted invalid restrictions: %#v", restrictions)
		}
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

func TestJSONRecordsEvidenceRedactionMetadata(t *testing.T) {
	var output bytes.Buffer
	if err := WriteJSON(&output, sampleReport()); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var decoded struct {
		Evidence []struct {
			Redaction struct {
				Applied bool   `json:"applied"`
				Policy  string `json:"policy"`
			} `json:"redaction"`
		} `json:"evidence"`
	}
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if len(decoded.Evidence) != 1 {
		t.Fatalf("evidence count = %d, want 1", len(decoded.Evidence))
	}
	metadata := decoded.Evidence[0].Redaction
	if !metadata.Applied || metadata.Policy != "credential-redaction-v1" {
		t.Fatalf("evidence redaction metadata = %#v, want applied credential-redaction-v1 policy", metadata)
	}
}

func TestJSONPreservesUpstreamConfidenceSeparatelyFromInternalAssessment(t *testing.T) {
	var input Report
	const imported = `{"generated_at":"2026-12-03T10:00:00Z","evidence":[{"id":"evidence-nmap-confidence","kind":"nmap_service","source_tool":"nmap","collector_id":"nmap","subject_id":"service-1","source_type":"self_reported","observation_type":"service_banner","observed_value":"PHP 7.4.33","interpretation":"service claims PHP 7.4.33","upstream_confidence":"10","confidence_class":"verified","verification_status":"verified"}]}`
	if err := json.Unmarshal([]byte(imported), &input); err != nil {
		t.Fatalf("decode report fixture: %v", err)
	}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var decoded struct {
		Evidence []map[string]any `json:"evidence"`
	}
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("decode canonical report: %v", err)
	}
	if len(decoded.Evidence) != 1 {
		t.Fatalf("evidence count = %d, want 1", len(decoded.Evidence))
	}
	evidence := decoded.Evidence[0]
	if evidence["upstream_confidence"] != "10" {
		t.Fatalf("canonical report lost Nmap's original confidence: %#v", evidence)
	}
	if evidence["confidence_class"] != string(ConfidenceSelfReported) || evidence["verification_status"] != string(VerificationUnverified) {
		t.Fatalf("upstream tool estimate was treated as PENTAGRA confidence: %#v", evidence)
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

func TestJSONWriterLeavesUnlinkedClaimsUnknown(t *testing.T) {
	input := Report{
		GeneratedAt: testTime(),
		Assets: []Asset{{
			ID: "host-without-evidence", Type: "host", Confidence: 0.9,
			ConfidenceClass: ConfidenceVerified, VerificationStatus: VerificationVerified,
			Services: []Service{{
				ID: "service-without-evidence", Port: 443, Protocol: "tcp", Confidence: 0.9,
				ConfidenceClass: ConfidenceVerified, VerificationStatus: VerificationVerified,
			}},
		}},
	}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if len(got.Evidence) != 0 || len(got.Assets) != 1 || len(got.Assets[0].Services) != 1 {
		t.Fatalf("report without evidence did not remain empty and structurally stable: %#v", got)
	}
	for name, assessment := range map[string]struct {
		class  ConfidenceClass
		status VerificationStatus
		score  float64
	}{
		"asset":   {got.Assets[0].ConfidenceClass, got.Assets[0].VerificationStatus, got.Assets[0].Confidence},
		"service": {got.Assets[0].Services[0].ConfidenceClass, got.Assets[0].Services[0].VerificationStatus, got.Assets[0].Services[0].Confidence},
	} {
		if assessment.class != ConfidenceUnknown || assessment.status != VerificationUnknown || assessment.score != 0 {
			t.Errorf("%s without linked evidence retained assessment %q/%q/%.2f", name, assessment.class, assessment.status, assessment.score)
		}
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
		ParsingDurationNS: 125_000, NormalizationDurationNS: 250_000,
		Processes: []ProcessExecution{{ToolID: "nmap", ToolVersion: "7.95", Status: ExecutionCompleted, StartedAt: &processStarted, ProcessStartedAt: &processStarted, CompletedAt: &processFinished, ConfigurationValidationDurationNS: 250_000, OutputAvailable: true, ParsingStatus: "valid"}},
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
	if len(got.ModuleExecutions[0].Processes) != 1 || got.ModuleExecutions[0].Processes[0].ToolVersion != "7.95" || got.ModuleExecutions[0].Processes[0].ParsingStatus != "valid" || got.ModuleExecutions[0].Processes[0].ConfigurationValidationDurationNS != 250_000 {
		t.Fatalf("report lost external process metadata: %#v", got.ModuleExecutions[0].Processes)
	}
	if got.ModuleExecutions[0].ParsingDurationNS != 125_000 || got.ModuleExecutions[0].NormalizationDurationNS != 250_000 {
		t.Fatalf("report lost module processing phase durations: parse=%d normalize=%d", got.ModuleExecutions[0].ParsingDurationNS, got.ModuleExecutions[0].NormalizationDurationNS)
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
		{name: "unknown legacy finding evidence reference", mutate: func(r *Report) {
			r.Findings[0].EvidenceID = "missing-evidence"
		}},
		{name: "unknown finding lifecycle evidence reference", mutate: func(r *Report) {
			r.Findings[0].LifecycleEvidenceIDs = []string{"missing-evidence"}
		}},
		{name: "unknown asset evidence reference", mutate: func(r *Report) {
			r.Assets[0].EvidenceIDs = []string{"missing-evidence"}
		}},
		{name: "unknown service evidence reference", mutate: func(r *Report) {
			r.Assets[0].Services = []Service{{Port: 443, Protocol: "tcp", EvidenceIDs: []string{"missing-evidence"}}}
		}},
		{name: "unknown relation evidence reference", mutate: func(r *Report) {
			r.Relations = []Relation{{ID: "rel-1", FromID: "asset-1", ToID: "finding-1", Type: RelationExposes, Source: "fixture", EvidenceIDs: []string{"missing-evidence"}}}
		}},
		{name: "unknown check evidence reference", mutate: func(r *Report) {
			r.ModuleExecutions = []ModuleExecution{{ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionCompleted, Checks: []CheckResult{{ID: "check-1", Name: "check", ModuleID: "http-analysis", Status: CheckCompleted, EvidenceIDs: []string{"missing-evidence"}}}}}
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

func TestJSONRejectsNegativeModuleProcessingPhaseDurations(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*ModuleExecution)
	}{
		{name: "parsing", edit: func(execution *ModuleExecution) { execution.ParsingDurationNS = -1 }},
		{name: "normalization", edit: func(execution *ModuleExecution) { execution.NormalizationDurationNS = -1 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := sampleReport()
			input.ModuleExecutions = []ModuleExecution{{ID: "duration-check", ModuleID: "http-analysis", Status: ExecutionCompleted}}
			test.edit(&input.ModuleExecutions[0])
			if err := input.validate(); err == nil {
				t.Fatal("report accepted a negative processing phase duration")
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

func TestSensitiveEvidenceExcludesOpaquePayloads(t *testing.T) {
	const raw = "opaqueFixtureValue"
	input := Report{
		GeneratedAt: testTime(),
		SensitiveEvidence: []SensitiveEvidenceSummary{{
			EvidenceID: "ev1", ModuleID: "fixture", Experiment: "form", URL: "https://" + raw + "@example.test/login/" + raw + "?code=" + raw + "#" + raw,
			Field: "password", Category: "credential", Severity: "high",
			FingerprintSHA256: strings.Repeat("a", 64), Recommendation: "Rotate.",
		}},
		Evidence: []Evidence{
			{ID: "ev1", Kind: "http", SourceType: EvidenceSourceSelfReported, SubjectID: raw, ObservationType: "form", Content: raw, ObservedValue: raw, Summary: raw, Interpretation: raw,
				Metadata: map[string]any{"body": raw, "route": "/login/" + raw + "?code=" + raw, "parameter": "field=" + raw, "probe_class": "form " + raw, "response_summary": "200 OK " + raw, "request_summary": raw, "method": "GET", "rule_id": raw, "template_id": raw}},
			{ID: "ev2", Kind: "secret_observation", Content: raw, ObservedValue: raw, SubjectID: raw},
			{ID: "ev3", Kind: "http", Content: "ordinary fixture"},
		},
	}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), raw) {
		t.Error("opaque secret in JSON")
	}
	for _, variant := range []ReportVariant{ReportVariantClient, ReportVariantTechnical, ReportVariantBoth} {
		for _, language := range []ReportLanguage{ReportLanguageEnglish, ReportLanguageRussian, ReportLanguageAll} {
			output.Reset()
			if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: variant, Language: language}); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(output.String(), raw) {
				t.Errorf("opaque secret in %s/%s Markdown", variant, language)
			}
		}
	}
	safe := CanonicalizeReport(input)
	if safe.SensitiveEvidence[0].URL != "https://example.test/[REDACTED]" || safe.Evidence[0].Metadata["route"] != nil {
		t.Fatal("sensitive evidence must retain the service origin and omit the request path")
	}
	again := CanonicalizeReport(safe)
	if again.Evidence[0].ConfidenceClass != safe.Evidence[0].ConfidenceClass || again.SensitiveEvidence[0].URL != safe.SensitiveEvidence[0].URL {
		t.Error("repeated export changed confidence or URL")
	}
	output.Reset()
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), raw) {
		t.Error("opaque secret in default Markdown")
	}
	for _, e := range safe.Evidence[:2] {
		if e.Content != "" || e.SHA256 != "" || e.SubjectID != "" || e.ConfidenceClass != ConfidenceUnknown {
			t.Errorf("retained subject, payload, digest or derived confidence for %s", e.ID)
		}
	}
	if safe.Evidence[0].Metadata["method"] != "GET" || safe.Evidence[2].Content != "ordinary fixture" {
		t.Error("lost safe context")
	}
	if input.Evidence[0].Content != raw || input.Evidence[0].Metadata["body"] != raw {
		t.Error("mutated input")
	}
}

func TestImportedEvidenceDoesNotExportRawRoutes(t *testing.T) {
	const route = "/admin/private-fixture-route-7f3a9c"
	const absoluteRoute = "https://app.example.test/admin/private-fixture-route-7f3a9c?token=private-import-token"
	const protocolRelativeRoute = "//app.example.test/admin/private-fixture-route-7f3a9c?tenant=private-tenant"
	input := MarkImported(Report{
		GeneratedAt: testTime(),
		Evidence: []Evidence{{
			ID: "imported-route-evidence", Kind: "http", SourceTool: "fixture-importer",
			Summary:   "Observed route " + route + " at " + absoluteRoute + " and " + protocolRelativeRoute,
			Content:   "Imported response referenced " + route + ", " + absoluteRoute + ", and " + protocolRelativeRoute,
			SubjectID: route, ObservedValue: route, Interpretation: "Imported route " + route,
			UpstreamConfidence:  "route:" + route,
			ConfidenceRationale: "Fixture saw " + absoluteRoute,
			Metadata: map[string]any{
				"route": route, "method": "GET", "probe_class": "route_discovery",
				"response_summary": "200 OK",
			},
		}},
	})

	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	for _, sensitive := range []string{route, "app.example.test/admin", "private-import-token", "private-tenant"} {
		if strings.Contains(output.String(), sensitive) {
			t.Fatalf("JSON report exposed imported route detail %q: %s", sensitive, output.String())
		}
	}
	if !strings.Contains(output.String(), "https://app.example.test [ROUTE REDACTED]") {
		t.Fatalf("safe imported origin was not retained with its route removed: %s", output.String())
	}

	for _, variant := range []ReportVariant{ReportVariantClient, ReportVariantTechnical, ReportVariantBoth} {
		for _, language := range []ReportLanguage{ReportLanguageEnglish, ReportLanguageRussian, ReportLanguageAll} {
			output.Reset()
			if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: variant, Language: language}); err != nil {
				t.Fatalf("WriteMarkdownWithOptions(%s, %s): %v", variant, language, err)
			}
			for _, sensitive := range []string{route, "app.example.test/admin", "private-import-token"} {
				if strings.Contains(output.String(), sensitive) {
					t.Errorf("%s/%s Markdown exposed imported route detail %q", variant, language, sensitive)
				}
			}
		}
	}
}

func TestImportedEvidenceDoesNotExportNestedRawRoutes(t *testing.T) {
	const route = "/admin/private-nested-fixture-route-c48e1d"
	input := MarkImported(Report{
		GeneratedAt: testTime(),
		Evidence: []Evidence{{
			ID: "imported-nested-route-evidence", Kind: "http", SourceTool: "fixture-importer",
			Metadata: map[string]any{
				"discovery":     map[string]any{"route": route, "method": "GET"},
				"history":       []any{map[string]any{"path": route, "status": 200}},
				"typed_history": []map[string]any{{"url_path": route, "status": "200"}},
				"typed_fields":  []map[string]string{{"request_url": route, "method": "GET"}},
				"route_url":     route,
				"target_url":    route,
				"observed_path": route,
				"route_count":   3,
				"request_count": 4,
				"description":   "Observed imported endpoint " + route,
				"notes":         []string{"Route evidence: " + route},
				"colon_note":    "route:" + route,
			},
		}},
	})

	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	if strings.Contains(output.String(), route) {
		t.Fatalf("JSON report exposed nested imported route %q: %s", route, output.String())
	}
	if !strings.Contains(output.String(), `"route_count": 3`) || !strings.Contains(output.String(), `"request_count": 4`) {
		t.Fatalf("route/request counts were removed with location data: %s", output.String())
	}
	discovery := input.Evidence[0].Metadata["discovery"].(map[string]any)
	if discovery["route"] != route {
		t.Fatal("report serialization mutated caller-owned nested metadata")
	}
	if typedHistory := input.Evidence[0].Metadata["typed_history"].([]map[string]any); typedHistory[0]["url_path"] != route {
		t.Fatal("report serialization mutated caller-owned typed history")
	}
	if typedFields := input.Evidence[0].Metadata["typed_fields"].([]map[string]string); typedFields[0]["request_url"] != route {
		t.Fatal("report serialization mutated caller-owned typed fields")
	}
	if input.Evidence[0].Metadata["description"] != "Observed imported endpoint "+route {
		t.Fatal("report serialization mutated caller-owned metadata text")
	}
	if notes := input.Evidence[0].Metadata["notes"].([]string); notes[0] != "Route evidence: "+route {
		t.Fatal("report serialization mutated caller-owned metadata strings")
	}
}

func TestImportedEvidenceRouteIDIsRemappedWithoutBreakingReferences(t *testing.T) {
	const routeID = "/admin/private-evidence-id-2b50af"
	input := sampleReport()
	input.Evidence[0].ID = routeID
	input.Assets[0].EvidenceIDs = []string{routeID}
	input.Findings[0].EvidenceID = routeID
	input.Findings[0].EvidenceIDs = []string{routeID}
	input.Relations = []Relation{{
		ID: "relation-1", FromID: "asset-1", ToID: "finding-1", Type: RelationFoundBy,
		Source: "fixture", EvidenceIDs: []string{routeID}, ConfidenceClass: ConfidenceUnknown, VerificationStatus: VerificationUnknown,
	}}
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionCompleted,
		Checks: []CheckResult{{ID: "http-root", Name: "GET /", ModuleID: "http-analysis", Required: true, Status: CheckCompleted, EvidenceIDs: []string{routeID}}},
	}}
	input.SensitiveEvidence = []SensitiveEvidenceSummary{{
		EvidenceID: routeID, ModuleID: "http-analysis", Experiment: "fixture-check", URL: "https://app.example.test/", Field: "query",
		Category: "credential exposure", Severity: "low", FingerprintSHA256: strings.Repeat("b", 64), Recommendation: "Review the fixture finding.",
	}}
	input = MarkImported(input)

	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	if strings.Contains(output.String(), routeID) {
		t.Fatalf("JSON report exposed imported route in evidence ID: %s", output.String())
	}
	var decoded Report
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("decode sanitized JSON report: %v", err)
	}
	if len(decoded.Evidence) != 1 || decoded.Evidence[0].ID == "" || decoded.Evidence[0].ID == routeID {
		t.Fatalf("imported evidence ID was not safely remapped: %#v", decoded.Evidence)
	}
	if decoded.Assets[0].EvidenceIDs[0] != decoded.Evidence[0].ID ||
		decoded.Findings[0].EvidenceID != decoded.Evidence[0].ID || decoded.Findings[0].EvidenceIDs[0] != decoded.Evidence[0].ID {
		t.Fatalf("evidence references were not kept consistent after ID remapping: %#v", decoded)
	}
	if decoded.Relations[0].EvidenceIDs[0] != decoded.Evidence[0].ID ||
		decoded.ModuleExecutions[0].Checks[0].EvidenceIDs[0] != decoded.Evidence[0].ID ||
		decoded.SensitiveEvidence[0].EvidenceID != decoded.Evidence[0].ID {
		t.Fatalf("non-finding evidence references were not kept consistent after ID remapping: %#v", decoded)
	}
	if input.Evidence[0].ID != routeID || input.Assets[0].EvidenceIDs[0] != routeID || input.Findings[0].EvidenceID != routeID {
		t.Fatal("canonical report export mutated the caller-owned imported report")
	}
	var repeated bytes.Buffer
	if err := WriteJSON(&repeated, input); err != nil {
		t.Fatalf("repeat WriteJSON(): %v", err)
	}
	if !bytes.Equal(output.Bytes(), repeated.Bytes()) {
		t.Fatal("imported evidence ID remapping was not stable across exports")
	}
}
