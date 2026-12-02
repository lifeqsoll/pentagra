package serviceapi

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	probeSource      = "PENTAGRA service API audit"
	maxProbeTime     = 30 * time.Second
	tlsHandshakeTime = 3 * time.Second
	maxAddresses     = 4
)

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Adapter struct{ Resolver Resolver }

type moduleSpec struct {
	category string
	method   string
	product  string
	path     string
}

var moduleSpecs = map[string]moduleSpec{
	searchModule:     {category: "search", method: "SEARCH_API_GET", product: "search-api", path: "/"},
	dockerModule:     {category: "docker_api", method: "DOCKER_API_GET", product: "docker", path: dockerVersionPath},
	kubernetesModule: {category: "kubernetes_api", method: "KUBERNETES_API_GET", product: "kubernetes", path: kubeVersionPath},
}

type observation struct {
	Address    string `json:"-"`
	Endpoint   string `json:"endpoint"`
	Scheme     string `json:"scheme"`
	TLS        bool   `json:"tls"`
	TLSVersion string `json:"tls_version,omitempty"`
	TLSCipher  string `json:"tls_cipher,omitempty"`
	HTTPStatus int    `json:"http_status"`
	Outcome    string `json:"outcome"`
	Product    string `json:"product,omitempty"`
	Version    string `json:"version,omitempty"`
	APIVersion string `json:"api_version,omitempty"`
	ItemKind   string `json:"item_kind,omitempty"`
	ItemCount  *int   `json:"item_count,omitempty"`
}

type endpointResult struct {
	observation observation
	metadata    parsedMetadata
	status      report.ExecutionStatus
	reason      string
}

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	spec, ok := moduleSpecs[task.ModuleID]
	if !ok || task.Action != scope.ActionActive || task.Category != spec.category || task.Method != spec.method {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "service API checks require the matching explicitly authorized GET operation"}
	}
	if task.Target.Kind != target.KindDomain && task.Target.Kind != target.KindAddress {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "service API checks require one explicitly scoped domain or IP target"}
	}
	port := task.Port
	if port == 0 {
		port = task.Target.EffectivePort()
	}
	if port < 1 || port > 65535 || (task.Port != 0 && task.Target.Port != 0 && task.Port != task.Target.Port) {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "service API checks require an explicitly authorized TCP port"}
	}
	task.Port = port
	if err := authorize(task, task.Target.Host, port, max(1, task.HostsRequested)); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "service API target or port is outside the authorized scope"}
	}
	scheme, err := targetScheme(task.Target, task.ModuleID, port)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: err.Error()}
	}
	probeCtx, cancel := context.WithTimeout(ctx, effectiveTimeout(task.Timeout))
	defer cancel()
	addresses, omitted, status, reason := adapter.authorizedAddresses(probeCtx, task, port)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	if len(addresses) == 0 {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "DNS answers contain no explicitly authorized service API address"}
	}
	hostsRequested := max(1, task.HostsRequested) + len(addresses) - 1
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	var firstFailure report.ExecutionStatus
	var firstReason string
	for index, address := range addresses {
		if probeCtx.Err() != nil {
			return contextResult(ctx, probeCtx, result, "service API scan")
		}
		if index > 0 {
			if err := waitForAdditionalRequest(probeCtx, task.Rate); err != nil {
				return contextResult(ctx, probeCtx, result, "service API address pacing")
			}
		}
		observations, probeStatus, probeReason := adapter.probeAddress(probeCtx, task, address, port, scheme, hostsRequested, spec)
		for _, item := range observations {
			addObservation(&result, task, item)
		}
		if probeStatus != "" && firstFailure == "" {
			firstFailure, firstReason = probeStatus, probeReason
		}
		if probeStatus == report.ExecutionCancelled {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: probeReason, Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations}
		}
	}
	if firstFailure != "" {
		if len(result.Evidence) == 0 {
			return scanner.ModuleResult{Status: firstFailure, Reason: firstReason}
		}
		markPartial(&result, firstReason)
	}
	if omitted > 0 {
		markPartial(&result, fmt.Sprintf("omitted %d resolved service API address(es) outside scope or beyond the address budget", omitted))
	}
	if len(result.Evidence) == 0 && result.Status == report.ExecutionCompleted {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "service API probe produced no normalized observations"}
	}
	return result
}

