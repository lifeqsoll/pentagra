package http

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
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

const (
	maxRedirects           = 5
	maxDiagnosticReadBytes = 4096
	corsProbeOrigin        = "https://penta.invalid"
)

var fixedPaths = []string{"/", "/metrics", "/actuator", "/actuator/health", "/health", "/swagger", "/openapi.json", "/graphiql", "/.git/HEAD", "/.env"}
var diagnosticGETPaths = []string{"/metrics", "/actuator", "/actuator/health", "/health", "/swagger", "/openapi.json", "/graphiql", "/.git/HEAD", "/.env"}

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
	checks := initialHTTPChecks(task)
	if adapter.Runner == nil {
		return preflightHTTPFailure(checks, report.ExecutionFailedStart, "Tool Manager process runner is unavailable", "dependency_unavailable")
	}
	if task.Action != scope.ActionActive || task.Category != "http" || task.Method != "HEAD" || !task.Target.Networkable() {
		return preflightHTTPFailure(checks, report.ExecutionDeniedScope, "httpx requires a scoped active HEAD request", "scope_denied")
	}
	if task.Timeout <= 0 {
		return preflightHTTPFailure(checks, report.ExecutionFailedStart, "HTTP checks require a positive configured execution budget", "invalid_configuration")
	}
	baseURL, err := taskURL(task, task.Target.Host, task.Port, "/")
	if err != nil {
		return preflightHTTPFailure(checks, report.ExecutionFailedStart, security.Redact(err.Error()), "invalid_configuration")
	}
	addressBudget := newHTTPAddressBudget(task)
	ips, status, reason := adapter.authorizedIPs(ctx, task, task.Target.Host, task.Port, "HEAD", addressBudget)
	if status != "" {
		return preflightHTTPFailure(checks, status, reason, httpCheckErrorCode(status))
	}
	args, err := HTTPXArgs(task, baseURL, ips)
	if err != nil {
		return preflightHTTPFailure(checks, report.ExecutionFailedStart, security.Redact(err.Error()), "invalid_configuration")
	}
	process := adapter.Runner.Run(ctx, "httpx", args, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 16 << 20})
	records, parseErr, parsingDuration := parseHTTPRecords(process.Stdout)
	result := normalizeHTTPRecords(task, records)
	result.ParsingDuration = parsingDuration
	result.Checks = checks
	recordHTTPCheckBatch(&result, task, httpCheckIDsForMethod(checks, "HEAD"), "HEAD", records, process, parseErr)
	result.ProcessExecutions = append(result.ProcessExecutions, process.ReportExecution(scanner.ProcessParseStatus(parseErr, len(records))))
	if process.Status != report.ExecutionCompleted {
		result.Status = process.Status
		result.Reason = security.Redact(process.Reason)
		setHTTPPendingChecks(&result, task, process.Status, process.Reason)
		if parseErr != nil && len(records) > 0 {
			result.Reason += "; valid structured records were retained"
		}
		return result
	}
	if parseErr != nil {
		result.Status = report.ExecutionFailedParse
		result.Reason = security.Redact(parseErr.Error()) + "; valid structured records were retained"
		setHTTPPendingChecks(&result, task, report.ExecutionFailedParse, parseErr.Error())
		return result
	}
	if missingRequiredHTTPChecks(result.Checks) > 0 {
		markPartial(&result, fmt.Sprintf("%d required HTTP checks returned no structured result", missingRequiredHTTPChecks(result.Checks)))
	}
	if err := authorizeHTTPMethod(task, task.Target.Host, task.Port, "OPTIONS"); err != nil {
		setHTTPCheckSkipped(&result, "http-options-cors", "CORS preflight skipped because OPTIONS is outside the authorized scope")
		appendReason(&result, "CORS preflight skipped because OPTIONS is outside the authorized scope")
	} else {
		optionsCheckIDs := []string{"http-options-cors"}
		optionsIPs, optionsStatus, optionsReason := adapter.authorizedIPs(ctx, task, task.Target.Host, task.Port, "OPTIONS", addressBudget)
		if optionsStatus != "" {
			setHTTPChecksWithoutProcess(&result, optionsCheckIDs, optionsStatus, optionsReason)
			if optionsStatus == report.ExecutionCancelled || optionsStatus == report.ExecutionFailedTimeout {
				result.Status = optionsStatus
				appendReason(&result, optionsReason)
				setHTTPPendingChecks(&result, task, optionsStatus, optionsReason)
				return result
			}
			markPartial(&result, "CORS preflight unavailable: "+security.Redact(optionsReason))
		} else if err := waitForRequestRate(ctx, task.Rate); err != nil {
			status := httpContextStatus(ctx, err)
			setHTTPChecksWithoutProcess(&result, optionsCheckIDs, status, "execution stopped while rate limiting CORS preflight")
			result.Status, result.Reason = status, "execution stopped while rate limiting CORS preflight"
			setHTTPPendingChecks(&result, task, status, result.Reason)
			return result
		} else {
			optionsArgs, argsErr := HTTPXOptionsArgs(task, baseURL, optionsIPs)
			if argsErr != nil {
				setHTTPChecksWithoutProcess(&result, optionsCheckIDs, report.ExecutionFailedStart, argsErr.Error())
				markPartial(&result, "CORS preflight could not be prepared: "+security.Redact(argsErr.Error()))
			} else {
				optionsProcess := adapter.Runner.Run(ctx, "httpx", optionsArgs, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 4 << 20})
				optionsRecords, optionsParseErr, optionsParsingDuration := parseHTTPRecords(optionsProcess.Stdout)
				result.ParsingDuration += optionsParsingDuration
				result.ProcessExecutions = append(result.ProcessExecutions, optionsProcess.ReportExecution(scanner.ProcessParseStatus(optionsParseErr, len(optionsRecords))))
				if optionsProcess.Status != report.ExecutionCompleted {
					if len(optionsRecords) > 0 {
						result = mergeResults(result, normalizeHTTPRecords(task, optionsRecords))
					}
					recordHTTPCheckBatch(&result, task, optionsCheckIDs, "OPTIONS", optionsRecords, optionsProcess, optionsParseErr)
					if optionsProcess.Status == report.ExecutionCancelled {
						result.Status = optionsProcess.Status
						appendReason(&result, "CORS preflight cancelled: "+security.Redact(optionsProcess.Reason))
						setHTTPPendingChecks(&result, task, optionsProcess.Status, optionsProcess.Reason)
						return result
					}
					markPartial(&result, fmt.Sprintf("CORS preflight failed (%s): %s", optionsProcess.Status, security.Redact(optionsProcess.Reason)))
				} else {
					result = mergeResults(result, normalizeHTTPRecords(task, optionsRecords))
					recordHTTPCheckBatch(&result, task, optionsCheckIDs, "OPTIONS", optionsRecords, optionsProcess, optionsParseErr)
					if optionsParseErr != nil {
						markPartial(&result, "CORS preflight output could not be parsed: "+security.Redact(optionsParseErr.Error()))
					} else if failedHTTPChecks(result.Checks, optionsCheckIDs) > 0 {
						markPartial(&result, "CORS preflight returned no structured result")
					}
				}
			}
		}
	}
	if err := authorizeHTTPMethod(task, task.Target.Host, task.Port, "GET"); err != nil {
		for _, id := range httpCheckIDsForMethod(result.Checks, "GET") {
			setHTTPCheckSkipped(&result, id, "diagnostic GET skipped because GET is outside the authorized scope")
		}
		appendReason(&result, "diagnostic GET checks skipped because GET is outside the authorized scope")
	} else {
		getCheckIDs := httpCheckIDsForMethod(result.Checks, "GET")
		getIPs, getStatus, getReason := adapter.authorizedIPs(ctx, task, task.Target.Host, task.Port, "GET", addressBudget)
		if getStatus == report.ExecutionCancelled || getStatus == report.ExecutionFailedTimeout {
			setHTTPChecksWithoutProcess(&result, getCheckIDs, getStatus, getReason)
			result.Status = getStatus
			appendReason(&result, "diagnostic GET cancelled: "+security.Redact(getReason))
			return result
		}
		if getStatus == report.ExecutionDeniedScope {
			for _, id := range getCheckIDs {
				setHTTPCheckSkipped(&result, id, "diagnostic GET target was outside the authorized scope")
			}
			appendReason(&result, "diagnostic GET skipped: "+security.Redact(getReason))
		} else if getStatus != "" {
			setHTTPChecksWithoutProcess(&result, getCheckIDs, getStatus, getReason)
			markPartial(&result, "diagnostic GET target resolution failed: "+security.Redact(getReason))
		} else if err := waitForRequestRate(ctx, task.Rate); err != nil {
			status := httpContextStatus(ctx, err)
			setHTTPChecksWithoutProcess(&result, getCheckIDs, status, "execution stopped while rate limiting diagnostic GET checks")
			result.Status, result.Reason = status, "execution stopped while rate limiting diagnostic GET checks"
			return result
		} else {
			getArgs, argsErr := HTTPXDiagnosticGETArgs(task, baseURL, getIPs)
			if argsErr != nil {
				setHTTPChecksWithoutProcess(&result, getCheckIDs, report.ExecutionFailedStart, argsErr.Error())
				markPartial(&result, "diagnostic GET could not be prepared: "+security.Redact(argsErr.Error()))
			} else {
				getProcess := adapter.Runner.Run(ctx, "httpx", getArgs, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 4 << 20})
				getRecords, getParseErr, getParsingDuration := parseHTTPRecords(getProcess.Stdout)
				result.ParsingDuration += getParsingDuration
				result.ProcessExecutions = append(result.ProcessExecutions, getProcess.ReportExecution(scanner.ProcessParseStatus(getParseErr, len(getRecords))))
				if getProcess.Status == report.ExecutionCancelled {
					if len(getRecords) > 0 {
						result = mergeResults(result, normalizeHTTPRecords(task, getRecords))
					}
					recordHTTPCheckBatch(&result, task, getCheckIDs, "GET", getRecords, getProcess, getParseErr)
					result.Status = getProcess.Status
					appendReason(&result, "diagnostic GET cancelled: "+security.Redact(getProcess.Reason))
					setHTTPPendingChecks(&result, task, getProcess.Status, getProcess.Reason)
					return result
				}
				if getProcess.Status != report.ExecutionCompleted {
					if len(getRecords) > 0 {
						result = mergeResults(result, normalizeHTTPRecords(task, getRecords))
					}
					recordHTTPCheckBatch(&result, task, getCheckIDs, "GET", getRecords, getProcess, getParseErr)
					markPartial(&result, fmt.Sprintf("diagnostic GET failed (%s): %s", getProcess.Status, security.Redact(getProcess.Reason)))
				} else {
					result = mergeResults(result, normalizeHTTPRecords(task, getRecords))
					recordHTTPCheckBatch(&result, task, getCheckIDs, "GET", getRecords, getProcess, getParseErr)
					if getParseErr != nil {
						markPartial(&result, "diagnostic GET output could not be parsed: "+security.Redact(getParseErr.Error()))
					} else if failedHTTPChecks(result.Checks, getCheckIDs) > 0 {
						markPartial(&result, "diagnostic GET checks returned no structured results")
					}
				}
			}
		}
	}
	// httpx is deliberately run without -follow-redirects. Follow only the
	// root response's Location when its status is a redirect, and authorize every
	// hop before making a request.
	root := findRootRecord(records)
	if root == nil || root.Location == "" || !isRedirectStatus(root.StatusCode) {
		return result
	}
	currentURL := baseURL
	location := root.Location
	visited := map[string]struct{}{cleanURL(baseURL): {}}
	redirectsFollowed := 0
	for hop := 0; hop < maxRedirects && location != ""; hop++ {
		checkID := fmt.Sprintf("http-redirect-hop-%d", hop+1)
		result.Checks = append(result.Checks, newHTTPCheck(task, checkID, fmt.Sprintf("redirect hop %d", hop+1), false))
		nextURL, redirectErr := ScopedRedirect(task, currentURL, location)
		if redirectErr != nil {
			setHTTPCheckSkipped(&result, checkID, "redirect destination was unsafe or outside the authorized scope; no request was made")
			markPartial(&result, "redirect chain stopped at an out-of-scope or unsafe destination")
			break
		}
		if _, exists := visited[nextURL]; exists {
			setHTTPCheckSkipped(&result, checkID, "redirect destination repeated an earlier URL; no request was made")
			markPartial(&result, "redirect loop detected; repeated destination was not requested")
			break
		}
		visited[nextURL] = struct{}{}
		parsed, _ := url.Parse(nextURL)
		host := parsed.Hostname()
		port := effectivePort(parsed)
		hopIPs, hopStatus, hopReason := adapter.authorizedIPs(ctx, task, host, port, "HEAD", addressBudget)
		if hopStatus != "" {
			if hopStatus == report.ExecutionDeniedScope {
				setHTTPCheckSkipped(&result, checkID, "redirect destination was outside the authorized scope; no request was made")
			} else {
				setHTTPChecksWithoutProcess(&result, []string{checkID}, hopStatus, hopReason)
			}
			if hopStatus == report.ExecutionCancelled || hopStatus == report.ExecutionFailedTimeout {
				result.Status = hopStatus
				appendReason(&result, "redirect processing stopped: "+security.Redact(hopReason))
				return result
			}
			markPartial(&result, "redirect chain stopped: "+security.Redact(hopReason))
			break
		}
		if err := waitForRequestRate(ctx, task.Rate); err != nil {
			status := httpContextStatus(ctx, err)
			setHTTPChecksWithoutProcess(&result, []string{checkID}, status, "execution stopped while rate limiting redirect checks")
			result.Status, result.Reason = status, "execution stopped while rate limiting redirect checks"
			return result
		}
		hopArgs, argsErr := httpxArgs(task, nextURL, hopIPs, "HEAD", false, false)
		if argsErr != nil {
			setHTTPChecksWithoutProcess(&result, []string{checkID}, report.ExecutionFailedStart, "redirect request could not be prepared")
			appendReason(&result, "redirect chain stopped because its destination was invalid")
			break
		}
		hopProcess := adapter.Runner.Run(ctx, "httpx", hopArgs, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 4 << 20})
		hopRecords, hopParseErr, hopParsingDuration := parseHTTPRecords(hopProcess.Stdout)
		result.ParsingDuration += hopParsingDuration
		result.ProcessExecutions = append(result.ProcessExecutions, hopProcess.ReportExecution(scanner.ProcessParseStatus(hopParseErr, len(hopRecords))))
		if len(hopRecords) > 0 {
			result = mergeResults(result, normalizeHTTPRecords(task, hopRecords))
		}
		recordHTTPCheckBatch(&result, task, []string{checkID}, "HEAD", hopRecords, hopProcess, hopParseErr)
		if hopProcess.Status != report.ExecutionCompleted {
			result.Status, result.Reason = hopProcess.Status, security.Redact(hopProcess.Reason)
			return result
		}
		if hopParseErr != nil {
			result.Status = report.ExecutionFailedParse
			result.Reason = security.Redact(hopParseErr.Error())
			return result
		}
		if len(hopRecords) == 0 {
			markPartial(&result, "redirect hop returned no structured result")
			location = ""
			break
		}
		currentURL = nextURL
		location = hopRecords[0].Location
		redirectsFollowed++
	}
	if location != "" && redirectsFollowed >= maxRedirects {
		result.Checks = append(result.Checks, newHTTPCheck(task, "http-redirect-limit", "redirect beyond configured hop limit", false))
		setHTTPCheckSkipped(&result, "http-redirect-limit", "redirect hop limit reached; no additional request was made")
		markPartial(&result, fmt.Sprintf("redirect chain reached the %d-hop limit", maxRedirects))
	}
	return result
}

