package webdiscovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"

	"penta/internal/authprofile"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/security"
)

const (
	maxAuthenticatedObjectProbes = 32
	maxAuthenticatedObjectSample = 3
	maxAuthenticatedObjectPeers  = 8
	maxAuthenticatedObjectGets   = 128
)

type objectAccessOutcome struct {
	OwnerActor            string `json:"owner_actor"`
	PeerActor             string `json:"peer_actor"`
	ObjectSet             string `json:"object_set"`
	CollectionPath        string `json:"collection_path"`
	ObjectPathTemplate    string `json:"object_path_template"`
	ObjectReference       string `json:"object_reference"`
	ObjectSelectionSource string `json:"object_selection_source"`
	OwnerCollectionStatus int    `json:"owner_collection_status,omitempty"`
	OwnerDetailStatus     int    `json:"owner_detail_status,omitempty"`
	PeerCollectionStatus  int    `json:"peer_collection_status,omitempty"`
	PeerDetailStatus      int    `json:"peer_detail_status,omitempty"`
	ListedForPeer         bool   `json:"listed_for_peer,omitempty"`
	ResponseMatched       bool   `json:"response_matched,omitempty"`
}

func (adapter Adapter) runAuthenticatedObjectAccess(ctx context.Context, task scanner.Task, base *url.URL, addresses []netip.Addr, maxBody int64) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	if adapter.AuthProfile == nil || adapter.AuthProfile.ID != task.AuthProfileID || adapter.CredentialLookup == nil || !hasActor(*adapter.AuthProfile, task.AuthActorID, task.AuthActorRole, task.AuthActorType) {
		return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "authenticated object-access comparison requires a valid runtime auth-profile actor"}
	}
	if !authProfileMatchesOrigin(adapter.AuthProfile.Origin, base) {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "auth-profile origin does not match the selected web target"}
	}
	if len(task.AuthObjectProbes) == 0 || len(task.AuthObjectProbes) > maxAuthenticatedObjectProbes {
		return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "authenticated object-access task has no bounded route probes"}
	}
	seen := make(map[string]struct{}, len(task.AuthObjectProbes))
	for _, probe := range task.AuthObjectProbes {
		if !validAuthenticatedObjectProbe(probe) {
			return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "authenticated object-access route probe failed strict same-origin GET validation"}
		}
		key := probe.CollectionPath + "\x00" + probe.ObjectPathTemplate
		if _, duplicate := seen[key]; duplicate {
			return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "authenticated object-access task contains a duplicate route probe"}
		}
		seen[key] = struct{}{}
	}

	peers := make([]string, 0)
	for _, actor := range adapter.AuthProfile.Actors {
		if actor.ID != task.AuthActorID && actor.Role == task.AuthActorRole && (actor.Auth.Type == "bearer-env" || actor.Auth.Type == "cookie-env") {
			peers = append(peers, actor.ID)
		}
	}
	sort.Strings(peers)
	if len(peers) == 0 {
		return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "at least two supported actors with the same role are required for an object-access comparison"}
	}
	partialReasons := make([]string, 0, 3)
	if len(peers) > maxAuthenticatedObjectPeers {
		peers = peers[:maxAuthenticatedObjectPeers]
		partialReasons = append(partialReasons, "same-role peer comparison limit reached; remaining actors were not tested")
	}

	pageCount := 0
	lastRequestAt := time.Time{}
	for _, probe := range task.AuthObjectProbes {
		ownerTask := task
		ownerTask.AuthActorID = task.AuthActorID
		ownerTask.AuthActorRole = task.AuthActorRole
		ownerTask.AuthActorType = task.AuthActorType
		collectionPage, status, reason := adapter.fetchObjectAccessPage(ctx, ownerTask, base, probe.CollectionPath, addresses, maxBody, &pageCount, &lastRequestAt, &result)
		if status != "" {
			appendObjectAccessSkip(&result, task, probe, "owner-collection", "", reason)
			if status == report.ExecutionCancelled || status == report.ExecutionFailedTimeout {
				return finishObjectAccess(ctx, result, partialReasons, status, "authenticated object-access comparison stopped")
			}
			partialReasons = appendOnce(partialReasons, reason)
			continue
		}
		if collectionPage == nil || collectionPage.status < 200 || collectionPage.status >= 300 {
			appendObjectAccessSkip(&result, task, probe, "owner-collection", "", "owner collection did not return a successful GET response")
			partialReasons = appendOnce(partialReasons, "one or more owner collections did not return a usable response")
			continue
		}
		ownerCandidates, err := extractObjectCandidates(collectionPage.body, collectionPage.mediaType, probe.CollectionPath, probe.PathParameter, maxObjectCandidateCount)
		if err != nil {
			appendObjectAccessSkip(&result, task, probe, "owner-collection", "", "owner collection response was not a supported bounded JSON object list")
			partialReasons = appendOnce(partialReasons, "one or more object collections could not be parsed safely")
			continue
		}
		selectionSource := "owner collection auto-sample"
		seedIDs := authenticatedObjectSeedIDs(*adapter.AuthProfile, task.AuthActorID, probe.ObjectSet)
		if len(seedIDs) > 0 {
			selectionSource = "auth-profile ownership seed"
			candidatesByID := make(map[string]objectCandidate, len(ownerCandidates))
			for _, candidate := range ownerCandidates {
				candidatesByID[candidate.ID] = candidate
			}
			selected := make([]objectCandidate, 0, len(seedIDs))
			missingSeeds := false
			for _, seedID := range seedIDs {
				candidate, found := candidatesByID[seedID]
				if !found {
					missingSeeds = true
					continue
				}
				selected = append(selected, candidate)
			}
			if missingSeeds {
				partialReasons = appendOnce(partialReasons, "one or more configured ownership seeds were absent from the owner collection and were not compared")
			}
			ownerCandidates = selected
			if len(ownerCandidates) == 0 {
				appendObjectAccessSkip(&result, task, probe, "owner-collection", "", "configured ownership seeds were not present in the owner collection response")
				partialReasons = appendOnce(partialReasons, "configured ownership seeds could not be matched to the owner collection")
				continue
			}
		}
		if len(ownerCandidates) > maxAuthenticatedObjectSample {
			ownerCandidates = ownerCandidates[:maxAuthenticatedObjectSample]
			partialReasons = appendOnce(partialReasons, "object sample limit reached; remaining owner objects were not compared")
		}
		if len(ownerCandidates) == 0 {
			appendObjectAccessSkip(&result, task, probe, "owner-collection", "", "owner collection contained no supported object identifiers")
			partialReasons = appendOnce(partialReasons, "one or more owner collections contained no supported object identifiers")
			continue
		}

		for _, ownerCandidate := range ownerCandidates {
			if ctx.Err() != nil {
				return finishObjectAccess(ctx, result, partialReasons, contextStatus(ctx), "authenticated object-access comparison stopped")
			}
			ownerDetailPath, err := authenticatedObjectDetailPath(probe, ownerCandidate.ID)
			if err != nil {
				partialReasons = appendOnce(partialReasons, "one or more object identifiers could not be placed safely into a detail route")
				continue
			}
			objectReference, err := newOpaqueObjectReference()
			if err != nil {
				return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "authenticated object-access reference could not be generated securely"}
			}
			ownerDetailPage, status, reason := adapter.fetchObjectAccessPage(ctx, ownerTask, base, ownerDetailPath, addresses, maxBody, &pageCount, &lastRequestAt, &result)
			if status != "" {
				partialReasons = appendOnce(partialReasons, reason)
				appendObjectAccessSkip(&result, task, probe, "owner-detail", objectReference, "owner detail response was not available for comparison")
				if status == report.ExecutionCancelled || status == report.ExecutionFailedTimeout {
					return finishObjectAccess(ctx, result, partialReasons, status, "authenticated object-access comparison stopped")
				}
				continue
			}
			ownerDetail, ok := objectAccessDetailCandidate(ownerDetailPage, probe, ownerCandidate.ID)
			if !ok {
				appendObjectAccessSkip(&result, task, probe, "owner-detail", objectReference, "owner detail response did not identify the requested object as bounded JSON")
				partialReasons = appendOnce(partialReasons, "one or more owner detail responses were inconclusive")
				continue
			}

			for _, peerID := range peers {
				peerActor := authActorByID(*adapter.AuthProfile, peerID)
				peerTask := task
				peerTask.AuthActorID = peerActor.ID
				peerTask.AuthActorRole = peerActor.Role
				peerTask.AuthActorType = peerActor.Auth.Type
				peerCollectionPage, status, reason := adapter.fetchObjectAccessPage(ctx, peerTask, base, probe.CollectionPath, addresses, maxBody, &pageCount, &lastRequestAt, &result)
				if status != "" {
					appendObjectAccessSkip(&result, task, probe, "peer-collection-"+peerID, objectReference, "peer collection response was not available for comparison")
					partialReasons = appendOnce(partialReasons, reason)
					if status == report.ExecutionCancelled || status == report.ExecutionFailedTimeout {
						return finishObjectAccess(ctx, result, partialReasons, status, "authenticated object-access comparison stopped")
					}
					continue
				}
				if peerCollectionPage == nil || peerCollectionPage.status < 200 || peerCollectionPage.status >= 300 {
					appendObjectAccessSkip(&result, task, probe, "peer-collection-"+peerID, objectReference, "peer collection did not return a successful GET response")
					partialReasons = appendOnce(partialReasons, "one or more peer collections did not return a usable response")
					continue
				}
				peerCandidates, err := extractObjectCandidates(peerCollectionPage.body, peerCollectionPage.mediaType, probe.CollectionPath, probe.PathParameter, maxObjectCandidateCount)
				if err != nil {
					appendObjectAccessSkip(&result, task, probe, "peer-collection-"+peerID, objectReference, "peer collection response was not a supported bounded JSON object list")
					partialReasons = appendOnce(partialReasons, "one or more peer collections could not be parsed safely")
					continue
				}
				if objectCandidateExists(peerCandidates, ownerCandidate.ID) {
					outcome := objectAccessOutcome{
						OwnerActor: task.AuthActorID, PeerActor: peerID, ObjectSet: probe.ObjectSet,
						CollectionPath: probe.CollectionPath, ObjectPathTemplate: probe.ObjectPathTemplate,
						ObjectReference: objectReference, ObjectSelectionSource: selectionSource,
						OwnerCollectionStatus: collectionPage.status, OwnerDetailStatus: ownerDetailPage.status,
						PeerCollectionStatus: peerCollectionPage.status, ListedForPeer: true,
					}
					appendObjectAccessOutcome(&result, task, outcome, report.CheckCompleted, "object is present in the peer collection", false)
					continue
				}

				peerDetailPage, status, reason := adapter.fetchObjectAccessPage(ctx, peerTask, base, ownerDetailPath, addresses, maxBody, &pageCount, &lastRequestAt, &result)
				if status != "" {
					appendObjectAccessSkip(&result, task, probe, "peer-detail-"+peerID, objectReference, "peer detail response was not available for comparison")
					partialReasons = appendOnce(partialReasons, reason)
					if status == report.ExecutionCancelled || status == report.ExecutionFailedTimeout {
						return finishObjectAccess(ctx, result, partialReasons, status, "authenticated object-access comparison stopped")
					}
					continue
				}
				if peerDetailPage == nil {
					appendObjectAccessSkip(&result, task, probe, "peer-detail-"+peerID, objectReference, "peer detail response contained no usable metadata")
					partialReasons = appendOnce(partialReasons, "one or more peer detail responses were inconclusive")
					continue
				}
				if peerDetailPage.status == 401 || peerDetailPage.status == 403 || peerDetailPage.status == 404 {
					outcome := objectAccessOutcome{
						OwnerActor: task.AuthActorID, PeerActor: peerID, ObjectSet: probe.ObjectSet,
						CollectionPath: probe.CollectionPath, ObjectPathTemplate: probe.ObjectPathTemplate,
						ObjectReference: objectReference, ObjectSelectionSource: selectionSource,
						OwnerCollectionStatus: collectionPage.status, OwnerDetailStatus: ownerDetailPage.status,
						PeerCollectionStatus: peerCollectionPage.status, PeerDetailStatus: peerDetailPage.status,
					}
					appendObjectAccessOutcome(&result, task, outcome, report.CheckCompleted, "peer detail returned an authorization denial or not-found response", false)
					continue
				}
				if peerDetailPage.status < 200 || peerDetailPage.status >= 300 {
					appendObjectAccessSkip(&result, task, probe, "peer-detail-"+peerID, objectReference, "peer detail returned an inconclusive HTTP status")
					partialReasons = appendOnce(partialReasons, "one or more peer detail responses were inconclusive")
					continue
				}
				peerDetail, ok := objectAccessDetailCandidate(peerDetailPage, probe, ownerCandidate.ID)
				if !ok {
					appendObjectAccessSkip(&result, task, probe, "peer-detail-"+peerID, objectReference, "peer detail response could not be tied to the requested object")
					partialReasons = appendOnce(partialReasons, "one or more peer detail responses were inconclusive")
					continue
				}
				matched := peerDetail.Fingerprint == ownerDetail.Fingerprint
				outcome := objectAccessOutcome{
					OwnerActor: task.AuthActorID, PeerActor: peerID, ObjectSet: probe.ObjectSet,
					CollectionPath: probe.CollectionPath, ObjectPathTemplate: probe.ObjectPathTemplate,
					ObjectReference: objectReference, ObjectSelectionSource: selectionSource,
					OwnerCollectionStatus: collectionPage.status, OwnerDetailStatus: ownerDetailPage.status,
					PeerCollectionStatus: peerCollectionPage.status, PeerDetailStatus: responseStatus(peerDetailPage),
					ResponseMatched: matched,
				}
				if matched {
					appendObjectAccessOutcome(&result, task, outcome, report.CheckCompleted, "peer detail returned the same object identifier and canonical response; ownership policy needs manual confirmation", true)
				} else {
					appendObjectAccessOutcome(&result, task, outcome, report.CheckCompleted, "peer detail returned the requested identifier with a different canonical object response", false)
				}
			}
		}
	}
	if len(partialReasons) > 0 {
		result.Status = report.ExecutionPartial
		result.Reason = strings.Join(partialReasons, "; ")
	}
	return result
}

