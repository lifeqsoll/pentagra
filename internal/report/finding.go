package report

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// FindingClassification distinguishes observed information from a substantiated
// security conclusion. It is derived from the linked evidence policy unless a
// reviewer has explicitly recorded a false-positive or not-applicable outcome.
type FindingClassification string

const (
	FindingInformationalObservation FindingClassification = "informational_observation"
	FindingPotentialIssue           FindingClassification = "unverified_potential_issue"
	FindingConfirmed                FindingClassification = "confirmed_finding"
	FindingFalsePositive            FindingClassification = "false_positive"
	FindingNotApplicable            FindingClassification = "not_applicable"
	FindingInsufficientEvidence     FindingClassification = "insufficient_evidence"
)

const (
	FindingStatusNew         = "new"
	FindingStatusExisting    = "existing"
	FindingStatusUnderReview = "under_review"
	FindingStatusResolved    = "resolved"
	FindingStatusReopened    = "reopened"
	FindingStatusFalsePos    = "false_positive"
	FindingStatusNotObserved = "not_observed"
	FindingStatusUnknown     = "unknown"
)

func validFindingClassification(classification FindingClassification) bool {
	switch classification {
	case "", FindingInformationalObservation, FindingPotentialIssue, FindingConfirmed,
		FindingFalsePositive, FindingNotApplicable, FindingInsufficientEvidence:
		return true
	default:
		return false
	}
}

func validFindingLifecycle(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "open", FindingStatusNew, FindingStatusExisting, FindingStatusUnderReview,
		FindingStatusResolved, FindingStatusReopened, FindingStatusFalsePos,
		FindingStatusNotObserved, FindingStatusUnknown:
		return true
	default:
		return false
	}
}

func normalizeFindingLifecycle(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "open":
		return FindingStatusNew
	default:
		return strings.ToLower(strings.TrimSpace(status))
	}
}

// NormalizeFindingLifecycleStatus maps the legacy "open" value to the
// canonical lifecycle state used by reports and local APIs.
func NormalizeFindingLifecycleStatus(status string) string {
	return normalizeFindingLifecycle(status)
}

