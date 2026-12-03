package nuclei

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Adapter struct {
	Runner       *scanner.ProcessRunner
	Resolver     Resolver
	Workspace    string
	TemplateRoot string
}

type Info struct {
	Name        string `json:"name"`
	Severity    string `json:"severity"`
	Description string `json:"description"`
}

type Record struct {
	TemplateID  string `json:"template-id"`
	Info        Info   `json:"info"`
	Type        string `json:"type"`
	Host        string `json:"host"`
	MatchedAt   string `json:"matched-at"`
	MatcherName string `json:"matcher-name"`
}

type safeTemplateDocument struct {
	ID   string `yaml:"id"`
	Info struct {
		Name        string `yaml:"name"`
		Author      string `yaml:"author"`
		Severity    string `yaml:"severity"`
		Description string `yaml:"description"`
	} `yaml:"info"`
	HTTP []struct {
		Method   string   `yaml:"method"`
		Path     []string `yaml:"path"`
		Matchers []struct {
			Type   string `yaml:"type"`
			Status []int  `yaml:"status"`
		} `yaml:"matchers"`
	} `yaml:"http"`
}

const maxTemplateFileBytes = 128 << 10

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if adapter.Runner == nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "Tool Manager process runner is unavailable"}
	}
	runnerWorkspace, runnerWorkspaceErr := filepath.Abs(adapter.Runner.Workspace)
	configuredWorkspace, configuredWorkspaceErr := filepath.Abs(adapter.Workspace)
	if runnerWorkspaceErr != nil || configuredWorkspaceErr != nil || filepath.Clean(runnerWorkspace) != filepath.Clean(configuredWorkspace) {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "Nuclei templates and process cache must share the same workspace"}
	}
	if task.Action != scope.ActionActive || task.Category != "vulnerability" || task.Method != "NUCLEI_HTTP_SAFE" || !task.Target.Networkable() {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "Nuclei requires an explicitly authorized safe HTTP template action"}
	}
	if task.Preset != "standard" && task.Preset != "deep" {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "Nuclei templates run only in standard or deep preset"}
	}
	version, err := TemplateVersion(adapter.Workspace, adapter.TemplateRoot)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error())}
	}
	port := task.Port
	if port == 0 {
		port = task.Target.EffectivePort()
	}
	if port < 1 || port > 65535 {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "Nuclei target port is not explicitly selected"}
	}
	if err := task.AuthorizedScope.Authorize(scope.Request{Host: task.Target.Host, Port: port, Action: scope.ActionActive, Category: "vulnerability", Method: "NUCLEI_HTTP_SAFE", Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()}); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "Nuclei target is outside the authorized scope"}
	}
	address, status, reason := adapter.authorizedAddress(ctx, task, port)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	scheme := task.Target.Scheme
	if scheme == "" {
		scheme = "http"
		if port == 443 || port == 8443 {
			scheme = "https"
		}
	}
	inputURL := scheme + "://" + net.JoinHostPort(address.String(), strconv.Itoa(port))
	args, err := BuildArgs(adapter.Workspace, adapter.TemplateRoot, task, inputURL, version)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error())}
	}
	args = append(args, "-H", "Host: "+hostHeader(task.Target.Host, port, scheme))
	if task.Target.Kind == target.KindDomain {
		args = append(args, "-sni", task.Target.Host)
	}
	process := adapter.Runner.Run(ctx, "nuclei", args, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 16 << 20})
	parseStarted := time.Now()
	records, parseErr := ParseJSONL(process.Stdout)
	parsingDuration := time.Since(parseStarted)
	normalizationStarted := time.Now()
	result := Normalize(task, records, version)
	result.ParsingDuration = parsingDuration
	result.NormalizationDuration = time.Since(normalizationStarted)
	result.ProcessExecutions = append(result.ProcessExecutions, process.ReportExecution(scanner.ProcessParseStatus(parseErr, len(records))))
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
	}
	return result
}