func parseHTTPRecords(data []byte) ([]Record, error, time.Duration) {
	started := time.Now()
	records, err := ParseJSONL(data)
	return records, err, time.Since(started)
}

func normalizeHTTPRecords(task scanner.Task, records []Record) scanner.ModuleResult {
	started := time.Now()
	result := Normalize(task, records)
	result.NormalizationDuration = time.Since(started)
	return result
}

func isRedirectStatus(status int) bool {
	switch status {
	case 301, 302, 303, 307, 308:
		return true
	default:
		return false
	}
}

func HTTPXArgs(task scanner.Task, rawURL string, resolvedIPs []netip.Addr) ([]string, error) {
	return httpxArgs(task, rawURL, resolvedIPs, "HEAD", true, false)
}

func HTTPXDiagnosticGETArgs(task scanner.Task, rawURL string, resolvedIPs []netip.Addr) ([]string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("diagnostic GET URL must be a valid http(s) endpoint")
	}
	if err := authorizeHTTPMethod(task, parsed.Hostname(), effectivePort(parsed), "GET"); err != nil {
		return nil, fmt.Errorf("diagnostic GET is not authorized by scope")
	}
	if len(resolvedIPs) == 0 {
		return nil, fmt.Errorf("diagnostic GET requires at least one explicitly scoped resolved address")
	}
	for _, address := range resolvedIPs {
		if !address.IsValid() || authorizeHTTPMethod(task, address.Unmap().String(), effectivePort(parsed), "GET") != nil {
			return nil, fmt.Errorf("diagnostic GET address is not authorized by scope")
		}
	}
	return httpxArgs(task, rawURL, resolvedIPs, "GET", true, false)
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
	if method != "HEAD" && method != "OPTIONS" && method != "GET" {
		return nil, fmt.Errorf("httpx method is not supported by the scoped metadata adapter")
	}
	if method == "GET" && (!includeFixedPaths || corsHeaders) {
		return nil, fmt.Errorf("GET is limited to fixed diagnostic paths")
	}
	args := []string{"-u", rawURL, "-j", "-sc", "-location", "-irh", "-nfs", "-duc", "-silent", "-nc", "-x", method, "-rl", strconv.Itoa(task.Rate), "-t", strconv.Itoa(task.Concurrency), "-allow", strings.Join(addresses, ",")}
	if method == "GET" {
		args = append(args, "-rstr", strconv.Itoa(maxDiagnosticReadBytes))
	} else {
		args = append(args, "-title", "-server", "-td")
	}
	if corsHeaders {
		args = append(args, "-H", "Origin: "+corsProbeOrigin, "-H", "Access-Control-Request-Method: GET")
	}
	if includeFixedPaths {
		paths := fixedPaths
		if method == "GET" {
			paths = diagnosticGETPaths
		}
		args = append(args, "-path", strings.Join(paths, ","))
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
		if record.Method != "GET" {
			record.Title = security.Redact(decodeString("title"))
			record.WebServer = security.Redact(decodeString("webserver"))
			record.Location = cleanLocation(decodeString("location"))
		}
		record.Port = jsonInt(value["port"])
		record.StatusCode = jsonInt(value["status_code"])
		if record.Method != "GET" {
			_ = json.Unmarshal(value["tech"], &record.Tech)
			record.Tech = safeStrings(record.Tech)
		}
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
		evidenceID := httpEvidenceID(task, record)
		content := fmt.Sprintf("method=%s; status=%d; url=%s", method, record.StatusCode, safeURL)
		webServer, tech, location := record.WebServer, record.Tech, record.Location
		if method == "GET" {
			webServer, tech, location = "", nil, ""
		}
		if webServer != "" {
			content += "; server=" + security.Redact(webServer)
		}
		if location != "" {
			content += "; location=" + location
		}
		keys := make([]string, 0, len(record.Header))
		for key := range record.Header {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			content += "; " + key + "=" + security.Redact(record.Header[key])
		}
		for _, detectedTech := range tech {
			content += "; tech=" + detectedTech
		}
		result.Evidence = append(result.Evidence, report.Evidence{ID: evidenceID, Kind: "http_response_metadata", SourceTool: "httpx", Summary: fmt.Sprintf("HTTP %s returned status %d for %s", method, record.StatusCode, safeURL), Content: security.Redact(content), CollectedAt: time.Now().UTC()})
		result.Assets = append(result.Assets,
			report.Asset{ID: hostID, Type: "host", Name: host, Address: host, Source: "httpx", EvidenceIDs: []string{evidenceID}},
			report.Asset{ID: serviceID, Type: "web_service", Name: scheme, Address: net.JoinHostPort(host, strconv.Itoa(port)), Source: "httpx", EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"status_code": record.StatusCode, "server": security.Redact(webServer)}},
			report.Asset{ID: endpointID, Type: "web_endpoint", Name: path, Address: safeURL, Source: "httpx", EvidenceIDs: []string{evidenceID}},
		)
		result.Relations = append(result.Relations, relation(hostID, serviceID, report.RelationExposes, evidenceID), relation(serviceID, endpointID, report.RelationRuns, evidenceID))
		if path == "/" && method == "HEAD" {
			result.Findings = append(result.Findings, headerFindings(endpointID, evidenceID, record, scheme)...)
		} else if path == "/" && method == "OPTIONS" {
			result.Findings = append(result.Findings, corsFinding(endpointID, evidenceID, record.Header, true)...)
		}
		if fixedDiagnosticPath(path) && (method == "HEAD" || method == "GET") && record.StatusCode >= 200 && record.StatusCode < 400 {
			severity := "low"
			if path == "/.env" || path == "/.git/HEAD" {
				severity = "medium"
			}
			title := "Public diagnostic endpoint responds to HEAD"
			description := "A fixed diagnostic or sensitive-path check returned a successful HTTP status. The response body was not collected."
			rationale := "Unauthenticated diagnostic endpoints can reveal operational information; a successful HEAD response confirms reachability but does not establish that sensitive content is readable."
			impact := "The endpoint may disclose operational or repository metadata if its GET response is also accessible."
			if method == "GET" {
				title = "Public diagnostic endpoint responds to GET"
				description = "A fixed diagnostic or sensitive-path GET request returned a successful HTTP status. The response body was deliberately not retained."
				rationale = "An unauthenticated GET request reached a fixed diagnostic or sensitive path. Status and allowlisted headers were recorded, but the response body was not retained, so sensitive content exposure is not confirmed."
				impact = "The route responds to GET; disclosure of sensitive content remains unconfirmed because the response body was not inspected."
				if severity == "medium" {
					severity = "low"
				}
			}
			result.Findings = append(result.Findings, report.Finding{ID: stableID("finding", "diagnostic|"+host+"|"+path+"|"+method), Title: title, Description: description, Rationale: rationale, Category: "web-exposure", Severity: severity, Asset: endpointID, EvidenceID: evidenceID, SourceTool: "httpx", Impact: impact, Remediation: "Restrict diagnostic endpoints to trusted operators and verify sensitive paths are not served."})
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
		findings = append(findings, report.Finding{ID: stableID("finding", id+"|"+endpointID), Title: title, Description: rationale, Rationale: rationale, Category: "web-configuration", Severity: reportSeverity(severity), Asset: endpointID, EvidenceID: evidenceID, SourceTool: "httpx", Remediation: "Set the header at the application or reverse-proxy boundary after reviewing application compatibility."})
	}
	if scheme == "https" && strings.TrimSpace(values["strict-transport-security"]) == "" {
		add("missing-hsts", "Missing HTTP Strict Transport Security", "The HTTPS response did not include Strict-Transport-Security, so browsers are not instructed to require HTTPS on future visits.", "low")
	}
	if strings.TrimSpace(values["content-security-policy"]) == "" {
		add("missing-csp", "Missing Content Security Policy", "The response did not include Content-Security-Policy, so browser content restrictions are not expressed by this response.", "info")
	}
	if strings.TrimSpace(values["x-frame-options"]) == "" && !hasCSPFrameAncestors(values["content-security-policy"]) {
		add("missing-frame-policy", "Missing clickjacking framing policy", "The response did not include X-Frame-Options or a CSP frame-ancestors directive.", "low")
	}
	if strings.TrimSpace(values["x-content-type-options"]) == "" {
		add("missing-nosniff", "Missing X-Content-Type-Options", "The response did not include X-Content-Type-Options: nosniff.", "info")
	}
	if strings.TrimSpace(values["referrer-policy"]) == "" {
		add("missing-referrer-policy", "Missing Referrer-Policy", "The response did not declare a Referrer-Policy for outbound navigation.", "info")
	}
	findings = append(findings, corsFinding(endpointID, evidenceID, record.Header, false)...)
	for _, header := range []string{"server", "x-powered-by"} {
		value := strings.TrimSpace(values[header])
		if value != "" && containsVersion(value) {
			add("version-header-"+header, "Software version disclosed in "+header, "The response header identifies a product version: "+security.Redact(value)+".", "info")
		}
	}
	return findings
}