func (adapter Adapter) probeAddress(ctx context.Context, task scanner.Task, address netip.Addr, port int, scheme string, hostsRequested int, spec moduleSpec) ([]observation, report.ExecutionStatus, string) {
	client, transport := adapter.client(task, address, port, hostsRequested)
	defer transport.CloseIdleConnections()
	observations := make([]observation, 0, 2)
	requestCount := 0
	request := func(path string, query url.Values, prior parsedMetadata) endpointResult {
		if requestCount > 0 {
			if err := waitForAdditionalRequest(ctx, task.Rate); err != nil {
				return endpointResult{status: contextStatus(ctx), reason: "service API request pacing was cancelled or timed out"}
			}
		}
		requestCount++
		result := adapter.get(ctx, client, task, address, port, scheme, hostsRequested, path, query, spec, prior)
		if result.observation.HTTPStatus != 0 {
			observations = append(observations, result.observation)
		}
		return result
	}

	first := request(spec.path, nil, parsedMetadata{})
	if first.status != "" || first.observation.Outcome != "anonymous_operation_accepted" {
		return observations, first.status, first.reason
	}
	if task.ModuleID == searchModule {
		return observations, "", ""
	}
	version := first.metadata
	path := ""
	query := make(url.Values)
	switch task.ModuleID {
	case dockerModule:
		path = "/v" + version.APIVersion + "/containers/json"
		query.Set("all", "0")
		query.Set("limit", "1")
	case kubernetesModule:
		path = "/api/v1/namespaces"
		query.Set("limit", "1")
	default:
		return observations, report.ExecutionFailedStart, "service API module has no fixed read-only endpoint"
	}
	listing := request(path, query, version)
	if listing.status != "" || listing.observation.Outcome != "anonymous_operation_accepted" {
		return observations, listing.status, listing.reason
	}
	return observations, "", ""
}

func (adapter Adapter) get(ctx context.Context, client *http.Client, task scanner.Task, address netip.Addr, port int, scheme string, hostsRequested int, path string, query url.Values, spec moduleSpec, prior parsedMetadata) endpointResult {
	if err := authorize(task, task.Target.Host, port, hostsRequested); err != nil || authorize(task, address.String(), port, hostsRequested) != nil {
		return endpointResult{status: report.ExecutionDeniedScope, reason: "service API connection was blocked by scope authorization"}
	}
	requestURL := url.URL{Scheme: scheme, Host: net.JoinHostPort(targetURLHost(task.Target.Host), strconv.Itoa(port)), Path: path, RawQuery: query.Encode()}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return endpointResult{status: report.ExecutionFailedStart, reason: "fixed service API request could not be constructed"}
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("User-Agent", "PENTAGRA-service-api-audit")
	response, err := client.Do(request)
	if err != nil {
		return endpointResult{status: classifyError(ctx, err), reason: classifyReason(ctx, err)}
	}
	defer response.Body.Close()
	observed := observation{Address: address.String(), Endpoint: pathWithQuery(path, query), Scheme: scheme, TLS: scheme == "https", HTTPStatus: response.StatusCode, Outcome: classifyHTTPStatus(response.StatusCode), Product: spec.product}
	if response.TLS != nil {
		observed.TLSVersion = tlsVersionName(response.TLS.Version)
		observed.TLSCipher = tls.CipherSuiteName(response.TLS.CipherSuite)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return endpointResult{observation: observed}
	}
	if response.ContentLength > maxAPIResponse {
		observed.Outcome = "response_too_large"
		return endpointResult{observation: observed, status: report.ExecutionFailedOutputLimit, reason: "fixed service API response exceeded the configured size limit"}
	}
	mediaType, _, mediaErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaErr != nil || !(mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")) {
		observed.Outcome = "invalid_response"
		return endpointResult{observation: observed, status: report.ExecutionFailedParse, reason: "fixed service API response did not use a JSON content type"}
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxAPIResponse+1))
	if readErr != nil {
		observed.Outcome = "invalid_response"
		if ctx.Err() != nil {
			return endpointResult{observation: observed, status: contextStatus(ctx), reason: "service API response read was cancelled or timed out"}
		}
		return endpointResult{observation: observed, status: report.ExecutionFailedParse, reason: "fixed service API response could not be read safely"}
	}
	if len(body) > maxAPIResponse {
		observed.Outcome = "response_too_large"
		return endpointResult{observation: observed, status: report.ExecutionFailedOutputLimit, reason: "fixed service API response exceeded the configured size limit"}
	}
	metadata, parseErr := parsePayload(task.ModuleID, path, body)
	if parseErr != nil {
		observed.Outcome = "invalid_response"
		return endpointResult{observation: observed, status: report.ExecutionFailedParse, reason: "fixed service API response did not match its expected structure"}
	}
	observed.Outcome = "anonymous_operation_accepted"
	observed.Product = metadata.Product
	observed.Version = metadata.Version
	observed.APIVersion = metadata.APIVersion
	if prior.Product != "" {
		observed.Product = prior.Product
		observed.Version = prior.Version
		observed.APIVersion = prior.APIVersion
	}
	if metadata.ItemKind != "" {
		observed.ItemKind = metadata.ItemKind
		observed.ItemCount = metadata.ItemCount
	}
	if observed.Product == "" {
		observed.Product = spec.product
	}
	return endpointResult{observation: observed, metadata: metadata}
}

