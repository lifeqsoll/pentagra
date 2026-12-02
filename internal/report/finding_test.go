package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestReportRequiresRationaleForTerminalFindingLifecycle(t *testing.T) {
	cases := []struct {
		name    string
		finding Finding
	}{
		{name: "resolved", finding: Finding{Status: FindingStatusResolved}},
		{name: "resolved without resolution evidence", finding: Finding{Status: FindingStatusResolved, LifecycleRationale: "Retest passed."}},
		{name: "false positive", finding: Finding{Status: FindingStatusFalsePos}},
		{name: "not observed", finding: Finding{Status: FindingStatusNotObserved}},
		{name: "not applicable", finding: Finding{Classification: FindingNotApplicable}},
		{name: "unknown lifecycle", finding: Finding{Status: "fixed-ish"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			input := sampleReport()
			input.Findings[0].Status = test.finding.Status
			input.Findings[0].Classification = test.finding.Classification
			input.Findings[0].LifecycleRationale = test.finding.LifecycleRationale
			input.Findings[0].LifecycleEvidenceIDs = test.finding.LifecycleEvidenceIDs
			var output bytes.Buffer
			if err := WriteJSON(&output, input); err == nil {
				t.Fatal("WriteJSON() accepted an unjustified or unsupported lifecycle state")
			}
		})
	}

	input := sampleReport()
	input.Findings[0].Status = FindingStatusResolved
	input.Findings[0].LifecycleRationale = "A complete authorized retest confirmed the condition is no longer present."
	input.Findings[0].LifecycleEvidenceIDs = []string{"evidence-1"}
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON() rejected a resolved finding with a rationale: %v", err)
	}
}

func TestJSONWriterNormalizesLegacyOpenFindingAndDerivesClassification(t *testing.T) {
	input := sampleReport()
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(): %v", err)
	}
	finding := got.Findings[0]
	if finding.Status != FindingStatusNew || finding.Classification != FindingInsufficientEvidence {
		t.Fatalf("normalized finding = %#v, want lifecycle new and insufficient evidence", finding)
	}
}

func TestMarkdownShowsFindingClassificationLifecycleAndRationale(t *testing.T) {
	input := sampleReport()
	input.Findings[0].Classification = FindingNotApplicable
	input.Findings[0].LifecycleRationale = "The service is outside this control's applicability."
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	for _, expected := range []string{"| Classification |", `not\_applicable`, "Lifecycle rationale:", "new"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("Markdown omitted %q: %s", expected, output.String())
		}
	}
}

func TestMarkdownUsesQualitativeConfidenceWithoutUncalibratedScores(t *testing.T) {
	input := sampleReport()
	input.Assets[0].Confidence = 0.99
	input.Assets[0].Services[0].ID = "service-1"
	input.Assets[0].Services[0].Confidence = 0.98
	input.Findings[0].Confidence = 0.97
	input.Relations = []Relation{{ID: "relation-1", FromID: "asset-1", ToID: "service-1", Type: RelationRuns, Source: "synthetic-fixture", Confidence: 0.96, EvidenceIDs: []string{"evidence-1"}}}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	for _, score := range []string{"99%", "98%", "97%", "96%"} {
		if strings.Contains(output.String(), score) {
			t.Errorf("Markdown retained unsupported numeric confidence %s", score)
		}
	}
	if !strings.Contains(output.String(), "unknown") {
		t.Fatal("Markdown omitted the explicit unknown confidence state")
	}
	if confidenceDisplay("") != string(ConfidenceUnknown) || confidenceDisplay(ConfidenceSelfReported) != string(ConfidenceSelfReported) {
		t.Fatal("confidenceDisplay() did not preserve qualitative classes and unknown state")
	}
}

func TestFindingIdentityKeyUsesSemanticIdentityAndAffectedObject(t *testing.T) {
	first := Finding{ID: "source-id-one", Title: "Weak TLS Policy", Category: "Web", Asset: "service-443", CVE: "CVE-2024-1000", SourceTool: "collector-a", FirstSeen: "2026-01-01T00:00:00Z"}
	repeat := Finding{ID: "source-id-two", Title: " weak   tls policy ", Category: "web", Asset: "service-443", CVE: "cve-2024-1000", SourceTool: "collector-b", FirstSeen: "2026-02-01T00:00:00Z"}
	if FindingIdentityKey(first) == "" || FindingIdentityKey(first) != FindingIdentityKey(repeat) {
		t.Fatalf("equivalent findings produced different semantic keys: %q != %q", FindingIdentityKey(first), FindingIdentityKey(repeat))
	}
	differentCVE := repeat
	differentCVE.CVE = "CVE-2024-2000"
	if FindingIdentityKey(first) == FindingIdentityKey(differentCVE) {
		t.Fatal("findings for distinct CVEs shared an identity")
	}
	differentAsset := repeat
	differentAsset.Asset = "service-8443"
	if FindingIdentityKey(first) == FindingIdentityKey(differentAsset) {
		t.Fatal("findings affecting different assets shared an identity")
	}
	if FindingIdentityKey(Finding{ID: "legacy-id", Title: "No affected object", Category: "web"}) != "" {
		t.Fatal("finding without an affected object received a longitudinal identity")
	}
	firstID := StableFindingIdentityID("engagement-a", first)
	if firstID == "" || firstID != StableFindingIdentityID("engagement-a", repeat) {
		t.Fatalf("engagement-scoped identity was not stable: %q / %q", firstID, StableFindingIdentityID("engagement-a", repeat))
	}
	if firstID == StableFindingIdentityID("engagement-b", first) || StableFindingIdentityID("", first) != "" {
		t.Fatal("finding identity was not namespaced by a nonempty engagement")
	}
}

