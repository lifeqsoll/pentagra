package webdiscovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"penta/internal/authprofile"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/security"
)

const maxAuthenticatedFunctionProbes = 32

type functionAccessOutcome struct {
	Path                  string `json:"path"`
	RouteEvidenceSource   string `json:"route_evidence_source"`
	AllowedActor          string `json:"allowed_actor"`
	AllowedRole           string `json:"allowed_role"`
	DeniedActor           string `json:"denied_actor"`
	DeniedRole            string `json:"denied_role"`
	AllowedStatus         int    `json:"allowed_status"`
	DeniedStatus          int    `json:"denied_status"`
	AllowedObservedStatus int    `json:"allowed_observed_status"`
	DeniedObservedStatus  int    `json:"denied_observed_status"`
	ResponseMatched       bool   `json:"response_matched"`
}

func (adapter Adapter) runAuthenticatedFunctionAccess(ctx context.Context, task scanner.Task, base *url.URL, addresses []netip.Addr, maxBody int64) scanner.ModuleResult {
	if adapter.AuthProfile == nil || adapter.AuthProfile.ID != task.AuthProfileID || adapter.CredentialLookup == nil || !hasActor(*adapter.AuthProfile, task.AuthActorID, task.AuthActorRole, task.AuthActorType) {
		return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "authenticated function comparison requires a valid runtime auth-profile actor"}
	}
	if !authProfileMatchesOrigin(adapter.AuthProfile.Origin, base) {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "auth-profile origin does not match the selected web target"}
	}
	if len(task.AuthFunctionProbes) == 0 || len(task.AuthFunctionProbes) > maxAuthenticatedFunctionProbes {
		return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "authenticated function task has no bounded mapped probes"}
	}
	seen := make(map[string]struct{}, len(task.AuthFunctionProbes))
	for _, probe := range task.AuthFunctionProbes {
		if !validAuthenticatedFunctionProbe(probe, *adapter.AuthProfile) {
			return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "authenticated function probe failed strict mapped same-origin GET validation"}
		}
		if _, duplicate := seen[probe.Path+"\x00"+probe.AllowedActorID+"\x00"+probe.DeniedActorID]; duplicate {
			return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "authenticated function task contains a duplicate actor comparison"}
		}
		seen[probe.Path+"\x00"+probe.AllowedActorID+"\x00"+probe.DeniedActorID] = struct{}{}
	}

	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	pageCount := 0
	lastRequestAt := time.Time{}
	for _, probe := range task.AuthFunctionProbes {
		if ctx.Err() != nil {
			return finishObjectAccess(ctx, result, nil, contextStatus(ctx), "authenticated function comparison stopped")
		}
		allowedActor := authActorByID(*adapter.AuthProfile, probe.AllowedActorID)
		deniedActor := authActorByID(*adapter.AuthProfile, probe.DeniedActorID)
		allowedTask := taskForAuthActor(task, allowedActor)
		deniedTask := taskForAuthActor(task, deniedActor)
		allowedPage, status, reason := adapter.fetchObjectAccessPage(ctx, allowedTask, base, probe.Path, addresses, maxBody, &pageCount, &lastRequestAt, &result)
		if status != "" {
			appendFunctionAccessSkip(&result, task, probe, "allowed-role baseline", reason)
			if status == report.ExecutionCancelled || status == report.ExecutionFailedTimeout {
				return finishObjectAccess(ctx, result, nil, status, "authenticated function comparison stopped")
			}
			result.Status = report.ExecutionPartial
			result.Reason = appendReason(result.Reason, reason)
			continue
		}
		if allowedPage == nil || allowedPage.status < 200 || allowedPage.status >= 300 {
			appendFunctionAccessSkip(&result, task, probe, "allowed-role baseline", "allowed-role actor did not return a successful GET response")
			result.Status = report.ExecutionPartial
			result.Reason = appendReason(result.Reason, "one or more allowed-role baselines were inconclusive")
			continue
		}
		deniedPage, status, reason := adapter.fetchObjectAccessPage(ctx, deniedTask, base, probe.Path, addresses, maxBody, &pageCount, &lastRequestAt, &result)
		if status != "" {
			appendFunctionAccessSkip(&result, task, probe, "denied-role comparison", reason)
			if status == report.ExecutionCancelled || status == report.ExecutionFailedTimeout {
				return finishObjectAccess(ctx, result, nil, status, "authenticated function comparison stopped")
			}
			result.Status = report.ExecutionPartial
			result.Reason = appendReason(result.Reason, reason)
			continue
		}
		if deniedPage == nil {
			appendFunctionAccessSkip(&result, task, probe, "denied-role comparison", "denied-role response had no usable metadata")
			result.Status = report.ExecutionPartial
			result.Reason = appendReason(result.Reason, "one or more denied-role comparisons were inconclusive")
			continue
		}

		outcome := functionAccessOutcome{
			Path: probe.Path, RouteEvidenceSource: probe.RouteEvidenceSource, AllowedActor: allowedActor.ID, AllowedRole: allowedActor.Role,
			DeniedActor: deniedActor.ID, DeniedRole: deniedActor.Role,
			AllowedStatus: allowedPage.status, DeniedStatus: deniedPage.status,
			AllowedObservedStatus: probe.AllowedObservedStatus, DeniedObservedStatus: probe.DeniedObservedStatus,
		}
		matched := false
		comparable := false
		if deniedPage.status >= 200 && deniedPage.status < 300 {
			allowedJSON, allowedOK := canonicalFunctionJSON(allowedPage)
			deniedJSON, deniedOK := canonicalFunctionJSON(deniedPage)
			if allowedOK && deniedOK {
				comparable = true
				matched = string(allowedJSON) == string(deniedJSON)
			}
		} else if deniedPage.status == 401 || deniedPage.status == 403 || deniedPage.status == 404 {
			comparable = true
		}
		outcome.ResponseMatched = matched
		if !comparable {
			appendFunctionAccessSkip(&result, task, probe, "response comparison", "responses were not comparable bounded JSON or the denied-role status was inconclusive")
			result.Status = report.ExecutionPartial
			result.Reason = appendReason(result.Reason, "one or more function responses were not safely comparable")
			continue
		}
		appendFunctionAccessOutcome(&result, task, outcome, matched)
	}
	return result
}

