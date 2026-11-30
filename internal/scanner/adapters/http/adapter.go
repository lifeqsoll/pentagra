package http

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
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
)

const maxRedirects = 5

var fixedPaths = []string{"/", "/metrics", "/actuator/health", "/health", "/swagger", "/openapi.json", "/graphiql", "/.git/HEAD", "/.env"}

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Adapter struct {
	Runner   *scanner.ProcessRunner
	Resolver Resolver
}

type Record struct {
	URL        string
	Host       string
	Scheme     string
	Path       string
	Port       int
	Method     string
	StatusCode int
	Title      string
	WebServer  string
	Location   string
	Tech       []string
	Header     map[string]string
}

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if adapter.Runner == nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "Tool Manager process runner is unavailable"}
	}
	if task.Action != scope.ActionActive || task.Category != "http" || task.Method != "HEAD" || !task.Target.Networkable() {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "httpx requires a scoped active HEAD request"}
	}
	baseURL, err := taskURL(task, task.Target.Host, task.Port, "/")
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error())}
	}
	ips, status, reason := adapter.authorizedIPs(ctx, task, task.Target.Host, task.Port, "HEAD")
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	args, err := HTTPXArgs(task, baseURL, ips)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error())}
	}
	process := adapter.Runner.Run(ctx, "httpx", args, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 16 << 20})
	records, parseErr := ParseJSONL(process.Stdout)
	result := Normalize(task, records)
	if process.Status != report.ExecutionCompleted {
		result.Status = process.Status
		result.Reason = security.Redact(process.Reason)
		if parseErr != nil && len(records) > 0 {
			result.Reason += "; valid structured records were retained"
		}
		return result
	}
	if parseErr != nil {
		result.Status = report.ExecutionFailedParse
		result.Reason = security.Redact(parseErr.Error()) + "; valid structured records were retained"
		return result
	}
	if err := authorizeHTTPMethod(task, task.Target.Host, task.Port, "OPTIONS"); err != nil {
		result.Reason = "CORS preflight check skipped because OPTIONS is outside the authorized scope"
	} else {
		optionsIPs, optionsStatus, optionsReason := adapter.authorizedIPs(ctx, task, task.Target.Host, task.Port, "OPTIONS")
		if optionsStatus != "" {
			result.Reason = security.Redact(optionsReason)
		} else if err := waitForRequestRate(ctx, task.Rate); err != nil {
			result.Status, result.Reason = report.ExecutionCancelled, "execution cancelled while rate limiting CORS preflight"
			return result
		} else {
			optionsArgs, argsErr := HTTPXOptionsArgs(task, baseURL, optionsIPs)
			if argsErr != nil {
				result.Reason = security.Redact(argsErr.Error())
			} else {
				optionsProcess := adapter.Runner.Run(ctx, "httpx", optionsArgs, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 4 << 20})
				if optionsProcess.Status != report.ExecutionCompleted {
					result.Status, result.Reason = optionsProcess.Status, security.Redact(optionsProcess.Reason)
					return result
				}
				optionsRecords, optionsParseErr := ParseJSONL(optionsProcess.Stdout)
				result = mergeResults(result, Normalize(task, optionsRecords))
				if optionsParseErr != nil {
					result.Status, result.Reason = report.ExecutionFailedParse, security.Redact(optionsParseErr.Error())
					return result
				}
			}
		}
	}
	// httpx is deliberately run without -follow-redirects. Follow only the
	// root response's Location, and authorize every hop before making a request.
	root := findRootRecord(records)
	if root == nil || root.Location == "" {
		return result
	}
	currentURL := baseURL
	location := root.Location
	for hop := 0; hop < maxRedirects && location != ""; hop++ {
		nextURL, redirectErr := ScopedRedirect(task, currentURL, location)
		if redirectErr != nil {
			result.Reason = "redirect chain stopped at an out-of-scope or unsafe destination"
			break
		}
		parsed, _ := url.Parse(nextURL)
		host := parsed.Hostname()
		port := effectivePort(parsed)
		hopIPs, hopStatus, hopReason := adapter.authorizedIPs(ctx, task, host, port, "HEAD")
		if hopStatus != "" {
			result.Reason = "redirect chain stopped: " + security.Redact(hopReason)
			break
		}
		if err := waitForRequestRate(ctx, task.Rate); err != nil {
			result.Status, result.Reason = report.ExecutionCancelled, "execution cancelled while rate limiting redirect checks"
			return result
		}
		hopArgs, argsErr := httpxArgs(task, nextURL, hopIPs, "HEAD", false, false)
		if argsErr != nil {
			result.Reason = "redirect chain stopped because its destination was invalid"
			break
		}
		hopProcess := adapter.Runner.Run(ctx, "httpx", hopArgs, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 4 << 20})
		if hopProcess.Status != report.ExecutionCompleted {
			result.Status, result.Reason = hopProcess.Status, security.Redact(hopProcess.Reason)
			return result
		}
		hopRecords, hopParseErr := ParseJSONL(hopProcess.Stdout)
		result = mergeResults(result, Normalize(task, hopRecords))
		if hopParseErr != nil {
			result.Status = report.ExecutionFailedParse
			result.Reason = security.Redact(hopParseErr.Error())
			return result
		}
		if len(hopRecords) == 0 {
			break
		}
		currentURL = nextURL
		location = hopRecords[0].Location
	}
	return result
}