func authenticatedObjectSeedIDs(profile authprofile.Profile, actorID, objectSet string) []string {
	var ids []string
	for _, seed := range profile.OptionalSeeds {
		if seed.ActorID == actorID && seed.ObjectSet == objectSet {
			ids = append(ids, seed.ObjectIDs...)
		}
	}
	sort.Strings(ids)
	unique := ids[:0]
	for _, id := range ids {
		if len(unique) == 0 || unique[len(unique)-1] != id {
			unique = append(unique, id)
		}
	}
	return unique
}

func validAuthenticatedObjectProbe(probe scanner.AuthObjectProbe) bool {
	if !validObjectCandidateField(probe.ObjectSet) || isSensitiveObjectCandidateField(probe.ObjectSet) || !validAuthObjectAccessPath(probe.CollectionPath, false) || !validAuthObjectAccessPath(probe.ObjectPathTemplate, true) || !validObjectCandidateField(probe.PathParameter) || isSensitiveObjectCandidateField(probe.PathParameter) {
		return false
	}
	segments := strings.Split(strings.Trim(probe.CollectionPath, "/"), "/")
	if len(segments) == 0 || segments[len(segments)-1] != probe.ObjectSet || probe.ObjectPathTemplate != probe.CollectionPath+"/{"+probe.PathParameter+"}" {
		return false
	}
	return true
}

