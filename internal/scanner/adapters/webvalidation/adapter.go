// Package webvalidation implements bounded, evidence-backed parameter checks.
// It sends no SQL statements, extracts no data, and uses only an inert HTML
// marker for XSS reflection checks.
package webvalidation

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"penta/internal/report"
	"penta/internal/requestgate"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
)

const (
	moduleID       = "web-parameter-validation"
	taskMethod     = "GET"
	maxProbeRoutes = 32
	maxBodyBytes   = 64 << 10
	maxHeaderBytes = 32 << 10
	maxProbeWait   = 5 * time.Second
)

var actionLikePathSegments = map[string]struct{}{
	"logout": {}, "delete": {}, "remove": {}, "destroy": {}, "purchase": {}, "checkout": {}, "payment": {},
	"transfer": {}, "send": {}, "subscribe": {}, "unsubscribe": {}, "activate": {}, "deactivate": {},
	"reset": {}, "verify": {}, "invite": {}, "confirm": {}, "approve": {}, "cancel": {}, "enable": {},
	"disable": {}, "submit": {}, "create": {}, "update": {},
}

var sensitivePathSegments = map[string]struct{}{
	"auth": {}, "authorization": {}, "password": {}, "passwd": {}, "secret": {}, "token": {}, "apikey": {},
	"key": {}, "session": {}, "sid": {}, "signature": {}, "reset": {}, "verify": {}, "invite": {},
}

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Adapter struct {
	Resolver           Resolver
	ResponseHeaderWait time.Duration
}

type safeResponse struct {
	status              int
	mediaType           string
	body                []byte
	fingerprint         string
	location            string
	requestAttempted    bool
	attemptCheckpointed bool
}

type probeState struct {
	addresses     []netip.Addr
	lastRequestAt time.Time
}

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	if ctx == nil {
		ctx = context.Background()
	}
	if task.ModuleID != moduleID || task.Action != scope.ActionActive || task.Category != "http" || !strings.EqualFold(task.Method, taskMethod) || !task.Target.Networkable() {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "web parameter validation requires an explicitly scoped HTTP GET task"}
	}
	if task.Timeout <= 0 || task.Rate < 1 || task.Concurrency < 1 {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "web parameter validation requires a positive timeout, rate, and concurrency"}
	}
	if len(task.WebProbeTargets) == 0 {
		return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "no discovered route parameters were selected for validation"}
	}
	probeCtx, cancel := context.WithTimeout(ctx, task.Timeout)
	defer cancel()
	state := probeState{}
	var partialReasons []string
	targets := task.WebProbeTargets
	if len(targets) > maxProbeRoutes {
		targets = targets[:maxProbeRoutes]
		partialReasons = append(partialReasons, "web parameter route limit reached")
	}
	for _, candidate := range targets {
		if err := probeCtx.Err(); err != nil {
			return interrupted(probeCtx, result, "web parameter validation")
		}
		endpoint, port, err := validateEndpoint(task, candidate.URL)
		if err != nil {
			addSkipped(&result, task, candidate, "route is outside the exact authorized origin or has unsafe URL components")
			partialReasons = appendOnce(partialReasons, "one or more route parameters were skipped by origin validation")
			continue
		}
		parameter := strings.TrimSpace(candidate.Parameter)
		if !validParameter(parameter) || sensitiveParameter(parameter) {
			addSkipped(&result, task, candidate, "credential-like or invalid parameter name was not tested")
			continue
		}
		method := strings.ToUpper(strings.TrimSpace(candidate.Method))
		if method == http.MethodPost {
			if status, reason := adapter.postMarker(probeCtx, task, candidate, endpoint, port, &state, &result); status != "" {
				if status == report.ExecutionDeniedScope {
					result.Status = report.ExecutionDeniedScope
				}
				partialReasons = appendOnce(partialReasons, reason)
			}
			continue
		}
		if method != http.MethodGet || strings.Contains(endpoint.Path, "\\") || stateChangingPath(endpoint.Path) {
			addSkipped(&result, task, candidate, "only same-origin, read-only GET routes are eligible for parameter checks")
			continue
		}
		if !candidate.CheckSQLi && !candidate.CheckXSS {
			addSkipped(&result, task, candidate, "route has no selected parameter checks")
			continue
		}
		if state.addresses == nil {
			addresses, status, reason := adapter.authorizedAddresses(probeCtx, task, endpoint, port)
			if status != "" {
				return scanner.ModuleResult{Status: status, Reason: reason}
			}
			state.addresses = addresses
		}
		assetID := addRouteAsset(&result, task, endpoint, port, method)
		if candidate.CheckSQLi {
			if err := adapter.checkSQLi(probeCtx, task, candidate, endpoint, port, assetID, &state, &result); err != nil {
				if probeCtx.Err() != nil {
					return interrupted(probeCtx, result, "SQL parameter validation")
				}
				if addProbeFailure(&result, task, candidate, endpoint, "Read-only SQL parameter validation", err) {
					result.Status = report.ExecutionDeniedScope
				}
				partialReasons = appendOnce(partialReasons, security.Redact(err.Error()))
			}
		}
		if candidate.CheckXSS {
			if err := adapter.checkXSS(probeCtx, task, candidate, endpoint, port, assetID, &state, &result); err != nil {
				if probeCtx.Err() != nil {
					return interrupted(probeCtx, result, "XSS reflection validation")
				}
				if addProbeFailure(&result, task, candidate, endpoint, "Inert HTML reflection validation", err) {
					result.Status = report.ExecutionDeniedScope
				}
				partialReasons = appendOnce(partialReasons, security.Redact(err.Error()))
			}
		}
	}
	if len(partialReasons) > 0 {
		if result.Status != report.ExecutionDeniedScope || hasCompletedCheck(result.Checks) {
			result.Status = report.ExecutionPartial
		}
		result.Reason = strings.Join(partialReasons, "; ")
	}
	return result
}