func HTTPXArgs(task scanner.Task, rawURL string, resolvedIPs []netip.Addr) ([]string, error) {
	return httpxArgs(task, rawURL, resolvedIPs, "HEAD", true, false)
}

func HTTPXOptionsArgs(task scanner.Task, rawURL string, resolvedIPs []netip.Addr) ([]string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("CORS preflight URL must be a valid http(s) endpoint")
	}
	if err := authorizeHTTPMethod(task, parsed.Hostname(), effectivePort(parsed), "OPTIONS"); err != nil {
		return nil, fmt.Errorf("CORS preflight is not authorized by scope")
	}
	return httpxArgs(task, rawURL, resolvedIPs, "OPTIONS", false, true)
}

func httpxArgs(task scanner.Task, rawURL string, resolvedIPs []netip.Addr, method string, includeFixedPaths, corsHeaders bool) ([]string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("httpx URL must be an http(s) endpoint without userinfo, query, or fragment")
	}
	if task.Rate < 1 || task.Rate > 1000 || task.Concurrency < 1 || task.Concurrency > 64 {
		return nil, fmt.Errorf("httpx rate or concurrency is outside supported limits")
	}
	addresses := make([]string, 0, len(resolvedIPs))
	seen := make(map[string]struct{})
	for _, address := range resolvedIPs {
		if !address.IsValid() {
			return nil, fmt.Errorf("httpx address is invalid")
		}
		address = address.Unmap()
		if _, exists := seen[address.String()]; exists {
			continue
		}
		seen[address.String()] = struct{}{}
		addresses = append(addresses, address.String())
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("httpx requires at least one explicitly scoped resolved address")
	}
	sort.Strings(addresses)
	if method != "HEAD" && method != "OPTIONS" {
		return nil, fmt.Errorf("httpx method is not supported by the scoped metadata adapter")
	}
	args := []string{"-u", rawURL, "-j", "-sc", "-title", "-location", "-server", "-td", "-irh", "-duc", "-silent", "-nc", "-x", method, "-rl", strconv.Itoa(task.Rate), "-t", strconv.Itoa(task.Concurrency), "-allow", strings.Join(addresses, ",")}
	if corsHeaders {
		args = append(args, "-H", "Origin: https://penta.invalid", "-H", "Access-Control-Request-Method: GET")
	}
	if includeFixedPaths {
		args = append(args, "-path", strings.Join(fixedPaths, ","))
	}
	return args, nil
}

func ParseJSONL(data []byte) ([]Record, error) {
	var records []Record
	malformed := 0
	lines := bufio.NewScanner(strings.NewReader(string(data)))
	lines.Buffer(make([]byte, 4096), 2<<20)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if line == "" {
			continue
		}
		var value map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &value); err != nil {
			malformed++
			continue
		}
		var record Record
		decodeString := func(key string) string {
			var text string
			_ = json.Unmarshal(value[key], &text)
			return text
		}
		record.URL = cleanURL(decodeString("url"))
		record.Host = decodeString("host")
		record.Scheme = decodeString("scheme")
		record.Path = decodeString("path")
		record.Method = strings.ToUpper(decodeString("method"))
		record.Title = security.Redact(decodeString("title"))
		record.WebServer = security.Redact(decodeString("webserver"))
		record.Location = cleanLocation(decodeString("location"))
		record.Port = jsonInt(value["port"])
		record.StatusCode = jsonInt(value["status_code"])
		_ = json.Unmarshal(value["tech"], &record.Tech)
		record.Tech = safeStrings(record.Tech)
		record.Header = safeHeaders(value["header"])
		if len(record.Header) == 0 {
			record.Header = safeHeaders(value["raw_header"])
		}
		if record.Host == "" && record.URL != "" {
			if parsed, err := url.Parse(record.URL); err == nil {
				record.Host, record.Scheme = parsed.Hostname(), parsed.Scheme
				if record.Port == 0 {
					record.Port = effectivePort(parsed)
				}
				if record.Path == "" {
					record.Path = parsed.EscapedPath()
				}
			}
		}
		if record.Host == "" || record.StatusCode < 0 || record.StatusCode > 999 {
			malformed++
			continue
		}
		if record.Path == "" {
			record.Path = "/"
		}
		record.Path = security.Redact(record.Path)
		records = append(records, record)
	}
	if lines.Err() != nil {
		return records, fmt.Errorf("read httpx JSONL: input line exceeds parser limits")
	}
	if malformed > 0 {
		return records, fmt.Errorf("httpx JSONL contained %d malformed record(s)", malformed)
	}
	return records, nil
}