func hasCSPFrameAncestors(policy string) bool {
	for _, directive := range strings.Split(policy, ";") {
		fields := strings.Fields(strings.TrimSpace(directive))
		if len(fields) >= 2 && strings.EqualFold(fields[0], "frame-ancestors") {
			return true
		}
	}
	return false
}

func corsFinding(endpointID, evidenceID string, headers map[string]string, isPreflight bool) []report.Finding {
	values := lowerHeaders(headers)
	allowOrigin := strings.TrimSpace(values["access-control-allow-origin"])
	credentials := strings.TrimSpace(values["access-control-allow-credentials"]) == "true"
	if !credentials {
		return nil
	}
	if allowOrigin == "*" {
		rationale := "The response combines Access-Control-Allow-Origin: * with credentials. Browsers reject credentialed CORS responses with a wildcard origin, so this is a contradictory policy rather than proof of cross-origin access."
		return []report.Finding{{ID: stableID("finding", "cors-wildcard-credentials|"+endpointID), Title: "CORS wildcard conflicts with credentials", Description: rationale, Rationale: rationale, Category: "web-configuration", Severity: "informational", Asset: endpointID, EvidenceID: evidenceID, SourceTool: "httpx", Remediation: "Use an explicit allowlist of trusted origins when credentialed cross-origin access is required."}}
	}
	if !isPreflight || allowOrigin != corsProbeOrigin || !allowsCORSMethod(values["access-control-allow-methods"], "GET") {
		return nil
	}
	rationale := "The OPTIONS response reflected the audit's supplied Origin, enabled credentials, and allowed GET. This confirms a credentialed CORS policy for an origin that was not configured as a PENTAGRA asset; verify that the application's origin allowlist is intentional."
	return []report.Finding{{ID: stableID("finding", "cors-reflected-credentialed-origin|"+endpointID), Title: "CORS reflects an origin with credentials enabled", Description: rationale, Rationale: rationale, Category: "web-configuration", Severity: "medium", Asset: endpointID, EvidenceID: evidenceID, SourceTool: "httpx", Impact: "A browser at an origin accepted by the server may be able to read responses using the visitor's credentials.", Remediation: "Validate Origin against a fixed trusted-origin allowlist and return Access-Control-Allow-Credentials only where required."}}
}