func BuildArgs(workspace, templateRoot string, task scanner.Task, inputURL, templateSetVersion string) ([]string, error) {
	if err := ValidateTemplateRoot(workspace, templateRoot); err != nil {
		return nil, err
	}
	if strings.TrimSpace(templateSetVersion) == "" {
		return nil, fmt.Errorf("Nuclei template set version is required")
	}
	parsed, err := url.Parse(inputURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("Nuclei input must be an http(s) URL without userinfo, query, or fragment")
	}
	if task.Rate < 1 || task.Rate > 1000 || task.Concurrency < 1 || task.Concurrency > 64 {
		return nil, fmt.Errorf("Nuclei rate or concurrency is outside supported limits")
	}
	severity := "info,low"
	switch task.Preset {
	case "standard":
	case "deep":
		severity = "info,low,medium"
	default:
		return nil, fmt.Errorf("Nuclei requires the standard or deep preset")
	}
	timeout := int(task.Timeout.Seconds())
	if timeout < 1 {
		timeout = 8
	}
	if timeout > 30 {
		timeout = 30
	}
	return []string{
		"-u", inputURL, "-jsonl", "-duc", "-no-interactsh", "-omit-raw", "-disable-redirects",
		"-t", templateRoot, "-rl", strconv.Itoa(task.Rate), "-c", strconv.Itoa(task.Concurrency),
		"-timeout", strconv.Itoa(timeout), "-retries", "0", "-severity", severity,
		"-silent", "-nc", "-no-httpx",
	}, nil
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
		var record Record
		if err := json.Unmarshal([]byte(line), &record); err != nil || strings.TrimSpace(record.TemplateID) == "" || strings.TrimSpace(record.Info.Name) == "" {
			malformed++
			continue
		}
		record.TemplateID = security.Redact(strings.TrimSpace(record.TemplateID))
		record.Info.Name = security.Redact(strings.TrimSpace(record.Info.Name))
		record.Info.Description = security.Redact(strings.TrimSpace(record.Info.Description))
		record.Info.Severity = normalizeSeverity(record.Info.Severity)
		record.Type = security.Redact(strings.TrimSpace(record.Type))
		record.Host = cleanURL(record.Host)
		record.MatchedAt = cleanURL(record.MatchedAt)
		record.MatcherName = security.Redact(strings.TrimSpace(record.MatcherName))
		records = append(records, record)
	}
	if lines.Err() != nil {
		return records, fmt.Errorf("read Nuclei JSONL: input line exceeds parser limits")
	}
	if malformed > 0 {
		return records, fmt.Errorf("Nuclei JSONL contained %d malformed record(s)", malformed)
	}
	return records, nil
}

func ValidateTemplateRoot(workspace, root string) error {
	if !filepath.IsAbs(workspace) || !filepath.IsAbs(root) {
		return fmt.Errorf("Nuclei workspace and template root must be absolute paths")
	}
	resolvedWorkspace, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return fmt.Errorf("Nuclei workspace is unavailable")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("explicit local Nuclei template root is unavailable")
	}
	relative, err := filepath.Rel(resolvedWorkspace, resolvedRoot)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return fmt.Errorf("Nuclei templates must be stored below the workspace")
	}
	info, err := os.Stat(resolvedRoot)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("Nuclei template root must be a directory")
	}
	files, err := safeTemplateFiles(resolvedRoot)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("Nuclei template root contains no approved local templates")
	}
	if len(files) > 64 {
		return fmt.Errorf("Nuclei template root exceeds the approved template count")
	}
	for _, filename := range files {
		data, err := readTemplateFile(filename)
		if err != nil {
			return fmt.Errorf("Nuclei template file is unreadable or exceeds its size limit")
		}
		if err := validateTemplate(data); err != nil {
			return err
		}
	}
	return nil
}

func TemplateVersion(workspace, root string) (string, error) {
	if err := ValidateTemplateRoot(workspace, root); err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("explicit local Nuclei template root is unavailable")
	}
	files, err := safeTemplateFiles(resolvedRoot)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	for _, filename := range files {
		relative, _ := filepath.Rel(root, filename)
		data, readErr := readTemplateFile(filename)
		if readErr != nil {
			return "", fmt.Errorf("Nuclei template file could not be read")
		}
		_, _ = hash.Write([]byte(filepath.ToSlash(relative) + "\x00"))
		_, _ = hash.Write(data)
	}
	return "penta-safe-" + hex.EncodeToString(hash.Sum(nil)[:8]), nil
}