func ScopedRedirect(task scanner.Task, currentURL, location string) (string, error) {
	base, err := url.Parse(currentURL)
	if err != nil || base.Hostname() == "" || base.User != nil {
		return "", fmt.Errorf("invalid current HTTP URL")
	}
	redirect, err := url.Parse(strings.TrimSpace(location))
	if err != nil || redirect.User != nil || redirect.Scheme != "" && redirect.Scheme != "http" && redirect.Scheme != "https" {
		return "", fmt.Errorf("invalid redirect destination")
	}
	resolved := base.ResolveReference(redirect)
	if (resolved.Scheme != "http" && resolved.Scheme != "https") || resolved.Hostname() == "" || resolved.User != nil {
		return "", fmt.Errorf("redirect must use an http(s) host")
	}
	resolved.RawQuery, resolved.Fragment, resolved.ForceQuery = "", "", false
	host := resolved.Hostname()
	port := effectivePort(resolved)
	if err := task.AuthorizedScope.Authorize(scope.Request{Host: host, Port: port, Action: scope.ActionActive, Category: "http", Method: "HEAD", Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()}); err != nil {
		return "", err
	}
	return resolved.String(), nil
}

func Normalize(task scanner.Task, records []Record) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	for _, record := range records {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(record.Host), "."))
		if host == "" {
			continue
		}
		port := record.Port
		if port == 0 {
			port = task.Port
		}
		path := record.Path
		if path == "" {
			path = "/"
		}
		scheme := record.Scheme
		if scheme == "" {
			scheme = schemeForPort(port)
		}
		safeURL := cleanURL(record.URL)
		if safeURL == "" {
			safeURL, _ = taskURL(task, host, port, path)
		}
		hostID := stableID("asset", "host|"+host)
		serviceID := stableID("asset", fmt.Sprintf("web-service|%s|%d|%s", host, port, scheme))
		endpointID := stableID("asset", "web-endpoint|"+safeURL)
		method := strings.ToUpper(record.Method)
		if method == "" {
			method = "HEAD"
		}
		evidenceID := stableID("evidence", fmt.Sprintf("httpx|%s|%d|%s|%s", host, record.StatusCode, path, method))
		content := fmt.Sprintf("method=%s; status=%d; url=%s", method, record.StatusCode, safeURL)
		if record.WebServer != "" {
			content += "; server=" + security.Redact(record.WebServer)
		}
		if record.Location != "" {
			content += "; location=" + record.Location
		}
		keys := make([]string, 0, len(record.Header))
		for key := range record.Header {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			content += "; " + key + "=" + security.Redact(record.Header[key])
		}
		for _, tech := range record.Tech {
			content += "; tech=" + tech
		}
		result.Evidence = append(result.Evidence, report.Evidence{ID: evidenceID, Kind: "http_response_metadata", SourceTool: "httpx", Summary: fmt.Sprintf("HTTP %s returned status %d for %s", method, record.StatusCode, safeURL), Content: security.Redact(content), CollectedAt: time.Now().UTC()})
		result.Assets = append(result.Assets,
			report.Asset{ID: hostID, Type: "host", Name: host, Address: host, Source: "httpx", Confidence: 0.99, EvidenceIDs: []string{evidenceID}},
			report.Asset{ID: serviceID, Type: "web_service", Name: scheme, Address: net.JoinHostPort(host, strconv.Itoa(port)), Source: "httpx", Confidence: 0.95, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"status_code": record.StatusCode, "server": security.Redact(record.WebServer)}},
			report.Asset{ID: endpointID, Type: "web_endpoint", Name: path, Address: safeURL, Source: "httpx", Confidence: 0.95, EvidenceIDs: []string{evidenceID}},
		)
		result.Relations = append(result.Relations, relation(hostID, serviceID, report.RelationExposes, evidenceID), relation(serviceID, endpointID, report.RelationRuns, evidenceID))
		if path == "/" && method == "HEAD" {
			result.Findings = append(result.Findings, headerFindings(endpointID, evidenceID, record, scheme)...)
		} else if path == "/" && method == "OPTIONS" {
			result.Findings = append(result.Findings, corsFinding(endpointID, evidenceID, record.Header)...)
		}
		if fixedDiagnosticPath(path) && record.StatusCode >= 200 && record.StatusCode < 400 {
			severity, confidence := "low", 0.7
			if path == "/.env" || path == "/.git/HEAD" {
				severity, confidence = "medium", 0.8
			}
			result.Findings = append(result.Findings, report.Finding{ID: stableID("finding", "diagnostic|"+host+"|"+path), Title: "Public diagnostic endpoint responds to HEAD", Description: "A fixed diagnostic or sensitive-path check returned a successful HTTP status. The response body was not collected.", Rationale: "Unauthenticated diagnostic endpoints can reveal operational information; a successful HEAD response confirms reachability but does not establish that sensitive content is readable.", Category: "web-exposure", Severity: severity, Asset: endpointID, EvidenceID: evidenceID, SourceTool: "httpx", Confidence: confidence, Impact: "The endpoint may disclose operational or repository metadata if its GET response is also accessible.", Remediation: "Restrict diagnostic endpoints to trusted operators and verify sensitive paths are not served."})
		}
		for i := range result.Findings {
			if result.Findings[i].Asset == endpointID && result.Findings[i].EvidenceID == evidenceID {
				result.Relations = append(result.Relations, relation(endpointID, result.Findings[i].ID, report.RelationExposes, evidenceID))
			}
		}
	}
	return deduplicate(result)
}