func hasCompletedCheck(checks []report.CheckResult) bool {
	for _, check := range checks {
		if check.Status == report.CheckCompleted {
			return true
		}
	}
	return false
}

func (adapter Adapter) checkSQLi(ctx context.Context, task scanner.Task, candidate scanner.WebProbeTarget, endpoint *url.URL, port int, assetID string, state *probeState, result *scanner.ModuleResult) error {
	if strings.EqualFold(candidate.ValueType, "integer") {
		values := []string{"1", "1 AND 1=1", "1 AND 1=2"}
		responses := make([]safeResponse, 0, len(values))
		for _, value := range values {
			response, err := adapter.getParameter(ctx, task, endpoint, port, candidate.Parameter, value, state)
			if err != nil {
				return err
			}
			responses = append(responses, response)
		}
		controlEqualTrue := responses[0].fingerprint == responses[1].fingerprint
		trueDiffersFromFalse := responses[1].fingerprint != responses[2].fingerprint
		differential := controlEqualTrue && trueDiffersFromFalse && allSuccessful(responses)
		parserProbe, err := adapter.getParameter(ctx, task, endpoint, port, candidate.Parameter, "1'", state)
		if err != nil {
			return err
		}
		parserEngine := databaseErrorEngine(string(parserProbe.body))
		baselineEngine := databaseErrorEngine(string(responses[0].body))
		verified := differential && parserEngine != "" && baselineEngine == ""
		interpretation := "The read-only SQL probes did not produce a repeatable boolean differential or a new recognized database parser error."
		observedValue := "no_verified_sql_signal"
		if differential {
			interpretation = "A repeatable read-only boolean response differential was observed without independent database parser-error corroboration; SQL injection is unconfirmed."
			observedValue = "boolean_differential_without_parser_corroboration"
		}
		if parserEngine != "" && baselineEngine == "" {
			interpretation = "A recognized database parser error appeared after the bounded quote probe and was absent from the baseline; this is a candidate signal."
			observedValue = "database_parser_error_candidate"
		}
		if verified {
			interpretation = "A repeatable read-only boolean response differential and a new recognized database parser error corroborated SQL injection."
			observedValue = "boolean_differential_with_parser_error_corroboration"
		}
		content := map[string]any{
			"method": http.MethodGet, "path": safePath(endpoint.Path), "parameter": candidate.Parameter,
			"probe": "read_only_boolean_differential", "response_statuses": responseStatuses(responses),
			"control_equal_true": controlEqualTrue, "true_differs_from_false": trueDiffersFromFalse,
			"parser_probe_status": parserProbe.status, "database_error_fingerprint": parserEngine, "baseline_had_database_error": baselineEngine != "",
			"response_bodies_saved": false, "data_extracted": false,
		}
		observation := report.Evidence{
			ID:   stableID("web-sqli-differential-evidence", task.ID, endpoint.String(), candidate.Parameter),
			Kind: "web_sqli_differential", SourceTool: "PENTAGRA built-in read-only web validation",
			CollectorID: "penta-web-sqli-differential", SourceType: "active_probe", ObservationType: "sql_boolean_differential",
			SubjectID: assetID, CollectedAt: time.Now().UTC(),
			ObservedValue: observedValue, Interpretation: interpretation,
			Content: encodeEvidence(content),
		}
		if verified {
			observation.CollectorID = report.EvidenceCollectorSQLDifferential
			observation.SourceType = "verification"
			observation.ObservationType = "sql_boolean_differential"
			observation.ConfidenceClass = report.ConfidenceVerified
			observation.VerificationStatus = report.VerificationVerified
			observation.ConfidenceRationale = report.ConfidenceRationale(report.ConfidenceVerified)
		}
		evidenceID := appendEvidence(result, observation)
		checkID := stableID("web-sqli-check", task.ID, endpoint.Path, candidate.Parameter)
		check := report.CheckResult{ID: checkID, Name: "Read-only SQL boolean differential", ModuleID: moduleID, Required: true, EvidenceIDs: []string{evidenceID}}
		if verified {
			check.Status = report.CheckCompleted
			result.Findings = append(result.Findings, report.Finding{
				ID: stableID("web-sqli-finding", assetID, candidate.Parameter), Title: "Boolean SQL injection differential verified",
				Description: "The equality control matched the baseline, the false condition changed the response, and a new recognized database parser error corroborated the result. The check used read-only GET probes and did not extract data.",
				Rationale:   interpretation, Category: "sqli", Severity: "medium", CWE: "CWE-89", Asset: assetID,
				EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "PENTAGRA built-in read-only web validation",
				Confidence: 1, ConfidenceClass: report.ConfidenceVerified, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceVerified),
				VerificationStatus: report.VerificationVerified, Classification: report.FindingConfirmed, Status: report.FindingStatusNew,
				Impact:      "The affected parameter may allow a caller to alter a database predicate.",
				Remediation: "Use parameterized queries and enforce the expected type at the application boundary.",
			})
		} else {
			check.Status = report.CheckCompleted
			if differential || parserEngine != "" && baselineEngine == "" {
				result.Findings = append(result.Findings, report.Finding{
					ID: stableID("web-sqli-candidate", assetID, candidate.Parameter), Title: "Read-only SQL signal needs manual verification",
					Description: "A bounded read-only SQL probe produced a differential or parser-error candidate, but the independent corroboration rule was not met. This result does not confirm SQL injection.",
					Rationale:   interpretation, Category: "sqli", Severity: "low", CWE: "CWE-89", Asset: assetID,
					EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "PENTAGRA built-in read-only web validation",
					ConfidenceClass: report.ConfidenceInferred, VerificationStatus: report.VerificationUnverified,
					Classification: report.FindingPotentialIssue, Status: report.FindingStatusNew,
				})
			}
		}
		result.Checks = append(result.Checks, check)
		return nil
	}
	baselineValue := "PENTA-CONTROL"
	probeValue := "PENTA-CONTROL'"
	baseline, err := adapter.getParameter(ctx, task, endpoint, port, candidate.Parameter, baselineValue, state)
	if err != nil {
		return err
	}
	probe, err := adapter.getParameter(ctx, task, endpoint, port, candidate.Parameter, probeValue, state)
	if err != nil {
		return err
	}
	engine := databaseErrorEngine(string(probe.body))
	baselineEngine := databaseErrorEngine(string(baseline.body))
	interpretation := "No recognized database parser error appeared in the bounded quote-probe response."
	observedValue := "no_recognized_database_parser_error"
	if engine != "" && baselineEngine == "" {
		interpretation = "A recognized database parser error appeared after the quote probe and not in the baseline response."
		observedValue = engine
	} else if engine != "" {
		interpretation = "A recognized database parser error appeared in both the baseline and quote-probe responses; the probe did not establish a new error signal."
		observedValue = "parser_error_present_in_baseline_and_probe"
	}
	content := map[string]any{
		"method": http.MethodGet, "path": safePath(endpoint.Path), "parameter": candidate.Parameter,
		"probe": "single_quote_error_signal", "baseline_status": baseline.status, "probe_status": probe.status,
		"database_error_fingerprint": engine, "baseline_had_database_error": baselineEngine != "",
		"response_bodies_saved": false, "data_extracted": false,
	}
	evidenceID := appendEvidence(result, report.Evidence{
		ID:   stableID("web-sqli-error-evidence", task.ID, endpoint.String(), candidate.Parameter),
		Kind: "web_sqli_error_probe", SourceTool: "PENTAGRA built-in read-only web validation",
		CollectorID: "penta-web-sqli-error", SubjectID: assetID, SourceType: "active_probe",
		ObservationType: "sql_error_signal", ObservedValue: observedValue,
		Interpretation: interpretation,
		CollectedAt:    time.Now().UTC(), Content: encodeEvidence(content),
	})
	checkID := stableID("web-sqli-check", task.ID, endpoint.Path, candidate.Parameter)
	check := report.CheckResult{ID: checkID, Name: "Read-only SQL error differential", ModuleID: moduleID, Required: true, Status: report.CheckCompleted, EvidenceIDs: []string{evidenceID}}
	if engine != "" && baselineEngine == "" {
		result.Findings = append(result.Findings, report.Finding{
			ID: stableID("web-sqli-candidate", assetID, candidate.Parameter), Title: "Database parser error follows a quote probe",
			Description: "A known database error signature appeared only after a bounded single quote probe. This is a candidate and does not independently prove SQL injection.",
			Rationale:   interpretation,
			Category:    "sqli", Severity: "low", CWE: "CWE-89", Asset: assetID,
			EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "PENTAGRA built-in read-only web validation",
			ConfidenceClass: report.ConfidenceInferred, VerificationStatus: report.VerificationUnverified,
			Classification: report.FindingPotentialIssue, Status: report.FindingStatusNew,
		})
	}
	result.Checks = append(result.Checks, check)
	return nil
}