func validAuthObjectAccessPath(raw string, allowTemplate bool) bool {
	if raw == "" || len(raw) > 512 || !strings.HasPrefix(raw, "/") || strings.ContainsAny(raw, "?#%\\") || strings.Contains(raw, "//") {
		return false
	}
	for _, segment := range strings.Split(strings.Trim(raw, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		if strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
			parameter := segment[1 : len(segment)-1]
			if !allowTemplate || !validObjectCandidateField(parameter) || isSensitiveObjectCandidateField(parameter) {
				return false
			}
			continue
		}
		for _, character := range segment {
			if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune("._~-", character)) {
				return false
			}
		}
		if isSensitiveObjectAccessSegment(segment) {
			return false
		}
	}
	return true
}

func isSensitiveObjectAccessSegment(value string) bool {
	switch strings.ToLower(value) {
	case "token", "secret", "password", "passwd", "session", "auth", "credential", "key", "checkout", "purchase", "payment", "transfer", "delete", "remove", "unsubscribe", "logout", "send", "invite", "confirm", "activate", "update", "edit", "create", "add", "cancel":
		return true
	default:
		return false
	}
}

func (adapter Adapter) fetchObjectAccessPage(ctx context.Context, task scanner.Task, base *url.URL, path string, addresses []netip.Addr, maxBody int64, pageCount *int, lastRequestAt *time.Time, result *scanner.ModuleResult) (*page, report.ExecutionStatus, string) {
	if *pageCount >= maxAuthenticatedObjectGets {
		return nil, report.ExecutionPartial, "authenticated object-access request budget reached"
	}
	endpoint, err := base.Parse(path)
	if err != nil || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || normalizedOrigin(endpoint) != normalizedOrigin(base) {
		return nil, report.ExecutionDeniedScope, "authenticated object-access route escaped the selected origin"
	}
	return adapter.fetchGET(ctx, task, crawlItem{url: endpoint}, addresses, maxBody, maxAuthenticatedObjectGets, pageCount, lastRequestAt, result)
}

