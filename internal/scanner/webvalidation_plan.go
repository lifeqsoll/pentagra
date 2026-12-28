package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
	"unicode"

	"penta/internal/report"
	"penta/internal/scope"
)

const (
	webRouteDiscoveryModuleID       = "web-route-discovery"
	webParameterValidationModuleID  = "web-parameter-validation"
	maxWebValidationTargets         = 32
	maxWebPostMarkerTargets         = 16
	maxWebValidationPathBytes       = 512
	maxWebValidationParameterBytes  = 128
	maxWebValidationPlanReasonRunes = 180
)

// WebParameterValidationPlan contains a deterministic bounded set of GET-only
// parameter validation tasks derived from completed route metadata.
type WebParameterValidationPlan struct {
	Tasks             []Task                 `json:"tasks,omitempty"`
	Status            report.ExecutionStatus `json:"status"`
	Reason            string                 `json:"reason,omitempty"`
	Truncated         bool                   `json:"truncated,omitempty"`
	SkippedCandidates int                    `json:"skipped_candidates,omitempty"`
}

type webParameterCandidate struct {
	url       string
	parameter string
}

type webFormFieldMetadata struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// BuildWebParameterValidationPlan converts safe route metadata to a single
// bounded GET task. It never consumes response evidence or submits forms.
func BuildWebParameterValidationPlan(discoveryTask Task, discoveryResults []TaskResult) WebParameterValidationPlan {
	plan := WebParameterValidationPlan{Status: report.ExecutionSkippedConfiguration}
	if discoveryTask.ModuleID != webRouteDiscoveryModuleID || discoveryTask.Action != scope.ActionActive ||
		!strings.EqualFold(strings.TrimSpace(discoveryTask.Method), "GET") || discoveryTask.Category != "http" || !discoveryTask.Target.Networkable() {
		plan.Status = report.ExecutionFailedStart
		plan.Reason = "source task is not an active scoped web route discovery task"
		return plan
	}
	port := discoveryTask.Port
	if port <= 0 {
		port = discoveryTask.Target.EffectivePort()
	}
	if port < 1 || port > 65535 || discoveryTask.Rate < 1 || discoveryTask.Concurrency < 1 || discoveryTask.Timeout <= 0 {
		plan.Status = report.ExecutionFailedStart
		plan.Reason = "source task is missing bounded HTTP execution controls"
		return plan
	}
	scheme := strings.ToLower(strings.TrimSpace(discoveryTask.Target.Scheme))
	if scheme == "" {
		if port == 443 || port == 8443 {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	if scheme != "http" && scheme != "https" {
		plan.Status = report.ExecutionFailedStart
		plan.Reason = "source task has no supported HTTP origin"
		return plan
	}
	if err := discoveryTask.AuthorizedScope.Authorize(scope.Request{
		Host: discoveryTask.Target.Host, Port: port, Action: scope.ActionActive, Category: "http", Method: "GET",
		Rate: discoveryTask.Rate, Concurrency: discoveryTask.Concurrency,
		HostsRequested: max(1, discoveryTask.HostsRequested), At: time.Now(),
	}); err != nil {
		plan.Status = report.ExecutionDeniedScope
		plan.Reason = "source origin is not authorized for GET validation"
		return plan
	}
	origin := scheme + "://" + discoveryTask.Target.Host
	if (scheme == "http" && port != 80) || (scheme == "https" && port != 443) {
		origin = scheme + "://" + net.JoinHostPort(discoveryTask.Target.Host, fmt.Sprint(port))
	} else if strings.Contains(discoveryTask.Target.Host, ":") {
		origin = scheme + "://[" + discoveryTask.Target.Host + "]"
	}

	candidates := make(map[string]webParameterCandidate)
	for _, discoveryResult := range discoveryResults {
		if discoveryResult.ModuleID != webRouteDiscoveryModuleID {
			continue
		}
		if discoveryResult.Status != report.ExecutionCompleted && discoveryResult.Status != report.ExecutionPartial {
			plan.SkippedCandidates++
			continue
		}
		resultPort := discoveryResult.Port
		if resultPort <= 0 {
			resultPort = port
		}
		if !strings.EqualFold(strings.TrimSpace(discoveryResult.Target), discoveryTask.Target.Host) || resultPort != port {
			plan.SkippedCandidates++
			continue
		}
		for _, asset := range discoveryResult.Assets {
			if asset.Type != "web_endpoint" && asset.Type != "web_form" && asset.Type != "api_operation" {
				continue
			}
			method, _ := asset.Metadata["method"].(string)
			if !strings.EqualFold(strings.TrimSpace(method), "GET") {
				continue
			}
			path, _ := asset.Metadata["path"].(string)
			safePath, ok := safeWebValidationPath(path)
			if !ok {
				if hasParameterMetadata(asset) {
					plan.SkippedCandidates++
				}
				continue
			}
			parameters := routeQueryParameters(asset)
			if asset.Type == "web_form" {
				parameters = append(parameters, eligibleGETFormFields(asset.Metadata["fields"])...)
			}
			for _, parameter := range parameters {
				parameter = strings.TrimSpace(parameter)
				if !validWebValidationParameter(parameter) || sensitiveWebValidationParameter(parameter) {
					plan.SkippedCandidates++
					continue
				}
				candidateURL := origin + safePath
				candidate := webParameterCandidate{url: candidateURL, parameter: parameter}
				candidates[candidateURL+"\x00"+parameter] = candidate
			}
		}
	}
	keys := make([]string, 0, len(candidates))
	for key := range candidates {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		if plan.SkippedCandidates == 0 {
			plan.Reason = "no eligible GET query or form parameters were discovered"
		} else {
			plan.Reason = "discovered route candidates were skipped by the GET-only validation policy"
		}
		return plan
	}
	if len(keys) > maxWebValidationTargets {
		plan.Truncated = true
		plan.SkippedCandidates += len(keys) - maxWebValidationTargets
		keys = keys[:maxWebValidationTargets]
		plan.Status = report.ExecutionPartial
		plan.Reason = boundedWebValidationReason("web parameter candidate limit reached; remaining GET parameters were not scheduled")
	} else {
		if plan.SkippedCandidates > 0 {
			plan.Status = report.ExecutionPartial
			plan.Reason = boundedWebValidationReason("some discovered candidates were skipped by GET-only, path-safety, scope, or candidate-limit policies")
		} else {
			plan.Status = report.ExecutionCompleted
		}
	}

	probes := make([]WebProbeTarget, 0, len(keys))
	identityParts := []string{discoveryTask.ID, discoveryTask.Target.Host, fmt.Sprint(port), scheme}
	for _, key := range keys {
		candidate := candidates[key]
		probes = append(probes, WebProbeTarget{
			URL: candidate.url, Method: "GET", Parameter: candidate.parameter,
			CheckSQLi: true, CheckXSS: true, MarkerAllowed: false,
		})
		identityParts = append(identityParts, candidate.url, candidate.parameter)
	}
	plan.Tasks = []Task{{
		ID: stableWebValidationTaskID(identityParts...), ModuleID: webParameterValidationModuleID,
		ProfileID: discoveryTask.ProfileID, Target: discoveryTask.Target, Port: port,
		Action: scope.ActionActive, Method: "GET", Category: "http",
		Rate: discoveryTask.Rate, Concurrency: discoveryTask.Concurrency,
		HostsRequested:     max(1, discoveryTask.HostsRequested),
		MaxDiscoveredHosts: discoveryTask.MaxDiscoveredHosts, MaxResolvedAddresses: discoveryTask.MaxResolvedAddresses,
		Preset: discoveryTask.Preset, Timeout: discoveryTask.Timeout,
		AuthorizedScope: discoveryTask.AuthorizedScope, WebProbeTargets: probes,
	}}
	return plan
}

// BuildWebPostMarkerPlan selects at most one plain text field from each safe,
// explicitly scoped POST form. The consent value is transient on Task and is
// checked again by the adapter immediately before the POST request.
func BuildWebPostMarkerPlan(discoveryTask Task, discoveryResults []TaskResult, postConsent bool, approvedRoutes []string) WebParameterValidationPlan {
	plan := WebParameterValidationPlan{Status: report.ExecutionSkippedConfiguration}
	if discoveryTask.ModuleID != webRouteDiscoveryModuleID || discoveryTask.Action != scope.ActionActive ||
		!strings.EqualFold(strings.TrimSpace(discoveryTask.Method), "GET") || discoveryTask.Category != "http" || !discoveryTask.Target.Networkable() {
		plan.Status = report.ExecutionFailedStart
		plan.Reason = "source task is not an active scoped web route discovery task"
		return plan
	}
	port := discoveryTask.Port
	if port <= 0 {
		port = discoveryTask.Target.EffectivePort()
	}
	if port < 1 || port > 65535 || discoveryTask.Rate < 1 || discoveryTask.Concurrency < 1 || discoveryTask.Timeout <= 0 {
		plan.Status = report.ExecutionFailedStart
		plan.Reason = "source task is missing bounded HTTP execution controls"
		return plan
	}
	scheme := strings.ToLower(strings.TrimSpace(discoveryTask.Target.Scheme))
	if scheme == "" {
		if port == 443 || port == 8443 {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	if scheme != "http" && scheme != "https" {
		plan.Status = report.ExecutionFailedStart
		plan.Reason = "source task has no supported HTTP origin"
		return plan
	}
	if !postConsent {
		plan.Reason = "current-run POST confirmation is required for marker planning"
		return plan
	}
	approvedRoutes, err := NormalizePOSTRouteApprovals(approvedRoutes)
	if err != nil {
		plan.Status = report.ExecutionFailedStart
		plan.Reason = "exact POST route approvals are invalid"
		return plan
	}
	if len(approvedRoutes) == 0 {
		plan.Reason = "an exact POST route approval is required for marker planning"
		return plan
	}
	approvedRouteSet := make(map[string]struct{}, len(approvedRoutes))
	for _, approvedRoute := range approvedRoutes {
		approvedRouteSet[approvedRoute] = struct{}{}
	}
	if err := discoveryTask.AuthorizedScope.Authorize(scope.Request{
		Host: discoveryTask.Target.Host, Port: port, Action: scope.ActionActive, Category: "http", Method: "GET",
		Rate: discoveryTask.Rate, Concurrency: discoveryTask.Concurrency,
		HostsRequested: max(1, discoveryTask.HostsRequested), At: time.Now(),
	}); err != nil {
		plan.Status = report.ExecutionDeniedScope
		plan.Reason = "source origin is not authorized for GET route discovery"
		return plan
	}
	// This evaluates only the configured scope grant. It is not run-time
	// consent; Task.PostConsent carries the current flag to the adapter.
	postScopeAllowed := discoveryTask.AuthorizedScope.Authorize(scope.Request{
		Host: discoveryTask.Target.Host, Port: port, Action: scope.ActionActive, Category: "http", Method: "POST", ConfirmPost: true,
		Rate: discoveryTask.Rate, Concurrency: discoveryTask.Concurrency,
		HostsRequested: max(1, discoveryTask.HostsRequested), At: time.Now(),
	}) == nil

	origin := scheme + "://" + discoveryTask.Target.Host
	if (scheme == "http" && port != 80) || (scheme == "https" && port != 443) {
		origin = scheme + "://" + net.JoinHostPort(discoveryTask.Target.Host, fmt.Sprint(port))
	} else if strings.Contains(discoveryTask.Target.Host, ":") {
		origin = scheme + "://[" + discoveryTask.Target.Host + "]"
	}
	candidates := make(map[string]webParameterCandidate)
	for _, discoveryResult := range discoveryResults {
		if discoveryResult.ModuleID != webRouteDiscoveryModuleID {
			continue
		}
		if discoveryResult.Status != report.ExecutionCompleted && discoveryResult.Status != report.ExecutionPartial {
			plan.SkippedCandidates++
			continue
		}
		resultPort := discoveryResult.Port
		if resultPort <= 0 {
			resultPort = port
		}
		if discoveryResult.TaskID != discoveryTask.ID || !strings.EqualFold(strings.TrimSpace(discoveryResult.Target), discoveryTask.Target.Host) || resultPort != port {
			plan.SkippedCandidates++
			continue
		}
		for _, asset := range discoveryResult.Assets {
			if asset.Type != "web_form" {
				continue
			}
			method, _ := asset.Metadata["method"].(string)
			if !strings.EqualFold(strings.TrimSpace(method), "POST") {
				continue
			}
			path, _ := asset.Metadata["path"].(string)
			safePath, ok := safeWebValidationPath(path)
			field := eligiblePOSTMarkerField(asset.Metadata["fields"])
			if !ok || field == "" || !postScopeAllowed {
				plan.SkippedCandidates++
				continue
			}
			if _, approved := approvedRouteSet[safePath]; !approved {
				plan.SkippedCandidates++
				continue
			}
			candidateURL := origin + safePath
			candidates[candidateURL+"\x00"+field] = webParameterCandidate{url: candidateURL, parameter: field}
		}
	}
	keys := make([]string, 0, len(candidates))
	for key := range candidates {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		if plan.SkippedCandidates > 0 {
			plan.Reason = "discovered POST forms were skipped by field-safety, path-safety, result-identity, or scope policy"
		}
		return plan
	}
	if len(keys) > maxWebPostMarkerTargets {
		plan.Truncated = true
		plan.SkippedCandidates += len(keys) - maxWebPostMarkerTargets
		keys = keys[:maxWebPostMarkerTargets]
		plan.Status = report.ExecutionPartial
		plan.Reason = boundedWebValidationReason("POST marker candidate limit reached; remaining forms were not scheduled")
	} else if plan.SkippedCandidates > 0 {
		plan.Status = report.ExecutionPartial
		plan.Reason = "some discovered POST forms were skipped by field-safety, path-safety, result-identity, or scope policy"
	} else {
		plan.Status = report.ExecutionCompleted
	}
	plan.Tasks = make([]Task, 0, len(keys))
	for _, key := range keys {
		candidate := candidates[key]
		plan.Tasks = append(plan.Tasks, Task{
			ID:       stableWebValidationTaskID("post-marker", discoveryTask.ID, discoveryTask.Target.Host, fmt.Sprint(port), scheme, candidate.url, candidate.parameter),
			ModuleID: webParameterValidationModuleID, ProfileID: discoveryTask.ProfileID,
			Target: discoveryTask.Target, Port: port, Action: scope.ActionActive, Method: "GET", Category: "http",
			PostConsent: postConsent, Rate: discoveryTask.Rate, Concurrency: discoveryTask.Concurrency,
			HostsRequested: max(1, discoveryTask.HostsRequested), MaxDiscoveredHosts: discoveryTask.MaxDiscoveredHosts,
			MaxResolvedAddresses: discoveryTask.MaxResolvedAddresses, Preset: discoveryTask.Preset, Timeout: discoveryTask.Timeout,
			AuthorizedScope: discoveryTask.AuthorizedScope,
			WebProbeTargets: []WebProbeTarget{{URL: candidate.url, Method: "POST", Parameter: candidate.parameter, CheckXSS: true, MarkerAllowed: true}},
		})
	}
	return plan
}

// NormalizePOSTRouteApprovals accepts exact in-origin URL paths only. It
// rejects query strings, wildcards, encoded separators, action-like paths,
// and other values that cannot safely identify one discovered form route.
func NormalizePOSTRouteApprovals(paths []string) ([]string, error) {
	approved := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		path := strings.TrimSpace(raw)
		if path == "" {
			return nil, fmt.Errorf("POST route approval must be a non-empty path")
		}
		normalized, ok := safeWebValidationPath(path)
		if !ok {
			return nil, fmt.Errorf("POST route approval is not a safe exact path")
		}
		approved[normalized] = struct{}{}
	}
	result := make([]string, 0, len(approved))
	for path := range approved {
		result = append(result, path)
	}
	sort.Strings(result)
	return result, nil
}

func routeQueryParameters(asset report.Asset) []string {
	if asset.Type == "api_operation" {
		parameters := metadataStrings(asset.Metadata["parameters"])
		result := make([]string, 0, len(parameters))
		for _, parameter := range parameters {
			location, name, found := strings.Cut(parameter, ":")
			if found && strings.EqualFold(strings.TrimSpace(location), "query") {
				result = append(result, name)
			}
		}
		return result
	}
	return metadataStrings(asset.Metadata["query_parameters"])
}

func eligibleGETFormFields(raw any) []string {
	encoded, err := json.Marshal(raw)
	if err != nil || len(encoded) > 1<<20 {
		return nil
	}
	var fields []webFormFieldMetadata
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil
	}
	result := make([]string, 0, len(fields))
	for _, field := range fields {
		switch strings.ToLower(strings.TrimSpace(field.Type)) {
		case "text", "search", "email", "url", "tel", "number", "date", "datetime-local", "month", "time", "week", "select", "textarea":
			result = append(result, field.Name)
		}
	}
	return result
}

func eligiblePOSTMarkerField(raw any) string {
	encoded, err := json.Marshal(raw)
	if err != nil || len(encoded) > 1<<20 {
		return ""
	}
	var fields []webFormFieldMetadata
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return ""
	}
	eligible := make([]string, 0, len(fields))
	for _, field := range fields {
		switch strings.ToLower(strings.TrimSpace(field.Type)) {
		case "text", "search", "textarea":
			name := strings.TrimSpace(field.Name)
			if validWebValidationParameter(name) && !sensitiveWebValidationParameter(name) {
				eligible = append(eligible, name)
			}
		}
	}
	sort.Strings(eligible)
	if len(eligible) == 0 {
		return ""
	}
	return eligible[0]
}

func metadataStrings(raw any) []string {
	switch values := raw.(type) {
	case []string:
		return append([]string(nil), values...)
	case []any:
		result := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				result = append(result, text)
			}
		}
		return result
	default:
		return nil
	}
}