func allowsCORSMethod(value, wanted string) bool {
	for _, method := range strings.Split(value, ",") {
		if strings.TrimSpace(method) == wanted {
			return true
		}
	}
	return false
}

func (adapter Adapter) authorizedIPs(ctx context.Context, task scanner.Task, host string, port int, method string, budget *httpAddressBudget) ([]netip.Addr, report.ExecutionStatus, string) {
	if err := authorizeHTTPMethod(task, host, port, method); err != nil {
		return nil, report.ExecutionDeniedScope, "HTTP target is outside the authorized scope"
	}
	var addresses []netip.Addr
	if address, err := netip.ParseAddr(host); err == nil {
		addresses = []netip.Addr{address.Unmap()}
	} else {
		resolver := adapter.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		var err error
		addresses, err = resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			if ctx.Err() != nil {
				return nil, httpContextStatus(ctx, err), "execution stopped while resolving HTTP target"
			}
			return nil, report.ExecutionFailedStart, "could not resolve HTTP target"
		}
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
	if budget == nil {
		budget = newHTTPAddressBudget(task)
	}
	if err := budget.reserve(task, host, port, method, result); err != nil {
		return nil, report.ExecutionDeniedScope, err.Error()
	}
	return result, "", ""
}

type httpAddressBudget struct {
	baseHosts            int
	maxHosts             int
	maxResolvedAddresses int
	addresses            map[netip.Addr]struct{}
}