func (adapter Adapter) client(task scanner.Task, address netip.Addr, port, hostsRequested int) (*http.Client, *http.Transport) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS13, InsecureSkipVerify: true} //nolint:gosec -- no credentials are sent; certificate identity is checked by tls-audit.
	transport := &http.Transport{
		Proxy: nil, DisableKeepAlives: true, DisableCompression: true, ForceAttemptHTTP2: false,
		MaxConnsPerHost: 1, TLSClientConfig: tlsConfig, TLSHandshakeTimeout: tlsHandshakeTime,
		ResponseHeaderTimeout: min(effectiveTimeout(task.Timeout), 8*time.Second),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			if network != "tcp" || authorize(task, task.Target.Host, port, hostsRequested) != nil || authorize(task, address.String(), port, hostsRequested) != nil {
				return nil, errors.New("service API dial is outside the authorized scope")
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
		},
	}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, transport
}

func addObservation(result *scanner.ModuleResult, task scanner.Task, observed observation) {
	encoded, err := json.Marshal(observed)
	if err != nil {
		markPartial(result, "service API metadata could not be encoded")
		return
	}
	content := security.Redact(string(encoded))
	address := observedAddressFromTask(task, observed)
	evidenceID := stableID("service-api-evidence", task.ModuleID, address, strconv.Itoa(task.Port), content)
	hostID := stableID("service-api-host", address)
	serviceID := stableID("service-api-service", task.ModuleID, address, strconv.Itoa(task.Port), observed.Scheme)
	endpointID := stableID("service-api-endpoint", task.ModuleID, address, strconv.Itoa(task.Port), observed.Endpoint)
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "service_api_response", SourceTool: probeSource,
		Summary: fmt.Sprintf("%s returned HTTP %d for a fixed read-only API request", observed.Product, observed.HTTPStatus),
		Content: content, CollectedAt: time.Now().UTC(), SHA256: digest(content),
	})
	if !hasAsset(result, hostID) {
		result.Assets = append(result.Assets, report.Asset{ID: hostID, Type: "host", Name: security.Redact(task.Target.Host), Address: address, Source: probeSource, Confidence: 0.98, EvidenceIDs: []string{evidenceID}})
	} else {
		appendAssetEvidence(result, hostID, evidenceID)
	}
	domainID := ""
	if task.Target.Kind == target.KindDomain {
		domainID = stableID("service-api-domain", task.Target.Host)
		if !hasAsset(result, domainID) {
			result.Assets = append(result.Assets, report.Asset{ID: domainID, Type: "domain", Name: security.Redact(task.Target.Host), Address: security.Redact(task.Target.Host), Source: probeSource, Confidence: 0.98, EvidenceIDs: []string{evidenceID}})
		} else {
			appendAssetEvidence(result, domainID, evidenceID)
		}
		appendRelation(result, domainID, hostID, report.RelationResolvesTo, evidenceID)
	}
	serviceName := observed.Product
	if serviceName == "" {
		serviceName = moduleSpecs[task.ModuleID].product
	}
	service := report.Service{ID: serviceID, Port: task.Port, Protocol: "tcp", State: "open", Name: serviceName, Version: observed.Version, Source: probeSource, Confidence: 0.98, EvidenceIDs: []string{evidenceID}}
	assetIndex := findAssetIndex(result, hostID)
	if assetIndex >= 0 {
		found := false
		for index := range result.Assets[assetIndex].Services {
			if result.Assets[assetIndex].Services[index].ID == serviceID {
				result.Assets[assetIndex].Services[index].EvidenceIDs = appendUnique(result.Assets[assetIndex].Services[index].EvidenceIDs, evidenceID)
				if service.Version != "" {
					result.Assets[assetIndex].Services[index].Version = service.Version
				}
				found = true
				break
			}
		}
		if !found {
			result.Assets[assetIndex].Services = append(result.Assets[assetIndex].Services, service)
		}
	}
	appendRelation(result, hostID, serviceID, report.RelationExposes, evidenceID)
	appendRelation(result, hostID, serviceID, report.RelationRuns, evidenceID)
	if observed.TLS {
		appendRelation(result, serviceID, endpointID, report.RelationTerminatesTLS, evidenceID)
	}
	endpointName := observed.Endpoint
	if endpointName == "" {
		endpointName = "/"
	}
	if !hasAsset(result, endpointID) {
		endpointAddress := observed.Scheme + "://" + net.JoinHostPort(targetURLHost(task.Target.Host), strconv.Itoa(task.Port)) + endpointName
		result.Assets = append(result.Assets, report.Asset{ID: endpointID, Type: "api_endpoint", Name: endpointName, Address: security.Redact(endpointAddress), Source: probeSource, Confidence: 0.98, EvidenceIDs: []string{evidenceID}})
	} else {
		appendAssetEvidence(result, endpointID, evidenceID)
	}
	appendRelation(result, serviceID, endpointID, report.RelationRuns, evidenceID)
	if observed.Outcome == "anonymous_operation_accepted" && reportableOperation(task.ModuleID, observed.Endpoint) {
		finding := exposureFinding(task, observed, hostID, serviceID, endpointID, evidenceID)
		result.Findings = append(result.Findings, finding)
		appendRelation(result, endpointID, finding.ID, report.RelationExposes, evidenceID)
	}
}