func hasParameterMetadata(asset report.Asset) bool {
	if len(metadataStrings(asset.Metadata["query_parameters"])) > 0 || len(eligibleGETFormFields(asset.Metadata["fields"])) > 0 {
		return true
	}
	if asset.Type == "api_operation" {
		for _, parameter := range metadataStrings(asset.Metadata["parameters"]) {
			if strings.HasPrefix(strings.ToLower(parameter), "query:") {
				return true
			}
		}
	}
	return false
}

func safeWebValidationPath(raw string) (string, bool) {
	if raw == "" {
		raw = "/"
	}
	if len(raw) > maxWebValidationPathBytes || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") ||
		strings.ContainsAny(raw, "\\?#\r\n\x00") || strings.Contains(raw, "%") {
		return "", false
	}
	segments := strings.Split(raw, "/")
	previous := ""
	for _, segment := range segments {
		if segment == "." || segment == ".." || strings.ContainsAny(segment, "{}") || isSensitiveWebPathKey(segment) || isSensitiveWebPathKey(previous) || opaqueWebPathToken(segment) || stateChangingWebPathSegment(segment) {
			return "", false
		}
		previous = strings.ToLower(strings.Trim(segment, "-_."))
	}
	if raw == "/" {
		return raw, true
	}
	return strings.TrimSuffix(raw, "/"), true
}