func newHTTPAddressBudget(task scanner.Task) *httpAddressBudget {
	baseHosts := max(1, task.HostsRequested)
	maxResolvedAddresses := task.MaxResolvedAddresses
	if maxResolvedAddresses < 1 {
		maxResolvedAddresses = max(1, task.AuthorizedScope.Policy.MaxHosts-baseHosts+1)
	}
	return &httpAddressBudget{
		baseHosts: baseHosts, maxHosts: task.AuthorizedScope.Policy.MaxHosts,
		maxResolvedAddresses: maxResolvedAddresses, addresses: make(map[netip.Addr]struct{}),
	}
}

func (budget *httpAddressBudget) reserve(task scanner.Task, host string, port int, method string, addresses []netip.Addr) error {
	proposed := make(map[netip.Addr]struct{}, len(budget.addresses)+len(addresses))
	for address := range budget.addresses {
		proposed[address] = struct{}{}
	}
	for _, address := range addresses {
		proposed[address.Unmap()] = struct{}{}
	}
	if len(proposed) > budget.maxResolvedAddresses {
		return fmt.Errorf("resolved address set exceeds the per-task host budget")
	}
	requestedHosts := budget.baseHosts - 1 + len(proposed)
	if requestedHosts < 1 {
		requestedHosts = 1
	}
	if budget.maxHosts > 0 && requestedHosts > budget.maxHosts {
		return fmt.Errorf("resolved address set exceeds the authorized host budget")
	}
	for _, address := range addresses {
		if err := task.AuthorizedScope.Authorize(scope.Request{
			Host: address.Unmap().String(), Port: port, Action: scope.ActionActive, Category: "http", Method: method,
			Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: requestedHosts, At: time.Now(),
		}); err != nil {
			return fmt.Errorf("resolved HTTP address set exceeds the authorized scope")
		}
	}
	budget.addresses = proposed
	return nil
}