func authenticatedObjectDetailPath(probe scanner.AuthObjectProbe, id string) (string, error) {
	if _, ok := scalarObjectCandidateID(id); !ok {
		return "", errors.New("object identifier is not a safe path segment")
	}
	return strings.Replace(probe.ObjectPathTemplate, "{"+probe.PathParameter+"}", url.PathEscape(id), 1), nil
}

func newOpaqueObjectReference() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return "object-" + hex.EncodeToString(value[:]), nil
}

func objectAccessDetailCandidate(response *page, probe scanner.AuthObjectProbe, expectedID string) (objectCandidate, bool) {
	if response == nil || response.status < 200 || response.status >= 300 {
		return objectCandidate{}, false
	}
	candidates, err := extractObjectCandidates(response.body, response.mediaType, probe.ObjectPathTemplate, probe.PathParameter, 1)
	if err != nil || len(candidates) != 1 || candidates[0].ID != expectedID {
		return objectCandidate{}, false
	}
	return candidates[0], true
}

func objectCandidateExists(candidates []objectCandidate, id string) bool {
	for _, candidate := range candidates {
		if candidate.ID == id {
			return true
		}
	}
	return false
}

func authActorByID(profile authprofile.Profile, id string) authprofile.Actor {
	for _, actor := range profile.Actors {
		if actor.ID == id {
			return actor
		}
	}
	return authprofile.Actor{}
}