func Normalize(task scanner.Task, records []Record, templateSetVersion string) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	seen := make(map[string]struct{})
	for _, record := range records {
		matchedAt := cleanURL(record.MatchedAt)
		if matchedAt == "" {
			continue
		}
		key := record.TemplateID + "|" + matchedAt
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		u, _ := url.Parse(matchedAt)
		host := task.Target.Host
		if host == "" && u != nil {
			host = u.Hostname()
		}
		if host == "" {
			continue
		}
		hostID := stableID("asset", "host|"+host)
		endpointID := stableID("asset", "web-endpoint|"+matchedAt)
		evidenceID := stableID("evidence", "nuclei|"+templateSetVersion+"|"+key+"|"+record.MatcherName)
		content := fmt.Sprintf("template_id=%s; template_set=%s; matched_at=%s; matcher=%s", record.TemplateID, templateSetVersion, matchedAt, record.MatcherName)
		result.Assets = append(result.Assets,
			report.Asset{ID: hostID, Type: "host", Name: host, Address: host, Source: "nuclei", EvidenceIDs: []string{evidenceID}},
			report.Asset{ID: endpointID, Type: "web_endpoint", Name: u.Path, Address: matchedAt, Source: "nuclei", EvidenceIDs: []string{evidenceID}},
		)
		result.Evidence = append(result.Evidence, report.Evidence{ID: evidenceID, Kind: "nuclei_match", SourceTool: "nuclei", Summary: "Approved local Nuclei template matched: " + record.Info.Name, Content: security.Redact(content), CollectedAt: time.Now().UTC()})
		findingID := stableID("finding", "nuclei|"+key)
		description := record.Info.Description
		if description == "" {
			description = record.Info.Name + " matched an approved read-only template."
		}
		result.Findings = append(result.Findings, report.Finding{ID: findingID, Title: record.Info.Name, Description: security.Redact(description), Rationale: "A fixed, local, read-only HTTP template matched the endpoint response; this result records the observed condition and does not establish exploitability.", Category: "web-template-check", Severity: reportSeverity(record.Info.Severity), Asset: endpointID, EvidenceID: evidenceID, SourceTool: "nuclei", Impact: "The matched endpoint or configuration may disclose operational metadata.", Remediation: "Review the endpoint exposure and restrict it to intended users."})
		result.Relations = append(result.Relations,
			relation(hostID, endpointID, report.RelationConnectsTo, evidenceID),
			relation(endpointID, findingID, report.RelationExposes, evidenceID),
		)
	}
	return result
}

func (adapter Adapter) authorizedAddress(ctx context.Context, task scanner.Task, port int) (netip.Addr, report.ExecutionStatus, string) {
	if address, err := netip.ParseAddr(task.Target.Host); err == nil {
		if err := authorize(task, address.String(), port); err != nil {
			return netip.Addr{}, report.ExecutionDeniedScope, "Nuclei address is outside the authorized scope"
		}
		return address.Unmap(), "", ""
	}
	resolver := adapter.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addresses, err := resolver.LookupNetIP(ctx, "ip", task.Target.Host)
	if err != nil {
		if ctx.Err() != nil {
			return netip.Addr{}, report.ExecutionCancelled, "execution cancelled during Nuclei target resolution"
		}
		return netip.Addr{}, report.ExecutionFailedStart, "could not resolve Nuclei target"
	}
	allowed := make([]netip.Addr, 0, len(addresses))
	seen := make(map[netip.Addr]struct{})
	for _, address := range addresses {
		if !address.IsValid() {
			continue
		}
		address = address.Unmap()
		if authorize(task, address.String(), port) != nil {
			continue
		}
		if _, exists := seen[address]; !exists {
			seen[address] = struct{}{}
			allowed = append(allowed, address)
		}
	}
	sort.Slice(allowed, func(i, j int) bool { return allowed[i].Less(allowed[j]) })
	if len(allowed) == 0 {
		return netip.Addr{}, report.ExecutionDeniedScope, "DNS answers do not include an explicitly scoped IP address"
	}
	return allowed[0], "", ""
}

func authorize(task scanner.Task, host string, port int) error {
	return task.AuthorizedScope.Authorize(scope.Request{Host: host, Port: port, Action: scope.ActionActive, Category: "vulnerability", Method: "NUCLEI_HTTP_SAFE", Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()})
}