func httpContextStatus(ctx context.Context, err error) report.ExecutionStatus {
	if ctx != nil && (errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded)) {
		return report.ExecutionFailedTimeout
	}
	if ctx != nil && (errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled)) {
		return report.ExecutionCancelled
	}
	return report.ExecutionFailedStart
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
		"access-control-allow-credentials": {}, "access-control-allow-methods": {},
		"access-control-allow-headers": {}, "vary": {}, "server": {}, "x-powered-by": {},
		"content-type": {}, "content-length": {},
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
			addSafeHeader(result, allowed, strings.ReplaceAll(key, "_", "-"), text)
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
	value = strings.TrimSpace(value)
	switch strings.ToLower(canonical) {
	case "content-type":
		mediaType, _, err := mime.ParseMediaType(value)
		if err != nil {
			return
		}
		value = mediaType
	case "content-length":
		length, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return
		}
		value = strconv.FormatUint(length, 10)
	}
	value = security.Redact(value)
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
	first.ParsingDuration += next.ParsingDuration
	first.NormalizationDuration += next.NormalizationDuration
	first.Assets = append(first.Assets, next.Assets...)
	first.Findings = append(first.Findings, next.Findings...)
	first.Evidence = append(first.Evidence, next.Evidence...)
	first.Relations = append(first.Relations, next.Relations...)
	first.ProcessExecutions = append(first.ProcessExecutions, next.ProcessExecutions...)
	first.Checks = append(first.Checks, next.Checks...)
	return deduplicate(first)
}

func initialHTTPChecks(task scanner.Task) []report.CheckResult {
	checks := make([]report.CheckResult, 0, len(fixedPaths)+1+len(diagnosticGETPaths))
	for _, path := range fixedPaths {
		checks = append(checks, newHTTPCheck(task, checkIDForPath("HEAD", path), "HEAD "+path, true))
	}
	checks = append(checks, newHTTPCheck(task, "http-options-cors", "CORS OPTIONS preflight at /", false))
	for _, path := range diagnosticGETPaths {
		checks = append(checks, newHTTPCheck(task, checkIDForPath("GET", path), "diagnostic GET "+path, false))
	}
	return checks
}