func reportableOperation(module, endpoint string) bool {
	switch module {
	case searchModule:
		return endpoint == "/"
	case dockerModule:
		return strings.Contains(endpoint, "/containers/json?")
	case kubernetesModule:
		return endpoint == "/api/v1/namespaces?limit=1"
	default:
		return false
	}
}

func exposureFinding(task scanner.Task, observed observation, hostID, serviceID, endpointID, evidenceID string) report.Finding {
	title, impact, severity := "Unauthenticated read-only API operation is reachable", "A fixed unauthenticated read-only API operation returned a valid response; the response was reduced to allowlisted metadata.", "low"
	switch task.ModuleID {
	case searchModule:
		title = "Search service exposes root metadata without authentication"
		impact = "An unauthenticated request retrieved the service identity and version from the fixed root endpoint; cluster identifiers and names were discarded. This does not establish access to search indices or documents."
	case dockerModule:
		title = "Docker API exposes a container-list operation without authentication"
		impact = "An unauthenticated request listed at most one running container summary. Container names, IDs, images, labels, and port mappings were discarded; this does not test any write or execution operation."
		severity = "medium"
	case kubernetesModule:
		title = "Kubernetes API permits an unauthenticated namespace-list request"
		impact = "An unauthenticated request listed at most one namespace. Namespace names and resource metadata were discarded; this does not establish access to workloads or permission to modify the cluster."
	}
	if !observed.TLS {
		impact += " The response used plaintext HTTP, so transport confidentiality was not provided."
	}
	return report.Finding{
		ID:    stableID("service-api-finding", task.ModuleID, observed.Endpoint, observed.Scheme, hostID),
		Title: title, Description: impact,
		Rationale: "The fixed read-only API operation returned a valid service-specific response without credentials; the assessment does not infer permissions beyond that operation.",
		Category:  "unauthenticated_api_exposure", Severity: severity,
		Asset: endpointID, Service: serviceID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID},
		SourceTool: probeSource, Confidence: 0.98, Impact: impact,
		Remediation: "Restrict the API listener to trusted management networks and require the service's supported authentication and transport protections.",
	}
}