func TestCanonicalizeFindingsCreatesStableIDAndMergesLifecycleMetadata(t *testing.T) {
	first := Finding{
		Title: "Synthetic lifecycle condition", Category: "configuration", Asset: "fixture-host",
		Severity: "low", EvidenceID: "evidence-a", FirstSeen: "2026-01-02T00:00:00Z", LastSeen: "2026-01-02T00:00:00Z",
		LifecycleEvidenceIDs: []string{"lifecycle-a"}, References: []string{"https://fixture.invalid/a"},
	}
	second := first
	second.ID = "source-finding-b"
	second.EvidenceID = "evidence-b"
	second.FirstSeen = "2026-01-01T00:00:00Z"
	second.LastSeen = "2026-01-03T00:00:00Z"
	second.LifecycleEvidenceIDs = []string{"lifecycle-b"}
	second.References = []string{"https://fixture.invalid/b"}

	findings, remap := canonicalizeFindings([]Finding{first, second})
	wantID := stableReportFindingID(FindingIdentityKey(first))
	if len(findings) != 1 || findings[0].ID != wantID || remap[second.ID] != wantID {
		t.Fatalf("canonical findings/remap=%#v/%#v, want one stable identity %q", findings, remap, wantID)
	}
	merged := findings[0]
	if merged.FirstSeen != second.FirstSeen || merged.LastSeen != second.LastSeen {
		t.Fatalf("merged first/last seen=%q/%q, want %q/%q", merged.FirstSeen, merged.LastSeen, second.FirstSeen, second.LastSeen)
	}
	for _, item := range []struct {
		name string
		got  []string
		want []string
	}{
		{name: "evidence", got: merged.EvidenceIDs, want: []string{"evidence-a", "evidence-b"}},
		{name: "lifecycle evidence", got: merged.LifecycleEvidenceIDs, want: []string{"lifecycle-a", "lifecycle-b"}},
		{name: "references", got: merged.References, want: []string{"https://fixture.invalid/a", "https://fixture.invalid/b"}},
	} {
		if strings.Join(item.got, "|") != strings.Join(item.want, "|") {
			t.Errorf("merged %s=%v, want %v", item.name, item.got, item.want)
		}
	}
}

func TestNormalizeFindingLifecycleStatusMapsLegacyAndWhitespace(t *testing.T) {
	for _, test := range []struct{ input, want string }{
		{"", FindingStatusNew},
		{" OPEN ", FindingStatusNew},
		{" RESOLVED ", FindingStatusResolved},
	} {
		if got := NormalizeFindingLifecycleStatus(test.input); got != test.want {
			t.Errorf("NormalizeFindingLifecycleStatus(%q)=%q, want %q", test.input, got, test.want)
		}
	}
}

func TestMergeFindingTimestampKeepsKnownChronologyAndUnknownValues(t *testing.T) {
	first := "2026-01-01T00:00:00Z"
	second := "2026-01-02T00:00:00Z"
	for _, test := range []struct {
		name     string
		previous string
		current  string
		earliest bool
		want     string
	}{
		{name: "missing previous", current: second, earliest: true, want: second},
		{name: "missing current", previous: first, earliest: false, want: first},
		{name: "earliest current wins", previous: second, current: first, earliest: true, want: first},
		{name: "earliest previous stays", previous: first, current: second, earliest: true, want: first},
		{name: "latest current wins", previous: first, current: second, earliest: false, want: second},
		{name: "latest previous stays", previous: second, current: first, earliest: false, want: second},
		{name: "invalid previous stays unchanged", previous: "unknown", current: second, earliest: true, want: "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := mergeFindingTimestamp(test.previous, test.current, test.earliest); got != test.want {
				t.Fatalf("mergeFindingTimestamp()=%q, want %q", got, test.want)
			}
		})
	}
}

func TestReportRejectsInvalidOrReversedFindingSeenTimes(t *testing.T) {
	cases := []struct {
		name      string
		firstSeen string
		lastSeen  string
	}{
		{name: "invalid first seen", firstSeen: "yesterday"},
		{name: "invalid last seen", firstSeen: "2026-11-01T00:00:00Z", lastSeen: "tomorrow"},
		{name: "last seen precedes first seen", firstSeen: "2026-11-02T00:00:00Z", lastSeen: "2026-11-01T00:00:00Z"},
		{name: "fabricated zero timestamp", firstSeen: "0001-01-01T00:00:00Z"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			input := sampleReport()
			input.Findings[0].FirstSeen = test.firstSeen
			input.Findings[0].LastSeen = test.lastSeen
			if err := WriteJSON(&bytes.Buffer{}, input); err == nil {
				t.Fatal("WriteJSON() accepted invalid finding observation times")
			}
		})
	}
}
