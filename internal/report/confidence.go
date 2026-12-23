package report

import (
	"fmt"
	"sort"
	"strings"
)

// ConfidenceClass describes the evidence basis for a claim. It is qualitative
// because a numeric score is not meaningful without a calibrated probability
// model.
type ConfidenceClass string

const (
	ConfidenceUnknown      ConfidenceClass = "unknown"
	ConfidenceSelfReported ConfidenceClass = "self-reported"
	ConfidenceInferred     ConfidenceClass = "inferred"
	ConfidenceCorroborated ConfidenceClass = "corroborated"
	ConfidenceVerified     ConfidenceClass = "verified"
)

// VerificationStatus is independent of severity and records whether a claim
// has been checked beyond the observation that produced it.
type VerificationStatus string

const (
	VerificationUnknown       VerificationStatus = "unknown"
	VerificationUnverified    VerificationStatus = "unverified"
	VerificationVerified      VerificationStatus = "verified"
	VerificationConflicted    VerificationStatus = "conflicted"
	VerificationNotApplicable VerificationStatus = "not_applicable"
)

const EvidenceSourceSelfReported = "self_reported"

// These collectors perform explicit protocol exchanges implemented by
// PENTAGRA. Adapter-provided class/status labels alone never establish
// verification; the provenance must identify one of these concrete methods.
const (
	EvidenceCollectorFTPProbe        = "penta-ftp-probe"
	EvidenceCollectorRedisProbe      = "penta-redis-probe"
	EvidenceCollectorSQLDifferential = "penta-web-sql-differential"
)

var trustedVerificationCollectors = map[string]struct{}{
	EvidenceCollectorFTPProbe:        {},
	EvidenceCollectorRedisProbe:      {},
	EvidenceCollectorSQLDifferential: {},
}

type ConfidenceAssessment struct {
	Class              ConfidenceClass
	VerificationStatus VerificationStatus
	Rationale          string
}

// ClassifyConfidence applies one policy to evidence for a single claim.
// Repeated records from one collector, or repeated self-reported statements
// from multiple adapters, do not count as independent corroboration.
func ClassifyConfidence(evidence []Evidence, claim string) ConfidenceClass {
	claim = strings.TrimSpace(claim)
	if claim == "" {
		return ConfidenceUnknown
	}
	var matched, hasSelfReported bool
	collectors := make(map[string]struct{})
	sources := make(map[string]struct{})
	for _, item := range evidence {
		if strings.TrimSpace(item.Interpretation) != claim {
			continue
		}
		matched = true
		if trustedVerificationEvidence(item) {
			return ConfidenceVerified
		}
		if item.SourceType == EvidenceSourceSelfReported {
			hasSelfReported = true
			continue
		}
		collector := strings.TrimSpace(item.CollectorID)
		source := strings.TrimSpace(item.SourceType)
		if collector == "" || source == "" {
			continue
		}
		collectors[collector] = struct{}{}
		sources[source] = struct{}{}
	}
	if !matched {
		return ConfidenceUnknown
	}
	if len(collectors) >= 2 && len(sources) >= 2 {
		return ConfidenceCorroborated
	}
	if len(collectors) > 0 {
		return ConfidenceInferred
	}
	if hasSelfReported {
		return ConfidenceSelfReported
	}
	return ConfidenceUnknown
}

// AssessConfidence evaluates all retained observations for one subject and
// observation type. Contradictory values remain attached to their evidence
// and produce an explicit conflicted status instead of a last-write winner.
func AssessConfidence(evidence []Evidence, subjectID, observationType, claim string) ConfidenceAssessment {
	matched := make([]Evidence, 0)
	values := make(map[string]struct{})
	for _, item := range evidence {
		if strings.TrimSpace(item.SubjectID) != strings.TrimSpace(subjectID) || strings.TrimSpace(item.ObservationType) != strings.TrimSpace(observationType) {
			continue
		}
		matched = append(matched, item)
		if observed := strings.TrimSpace(item.ObservedValue); observed != "" {
			values[observed] = struct{}{}
		}
	}
	if len(values) > 1 {
		return ConfidenceAssessment{
			Class: ConfidenceUnknown, VerificationStatus: VerificationConflicted,
			Rationale: "Evidence sources report different observed values for the same subject and observation type.",
		}
	}
	class := ClassifyConfidence(matched, claim)
	status := VerificationUnknown
	if class != ConfidenceUnknown {
		status = VerificationUnverified
	}
	if class == ConfidenceVerified {
		status = VerificationVerified
	}
	return ConfidenceAssessment{Class: class, VerificationStatus: status, Rationale: ConfidenceRationale(class)}
}