func (adapter Adapter) checkXSS(ctx context.Context, task scanner.Task, candidate scanner.WebProbeTarget, endpoint *url.URL, port int, assetID string, state *probeState, result *scanner.ModuleResult) error {
	probeID := stableID("web-xss-marker", task.ID, endpoint.Path, candidate.Parameter)
	marker := "<penta-probe-" + strings.TrimPrefix(probeID, "web-xss-marker-")[:12] + ">"
	response, err := adapter.getParameter(ctx, task, endpoint, port, candidate.Parameter, marker, state)
	if err != nil {
		return err
	}
	reflected := strings.Contains(strings.ToLower(response.mediaType), "text/html") && bytes.Contains(response.body, []byte(marker))
	interpretation := "The inert HTML marker was not reflected unescaped in the bounded response; script execution was not tested."
	observedValue := "not_reflected_unescaped"
	if reflected {
		interpretation = "The inert HTML marker was reflected without escaping; script execution was not tested."
		observedValue = "reflected_unescaped"
	}
	content := map[string]any{
		"method": http.MethodGet, "path": safePath(endpoint.Path), "parameter": candidate.Parameter,
		"probe": "inert_html_marker", "response_status": response.status,
		"marker_reflected_without_html_escaping": reflected, "execution_tested": false,
		"response_body_saved": false,
	}
	evidenceID := appendEvidence(result, report.Evidence{
		ID:   stableID("web-xss-reflection-evidence", task.ID, endpoint.String(), candidate.Parameter),
		Kind: "web_xss_reflection", SourceTool: "PENTAGRA built-in inert HTML marker check",
		CollectorID: "penta-web-xss-marker", SubjectID: assetID, SourceType: "active_probe",
		ObservationType: "inert_html_marker_reflection", ObservedValue: observedValue,
		Interpretation: interpretation,
		CollectedAt:    time.Now().UTC(), Content: encodeEvidence(content),
	})
	checkID := stableID("web-xss-check", task.ID, endpoint.Path, candidate.Parameter)
	result.Checks = append(result.Checks, report.CheckResult{
		ID: checkID, Name: "Inert HTML marker reflection check", ModuleID: moduleID,
		Required: true, Status: report.CheckCompleted, EvidenceIDs: []string{evidenceID},
	})
	if reflected {
		result.Findings = append(result.Findings, report.Finding{
			ID: stableID("web-xss-candidate", assetID, candidate.Parameter), Title: "Unescaped inert HTML marker reflected",
			Description: "An inert custom-element marker was reflected in an HTML response without escaping. The probe contains no script and does not confirm JavaScript execution.",
			Rationale:   interpretation,
			Category:    "xss", Severity: "low", CWE: "CWE-79", Asset: assetID,
			EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "PENTAGRA built-in inert HTML marker check",
			ConfidenceClass: report.ConfidenceInferred, VerificationStatus: report.VerificationUnverified,
			Classification: report.FindingPotentialIssue, Status: report.FindingStatusNew,
		})
	}
	return nil
}