func targetScheme(endpoint target.Target, module string, port int) (string, error) {
	if endpoint.Scheme != "" {
		if endpoint.Scheme != "http" && endpoint.Scheme != "https" {
			return "", errors.New("service API target scheme must be http or https")
		}
		return endpoint.Scheme, nil
	}
	switch module {
	case searchModule:
		switch port {
		case 80, 9200:
			return "http", nil
		case 443, 9243:
			return "https", nil
		}
	case dockerModule:
		switch port {
		case 80, 2375:
			return "http", nil
		case 443, 2376:
			return "https", nil
		}
	case kubernetesModule:
		switch port {
		case 80:
			return "http", nil
		case 443, 6443:
			return "https", nil
		}
	}
	return "", errors.New("custom service API ports require an explicit http:// or https:// target scheme")
}

func authorize(task scanner.Task, host string, port, hostsRequested int) error {
	if hostsRequested < 1 {
		hostsRequested = 1
	}
	spec, ok := moduleSpecs[task.ModuleID]
	if !ok {
		return errors.New("unknown service API module")
	}
	return task.AuthorizedScope.Authorize(scope.Request{Host: host, Port: port, Action: scope.ActionActive, Category: spec.category, Method: spec.method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: hostsRequested, At: time.Now()})
}

func waitForAdditionalRequest(ctx context.Context, rate int) error {
	if paced, err := scanner.WaitForAdditionalRequest(ctx); paced {
		return err
	}
	if rate < 1 {
		rate = 1
	}
	timer := time.NewTimer(time.Second / time.Duration(rate))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (adapter Adapter) authorizedAddresses(ctx context.Context, task scanner.Task, port int) ([]netip.Addr, int, report.ExecutionStatus, string) {
	var candidates []netip.Addr
	if address, err := netip.ParseAddr(task.Target.Host); err == nil {
		candidates = []netip.Addr{address.Unmap()}
	} else {
		resolver := adapter.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		resolved, err := resolver.LookupNetIP(ctx, "ip", task.Target.Host)
		if err != nil {
			if ctx.Err() != nil {
				return nil, 0, contextStatus(ctx), "service API DNS lookup was cancelled or timed out"
			}
			return nil, 0, report.ExecutionFailedStart, "could not resolve the scoped service API domain"
		}
		candidates = append(candidates, resolved...)
	}
	unique := make(map[netip.Addr]struct{}, len(candidates))
	allowed := make([]netip.Addr, 0, len(candidates))
	for _, address := range candidates {
		if !address.IsValid() {
			continue
		}
		address = address.Unmap()
		if _, exists := unique[address]; exists {
			continue
		}
		unique[address] = struct{}{}
		if authorize(task, task.Target.Host, port, 1) == nil && authorize(task, address.String(), port, 1) == nil {
			allowed = append(allowed, address)
		}
	}
	sort.Slice(allowed, func(i, j int) bool { return allowed[i].Less(allowed[j]) })
	baseHosts := max(1, task.HostsRequested)
	maxByScope := task.AuthorizedScope.Policy.MaxHosts - baseHosts + 1
	if maxByScope < 1 {
		return nil, len(unique), report.ExecutionDeniedScope, "service API target count exceeds the authorized host budget"
	}
	budget := task.MaxResolvedAddresses
	if budget < 1 {
		budget = 1
	}
	if budget > maxAddresses {
		budget = maxAddresses
	}
	if budget > maxByScope {
		budget = maxByScope
	}
	omitted := len(unique) - len(allowed)
	if len(allowed) > budget {
		omitted += len(allowed) - budget
		allowed = allowed[:budget]
	}
	if len(allowed) == 0 {
		return nil, omitted, report.ExecutionDeniedScope, "DNS answers contain no explicitly authorized service API address"
	}
	hostsRequested := baseHosts + len(allowed) - 1
	if authorize(task, task.Target.Host, port, hostsRequested) != nil {
		return nil, omitted, report.ExecutionDeniedScope, "service API domain exceeds the authorized host budget"
	}
	for _, address := range allowed {
		if authorize(task, address.String(), port, hostsRequested) != nil {
			return nil, omitted, report.ExecutionDeniedScope, "resolved service API addresses exceed the authorized scope"
		}
	}
	return allowed, omitted, "", ""
}

func contextResult(parent, ctx context.Context, partial scanner.ModuleResult, operation string) scanner.ModuleResult {
	status := contextStatus(ctx)
	if parent.Err() == context.Canceled {
		status = report.ExecutionCancelled
	}
	if status == report.ExecutionCancelled {
		return scanner.ModuleResult{Status: status, Reason: operation + " was cancelled", Assets: partial.Assets, Findings: partial.Findings, Evidence: partial.Evidence, Relations: partial.Relations}
	}
	return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: operation + " exceeded its task deadline", Assets: partial.Assets, Findings: partial.Findings, Evidence: partial.Evidence, Relations: partial.Relations}
}