func headerFindings(endpointID, evidenceID string, record Record, scheme string) []report.Finding {
	values := lowerHeaders(record.Header)
	var findings []report.Finding
	add := func(id, title, rationale, severity string) {
		findings = append(findings, report.Finding{ID: stableID("finding", id+"|"+endpointID), Title: title, Description: rationale, Rationale: rationale, Category: "web-configuration", Severity: reportSeverity(severity), Asset: endpointID, EvidenceID: evidenceID, SourceTool: "httpx", Confidence: 0.9, Remediation: "Set the header at the application or reverse-proxy boundary after reviewing application compatibility."})
	}
	if scheme == "https" && strings.TrimSpace(values["strict-transport-security"]) == "" {
		add("missing-hsts", "Missing HTTP Strict Transport Security", "The HTTPS response did not include Strict-Transport-Security, so browsers are not instructed to require HTTPS on future visits.", "low")
	}
	if strings.TrimSpace(values["content-security-policy"]) == "" {
		add("missing-csp", "Missing Content Security Policy", "The response did not include Content-Security-Policy, so browser content restrictions are not expressed by this response.", "info")
	}
	if strings.TrimSpace(values["x-frame-options"]) == "" && !strings.Contains(strings.ToLower(values["content-security-policy"]), "frame-ancestors") {
		add("missing-frame-policy", "Missing clickjacking framing policy", "The response did not include X-Frame-Options or a CSP frame-ancestors directive.", "low")
	}
	if strings.TrimSpace(values["x-content-type-options"]) == "" {
		add("missing-nosniff", "Missing X-Content-Type-Options", "The response did not include X-Content-Type-Options: nosniff.", "info")
	}
	if strings.TrimSpace(values["referrer-policy"]) == "" {
		add("missing-referrer-policy", "Missing Referrer-Policy", "The response did not declare a Referrer-Policy for outbound navigation.", "info")
	}
	findings = append(findings, corsFinding(endpointID, evidenceID, record.Header)...)
	for _, header := range []string{"server", "x-powered-by"} {
		value := strings.TrimSpace(values[header])
		if value != "" && containsVersion(value) {
			add("version-header-"+header, "Software version disclosed in "+header, "The response header identifies a product version: "+security.Redact(value)+".", "info")
		}
	}
	return findings
}