func safeTemplateFiles(root string) ([]string, error) {
	files := make([]string, 0)
	err := filepath.WalkDir(root, func(filename string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk Nuclei templates: template source is unreadable")
		}
		if filename == root {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("Nuclei template tree cannot contain symbolic links")
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("Nuclei template tree may contain only regular files")
		}
		if info.Size() > maxTemplateFileBytes {
			return fmt.Errorf("Nuclei template file exceeds the approved size limit")
		}
		if !strings.EqualFold(filepath.Ext(filename), ".yaml") && !strings.EqualFold(filepath.Ext(filename), ".yml") {
			return fmt.Errorf("Nuclei template root may contain only YAML template files")
		}
		files = append(files, filename)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

func readTemplateFile(filename string) ([]byte, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxTemplateFileBytes {
		return nil, fmt.Errorf("template source is not a size-bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxTemplateFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxTemplateFileBytes {
		return nil, fmt.Errorf("template source exceeds its size limit")
	}
	return data, nil
}

func validateTemplate(data []byte) error {
	var value safeTemplateDocument
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&value); err != nil {
		return fmt.Errorf("Nuclei template does not match the approved static HTTP format")
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		return fmt.Errorf("Nuclei template must contain one YAML document")
	} else if err != io.EOF {
		return fmt.Errorf("Nuclei template contains invalid trailing YAML")
	}
	if !strings.HasPrefix(value.ID, "penta-") || value.Info.Name == "" || value.Info.Author != "PENTA" || len(value.HTTP) == 0 || len(value.HTTP) > 4 {
		return fmt.Errorf("Nuclei template is not part of the approved PENTA template set")
	}
	switch strings.ToLower(value.Info.Severity) {
	case "info", "low", "medium":
	default:
		return fmt.Errorf("Nuclei template severity is outside the approved range")
	}
	for _, request := range value.HTTP {
		if strings.ToUpper(request.Method) != "HEAD" || len(request.Path) == 0 || len(request.Path) > 4 || len(request.Matchers) == 0 || len(request.Matchers) > 4 {
			return fmt.Errorf("Nuclei templates must use fixed HEAD requests with static status matchers")
		}
		for _, path := range request.Path {
			if !approvedTemplatePath(path) {
				return fmt.Errorf("Nuclei template contains a non-allowlisted request path")
			}
		}
		for _, matcher := range request.Matchers {
			if matcher.Type != "status" || len(matcher.Status) == 0 || len(matcher.Status) > 8 {
				return fmt.Errorf("Nuclei templates may use only bounded status-code matchers")
			}
			for _, status := range matcher.Status {
				if status < 200 || status > 399 {
					return fmt.Errorf("Nuclei template status code is outside the approved range")
				}
			}
		}
	}
	return nil
}

func approvedTemplatePath(path string) bool {
	if !strings.HasPrefix(path, "{{BaseURL}}/") || strings.ContainsAny(path, "?\\\r\n") || strings.Contains(path, "{{") && !strings.HasPrefix(path, "{{BaseURL}}/") {
		return false
	}
	allowed := map[string]struct{}{"/": {}, "/metrics": {}, "/actuator/health": {}, "/health": {}, "/swagger": {}, "/openapi.json": {}, "/graphiql": {}, "/.git/HEAD": {}, "/.env": {}}
	return truePathAllowed(path, allowed)
}

func truePathAllowed(path string, allowed map[string]struct{}) bool {
	path = strings.TrimPrefix(path, "{{BaseURL}}")
	_, exists := allowed[path]
	return exists
}

func hostHeader(host string, port int, scheme string) string {
	if scheme == "https" && port == 443 || scheme == "http" && port == 80 {
		return host
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
}

func cleanURL(value string) string {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Scheme != "http" && parsed.Scheme != "https" {
		return ""
	}
	parsed.RawQuery, parsed.Fragment, parsed.ForceQuery = "", "", false
	if parsed.Path == "" {
		parsed.Path = "/"
	}
	return parsed.String()
}

func normalizeSeverity(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "critical", "high", "medium", "low", "info":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return "info"
	}
}

func reportSeverity(value string) string {
	if normalizeSeverity(value) == "info" {
		return "informational"
	}
	return normalizeSeverity(value)
}

func relation(from, to string, relationType report.RelationType, evidenceID string) report.Relation {
	return report.Relation{ID: stableID("relation", from+"|"+string(relationType)+"|"+to), FromID: from, ToID: to, Type: relationType, Source: "nuclei", EvidenceIDs: []string{evidenceID}}
}

func stableID(kind, value string) string {
	digest := sha256.Sum256([]byte(value))
	return kind + "-" + hex.EncodeToString(digest[:12])
}