func taskForAuthActor(task scanner.Task, actor authprofile.Actor) scanner.Task {
	task.AuthActorID = actor.ID
	task.AuthActorRole = actor.Role
	task.AuthActorType = actor.Auth.Type
	return task
}

func validAuthenticatedFunctionProbe(probe scanner.AuthFunctionProbe, profile authprofile.Profile) bool {
	if !validAuthenticatedFunctionPath(probe.Path) || strings.ContainsAny(probe.Path, "{}") || (probe.RouteEvidenceSource != scanner.AuthFunctionRouteSourceOpenAPI && probe.RouteEvidenceSource != scanner.AuthFunctionRouteSourceSafeCrawler) || probe.AllowedRole == "" || probe.DeniedRole == "" || probe.AllowedRole == probe.DeniedRole || !successfulHTTPStatus(probe.AllowedObservedStatus) || (!successfulHTTPStatus(probe.DeniedObservedStatus) && !explicitFunctionDenialStatus(probe.DeniedObservedStatus)) || !profileExpectsFunctionAccess(profile, probe) {
		return false
	}
	allowed := authActorByID(profile, probe.AllowedActorID)
	denied := authActorByID(profile, probe.DeniedActorID)
	return allowed.ID != "" && denied.ID != "" && allowed.ID != denied.ID && allowed.Role == probe.AllowedRole && denied.Role == probe.DeniedRole && supportedAuthActor(allowed) && supportedAuthActor(denied)
}

func successfulHTTPStatus(status int) bool {
	return status >= 200 && status < 300
}

func explicitFunctionDenialStatus(status int) bool {
	return status == 401 || status == 403 || status == 404
}

func validAuthenticatedFunctionPath(path string) bool {
	return path == "/" || validAuthObjectAccessPath(path, false)
}