func (adapter Adapter) postMarker(ctx context.Context, task scanner.Task, candidate scanner.WebProbeTarget, endpoint *url.URL, port int, state *probeState, result *scanner.ModuleResult) (report.ExecutionStatus, string) {
	if stateChangingPath(endpoint.Path) {
		addSkipped(result, task, candidate, "business-action-like POST route was not used for a marker")
		return report.ExecutionDeniedScope, "business-action-like POST route was not used for a marker"
	}
	if !candidate.CheckXSS || !candidate.MarkerAllowed {
		addSkipped(result, task, candidate, "POST marker requires an explicitly selected harmless marker route")
		return report.ExecutionSkippedConfiguration, "POST marker route was not explicitly approved"
	}
	if !task.PostConsent {
		addSkipped(result, task, candidate, "current-run POST confirmation is missing")
		return report.ExecutionDeniedScope, "current-run POST confirmation is missing"
	}
	if !task.AuthorizedScope.Policy.AllowPost {
		addSkipped(result, task, candidate, "scope does not grant POST marker checks")
		return report.ExecutionDeniedScope, "scope does not grant POST marker checks"
	}
	if !validParameter(candidate.Parameter) || sensitiveParameter(candidate.Parameter) {
		addSkipped(result, task, candidate, "credential-like or invalid form field name was not tested")
		return report.ExecutionDeniedScope, "POST marker field is not eligible"
	}
	if err := authorizeRequest(task, endpoint, port, http.MethodPost); err != nil {
		addSkipped(result, task, candidate, "POST marker request was denied by scope")
		return report.ExecutionDeniedScope, "POST marker request was denied by scope"
	}
	if state.addresses == nil {
		addresses, status, reason := adapter.authorizedAddresses(ctx, task, endpoint, port)
		if status != "" {
			return status, reason
		}
		state.addresses = addresses
	}
	markerID, err := randomPOSTMarkerID()
	if err != nil {
		addSkipped(result, task, candidate, "a unique POST marker ID could not be generated")
		return report.ExecutionFailedStart, "unique POST marker ID could not be generated; no request was sent"
	}
	marker := "Hello from PENTAGRA " + markerID
	form := url.Values{candidate.Parameter: []string{marker}}
	attempt := requestgate.POSTMarkerAttempt{TaskID: task.ID, Method: http.MethodPost, URL: endpoint.String(), Parameter: candidate.Parameter, MarkerID: markerID}
	response, err := adapter.doRequest(ctx, task, endpoint, port, http.MethodPost, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", state, attempt)
	if err != nil {
		if response.requestAttempted {
			content := map[string]any{
				"method": http.MethodPost, "path": safePath(endpoint.Path), "parameter": candidate.Parameter,
				"path_fingerprint": routePathFingerprint(endpoint.Path), "marker_id": markerID,
				"response_status": "unavailable", "persistence": "submission_outcome_unknown",
				"verification_path": "", "cleanup": "not_attempted_no_safe_cleanup_operation", "marker_may_remain": true,
				"request_attempted": "in_flight", "response_body_saved": false, "executable_payload_sent": false,
			}
			evidenceID := appendEvidence(result, report.Evidence{
				ID:   stableID("web-post-marker-evidence", task.ID, endpoint.Path, candidate.Parameter),
				Kind: "web_post_marker_attempt", SourceTool: "PENTAGRA built-in plain POST marker",
				SubjectID: addRouteAsset(result, task, endpoint, port, http.MethodPost), CollectedAt: time.Now().UTC(), Content: encodeEvidence(content),
			})
			result.Checks = append(result.Checks, report.CheckResult{
				ID:   stableID("web-post-marker-check", task.ID, endpoint.Path, candidate.Parameter),
				Name: "Plain POST marker attempt; outcome unknown", ModuleID: moduleID, Required: true,
				Status: report.CheckFailed, ErrorCode: string(report.ErrorExecutionFailed),
				ErrorMessage: "The POST may have reached the application before the response failed; the marker will not be replayed automatically.",
				EvidenceIDs:  []string{evidenceID},
			})
			return report.ExecutionPartial, "authorized POST marker outcome is unknown; a marker may remain and this candidate will not be replayed automatically"
		}
		if response.attemptCheckpointed {
			content := map[string]any{
				"method": http.MethodPost, "path": safePath(endpoint.Path), "parameter": candidate.Parameter,
				"path_fingerprint": routePathFingerprint(endpoint.Path), "marker_id": markerID,
				"response_status": "unavailable", "persistence": "not_sent",
				"verification_path": "", "cleanup": "not_needed_request_not_written", "marker_may_remain": false,
				"request_attempted": false, "response_body_saved": false, "executable_payload_sent": false,
			}
			evidenceID := appendEvidence(result, report.Evidence{
				ID:   stableID("web-post-marker-evidence", task.ID, endpoint.Path, candidate.Parameter),
				Kind: "web_post_marker_attempt", SourceTool: "PENTAGRA built-in plain POST marker",
				SubjectID: addRouteAsset(result, task, endpoint, port, http.MethodPost), CollectedAt: time.Now().UTC(), Content: encodeEvidence(content),
			})
			result.Checks = append(result.Checks, report.CheckResult{
				ID:   stableID("web-post-marker-check", task.ID, endpoint.Path, candidate.Parameter),
				Name: "Plain POST marker not sent", ModuleID: moduleID, Required: true,
				Status: report.CheckFailed, ErrorCode: string(report.ErrorExecutionFailed),
				ErrorMessage: "The connection failed before request headers were written; no marker was submitted.", EvidenceIDs: []string{evidenceID},
			})
			return report.ExecutionPartial, "authorized POST marker was durably checkpointed but failed before request headers were written; no marker was submitted"
		}
		if strings.Contains(err.Error(), "durable POST marker attempt checkpoint failed") {
			return report.ExecutionPartial, "durable POST marker attempt checkpoint failed; the request was not sent"
		}
		return report.ExecutionPartial, "authorized POST marker request did not complete"
	}
	persistence := "persistence_unverified"
	verificationPath := ""
	if response.location != "" && response.status >= 200 && response.status < 400 {
		verificationEndpoint, err := endpoint.Parse(response.location)
		if err == nil && verificationEndpoint.RawQuery == "" && verificationEndpoint.Fragment == "" && verificationEndpoint.User == nil && !stateChangingPath(verificationEndpoint.Path) {
			if verifiedEndpoint, verifyPort, verifyErr := validateEndpoint(task, verificationEndpoint.String()); verifyErr == nil && verifyPort == port && authorizeRequest(task, verifiedEndpoint, verifyPort, http.MethodGet) == nil {
				verificationPath = safePath(verifiedEndpoint.Path)
				readback, readErr := adapter.doRequest(ctx, task, verifiedEndpoint, verifyPort, http.MethodGet, nil, "", state)
				if readErr == nil {
					if bytes.Contains(readback.body, []byte(marker)) {
						persistence = "persistence_observed"
					} else {
						persistence = "marker_not_found_at_readback"
					}
				}
			}
		}
	}
	content := map[string]any{
		"method": http.MethodPost, "path": safePath(endpoint.Path), "parameter": candidate.Parameter,
		"path_fingerprint": routePathFingerprint(endpoint.Path),
		"marker_id":        markerID, "response_status": response.status,
		"persistence": persistence, "verification_path": verificationPath,
		"cleanup": "not_attempted_no_safe_cleanup_operation", "marker_may_remain": true,
		"response_body_saved": false, "executable_payload_sent": false,
	}
	evidenceID := appendEvidence(result, report.Evidence{
		ID:   stableID("web-post-marker-evidence", task.ID, endpoint.Path, candidate.Parameter),
		Kind: "web_post_marker_attempt", SourceTool: "PENTAGRA built-in plain POST marker",
		SubjectID:   addRouteAsset(result, task, endpoint, port, http.MethodPost),
		CollectedAt: time.Now().UTC(), Content: encodeEvidence(content),
	})
	result.Checks = append(result.Checks, report.CheckResult{
		ID:   stableID("web-post-marker-check", task.ID, endpoint.Path, candidate.Parameter),
		Name: "Plain POST marker attempt; " + strings.ReplaceAll(persistence, "_", " "), ModuleID: moduleID,
		Required: true, Status: report.CheckCompleted, EvidenceIDs: []string{evidenceID},
	})
	return "", ""
}

func randomPOSTMarkerID() (string, error) {
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", errors.New("could not generate unique POST marker ID")
	}
	return "penta-" + hex.EncodeToString(entropy[:]), nil
}