func isSensitiveWebPathKey(segment string) bool {
	for _, token := range strings.FieldsFunc(strings.ToLower(strings.Trim(segment, "-_.")), func(character rune) bool {
		return !unicode.IsLetter(character) && !unicode.IsDigit(character)
	}) {
		switch token {
		case "auth", "authorization", "password", "passwd", "secret", "token", "apikey", "key", "session", "sid", "signature", "reset", "verify", "invite", "credential":
			return true
		}
	}
	return false
}

func opaqueWebPathToken(segment string) bool {
	if len(segment) >= 36 && strings.Count(segment, "-") == 4 {
		return true
	}
	if len(segment) < 24 {
		return false
	}
	letters, digits := false, false
	for _, character := range segment {
		if unicode.IsLetter(character) {
			letters = true
			continue
		}
		if unicode.IsDigit(character) {
			digits = true
			continue
		}
		if character != '_' && character != '-' && character != '.' {
			return false
		}
	}
	return letters && digits
}

func stateChangingWebPathSegment(segment string) bool {
	for _, token := range strings.FieldsFunc(strings.ToLower(strings.Trim(segment, "-_.")), func(character rune) bool {
		return !unicode.IsLetter(character) && !unicode.IsDigit(character)
	}) {
		switch token {
		case "logout", "delete", "remove", "destroy", "purchase", "checkout", "payment", "transfer", "send", "subscribe", "unsubscribe", "activate", "deactivate", "reset", "verify", "invite", "confirm", "approve", "cancel", "enable", "disable", "submit", "create", "update":
			return true
		}
	}
	return false
}