func corsFinding(endpointID, evidenceID string, headers map[string]string) []report.Finding {
	values := lowerHeaders(headers)
	if values["access-control-allow-origin"] != "*" || !strings.EqualFold(values["access-control-allow-credentials"], "true") {
		return nil
	}
	rationale := "The response combines Access-Control-Allow-Origin: * with credentials. Browsers reject credentialed CORS responses with a wildcard origin, so confirm this is intentional and test the application’s actual origin policy."
	return []report.Finding{{ID: stableID("finding", "cors-wildcard-credentials|"+endpointID), Title: "CORS wildcard conflicts with credentials", Description: rationale, Rationale: rationale, Category: "web-configuration", Severity: "informational", Asset: endpointID, EvidenceID: evidenceID, SourceTool: "httpx", Confidence: 0.9, Remediation: "Use an explicit allowlist of trusted origins when credentialed cross-origin access is required."}}
}

func (adapter Adapter) authorizedIPs(ctx context.Context, task scanner.Task, host string, port int, method string) ([]netip.Addr, report.ExecutionStatus, string) {
	if err := authorizeHTTPMethod(task, host, port, method); err != nil {
		return nil, report.ExecutionDeniedScope, "HTTP target is outside the authorized scope"
	}
	if address, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{address.Unmap()}, "", ""
	}
	resolver := adapter.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addresses, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		if ctx.Err() != nil {
			return nil, report.ExecutionCancelled, "execution cancelled while resolving HTTP target"
		}
		return nil, report.ExecutionFailedStart, "could not resolve HTTP target"
	}
	unique := make(map[netip.Addr]struct{})
	for _, address := range addresses {
		if !address.IsValid() {
			continue
		}
		address = address.Unmap()
		if authorizeHTTPMethod(task, address.String(), port, method) == nil {
			unique[address] = struct{}{}
		}
	}
	result := make([]netip.Addr, 0, len(unique))
	for address := range unique {
		result = append(result, address)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Less(result[j]) })
	if len(result) == 0 {
		return nil, report.ExecutionDeniedScope, "DNS answers do not include an explicitly scoped IP address"
	}
	return result, "", ""
}

func authorizeHTTPMethod(task scanner.Task, host string, port int, method string) error {
	return task.AuthorizedScope.Authorize(scope.Request{Host: host, Port: port, Action: scope.ActionActive, Category: "http", Method: method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()})
}

func taskURL(task scanner.Task, host string, port int, path string) (string, error) {
	scheme := task.Target.Scheme
	if scheme == "" {
		scheme = schemeForPort(port)
	}
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("HTTP scheme cannot be inferred from the authorized target")
	}
	authority := host
	if strings.Contains(host, ":") {
		authority = "[" + strings.Trim(host, "[]") + "]"
	}
	if (scheme == "https" && port != 443) || (scheme == "http" && port != 80) {
		authority = net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
	}
	return scheme + "://" + authority + path, nil
}