func (adapter Adapter) getParameter(ctx context.Context, task scanner.Task, endpoint *url.URL, port int, parameter, value string, state *probeState) (safeResponse, error) {
	requestURL := *endpoint
	query := url.Values{}
	query.Set(parameter, value)
	requestURL.RawQuery = query.Encode()
	return adapter.doRequest(ctx, task, &requestURL, port, http.MethodGet, nil, "", state)
}

func (adapter Adapter) doRequest(ctx context.Context, task scanner.Task, endpoint *url.URL, port int, method string, body io.Reader, contentType string, state *probeState, markerAttempt ...requestgate.POSTMarkerAttempt) (safeResponse, error) {
	if err := authorizeRequest(task, endpoint, port, method); err != nil {
		return safeResponse{}, err
	}
	if err := waitForRequest(ctx, task.Rate, state.lastRequestAt); err != nil {
		return safeResponse{}, err
	}
	state.lastRequestAt = time.Now()
	if len(state.addresses) == 0 {
		return safeResponse{}, errors.New("no explicitly authorized resolved address")
	}
	address := state.addresses[0].Unmap()
	timeout := adapter.ResponseHeaderWait
	if timeout <= 0 || timeout > maxProbeWait {
		timeout = 3 * time.Second
	}
	transport := &http.Transport{
		Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		MaxConnsPerHost: 1, MaxResponseHeaderBytes: maxHeaderBytes, ResponseHeaderTimeout: timeout,
		DialContext: func(dialCtx context.Context, network, _ string) (net.Conn, error) {
			if network != "tcp" || authorizeRequest(task, endpoint, port, method) != nil ||
				authorizeRequestHost(task, address.String(), port, method) != nil {
				return nil, errors.New("web validation dial was denied by scope")
			}
			return (&net.Dialer{}).DialContext(dialCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return safeResponse{}, errors.New("web validation request could not be constructed")
	}
	request.Header.Set("Accept", "text/html, application/json, */*;q=0.1")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("User-Agent", "PENTAGRA-web-validation")
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	var headersWritten atomic.Bool
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{WroteHeaders: func() { headersWritten.Store(true) }}))
	attemptCheckpointed := false
	if method == http.MethodPost && len(markerAttempt) > 0 {
		if err := requestgate.RecordPOSTMarkerAttempt(ctx, markerAttempt[0]); err != nil {
			return safeResponse{}, errors.New("durable POST marker attempt checkpoint failed; request was not sent")
		}
		attemptCheckpointed = true
	}
	response, err := client.Do(request)
	if err != nil {
		return safeResponse{requestAttempted: headersWritten.Load(), attemptCheckpointed: attemptCheckpointed}, errors.New("web validation request failed")
	}
	defer response.Body.Close()
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if method == http.MethodPost {
		// A successful marker may have persisted even if its response body is
		// oversized or untrusted. Record status/Location without retaining or
		// reading that body so the attempt remains visible in the report.
		return safeResponse{status: response.StatusCode, mediaType: mediaType, location: response.Header.Get("Location"), requestAttempted: true}, nil
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		return safeResponse{}, errors.New("web validation response could not be read")
	}
	if len(data) > maxBodyBytes {
		return safeResponse{}, errors.New("web validation response exceeded its body limit")
	}
	fingerprintData := make([]byte, 0, len(data)+32)
	fingerprintData = append(fingerprintData, strconv.Itoa(response.StatusCode)...)
	fingerprintData = append(fingerprintData, 0)
	fingerprintData = append(fingerprintData, strings.ToLower(mediaType)...)
	fingerprintData = append(fingerprintData, 0)
	fingerprintData = append(fingerprintData, data...)
	digest := sha256.Sum256(fingerprintData)
	return safeResponse{status: response.StatusCode, mediaType: mediaType, body: data, fingerprint: hex.EncodeToString(digest[:]), location: response.Header.Get("Location")}, nil
}