func newHTTPCheck(task scanner.Task, id, name string, required bool) report.CheckResult {
	budget := task.Timeout.Milliseconds()
	if budget < 0 {
		budget = 0
	}
	return report.CheckResult{ID: id, Name: name, ModuleID: task.ModuleID, Required: required, ConfiguredBudgetMS: budget, Status: report.CheckPending}
}

func checkIDForPath(method, path string) string {
	slug := strings.ToLower(strings.Trim(path, "/"))
	if slug == "" {
		slug = "root"
	}
	var normalized strings.Builder
	lastDash := false
	for _, char := range slug {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' {
			normalized.WriteRune(char)
			lastDash = false
		} else if !lastDash && normalized.Len() > 0 {
			normalized.WriteByte('-')
			lastDash = true
		}
	}
	value := strings.Trim(normalized.String(), "-")
	if value == "" {
		value = "root"
	}
	return "http-" + strings.ToLower(method) + "-" + value
}

func httpCheckIDsForMethod(checks []report.CheckResult, method string) []string {
	prefix := "http-" + strings.ToLower(method) + "-"
	ids := make([]string, 0)
	for _, check := range checks {
		if strings.HasPrefix(check.ID, prefix) {
			ids = append(ids, check.ID)
		}
	}
	return ids
}

func preflightHTTPFailure(checks []report.CheckResult, status report.ExecutionStatus, reason, code string) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: status, Reason: security.Redact(reason), Checks: checks}
	ids := make([]string, 0, len(checks))
	for _, check := range checks {
		ids = append(ids, check.ID)
	}
	setHTTPChecksWithoutProcess(&result, ids, status, reason)
	for index := range result.Checks {
		if result.Checks[index].Status == report.CheckFailed {
			result.Checks[index].ErrorCode = code
		}
	}
	return result
}

func recordHTTPCheckBatch(result *scanner.ModuleResult, task scanner.Task, checkIDs []string, method string, records []Record, process scanner.ProcessResult, parseErr error) {
	if result == nil {
		return
	}
	checks := make(map[string]int, len(result.Checks))
	for index, check := range result.Checks {
		checks[check.ID] = index
	}
	recordIDs := make(map[string][]string, len(checkIDs))
	for _, record := range records {
		recordMethod := strings.ToUpper(strings.TrimSpace(record.Method))
		if recordMethod == "" {
			recordMethod = "HEAD"
		}
		if recordMethod != method {
			continue
		}
		checkID := ""
		if method == "OPTIONS" || len(checkIDs) == 1 && strings.HasPrefix(checkIDs[0], "http-redirect-hop-") {
			if len(checkIDs) == 1 {
				checkID = checkIDs[0]
			}
		} else {
			checkID = checkIDForPath(method, record.Path)
		}
		if _, exists := checks[checkID]; !exists {
			continue
		}
		evidenceID := httpEvidenceID(task, record)
		if evidenceID == "" {
			continue
		}
		recordIDs[checkID] = appendUnique(recordIDs[checkID], evidenceID)
	}
	startedAt := optionalHTTPTime(process.ProcessStartedAt)
	finishedAt := optionalHTTPTime(process.CompletedAt)
	for _, checkID := range checkIDs {
		index, exists := checks[checkID]
		if !exists {
			continue
		}
		check := &result.Checks[index]
		if evidenceIDs := recordIDs[checkID]; len(evidenceIDs) > 0 {
			check.Status = report.CheckCompleted
			check.StartedAt = startedAt
			check.FinishedAt = finishedAt
			check.EvidenceIDs = appendUnique(check.EvidenceIDs, evidenceIDs...)
			continue
		}
		setHTTPCheckOutcome(check, process.Status, process.Reason, parseErr, startedAt, finishedAt)
	}
}

func httpEvidenceID(task scanner.Task, record Record) string {
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(record.Host), "."))
	if host == "" {
		return ""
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
	method := strings.ToUpper(record.Method)
	if method == "" {
		method = "HEAD"
	}
	return stableID("evidence", fmt.Sprintf("httpx|%s|%s|%d|%d|%s|%s", host, scheme, port, record.StatusCode, path, method))
}

func optionalHTTPTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	value = value.UTC()
	return &value
}

func setHTTPChecksWithoutProcess(result *scanner.ModuleResult, ids []string, status report.ExecutionStatus, reason string) {
	if result == nil {
		return
	}
	indexByID := make(map[string]int, len(result.Checks))
	for index, check := range result.Checks {
		indexByID[check.ID] = index
	}
	for _, id := range ids {
		index, exists := indexByID[id]
		if !exists {
			continue
		}
		setHTTPCheckOutcome(&result.Checks[index], status, reason, nil, nil, nil)
	}
}

func setHTTPPendingChecks(result *scanner.ModuleResult, task scanner.Task, status report.ExecutionStatus, reason string) {
	if result == nil {
		return
	}
	for index := range result.Checks {
		check := &result.Checks[index]
		if check.Status != report.CheckPending && check.Status != report.CheckRunning {
			continue
		}
		if check.ID == "http-options-cors" && authorizeHTTPMethod(task, task.Target.Host, task.Port, "OPTIONS") != nil {
			setHTTPCheckSkipped(result, check.ID, "CORS preflight skipped because OPTIONS is outside the authorized scope")
			continue
		}
		if strings.HasPrefix(check.ID, "http-get-") && authorizeHTTPMethod(task, task.Target.Host, task.Port, "GET") != nil {
			setHTTPCheckSkipped(result, check.ID, "diagnostic GET skipped because GET is outside the authorized scope")
			continue
		}
		setHTTPCheckOutcome(check, status, reason, nil, nil, nil)
	}
}