func classifyHTTPStatus(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_required"
	case status == http.StatusForbidden:
		return "authorization_denied"
	case status >= 300 && status < 400:
		return "redirect_not_followed"
	case status == http.StatusNotFound:
		return "not_found"
	case status >= 200 && status < 300:
		return "response_received"
	case status >= 400 && status < 500:
		return "request_rejected"
	default:
		return "indeterminate"
	}
}

func classifyError(ctx context.Context, err error) report.ExecutionStatus {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return report.ExecutionCancelled
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
		return report.ExecutionFailedTimeout
	}
	return report.ExecutionFailedStart
}

func classifyReason(ctx context.Context, err error) string {
	switch classifyError(ctx, err) {
	case report.ExecutionCancelled:
		return "service API request was cancelled"
	case report.ExecutionFailedTimeout:
		return "service API request timed out"
	default:
		return "service API request could not be completed"
	}
}

func contextStatus(ctx context.Context) report.ExecutionStatus {
	if errors.Is(ctx.Err(), context.Canceled) {
		return report.ExecutionCancelled
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return report.ExecutionFailedTimeout
	}
	return report.ExecutionFailedStart
}

func isTimeout(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}

func effectiveTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 || timeout > maxProbeTime {
		return maxProbeTime
	}
	return timeout
}

func targetURLHost(host string) string { return strings.Trim(host, "[]") }

func pathWithQuery(path string, query url.Values) string {
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

func tlsVersionName(version uint16) string {
	switch version {
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS13:
		return "TLS 1.3"
	default:
		return "unknown"
	}
}

func hasAsset(result *scanner.ModuleResult, id string) bool { return findAssetIndex(result, id) >= 0 }

func findAssetIndex(result *scanner.ModuleResult, id string) int {
	for index := range result.Assets {
		if result.Assets[index].ID == id {
			return index
		}
	}
	return -1
}

func appendAssetEvidence(result *scanner.ModuleResult, assetID, evidenceID string) {
	index := findAssetIndex(result, assetID)
	if index >= 0 {
		result.Assets[index].EvidenceIDs = appendUnique(result.Assets[index].EvidenceIDs, evidenceID)
	}
}

func appendRelation(result *scanner.ModuleResult, fromID, toID string, relationType report.RelationType, evidenceID string) {
	id := stableID("service-api-relation", fromID, toID, string(relationType))
	for index := range result.Relations {
		if result.Relations[index].ID == id {
			result.Relations[index].EvidenceIDs = appendUnique(result.Relations[index].EvidenceIDs, evidenceID)
			return
		}
	}
	result.Relations = append(result.Relations, report.Relation{ID: id, FromID: fromID, ToID: toID, Type: relationType, Source: probeSource, Confidence: 0.98, EvidenceIDs: []string{evidenceID}})
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func stableID(prefix string, parts ...string) string {
	joined := prefix + "\x00" + strings.Join(parts, "\x00")
	return prefix + "-" + digest(joined)[:16]
}

func digest(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:])
}

func observedAddressFromTask(_ scanner.Task, observed observation) string { return observed.Address }

func markPartial(result *scanner.ModuleResult, reason string) {
	result.Status = report.ExecutionPartial
	reason = security.Redact(strings.TrimSpace(reason))
	if result.Reason == "" {
		result.Reason = reason
		return
	}
	result.Reason += "; " + reason
}

var _ scanner.Adapter = Adapter{}