func safeHeaders(raw json.RawMessage) map[string]string {
	allowed := map[string]struct{}{
		"strict-transport-security": {}, "content-security-policy": {}, "x-frame-options": {},
		"x-content-type-options": {}, "referrer-policy": {}, "access-control-allow-origin": {},
		"access-control-allow-credentials": {}, "server": {}, "x-powered-by": {},
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(raw, &values) == nil {
		result := make(map[string]string)
		for key, value := range values {
			var text string
			if json.Unmarshal(value, &text) != nil {
				var multi []string
				if json.Unmarshal(value, &multi) != nil {
					continue
				}
				text = strings.Join(multi, ", ")
			}
			addSafeHeader(result, allowed, key, text)
		}
		return result
	}
	var block string
	if json.Unmarshal(raw, &block) != nil {
		return nil
	}
	result := make(map[string]string)
	for _, line := range strings.Split(strings.ReplaceAll(block, "\r\n", "\n"), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		addSafeHeader(result, allowed, key, value)
	}
	return result
}

func addSafeHeader(result map[string]string, allowed map[string]struct{}, key, value string) {
	canonical := httpCanonicalHeader(strings.TrimSpace(key))
	if _, ok := allowed[strings.ToLower(canonical)]; !ok {
		return
	}
	value = security.Redact(strings.TrimSpace(value))
	if value == "" {
		return
	}
	if previous := result[canonical]; previous != "" {
		value = previous + ", " + value
	}
	result[canonical] = value
}

func lowerHeaders(headers map[string]string) map[string]string {
	result := make(map[string]string, len(headers))
	for key, value := range headers {
		result[strings.ToLower(key)] = value
	}
	if result["server"] == "" {
		for key, value := range headers {
			if strings.EqualFold(key, "server") {
				result["server"] = value
			}
		}
	}
	if result["x-powered-by"] == "" {
		for key, value := range headers {
			if strings.EqualFold(key, "x-powered-by") {
				result["x-powered-by"] = value
			}
		}
	}
	return result
}

func mergeResults(first, next scanner.ModuleResult) scanner.ModuleResult {
	first.Assets = append(first.Assets, next.Assets...)
	first.Findings = append(first.Findings, next.Findings...)
	first.Evidence = append(first.Evidence, next.Evidence...)
	first.Relations = append(first.Relations, next.Relations...)
	return deduplicate(first)
}

func deduplicate(result scanner.ModuleResult) scanner.ModuleResult {
	assetSeen := make(map[string]struct{})
	assets := result.Assets[:0]
	for _, asset := range result.Assets {
		if _, exists := assetSeen[asset.ID]; exists {
			continue
		}
		assetSeen[asset.ID] = struct{}{}
		assets = append(assets, asset)
	}
	result.Assets = assets
	findingSeen := make(map[string]struct{})
	findings := result.Findings[:0]
	for _, finding := range result.Findings {
		if _, exists := findingSeen[finding.ID]; exists {
			continue
		}
		findingSeen[finding.ID] = struct{}{}
		findings = append(findings, finding)
	}
	result.Findings = findings
	evidenceSeen := make(map[string]struct{})
	evidence := result.Evidence[:0]
	for _, item := range result.Evidence {
		if _, exists := evidenceSeen[item.ID]; exists {
			continue
		}
		evidenceSeen[item.ID] = struct{}{}
		evidence = append(evidence, item)
	}
	result.Evidence = evidence
	relationSeen := make(map[string]struct{})
	relations := result.Relations[:0]
	for _, item := range result.Relations {
		if _, exists := relationSeen[item.ID]; exists {
			continue
		}
		relationSeen[item.ID] = struct{}{}
		relations = append(relations, item)
	}
	result.Relations = relations
	return result
}

func relation(from, to string, relationType report.RelationType, evidenceID string) report.Relation {
	return report.Relation{ID: stableID("relation", from+"|"+string(relationType)+"|"+to), FromID: from, ToID: to, Type: relationType, Source: "httpx", Confidence: 0.95, EvidenceIDs: []string{evidenceID}}
}

func findRootRecord(records []Record) *Record {
	for i := range records {
		if records[i].Path == "/" {
			return &records[i]
		}
	}
	return nil
}

func cleanURL(value string) string {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}
	parsed.RawQuery, parsed.Fragment, parsed.ForceQuery = "", "", false
	if parsed.Path == "" {
		parsed.Path = "/"
	}
	return parsed.String()
}

func cleanLocation(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.User != nil {
		return ""
	}
	parsed.RawQuery, parsed.Fragment, parsed.ForceQuery = "", "", false
	return security.Redact(parsed.String())
}

func jsonInt(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		value, _ := strconv.Atoi(number.String())
		return value
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		value, _ := strconv.Atoi(text)
		return value
	}
	return 0
}

func safeStrings(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = security.Redact(strings.TrimSpace(value))
		if value != "" {
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

func effectivePort(parsed *url.URL) int {
	if parsed.Port() != "" {
		port, _ := strconv.Atoi(parsed.Port())
		return port
	}
	if parsed.Scheme == "https" {
		return 443
	}
	if parsed.Scheme == "http" {
		return 80
	}
	return 0
}

func schemeForPort(port int) string {
	if port == 443 || port == 8443 {
		return "https"
	}
	return "http"
}

func fixedDiagnosticPath(path string) bool {
	for _, fixed := range fixedPaths[1:] {
		if path == fixed {
			return true
		}
	}
	return false
}

func containsVersion(value string) bool {
	for _, r := range value {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	return false
}

func reportSeverity(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), "info") {
		return "informational"
	}
	return strings.ToLower(strings.TrimSpace(value))
}

func waitForRequestRate(ctx context.Context, rate int) error {
	if rate < 1 {
		return fmt.Errorf("rate limit is not configured")
	}
	timer := time.NewTimer(time.Second / time.Duration(rate))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func httpCanonicalHeader(value string) string {
	parts := strings.Split(strings.ToLower(value), "-")
	for i := range parts {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "-")
}

func stableID(kind, value string) string {
	digest := sha256.Sum256([]byte(value))
	return kind + "-" + hex.EncodeToString(digest[:12])
}