// ApplyConfidencePolicy replaces supplied confidence labels with assessments
// derived from evidence provenance and linked observation values. Scores are
// cleared because there is no calibrated probability model.
func ApplyConfidencePolicy(evidence []Evidence, assets []Asset, findings []Finding, relations []Relation) ([]Evidence, []Asset, []Finding, []Relation) {
	evidence = append([]Evidence(nil), evidence...)
	evidenceIndex := indexConfidenceEvidence(evidence)
	for index := range evidence {
		assessment := assessEvidenceRecord(evidenceIndex, evidence[index])
		evidence[index].ConfidenceClass = assessment.Class
		evidence[index].ConfidenceRationale = assessment.Rationale
		evidence[index].VerificationStatus = assessment.VerificationStatus
	}

	assets = append([]Asset(nil), assets...)
	for index := range assets {
		assets[index].Confidence = 0
		assessment := assessLinkedEvidence(evidenceIndex, assets[index].EvidenceIDs)
		applyConfidenceAssessment(&assets[index].ConfidenceClass, &assets[index].ConfidenceRationale, &assets[index].VerificationStatus, assessment)
		assets[index].Services = append([]Service(nil), assets[index].Services...)
		for serviceIndex := range assets[index].Services {
			service := &assets[index].Services[serviceIndex]
			service.Confidence = 0
			assessment := assessLinkedEvidence(evidenceIndex, service.EvidenceIDs)
			applyConfidenceAssessment(&service.ConfidenceClass, &service.ConfidenceRationale, &service.VerificationStatus, assessment)
		}
	}

	findings = append([]Finding(nil), findings...)
	for index := range findings {
		finding := &findings[index]
		finding.Confidence = 0
		finding.Status = normalizeFindingLifecycle(finding.Status)
		ids := append([]string(nil), finding.EvidenceIDs...)
		if finding.EvidenceID != "" {
			ids = append(ids, finding.EvidenceID)
		}
		assessment := assessLinkedEvidence(evidenceIndex, ids)
		applyConfidenceAssessment(&finding.ConfidenceClass, &finding.ConfidenceRationale, &finding.VerificationStatus, assessment)
		finding.Classification = classifyFinding(*finding, assessment, linkedEvidenceCount(evidenceIndex, ids))
	}

	relations = append([]Relation(nil), relations...)
	for index := range relations {
		relations[index].Confidence = 0
		assessment := assessLinkedEvidence(evidenceIndex, relations[index].EvidenceIDs)
		applyConfidenceAssessment(&relations[index].ConfidenceClass, &relations[index].ConfidenceRationale, &relations[index].VerificationStatus, assessment)
	}
	return evidence, assets, findings, relations
}

type evidenceClaimGroup struct {
	subjectID       string
	observationType string
}

type confidenceEvidenceIndex struct {
	all                  []Evidence
	byID                 map[string][]int
	byTrimmedID          map[string][]int
	bySubjectObservation map[evidenceClaimGroup][]int
}

func indexConfidenceEvidence(evidence []Evidence) confidenceEvidenceIndex {
	index := confidenceEvidenceIndex{
		all:                  evidence,
		byID:                 make(map[string][]int, len(evidence)),
		byTrimmedID:          make(map[string][]int, len(evidence)),
		bySubjectObservation: make(map[evidenceClaimGroup][]int, len(evidence)),
	}
	for position, item := range evidence {
		index.byID[item.ID] = append(index.byID[item.ID], position)
		index.byTrimmedID[strings.TrimSpace(item.ID)] = append(index.byTrimmedID[strings.TrimSpace(item.ID)], position)
		key := evidenceClaimGroup{subjectID: strings.TrimSpace(item.SubjectID), observationType: strings.TrimSpace(item.ObservationType)}
		index.bySubjectObservation[key] = append(index.bySubjectObservation[key], position)
	}
	return index
}