func validWebValidationParameter(parameter string) bool {
	if parameter == "" || len(parameter) > maxWebValidationParameterBytes {
		return false
	}
	for _, character := range parameter {
		if unicode.IsControl(character) || strings.ContainsRune("/?#\\", character) {
			return false
		}
	}
	return true
}

func sensitiveWebValidationParameter(parameter string) bool {
	normalized := strings.Builder{}
	previousLowerOrDigit := false
	for _, character := range parameter {
		if unicode.IsUpper(character) && previousLowerOrDigit {
			normalized.WriteByte('_')
		}
		if unicode.IsLetter(character) || unicode.IsDigit(character) {
			normalized.WriteRune(unicode.ToLower(character))
			previousLowerOrDigit = unicode.IsLower(character) || unicode.IsDigit(character)
		} else {
			normalized.WriteByte('_')
			previousLowerOrDigit = false
		}
	}
	for _, token := range strings.FieldsFunc(normalized.String(), func(character rune) bool { return character == '_' }) {
		switch token {
		case "password", "passwd", "secret", "token", "cookie", "session", "auth", "authorization", "oauth", "key", "apikey", "credential", "uuid", "csrf":
			return true
		}
	}
	return strings.Contains(strings.ToLower(parameter), "sensitive-parameter")
}

func stableWebValidationTaskID(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "web-parameter-validation-" + hex.EncodeToString(digest[:12])
}

func boundedWebValidationReason(reason string) string {
	runes := []rune(reason)
	if len(runes) > maxWebValidationPlanReasonRunes {
		return string(runes[:maxWebValidationPlanReasonRunes-1]) + "…"
	}
	return reason
}