func responseStatus(response *page) int {
	if response == nil {
		return 0
	}
	return response.status
}

func appendObjectAccessOutcome(result *scanner.ModuleResult, task scanner.Task, outcome objectAccessOutcome, status report.CheckStatus, rationale string, candidate bool) {
	encoded, _ := json.Marshal(outcome)
	evidenceID := stableID("authenticated-object-access-evidence", task.ID, outcome.ObjectReference, outcome.PeerActor, rationale)
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "authenticated_object_access_comparison", SourceTool: "PENTAGRA built-in authenticated object-access comparison",
		CollectorID: "penta-authenticated-object-access", SourceType: "active_probe", ObservationType: "same_role_object_access",
		SubjectID: outcome.ObjectReference, Interpretation: rationale, Summary: "Bounded same-role authenticated GET comparison; response bodies and raw object identifiers were not retained",
		Content: string(encoded), CollectedAt: time.Now().UTC(), VerificationStatus: report.VerificationUnverified,
	})
	checkID := stableID("authenticated-object-access-check", task.ID, outcome.ObjectReference, outcome.PeerActor)
	result.Checks = append(result.Checks, report.CheckResult{
		ID: checkID, Name: fmt.Sprintf("GET %s owner/peer comparison (%s/%s)", outcome.ObjectPathTemplate, outcome.OwnerActor, outcome.PeerActor),
		ModuleID: authenticatedObjectAccessModuleID, Required: true, Status: status, EvidenceIDs: []string{evidenceID},
	})
	if !candidate {
		return
	}
	result.Findings = append(result.Findings, report.Finding{
		ID:          stableID("authenticated-object-access-candidate", task.ID, outcome.ObjectReference, outcome.PeerActor),
		Title:       "Cross-account object access needs manual review",
		Description: "A same-role peer actor fetched an object absent from its own collection, and the bounded detail response matched the owner's response. This is a candidate only: the application may intentionally expose shared objects, and PENTAGRA cannot infer ownership policy from these responses.",
		Rationale:   rationale, Category: "access-control", Severity: "low", CWE: "CWE-639", Asset: safeAssetAddress(task.Target, task.Port, outcome.ObjectPathTemplate),
		EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "PENTAGRA built-in authenticated object-access comparison",
		ConfidenceClass: report.ConfidenceInferred, ConfidenceRationale: rationale,
		VerificationStatus: report.VerificationUnverified, Classification: report.FindingPotentialIssue, Status: report.FindingStatusNew,
		Impact:      "If the resource is intended to be private to its owner, another authenticated account may be able to read it by object identifier.",
		Remediation: "Confirm the intended sharing policy and enforce object ownership or explicit authorization on every object-level read.",
	})
}

func appendObjectAccessSkip(result *scanner.ModuleResult, task scanner.Task, probe scanner.AuthObjectProbe, phase, reference, reason string) {
	identifier := stableID("authenticated-object-access-skip", task.ID, probe.ObjectPathTemplate, phase, reference, reason)
	result.Checks = append(result.Checks, report.CheckResult{
		ID: identifier, Name: "Authenticated object-access comparison " + phase, ModuleID: authenticatedObjectAccessModuleID,
		Required: true, Status: report.CheckSkipped, SkipReason: security.Redact(reason),
	})
}

func finishObjectAccess(ctx context.Context, result scanner.ModuleResult, partialReasons []string, status report.ExecutionStatus, reason string) scanner.ModuleResult {
	if len(partialReasons) > 0 {
		result.Reason = strings.Join(partialReasons, "; ")
		if status == report.ExecutionCompleted {
			status = report.ExecutionPartial
		}
	}
	if status == "" {
		status = report.ExecutionPartial
	}
	if ctx.Err() != nil && status == report.ExecutionCompleted {
		status = contextStatus(ctx)
	}
	result.Status = status
	if result.Reason == "" {
		result.Reason = reason
	}
	return result
}