func (index confidenceEvidenceIndex) evidenceForSubjectObservation(subjectID, observationType string) []Evidence {
	positions := index.bySubjectObservation[evidenceClaimGroup{
		subjectID: strings.TrimSpace(subjectID), observationType: strings.TrimSpace(observationType),
	}]
	result := make([]Evidence, 0, len(positions))
	for _, position := range positions {
		result = append(result, index.all[position])
	}
	return result
}

func (index confidenceEvidenceIndex) linkedEvidence(references []string) []Evidence {
	if len(references) == 0 {
		return nil
	}
	referenceSet := make(map[string]struct{}, len(references))
	positions := make([]int, 0, len(references))
	for _, id := range references {
		if _, exists := referenceSet[id]; exists {
			continue
		}
		referenceSet[id] = struct{}{}
		positions = append(positions, index.byID[id]...)
	}
	sort.Ints(positions)
	linked := make([]Evidence, 0, len(positions))
	for _, position := range positions {
		linked = append(linked, index.all[position])
	}
	return linked
}

func linkedEvidenceCount(index confidenceEvidenceIndex, references []string) int {
	ids := make(map[string]struct{}, len(references))
	for _, id := range references {
		ids[strings.TrimSpace(id)] = struct{}{}
	}
	count := 0
	for id := range ids {
		count += len(index.byTrimmedID[id])
	}
	return count
}

func assessEvidenceRecord(index confidenceEvidenceIndex, item Evidence) ConfidenceAssessment {
	if strings.TrimSpace(item.Interpretation) == "" {
		return ConfidenceAssessment{Class: ConfidenceUnknown, VerificationStatus: VerificationUnknown, Rationale: ConfidenceRationale(ConfidenceUnknown)}
	}
	group := index.evidenceForSubjectObservation(item.SubjectID, item.ObservationType)
	if item.SourceType == EvidenceSourceSelfReported {
		assessment := assessEvidenceClaim(group, item.SubjectID, item.ObservationType, item.Interpretation)
		if assessment.VerificationStatus == VerificationConflicted {
			return assessment
		}
		return ConfidenceAssessment{Class: ConfidenceSelfReported, VerificationStatus: VerificationUnverified, Rationale: ConfidenceRationale(ConfidenceSelfReported)}
	}
	return assessEvidenceClaim(group, item.SubjectID, item.ObservationType, item.Interpretation)
}

func assessEvidenceClaim(evidence []Evidence, subjectID, observationType, claim string) ConfidenceAssessment {
	claim = strings.TrimSpace(claim)
	if claim == "" {
		return ConfidenceAssessment{Class: ConfidenceUnknown, VerificationStatus: VerificationUnknown, Rationale: ConfidenceRationale(ConfidenceUnknown)}
	}
	var matched []Evidence
	values := make(map[string]struct{})
	for _, item := range evidence {
		if strings.TrimSpace(item.SubjectID) != strings.TrimSpace(subjectID) {
			continue
		}
		if strings.TrimSpace(item.ObservationType) != strings.TrimSpace(observationType) {
			continue
		}
		if observed := strings.TrimSpace(item.ObservedValue); observed != "" {
			values[observed] = struct{}{}
		}
		if strings.TrimSpace(item.Interpretation) == claim {
			matched = append(matched, item)
		}
	}
	if len(values) > 1 {
		return ConfidenceAssessment{
			Class: ConfidenceUnknown, VerificationStatus: VerificationConflicted,
			Rationale: "Evidence sources report different observed values for the same subject and observation type.",
		}
	}
	class := ClassifyConfidence(matched, claim)
	status := VerificationUnknown
	if class != ConfidenceUnknown {
		status = VerificationUnverified
	}
	if class == ConfidenceVerified {
		status = VerificationVerified
	}
	return ConfidenceAssessment{Class: class, VerificationStatus: status, Rationale: ConfidenceRationale(class)}
}

func trustedVerificationEvidence(item Evidence) bool {
	if item.Imported || item.SourceType != "verification" ||
		strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.SubjectID) == "" ||
		strings.TrimSpace(item.ObservationType) == "" || strings.TrimSpace(item.ObservedValue) == "" ||
		strings.TrimSpace(item.Interpretation) == "" {
		return false
	}
	_, trusted := trustedVerificationCollectors[strings.TrimSpace(item.CollectorID)]
	return trusted
}