func (adapter Adapter) authorizedAddresses(ctx context.Context, task scanner.Task, endpoint *url.URL, port int) ([]netip.Addr, report.ExecutionStatus, string) {
	if err := authorizeRequest(task, endpoint, port, http.MethodGet); err != nil {
		return nil, report.ExecutionDeniedScope, "route endpoint is outside the authorized scope"
	}
	var addresses []netip.Addr
	if address, err := netip.ParseAddr(endpoint.Hostname()); err == nil {
		addresses = []netip.Addr{address}
	} else {
		resolver := adapter.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		resolved, err := resolver.LookupNetIP(ctx, "ip", endpoint.Hostname())
		if err != nil {
			return nil, report.ExecutionPartial, "route hostname could not be resolved"
		}
		addresses = append(addresses, resolved...)
	}
	unique := make(map[netip.Addr]struct{}, len(addresses))
	for _, address := range addresses {
		address = address.Unmap()
		if !address.IsValid() {
			continue
		}
		if err := authorizeRequestHost(task, address.String(), port, http.MethodGet); err != nil {
			return nil, report.ExecutionDeniedScope, "route resolution included an address outside the authorized scope"
		}
		unique[address] = struct{}{}
	}
	// Every returned address must pass scope authorization before the first dial.
	resolvedAddresses := make([]netip.Addr, 0, len(unique))
	for address := range unique {
		resolvedAddresses = append(resolvedAddresses, address)
	}
	if len(resolvedAddresses) == 0 {
		return nil, report.ExecutionDeniedScope, "route resolution returned no address"
	}
	sort.Slice(resolvedAddresses, func(i, j int) bool { return resolvedAddresses[i].Less(resolvedAddresses[j]) })
	for _, address := range resolvedAddresses {
		if err := authorizeRequestHost(task, address.String(), port, http.MethodGet); err != nil {
			return nil, report.ExecutionDeniedScope, "route resolution included an address outside the authorized scope"
		}
	}
	return resolvedAddresses, "", ""
}