// FindingIdentityKey returns a stable, opaque key for a finding that names an
// affected asset or service. It deliberately excludes source IDs, timestamps,
// and collector names so repeat observations can be reconciled.
func FindingIdentityKey(finding Finding) string {
	asset := strings.TrimSpace(finding.Asset)
	service := strings.TrimSpace(finding.Service)
	if asset == "" && service == "" {
		return ""
	}
	identity := []string{
		normalizeFindingIdentityText(finding.Category),
		normalizeFindingIdentityText(finding.Title),
		asset,
		service,
		strings.ToUpper(strings.TrimSpace(finding.CVE)),
		strings.ToUpper(strings.TrimSpace(finding.CWE)),
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

// StableFindingIdentityID namespaces a semantic finding identity to an
// engagement while keeping the resulting persistent ID opaque and deterministic.
func StableFindingIdentityID(engagementID string, finding Finding) string {
	key := FindingIdentityKey(finding)
	if key == "" || strings.TrimSpace(engagementID) == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(strings.TrimSpace(engagementID) + "\x00" + key))
	return "finding-" + hex.EncodeToString(digest[:])
}

func stableReportFindingID(identityKey string) string {
	if identityKey == "" {
		return ""
	}
	return "finding-" + identityKey
}

func canonicalizeFindings(findings []Finding) ([]Finding, map[string]string) {
	result := make([]Finding, 0, len(findings))
	indices := make(map[string]int, len(findings))
	remap := make(map[string]string)
	for _, finding := range findings {
		identityKey := FindingIdentityKey(finding)
		if identityKey == "" {
			result = append(result, finding)
			continue
		}
		if finding.ID == "" {
			finding.ID = stableReportFindingID(identityKey)
		}
		if index, exists := indices[identityKey]; exists {
			previous := result[index]
			merged := finding
			merged.ID = previous.ID
			if merged.EvidenceID == "" {
				merged.EvidenceID = previous.EvidenceID
			}
			mergedEvidenceIDs := append([]string(nil), previous.EvidenceIDs...)
			mergedEvidenceIDs = append(mergedEvidenceIDs, previous.EvidenceID)
			mergedEvidenceIDs = append(mergedEvidenceIDs, finding.EvidenceIDs...)
			mergedEvidenceIDs = append(mergedEvidenceIDs, finding.EvidenceID)
			merged.EvidenceIDs = uniqueReportStrings(mergedEvidenceIDs)
			merged.LifecycleEvidenceIDs = uniqueReportStrings(append(append([]string(nil), previous.LifecycleEvidenceIDs...), finding.LifecycleEvidenceIDs...))
			merged.References = uniqueReportStrings(append(append([]string(nil), previous.References...), finding.References...))
			merged.FirstSeen = mergeFindingTimestamp(previous.FirstSeen, finding.FirstSeen, true)
			merged.LastSeen = mergeFindingTimestamp(previous.LastSeen, finding.LastSeen, false)
			result[index] = merged
			if finding.ID != "" && finding.ID != merged.ID {
				remap[finding.ID] = merged.ID
			}
			continue
		}
		indices[identityKey] = len(result)
		result = append(result, finding)
	}
	return result, remap
}

func canonicalizeRelations(relations []Relation, findingIDRemap map[string]string) []Relation {
	result := make([]Relation, 0, len(relations))
	indices := make(map[string]int, len(relations))
	for _, relation := range relations {
		if canonicalID := findingIDRemap[relation.FromID]; canonicalID != "" {
			relation.FromID = canonicalID
		}
		if canonicalID := findingIDRemap[relation.ToID]; canonicalID != "" {
			relation.ToID = canonicalID
		}
		key := strings.Join([]string{relation.FromID, relation.ToID, string(relation.Type)}, "\x00")
		if relation.FromID == "" || relation.ToID == "" || relation.Type == "" {
			key = "id:" + relation.ID
		}
		if index, exists := indices[key]; exists {
			previous := result[index]
			relation.ID = previous.ID
			if previous.Source != "" {
				relation.Source = previous.Source
			}
			relation.EvidenceIDs = uniqueReportStrings(append(append([]string(nil), previous.EvidenceIDs...), relation.EvidenceIDs...))
			result[index] = relation
			continue
		}
		indices[key] = len(result)
		result = append(result, relation)
	}
	return result
}

func uniqueReportStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

func mergeFindingTimestamp(previous, current string, earliest bool) string {
	if previous == "" {
		return current
	}
	if current == "" {
		return previous
	}
	previousTime, previousErr := time.Parse(time.RFC3339Nano, previous)
	currentTime, currentErr := time.Parse(time.RFC3339Nano, current)
	if previousErr != nil || currentErr != nil {
		return previous
	}
	if earliest && currentTime.Before(previousTime) || !earliest && currentTime.After(previousTime) {
		return current
	}
	return previous
}

func normalizeFindingIdentityText(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(value))), " ")
}

func parseFindingTimestamp(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, err
	}
	if parsed.IsZero() {
		return time.Time{}, fmt.Errorf("zero timestamp is not an observation time")
	}
	return parsed, nil
}

func requiresFindingLifecycleRationale(finding Finding) bool {
	return normalizeFindingLifecycle(finding.Status) == FindingStatusResolved ||
		normalizeFindingLifecycle(finding.Status) == FindingStatusFalsePos ||
		normalizeFindingLifecycle(finding.Status) == FindingStatusNotObserved ||
		finding.Classification == FindingNotApplicable
}

func classifyFinding(finding Finding, assessment ConfidenceAssessment, evidenceCount int) FindingClassification {
	if normalizeFindingLifecycle(finding.Status) == FindingStatusFalsePos {
		return FindingFalsePositive
	}
	if finding.Classification == FindingNotApplicable && strings.TrimSpace(finding.LifecycleRationale) != "" {
		return FindingNotApplicable
	}
	if evidenceCount == 0 || assessment.Class == ConfidenceUnknown || assessment.VerificationStatus == VerificationConflicted {
		return FindingInsufficientEvidence
	}
	if strings.EqualFold(strings.TrimSpace(finding.Severity), "informational") {
		return FindingInformationalObservation
	}
	if assessment.Class == ConfidenceVerified && assessment.VerificationStatus == VerificationVerified {
		return FindingConfirmed
	}
	return FindingPotentialIssue
}
