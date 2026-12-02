package proxyvpn

import (
	"sort"
	"strings"
	"unicode"

	"penta/internal/autodetect"
	"penta/internal/report"
)

var panelHeaders = []string{"Server", "X-Powered-By", "Via"}

type PanelCandidate struct {
	ProductID           string                    `json:"product_id"`
	ProductName         string                    `json:"product_name"`
	Target              string                    `json:"target"`
	ConfidenceClass     report.ConfidenceClass    `json:"confidence_class"`
	ConfidenceRationale string                    `json:"confidence_rationale"`
	VerificationStatus  report.VerificationStatus `json:"verification_status"`
	EvidenceIDs         []string                  `json:"evidence_ids"`
	Source              string                    `json:"source"`
	Method              string                    `json:"method"`
	Limitations         []string                  `json:"limitations"`
}

type panelDefinition struct {
	id      string
	name    string
	aliases []string
}

var panelDefinitions = []panelDefinition{
	{id: "3x-ui", name: "3x-ui", aliases: []string{"3x-ui", "3xui"}},
	{id: "x-ui", name: "X-UI", aliases: []string{"x-ui", "xui"}},
	{id: "marzban", name: "Marzban", aliases: []string{"marzban"}},
	{id: "remnawave", name: "Remnawave", aliases: []string{"remnawave"}},
	{id: "hiddify-manager", name: "Hiddify Manager", aliases: []string{"hiddify manager", "hiddify"}},
	{id: "s-ui", name: "S-UI", aliases: []string{"s-ui", "sui"}},
	{id: "1s-ui", name: "1S-UI", aliases: []string{"1s-ui", "1sui"}},
	{id: "wg-easy", name: "wg-easy", aliases: []string{"wg-easy", "wgeasy"}},
	{id: "firezone", name: "Firezone", aliases: []string{"firezone"}},
	{id: "netmaker", name: "Netmaker", aliases: []string{"netmaker"}},
	{id: "headscale", name: "Headscale", aliases: []string{"headscale"}},
	{id: "pritunl", name: "Pritunl", aliases: []string{"pritunl"}},
	{id: "openvpn-as", name: "OpenVPN Access Server", aliases: []string{"openvpn access server", "openvpn-as"}},
	{id: "outline-manager", name: "Outline Manager", aliases: []string{"outline manager"}},
}

// ClassifyPanels returns low-confidence panel candidates only when an
// explicit product alias appears in a completed root HTTP observation and
// matching allowlisted header evidence is present.
func ClassifyPanels(result autodetect.DetectionResult) []PanelCandidate {
	type candidateKey struct{ productID, target string }
	byKey := make(map[candidateKey]PanelCandidate)
	for _, targetResult := range result.Targets {
		for _, observation := range targetResult.HTTP {
			if observation.Status != autodetect.ProbeStatusComplete {
				continue
			}
			targetName := observation.Target
			if targetName == "" {
				targetName = targetResult.Target.Host
			}
			for _, headerName := range panelHeaders {
				value := observation.Headers[headerName]
				if value == "" {
					continue
				}
				evidenceID := matchingHeaderEvidence(result.Evidence, targetName, headerName, value)
				if evidenceID == "" {
					continue
				}
				for _, definition := range panelDefinitions {
					if !matchesAnyAlias(value, definition.aliases) {
						continue
					}
					key := candidateKey{productID: definition.id, target: targetName}
					candidate, exists := byKey[key]
					if !exists {
						candidate = PanelCandidate{
							ProductID: definition.id, ProductName: definition.name, Target: targetName,
							ConfidenceClass: report.ConfidenceSelfReported, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceSelfReported),
							VerificationStatus: report.VerificationUnverified, Source: "self-reported HTTP response header",
							Method: "self-reported HTTP response header",
							Limitations: []string{
								"The response header is self-reported and can be changed or spoofed.",
								"Only root HTTP HEAD metadata was observed; no match does not establish product absence.",
							},
						}
					}
					candidate.EvidenceIDs = appendUnique(candidate.EvidenceIDs, evidenceID)
					byKey[key] = candidate
				}
			}
		}
	}
	resultCandidates := make([]PanelCandidate, 0, len(byKey))
	for _, candidate := range byKey {
		sort.Strings(candidate.EvidenceIDs)
		resultCandidates = append(resultCandidates, candidate)
	}
	sort.Slice(resultCandidates, func(i, j int) bool {
		if resultCandidates[i].Target == resultCandidates[j].Target {
			return resultCandidates[i].ProductID < resultCandidates[j].ProductID
		}
		return resultCandidates[i].Target < resultCandidates[j].Target
	})
	return resultCandidates
}

func matchingHeaderEvidence(evidence []autodetect.Evidence, targetName, headerName, value string) string {
	wanted := headerName + " header reports " + value
	for _, item := range evidence {
		if item.Kind == "http_header" && item.Target == targetName && item.Summary == wanted && item.ID != "" {
			return item.ID
		}
	}
	return ""
}

func matchesAnyAlias(value string, aliases []string) bool {
	valueTokens := splitTokens(value)
	for _, alias := range aliases {
		aliasTokens := splitTokens(alias)
		if len(aliasTokens) == 0 || len(aliasTokens) > len(valueTokens) {
			continue
		}
		for start := 0; start+len(aliasTokens) <= len(valueTokens); start++ {
			matched := true
			for offset, token := range aliasTokens {
				if valueTokens[start+offset] != token {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
	}
	return false
}

func splitTokens(value string) []string {
	var tokens []string
	var current strings.Builder
	flush := func() {
		if current.Len() == 0 {
			return
		}
		tokens = append(tokens, strings.ToLower(current.String()))
		current.Reset()
	}
	for _, character := range value {
		if unicode.IsLetter(character) || unicode.IsNumber(character) {
			current.WriteRune(character)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}