func validateEndpoint(task scanner.Task, raw string) (*url.URL, int, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return nil, 0, errors.New("invalid route URL")
	}
	port := task.Port
	if port <= 0 {
		port = task.Target.EffectivePort()
	}
	targetScheme := strings.ToLower(strings.TrimSpace(task.Target.Scheme))
	if targetScheme == "" {
		if port == 443 || port == 8443 {
			targetScheme = "https"
		} else {
			targetScheme = "http"
		}
	}
	if !strings.EqualFold(parsed.Hostname(), task.Target.Host) ||
		!strings.EqualFold(parsed.Scheme, targetScheme) || effectivePort(parsed) != port {
		return nil, 0, errors.New("route URL does not match the exact authorized origin")
	}
	return parsed, port, nil
}

func authorizeRequest(task scanner.Task, endpoint *url.URL, port int, method string) error {
	if endpoint == nil {
		return errors.New("request endpoint is missing")
	}
	request := scope.Request{
		Host: endpoint.Hostname(), Port: port, Action: scope.ActionActive, Category: "http", Method: method,
		Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested),
		ConfirmPost: strings.EqualFold(method, http.MethodPost) && task.PostConsent, At: time.Now(),
	}
	return task.AuthorizedScope.Authorize(request)
}

func authorizeRequestHost(task scanner.Task, host string, port int, method string) error {
	return task.AuthorizedScope.Authorize(scope.Request{
		Host: host, Port: port, Action: scope.ActionActive, Category: "http", Method: method,
		Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested),
		ConfirmPost: strings.EqualFold(method, http.MethodPost) && task.PostConsent, At: time.Now(),
	})
}