func assessLinkedEvidence(index confidenceEvidenceIndex, references []string) ConfidenceAssessment {
	if len(references) == 0 {
		return ConfidenceAssessment{Class: ConfidenceUnknown, VerificationStatus: VerificationUnknown, Rationale: ConfidenceRationale(ConfidenceUnknown)}
	}
	linked := index.linkedEvidence(references)
	if len(linked) == 0 {
		return ConfidenceAssessment{Class: ConfidenceUnknown, VerificationStatus: VerificationUnknown, Rationale: ConfidenceRationale(ConfidenceUnknown)}
	}
	type claimKey struct{ subject, observationType, interpretation string }
	claims := make(map[claimKey][]Evidence)
	for _, item := range linked {
		if claim := strings.TrimSpace(item.Interpretation); claim != "" {
			key := claimKey{strings.TrimSpace(item.SubjectID), strings.TrimSpace(item.ObservationType), claim}
			claims[key] = append(claims[key], item)
			if assessment := assessEvidenceClaim(linked, key.subject, key.observationType, claim); assessment.VerificationStatus == VerificationConflicted {
				return assessment
			}
		}
	}
	if len(claims) == 0 {
		return ConfidenceAssessment{Class: ConfidenceUnknown, VerificationStatus: VerificationUnknown, Rationale: ConfidenceRationale(ConfidenceUnknown)}
	}
	worst := ConfidenceVerified
	for _, claimEvidence := range claims {
		claim := strings.TrimSpace(claimEvidence[0].Interpretation)
		class := ClassifyConfidence(claimEvidence, claim)
		if confidenceRank(class) < confidenceRank(worst) {
			worst = class
		}
	}
	status := VerificationUnverified
	if worst == ConfidenceUnknown {
		status = VerificationUnknown
	} else if worst == ConfidenceVerified {
		status = VerificationVerified
	}
	return ConfidenceAssessment{Class: worst, VerificationStatus: status, Rationale: ConfidenceRationale(worst)}
}

func confidenceRank(class ConfidenceClass) int {
	switch class {
	case ConfidenceSelfReported:
		return 1
	case ConfidenceInferred:
		return 2
	case ConfidenceCorroborated:
		return 3
	case ConfidenceVerified:
		return 4
	default:
		return 0
	}
}

func applyConfidenceAssessment(class *ConfidenceClass, rationale *string, status *VerificationStatus, assessment ConfidenceAssessment) {
	*class = assessment.Class
	*rationale = assessment.Rationale
	*status = assessment.VerificationStatus
}

func ConfidenceRationale(class ConfidenceClass) string {
	switch class {
	case ConfidenceSelfReported:
		return "The claim is based on a statement made by the observed service and may be spoofed."
	case ConfidenceInferred:
		return "The claim is inferred from one indirect evidence source."
	case ConfidenceCorroborated:
		return "The claim is supported by multiple independent evidence sources."
	case ConfidenceVerified:
		return "The claim was confirmed by an explicit verification method."
	default:
		return "There is not enough evidence to assign a confidence classification."
	}
}

func normalizeAssessment(class *ConfidenceClass, rationale *string, status *VerificationStatus) {
	if *class == "" {
		*class = ConfidenceUnknown
	}
	if *rationale == "" {
		*rationale = ConfidenceRationale(*class)
	}
	if *status == "" {
		switch *class {
		case ConfidenceVerified:
			*status = VerificationVerified
		case ConfidenceUnknown:
			*status = VerificationUnknown
		default:
			*status = VerificationUnverified
		}
	}
}

func validConfidenceClass(class ConfidenceClass) bool {
	switch class {
	case ConfidenceUnknown, ConfidenceSelfReported, ConfidenceInferred, ConfidenceCorroborated, ConfidenceVerified:
		return true
	default:
		return false
	}
}

func validVerificationStatus(status VerificationStatus) bool {
	switch status {
	case VerificationUnknown, VerificationUnverified, VerificationVerified, VerificationConflicted, VerificationNotApplicable:
		return true
	default:
		return false
	}
}

func validateAssessment(path string, class ConfidenceClass, status VerificationStatus) error {
	if class != "" && !validConfidenceClass(class) {
		return fmt.Errorf("%s.confidence_class is invalid", path)
	}
	if status != "" && !validVerificationStatus(status) {
		return fmt.Errorf("%s.verification_status is invalid", path)
	}
	return nil
}
