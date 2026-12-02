package proxyvpn

import (
	"reflect"
	"sort"
	"testing"

	"penta/internal/autodetect"
	"penta/internal/report"
	"penta/internal/target"
)

func TestClassifyPanelsMatchesAllCuratedProductAliases(t *testing.T) {
	cases := []struct {
		productID string
		header    string
		value     string
	}{
		{"3x-ui", "Server", "3x-ui"},
		{"x-ui", "Server", "x-ui"},
		{"marzban", "X-Powered-By", "Marzban panel"},
		{"remnawave", "Server", "Remnawave"},
		{"hiddify-manager", "Server", "Hiddify Manager"},
		{"s-ui", "X-Powered-By", "S-UI"},
		{"1s-ui", "Server", "1S-UI"},
		{"wg-easy", "Server", "wg-easy"},
		{"firezone", "Via", "Firezone edge"},
		{"netmaker", "Server", "Netmaker"},
		{"headscale", "Server", "Headscale"},
		{"pritunl", "X-Powered-By", "Pritunl"},
		{"openvpn-as", "Server", "OpenVPN Access Server"},
		{"outline-manager", "Via", "Outline Manager"},
	}
	for _, test := range cases {
		t.Run(test.productID, func(t *testing.T) {
			result := panelFixture(test.header, test.value)
			candidates := ClassifyPanels(result)
			if len(candidates) != 1 || candidates[0].ProductID != test.productID {
				t.Fatalf("ClassifyPanels() = %#v, want only %q", candidates, test.productID)
			}
			candidate := candidates[0]
			if candidate.ConfidenceClass != report.ConfidenceSelfReported || candidate.VerificationStatus != report.VerificationUnverified || candidate.ConfidenceRationale == "" || candidate.Target != "panel.example.test" {
				t.Fatalf("candidate assessment/target = %#v/%q", candidate, candidate.Target)
			}
			if len(candidate.EvidenceIDs) != 1 || candidate.EvidenceIDs[0] != "ev-header-1" {
				t.Fatalf("candidate evidence = %v, want linked header evidence", candidate.EvidenceIDs)
			}
			if candidate.Method != "self-reported HTTP response header" || len(candidate.Limitations) == 0 {
				t.Fatalf("candidate omitted method/limitations: %#v", candidate)
			}
		})
	}
}

func TestClassifyPanelsIgnoresUnrelatedHeadersAndRequiresEvidence(t *testing.T) {
	result := panelFixture("Server", "nginx/1.27")
	result.Targets[0].HTTP[0].Headers["Location"] = "https://panel.example.test/marzban"
	if got := ClassifyPanels(result); len(got) != 0 {
		t.Fatalf("unrelated server header or non-allowlisted Location produced candidates: %#v", got)
	}
	result = panelFixture("Server", "Marzban")
	result.Evidence = nil
	if got := ClassifyPanels(result); len(got) != 0 {
		t.Fatalf("candidate without supporting evidence = %#v", got)
	}
}

func TestClassifyPanelsReturnsStableUniqueLowConfidenceCandidates(t *testing.T) {
	result := autodetect.DetectionResult{
		Targets: []autodetect.TargetDetection{{
			Target: targetValue("panel.example.test"),
			HTTP: []autodetect.HTTPObservation{
				{Target: "panel.example.test", Status: autodetect.ProbeStatusComplete, Headers: map[string]string{"Server": "Headscale"}},
				{Target: "panel.example.test", Status: autodetect.ProbeStatusComplete, Headers: map[string]string{"Via": "Marzban"}},
				{Target: "panel.example.test", Status: autodetect.ProbeStatusUnavailable, Headers: map[string]string{"Server": "Pritunl"}},
			},
		}},
		Evidence: []autodetect.Evidence{
			{ID: "ev-headscale", Kind: "http_header", Target: "panel.example.test", Summary: "Server header reports Headscale"},
			{ID: "ev-marzban", Kind: "http_header", Target: "panel.example.test", Summary: "Via header reports Marzban"},
			{ID: "ev-unavailable", Kind: "http_header", Target: "panel.example.test", Summary: "Server header reports Pritunl"},
		},
	}
	first := ClassifyPanels(result)
	second := ClassifyPanels(result)
	if !reflect.DeepEqual(first, second) || !sort.SliceIsSorted(first, func(i, j int) bool { return first[i].ProductID < first[j].ProductID }) {
		t.Fatalf("panel candidates are not deterministic: first=%#v second=%#v", first, second)
	}
	if len(first) != 2 || first[0].ProductID != "headscale" || first[1].ProductID != "marzban" {
		t.Fatalf("candidates = %#v, want sorted unique observed candidates", first)
	}
	for _, candidate := range first {
		if candidate.ConfidenceClass != report.ConfidenceSelfReported || len(candidate.EvidenceIDs) == 0 {
			t.Errorf("candidate lacks self-reported classification or evidence: %#v", candidate)
		}
	}
}

func TestClassifyPanelsRequiresCompletedHTTPObservation(t *testing.T) {
	result := panelFixture("Server", "3x-ui")
	result.Targets[0].HTTP[0].Status = autodetect.ProbeStatusUnavailable
	if got := ClassifyPanels(result); len(got) != 0 {
		t.Fatalf("uncompleted HTTP observation produced candidates: %#v", got)
	}
}

func panelFixture(header, value string) autodetect.DetectionResult {
	return autodetect.DetectionResult{
		Targets: []autodetect.TargetDetection{{
			Target: targetValue("panel.example.test"),
			HTTP: []autodetect.HTTPObservation{{
				Target: "panel.example.test", Status: autodetect.ProbeStatusComplete,
				Headers: map[string]string{header: value},
			}},
		}},
		Evidence: []autodetect.Evidence{{
			ID: "ev-header-1", Kind: "http_header", Target: "panel.example.test",
			Summary: header + " header reports " + value,
		}},
	}
}

func targetValue(host string) target.Target {
	return target.Target{Kind: target.KindDomain, Host: host}
}