func waitForRequest(ctx context.Context, rate int, last time.Time) error {
	if _, err := requestgate.Wait(ctx); err != nil {
		return err
	}
	interval := time.Second / time.Duration(rate)
	if interval <= 0 || last.IsZero() {
		return nil
	}
	remaining := time.Until(last.Add(interval))
	if remaining <= 0 {
		return nil
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func validParameter(parameter string) bool {
	if parameter == "" || len(parameter) > 128 {
		return false
	}
	for _, r := range parameter {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func sensitiveParameter(parameter string) bool {
	name := strings.TrimSpace(parameter)
	var normalized strings.Builder
	previousWasWord := false
	previousWasLowerOrDigit := false
	for _, character := range name {
		if unicode.IsUpper(character) && previousWasLowerOrDigit {
			normalized.WriteByte('_')
		}
		if unicode.IsLetter(character) || unicode.IsDigit(character) {
			normalized.WriteRune(unicode.ToLower(character))
			previousWasWord = true
			previousWasLowerOrDigit = unicode.IsLower(character) || unicode.IsDigit(character)
			continue
		}
		if previousWasWord {
			normalized.WriteByte('_')
		}
		previousWasWord = false
		previousWasLowerOrDigit = false
	}
	for _, token := range strings.FieldsFunc(normalized.String(), func(character rune) bool { return character == '_' }) {
		switch token {
		case "password", "passwd", "secret", "token", "cookie", "session", "auth", "authorization", "oauth", "apikey", "credential":
			return true
		}
	}
	return false
}

func stateChangingPath(path string) bool {
	for _, segment := range strings.FieldsFunc(strings.ToLower(path), func(character rune) bool {
		return character == '/' || character == '-' || character == '_' || character == '.'
	}) {
		if _, found := actionLikePathSegments[segment]; found {
			return true
		}
	}
	return false
}

func databaseErrorEngine(body string) string {
	text := strings.ToLower(body)
	for _, signature := range []struct{ contains, engine string }{
		{"sqlite error", "sqlite"}, {"sqlite3::exception", "sqlite"}, {"syntax error at or near", "postgresql"},
		{"unterminated quoted string", "postgresql"}, {"you have an error in your sql syntax", "mysql"},
		{"ora-01756", "oracle"}, {"quoted string not properly terminated", "oracle"},
		{"sqlstate", "sqlstate"},
	} {
		if strings.Contains(text, signature.contains) {
			return signature.engine
		}
	}
	return ""
}

func allSuccessful(responses []safeResponse) bool {
	if len(responses) == 0 {
		return false
	}
	for _, response := range responses {
		if response.status < 200 || response.status >= 300 {
			return false
		}
	}
	return true
}

func responseStatuses(responses []safeResponse) []int {
	statuses := make([]int, len(responses))
	for index := range responses {
		statuses[index] = responses[index].status
	}
	return statuses
}

func addRouteAsset(result *scanner.ModuleResult, task scanner.Task, endpoint *url.URL, port int, method string) string {
	id := stableID("web-validation-route", task.Target.Host, strconv.Itoa(port), method, safePath(endpoint.Path))
	for index := range result.Assets {
		if result.Assets[index].ID == id {
			return id
		}
	}
	metadata := map[string]any{"method": method, "path": safePath(endpoint.Path)}
	result.Assets = append(result.Assets, report.Asset{
		ID: id, Type: "web_endpoint", Name: method + " " + safePath(endpoint.Path),
		Address: safeOrigin(endpoint, port) + safePath(endpoint.Path), Source: "PENTAGRA built-in web validation",
		Confidence: 0.9, ConfidenceClass: report.ConfidenceInferred, VerificationStatus: report.VerificationUnverified, Metadata: metadata,
	})
	return id
}

func appendEvidence(result *scanner.ModuleResult, evidence report.Evidence) string {
	result.Evidence = append(result.Evidence, evidence)
	for index := range result.Assets {
		if result.Assets[index].ID == evidence.SubjectID {
			result.Assets[index].EvidenceIDs = appendUnique(result.Assets[index].EvidenceIDs, evidence.ID)
		}
	}
	return evidence.ID
}

func addSkipped(result *scanner.ModuleResult, task scanner.Task, candidate scanner.WebProbeTarget, reason string) {
	endpoint, err := url.Parse(candidate.URL)
	path := ""
	if err == nil && endpoint != nil {
		path = safePath(endpoint.Path)
	}
	result.Checks = append(result.Checks, report.CheckResult{
		ID:   stableID("web-validation-skipped", task.ID, path, candidate.Method, candidate.Parameter, reason),
		Name: "Web parameter validation skipped", ModuleID: moduleID, Required: false,
		Status: report.CheckSkipped, SkipReason: security.Redact(reason),
	})
}

func addProbeFailure(result *scanner.ModuleResult, task scanner.Task, candidate scanner.WebProbeTarget, endpoint *url.URL, name string, cause error) bool {
	check := report.CheckResult{
		ID:   stableID("web-validation-failed", task.ID, safePath(endpoint.Path), candidate.Method, candidate.Parameter, name),
		Name: name, ModuleID: moduleID, Required: true,
	}
	var denied *scope.DeniedError
	if errors.As(cause, &denied) {
		check.Status = report.CheckSkipped
		check.SkipReason = "request was denied by the current authorization scope"
		result.Checks = append(result.Checks, check)
		return true
	}
	check.Status = report.CheckFailed
	check.ErrorCode = string(report.ErrorExecutionFailed)
	check.ErrorMessage = "The bounded probe request could not be completed within current request and response limits."
	result.Checks = append(result.Checks, check)
	return false
}

func encodeEvidence(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

func effectivePort(endpoint *url.URL) int {
	if endpoint == nil {
		return 0
	}
	if value, err := strconv.Atoi(endpoint.Port()); err == nil && value > 0 && value <= 65535 {
		return value
	}
	if strings.EqualFold(endpoint.Scheme, "https") {
		return 443
	}
	if strings.EqualFold(endpoint.Scheme, "http") {
		return 80
	}
	return 0
}

func safePath(path string) string {
	if path == "" {
		return "/"
	}
	if strings.ContainsAny(path, "\r\n") {
		return "/[invalid-path]"
	}
	if len(path) > 512 {
		return "/[redacted-route]"
	}
	parts := strings.Split(path, "/")
	for index, part := range parts {
		if index > 0 && sensitivePathKey(parts[index-1]) {
			parts[index] = "{redacted}"
			continue
		}
		if opaquePathToken(part) {
			parts[index] = "{redacted}"
		}
	}
	return security.Redact(strings.Join(parts, "/"))
}

func sensitivePathKey(segment string) bool {
	for _, token := range strings.FieldsFunc(strings.ToLower(segment), func(character rune) bool {
		return character == '-' || character == '_' || character == '.'
	}) {
		if _, found := sensitivePathSegments[token]; found {
			return true
		}
	}
	return false
}

func opaquePathToken(segment string) bool {
	if len(segment) >= 36 && strings.Count(segment, "-") == 4 {
		return true
	}
	if len(segment) < 32 {
		return false
	}
	for _, character := range segment {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9') || character == '_' || character == '-' || character == '.' {
			continue
		}
		return false
	}
	return true
}

func safeOrigin(endpoint *url.URL, port int) string {
	if endpoint == nil {
		return ""
	}
	host := strings.ToLower(endpoint.Hostname())
	if (strings.EqualFold(endpoint.Scheme, "http") && port == 80) || (strings.EqualFold(endpoint.Scheme, "https") && port == 443) {
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		return strings.ToLower(endpoint.Scheme) + "://" + host
	}
	return strings.ToLower(endpoint.Scheme) + "://" + net.JoinHostPort(host, strconv.Itoa(port))
}

func appendUnique(values []string, value string) []string {
	for _, current := range values {
		if current == value {
			return values
		}
	}
	return append(values, value)
}

func stableID(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "web-validation-" + hex.EncodeToString(digest[:12])
}

func routePathFingerprint(path string) string {
	digest := sha256.Sum256([]byte(path))
	return hex.EncodeToString(digest[:8])
}

func appendOnce(items []string, value string) []string {
	for _, existing := range items {
		if existing == value {
			return items
		}
	}
	return append(items, value)
}

func interrupted(ctx context.Context, result scanner.ModuleResult, name string) scanner.ModuleResult {
	status := report.ExecutionCancelled
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		status = report.ExecutionFailedTimeout
	}
	result.Status = status
	result.Reason = name + " stopped because the run was cancelled or timed out"
	return result
}