func profileExpectsFunctionAccess(profile authprofile.Profile, probe scanner.AuthFunctionProbe) bool {
	for _, expectation := range profile.FunctionAccess {
		if expectation.Path != probe.Path || !strings.EqualFold(expectation.Method, "GET") {
			continue
		}
		allowed, denied := false, false
		for _, role := range expectation.AllowRoles {
			allowed = allowed || role == probe.AllowedRole
		}
		for _, role := range expectation.DenyRoles {
			denied = denied || role == probe.DeniedRole
		}
		if allowed && denied {
			return true
		}
	}
	return false
}

func supportedAuthActor(actor authprofile.Actor) bool {
	return actor.Auth.Type == "bearer-env" || actor.Auth.Type == "cookie-env"
}

func canonicalFunctionJSON(response *page) ([]byte, bool) {
	if response == nil || response.status < 200 || response.status >= 300 || len(response.body) == 0 || len(response.body) > maxObjectCandidateBodyBytes || !isJSONMediaType(response.mediaType) {
		return nil, false
	}
	document, err := decodeUniqueObjectCandidateJSON(response.body)
	if err != nil {
		return nil, false
	}
	canonical, err := json.Marshal(document)
	return canonical, err == nil
}

func appendFunctionAccessOutcome(result *scanner.ModuleResult, task scanner.Task, outcome functionAccessOutcome, candidate bool) {
	encoded, _ := json.Marshal(outcome)
	key := stableID("authenticated-function-access", task.ID, outcome.Path, outcome.AllowedActor, outcome.DeniedActor)
	evidenceID := stableID("authenticated-function-evidence", key)
	rationale := "the explicitly denied role received a bounded JSON response matching the allowed-role baseline"
	if !candidate {
		rationale = "the denied-role request returned an authorization denial or a different bounded JSON response"
	}
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "authenticated_function_access_comparison", SourceTool: "PENTAGRA built-in authenticated function-access comparison",
		CollectorID: "penta-authenticated-function-access", SourceType: "active_probe", ObservationType: "role_function_access",
		SubjectID: key, Interpretation: rationale, Summary: "Explicit role expectation compared two bounded same-origin GET responses; response bodies and credentials were not retained",
		Content: string(encoded), CollectedAt: time.Now().UTC(), VerificationStatus: report.VerificationUnverified,
	})
	check := report.CheckResult{
		ID:       stableID("authenticated-function-check", key),
		Name:     "Authenticated function access comparison",
		ModuleID: authenticatedFunctionAccessModuleID, Required: true, Status: report.CheckCompleted, EvidenceIDs: []string{evidenceID},
	}
	result.Checks = append(result.Checks, check)
	if !candidate {
		return
	}
	result.Findings = append(result.Findings, report.Finding{
		ID:          stableID("authenticated-function-candidate", key),
		Title:       "Function access needs manual review",
		Description: "An actor in a role explicitly listed as denied received the same bounded JSON response as an allowed-role actor for this GET route. This is an unverified candidate: the configured role expectation may not reflect the application's intended policy.",
		Rationale:   rationale, Category: "access-control", Severity: "low", Asset: safeAssetAddress(task.Target, task.Port, outcome.Path),
		EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "PENTAGRA built-in authenticated function-access comparison",
		ConfidenceClass: report.ConfidenceInferred, ConfidenceRationale: rationale,
		VerificationStatus: report.VerificationUnverified, Classification: report.FindingPotentialIssue, Status: report.FindingStatusNew,
		Impact:      "If the configured role expectation is correct, a lower-privileged actor may be able to read a function response reserved for another role.",
		Remediation: "Confirm the intended role policy and enforce authorization for this function on every request.",
	})
}

func appendFunctionAccessSkip(result *scanner.ModuleResult, task scanner.Task, probe scanner.AuthFunctionProbe, phase, reason string) {
	checkID := stableID("authenticated-function-skip", task.ID, probe.Path, probe.AllowedActorID, probe.DeniedActorID, phase, reason)
	result.Checks = append(result.Checks, report.CheckResult{
		ID: checkID, Name: fmt.Sprintf("GET %s role access %s", probe.Path, phase), ModuleID: authenticatedFunctionAccessModuleID,
		Required: true, Status: report.CheckSkipped, SkipReason: security.Redact(reason),
	})
}

func appendReason(previous, next string) string {
	if previous == "" {
		return next
	}
	return previous + "; " + next
}