func setHTTPCheckOutcome(check *report.CheckResult, status report.ExecutionStatus, reason string, parseErr error, startedAt, finishedAt *time.Time) {
	if check == nil || check.Status == report.CheckCompleted {
		return
	}
	check.StartedAt, check.FinishedAt = startedAt, finishedAt
	reason = security.Redact(strings.TrimSpace(reason))
	switch status {
	case report.ExecutionDeniedScope, report.ExecutionSkippedConfiguration, report.ExecutionSkippedMissingTool,
		report.ExecutionSkippedUnverifiedTool, report.ExecutionBlockedDependency:
		check.Status = report.CheckSkipped
		check.SkipReason = reason
		if check.SkipReason == "" {
			check.SkipReason = "required execution prerequisite was unavailable"
		}
	case report.ExecutionFailedTimeout:
		check.Status = report.CheckTimedOut
		check.ErrorCode = "deadline_exceeded"
	case report.ExecutionCancelled:
		check.Status = report.CheckCancelled
		check.ErrorCode = "cancelled"
	default:
		check.Status = report.CheckFailed
		check.ErrorCode = httpCheckErrorCode(status)
	}
	if parseErr != nil {
		check.ErrorCode = "output_invalid"
		check.ErrorMessage = "the tool output contained invalid structured records"
	} else if reason != "" {
		check.ErrorMessage = reason
	} else if check.Status == report.CheckFailed {
		check.ErrorMessage = "no structured result was received for this check"
	}
}

func setHTTPCheckSkipped(result *scanner.ModuleResult, id, reason string) {
	setHTTPChecksWithoutProcess(result, []string{id}, report.ExecutionSkippedConfiguration, reason)
}

func httpCheckErrorCode(status report.ExecutionStatus) string {
	switch status {
	case report.ExecutionFailedTimeout:
		return "deadline_exceeded"
	case report.ExecutionCancelled:
		return "cancelled"
	case report.ExecutionDeniedScope:
		return "scope_denied"
	case report.ExecutionSkippedMissingTool, report.ExecutionSkippedUnverifiedTool, report.ExecutionBlockedDependency:
		return "dependency_unavailable"
	case report.ExecutionFailedParse:
		return "output_invalid"
	default:
		return "execution_failed"
	}
}

func missingRequiredHTTPChecks(checks []report.CheckResult) int {
	missing := 0
	for _, check := range checks {
		if check.Required && check.Status != report.CheckCompleted {
			missing++
		}
	}
	return missing
}

func failedHTTPChecks(checks []report.CheckResult, ids []string) int {
	failed := 0
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}
	for _, check := range checks {
		if _, exists := wanted[check.ID]; exists && check.Status != report.CheckCompleted && check.Status != report.CheckSkipped {
			failed++
		}
	}
	return failed
}

func appendUnique(existing []string, incoming ...string) []string {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	result := make([]string, 0, len(existing)+len(incoming))
	for _, value := range append(append([]string(nil), existing...), incoming...) {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func appendReason(result *scanner.ModuleResult, reason string) {
	reason = security.Redact(strings.TrimSpace(reason))
	if reason == "" {
		return
	}
	if result.Reason == "" {
		result.Reason = reason
		return
	}
	result.Reason += "; " + reason
}

func markPartial(result *scanner.ModuleResult, reason string) {
	if result.Status == report.ExecutionCompleted || result.Status == report.ExecutionPartial || result.Status == "" {
		result.Status = report.ExecutionPartial
	}
	appendReason(result, reason)
}

func deduplicate(result scanner.ModuleResult) scanner.ModuleResult {
	assetIndices := make(map[string]int)
	assets := make([]report.Asset, 0, len(result.Assets))
	for _, asset := range result.Assets {
		if index, exists := assetIndices[asset.ID]; exists {
			assets[index].EvidenceIDs = mergeEvidenceIDs(assets[index].EvidenceIDs, asset.EvidenceIDs)
			continue
		}
		assetIndices[asset.ID] = len(assets)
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
	relationIndices := make(map[string]int)
	relations := make([]report.Relation, 0, len(result.Relations))
	for _, item := range result.Relations {
		if index, exists := relationIndices[item.ID]; exists {
			relations[index].EvidenceIDs = mergeEvidenceIDs(relations[index].EvidenceIDs, item.EvidenceIDs)
			continue
		}
		relationIndices[item.ID] = len(relations)
		relations = append(relations, item)
	}
	result.Relations = relations
	return result
}

func mergeEvidenceIDs(existing, incoming []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	merged := make([]string, 0, len(existing)+len(incoming))
	for _, id := range append(append([]string(nil), existing...), incoming...) {
		if strings.TrimSpace(id) == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, id)
	}
	sort.Strings(merged)
	return merged
}

func relation(from, to string, relationType report.RelationType, evidenceID string) report.Relation {
	return report.Relation{ID: stableID("relation", from+"|"+string(relationType)+"|"+to), FromID: from, ToID: to, Type: relationType, Source: "httpx", EvidenceIDs: []string{evidenceID}}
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
	for _, fixed := range diagnosticGETPaths {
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
	if paced, err := scanner.WaitForAdditionalRequest(ctx); paced || err != nil {
		return err
	}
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
