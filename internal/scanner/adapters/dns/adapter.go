package dns

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

// Record is one dnsx JSONL record. Values are normalized to strings because
// ProjectDiscovery versions encode some RR types as objects and others as
// strings.
type Record struct {
	Host  string
	A     []string
	AAAA  []string
	CNAME []string
	NS    []string
	MX    []string
	TXT   []string
	SOA   []string
	CAA   []string
}

type Subdomain struct {
	Host    string
	Sources []string
}

type DNSXAdapter struct{ Runner *scanner.ProcessRunner }
type SubfinderAdapter struct{ Runner *scanner.ProcessRunner }

func (adapter DNSXAdapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if task.Action != scope.ActionPassive || task.Category != "dns" || task.Method != "DNS_QUERY" || task.Target.Kind != target.KindDomain {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "dnsx requires a scoped passive DNS query for a domain"}
	}
	if adapter.Runner == nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "Tool Manager process runner is unavailable"}
	}
	args, err := DNSXArgs(task.Rate, task.Concurrency)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error())}
	}
	if err := authorizePassiveDNS(task, task.Target.Host); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "DNS target is outside the authorized scope"}
	}
	process := adapter.Runner.Run(ctx, "dnsx", args, scanner.ProcessLimits{Timeout: task.Timeout, Stdin: []byte(task.Target.Host + "\n")})
	parseStarted := time.Now()
	records, parseErr := ParseDNSXJSONL(process.Stdout)
	parsingDuration := time.Since(parseStarted)
	normalizationStarted := time.Now()
	result := NormalizeDNSX(task, records)
	result.ParsingDuration = parsingDuration
	result.NormalizationDuration = time.Since(normalizationStarted)
	result = mergeProcessOutcome(result, process.Status, process.Reason, parseErr)
	result.ProcessExecutions = append(result.ProcessExecutions, process.ReportExecution(scanner.ProcessParseStatus(parseErr, len(records))))
	return result
}

func (adapter SubfinderAdapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if task.Action != scope.ActionPassive || task.Category != "dns" || task.Method != "SUBDOMAIN_DISCOVERY" || task.Target.Kind != target.KindDomain {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "subfinder requires a scoped passive domain discovery action"}
	}
	if adapter.Runner == nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "Tool Manager process runner is unavailable"}
	}
	if err := authorizePassiveDNS(task, task.Target.Host); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "DNS target is outside the authorized scope"}
	}
	args, err := SubfinderArgs(task)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error())}
	}
	process := adapter.Runner.Run(ctx, "subfinder", args, scanner.ProcessLimits{Timeout: task.Timeout})
	parseStarted := time.Now()
	records, parseErr := ParseSubfinderJSONL(process.Stdout)
	parsingDuration := time.Since(parseStarted)
	normalizationStarted := time.Now()
	result := NormalizeSubdomains(task, records)
	result.ParsingDuration = parsingDuration
	result.NormalizationDuration = time.Since(normalizationStarted)
	result = mergeProcessOutcome(result, process.Status, process.Reason, parseErr)
	result.ProcessExecutions = append(result.ProcessExecutions, process.ReportExecution(scanner.ProcessParseStatus(parseErr, len(records))))
	return result
}

func DNSXArgs(rate, concurrency int) ([]string, error) {
	if rate < 1 || rate > 1000 || concurrency < 1 || concurrency > 64 {
		return nil, fmt.Errorf("dnsx rate or concurrency is outside supported limits")
	}
	return []string{"-l", "-", "-a", "-aaaa", "-cname", "-ns", "-mx", "-txt", "-soa", "-caa", "-j", "-omit-raw", "-silent", "-duc", "-rl", fmt.Sprint(rate), "-t", fmt.Sprint(concurrency)}, nil
}

func SubfinderArgs(task scanner.Task) ([]string, error) {
	if task.Target.Kind != target.KindDomain || task.Rate < 1 || task.Rate > 1000 || task.Concurrency < 1 || task.Concurrency > 64 {
		return nil, fmt.Errorf("subfinder target or limits are invalid")
	}
	return []string{"-d", task.Target.Host, "-oJ", "-cs", "-silent", "-nc", "-duc", "-rl", fmt.Sprint(task.Rate)}, nil
}

func ParseDNSXJSONL(data []byte) ([]Record, error) {
	var records []Record
	var malformed int
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 4096), 4<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var value map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &value); err != nil {
			malformed++
			continue
		}
		var record Record
		if err := json.Unmarshal(value["host"], &record.Host); err != nil || normalizeDomainName(record.Host) == "" {
			malformed++
			continue
		}
		record.Host = normalizeDomainName(record.Host)
		record.A = jsonValues(value["a"])
		record.AAAA = jsonValues(value["aaaa"])
		record.CNAME = jsonValues(value["cname"])
		record.NS = jsonValues(value["ns"])
		record.MX = jsonValues(value["mx"])
		record.TXT = jsonValues(value["txt"])
		record.SOA = jsonValues(value["soa"])
		record.CAA = jsonValues(value["caa"])
		records = append(records, record)
	}
	if err := scanner.Err(); err != nil {
		return records, fmt.Errorf("read dnsx JSONL: input line exceeds parser limits")
	}
	if malformed > 0 {
		return records, fmt.Errorf("dnsx JSONL contained %d malformed record(s)", malformed)
	}
	return records, nil
}

func ParseSubfinderJSONL(data []byte) ([]Subdomain, error) {
	var records []Subdomain
	var malformed int
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var value struct {
			Host    string   `json:"host"`
			Source  string   `json:"source"`
			Sources []string `json:"sources"`
		}
		if err := json.Unmarshal([]byte(line), &value); err != nil || normalizeDomainName(value.Host) == "" {
			malformed++
			continue
		}
		sources := append([]string(nil), value.Sources...)
		if value.Source != "" {
			sources = append(sources, value.Source)
		}
		sources = uniqueSorted(sources)
		records = append(records, Subdomain{Host: normalizeDomainName(value.Host), Sources: sources})
	}
	if scanner.Err() != nil {
		return records, fmt.Errorf("read subfinder JSONL: input line exceeds parser limits")
	}
	if malformed > 0 {
		return records, fmt.Errorf("subfinder JSONL contained %d malformed record(s)", malformed)
	}
	return records, nil
}

func NormalizeDNSX(task scanner.Task, records []Record) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	seenRecords := make(map[string]struct{})
	assetIDs := make(map[string]struct{})
	for _, record := range records {
		host := normalizeDomainName(record.Host)
		if host == "" {
			continue
		}
		domainID := stableID("asset", "domain|"+host)
		if _, exists := assetIDs[domainID]; !exists {
			result.Assets = append(result.Assets, report.Asset{ID: domainID, Type: "domain", Name: host, Address: host, Source: "dnsx"})
			assetIDs[domainID] = struct{}{}
		}
		add := func(kind string, values []string) {
			for _, value := range values {
				value = security.Redact(strings.TrimSpace(value))
				if value == "" {
					continue
				}
				key := strings.ToLower(value)
				if _, exists := seenRecords[host+"|"+kind+"|"+key]; exists {
					continue
				}
				seenRecords[host+"|"+kind+"|"+key] = struct{}{}
				evidenceID := stableID("evidence", host+"|"+kind+"|"+value)
				summary := fmt.Sprintf("dnsx returned %s metadata for %s", kind, host)
				result.Evidence = append(result.Evidence, report.Evidence{ID: evidenceID, Kind: "dns_record", SourceTool: "dnsx", Summary: summary, Content: kind + "=" + value, CollectedAt: time.Now().UTC()})
				address, parseErr := netip.ParseAddr(value)
				if kind == "A" || kind == "AAAA" {
					if parseErr != nil || (kind == "A" && !address.Is4()) || (kind == "AAAA" && !address.Is6()) {
						return
					}
					addressAssetID := stableID("asset", "ip|"+address.String())
					if _, exists := assetIDs[addressAssetID]; !exists {
						result.Assets = append(result.Assets, report.Asset{ID: addressAssetID, Type: "host", Address: address.String(), Source: "dnsx", EvidenceIDs: []string{evidenceID}})
						assetIDs[addressAssetID] = struct{}{}
					}
					result.Relations = append(result.Relations, graphRelation(domainID, addressAssetID, report.RelationResolvesTo, evidenceID))
					return
				}
				asset := result.Assets[assetIndex(result.Assets, domainID)]
				asset.EvidenceIDs = append(asset.EvidenceIDs, evidenceID)
				asset.Metadata = appendMetadata(asset.Metadata, kind, value)
				result.Assets[assetIndex(result.Assets, domainID)] = asset
			}
		}
		add("A", record.A)
		add("AAAA", record.AAAA)
		add("CNAME", record.CNAME)
		add("NS", record.NS)
		add("MX", record.MX)
		add("TXT", record.TXT)
		add("SOA", record.SOA)
		add("CAA", record.CAA)
	}
	return result
}

func NormalizeSubdomains(task scanner.Task, records []Subdomain) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	root := normalizeDomainName(task.Target.Host)
	seen := make(map[string]struct{})
	omittedByHostLimit := 0
	for _, record := range records {
		host := normalizeDomainName(record.Host)
		if root == "" || host == "" || host == root || !strings.HasSuffix(host, "."+root) {
			continue
		}
		if _, exists := seen[host]; exists {
			continue
		}
		seen[host] = struct{}{}
		if len(result.Assets) >= task.MaxDiscoveredHosts {
			omittedByHostLimit++
			continue
		}
		requested := max(1, task.HostsRequested+len(result.Assets)+1)
		if requested > task.AuthorizedScope.Policy.MaxHosts {
			omittedByHostLimit++
			continue
		}
		// The root discovery task was authorized before Subfinder ran. A result
		// is checked as an in-scope passive observation, so a wildcard target
		// grant can admit the child without letting it start another discovery.
		if err := task.AuthorizedScope.Authorize(scope.Request{Host: host, Action: scope.ActionPassive, Category: task.Category, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: requested, At: time.Now()}); err != nil {
			continue
		}
		sources := uniqueSorted(record.Sources)
		evidenceID := stableID("evidence", "subfinder|"+host+"|"+strings.Join(sources, ","))
		content := "subdomain=" + host
		if len(sources) != 0 {
			content += "; sources=" + security.Redact(strings.Join(sources, ","))
		}
		result.Evidence = append(result.Evidence, report.Evidence{ID: evidenceID, Kind: "passive_subdomain", SourceTool: "subfinder", Summary: "Subfinder reported an in-scope subdomain", Content: content, CollectedAt: time.Now().UTC()})
		result.Assets = append(result.Assets, report.Asset{ID: stableID("asset", "domain|"+host), Type: "domain", Name: host, Address: host, Source: "subfinder", EvidenceIDs: []string{evidenceID}})
	}
	if omittedByHostLimit > 0 {
		result.Reason = fmt.Sprintf("scope max_hosts omitted %d passive subdomain result(s)", omittedByHostLimit)
	}
	return result
}

func mergeProcessOutcome(result scanner.ModuleResult, status report.ExecutionStatus, reason string, parseErr error) scanner.ModuleResult {
	if status != report.ExecutionCompleted {
		result.Status, result.Reason = status, security.Redact(reason)
		if parseErr != nil && (len(result.Assets) > 0 || len(result.Evidence) > 0) {
			result.Reason += "; valid structured records were retained despite malformed lines"
		}
		return result
	}
	if parseErr != nil {
		result.Status = report.ExecutionFailedParse
		result.Reason = security.Redact(parseErr.Error()) + "; valid structured records were retained"
	}
	return result
}

func authorizePassiveDNS(task scanner.Task, host string) error {
	return task.AuthorizedScope.Authorize(scope.Request{Host: host, Action: scope.ActionPassive, Category: task.Category, Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()})
}

func jsonValues(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var stringsValue []string
	if err := json.Unmarshal(raw, &stringsValue); err == nil {
		return stringsValue
	}
	var values []any
	if err := json.Unmarshal(raw, &values); err != nil {
		var single string
		if json.Unmarshal(raw, &single) == nil && single != "" {
			return []string{single}
		}
		return nil
	}
	result := make([]string, 0, len(values))
	for _, value := range values {
		switch item := value.(type) {
		case string:
			result = append(result, item)
		case map[string]any:
			keys := make([]string, 0, len(item))
			for key := range item {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, key := range keys {
				parts = append(parts, key+"="+fmt.Sprint(item[key]))
			}
			result = append(result, strings.Join(parts, " "))
		case float64:
			result = append(result, fmt.Sprint(item))
		}
	}
	return result
}

func appendMetadata(metadata map[string]any, key, value string) map[string]any {
	if metadata == nil {
		metadata = make(map[string]any)
	}
	current, _ := metadata[key].([]string)
	metadata[key] = append(current, value)
	return metadata
}

func assetIndex(assets []report.Asset, id string) int {
	for i := range assets {
		if assets[i].ID == id {
			return i
		}
	}
	return 0
}

func graphRelation(from, to string, relationType report.RelationType, evidence string) report.Relation {
	return report.Relation{ID: stableID("relation", from+"|"+string(relationType)+"|"+to), FromID: from, ToID: to, Type: relationType, Source: "dnsx", EvidenceIDs: []string{evidence}}
}

func stableID(kind, value string) string {
	digest := sha256.Sum256([]byte(value))
	return kind + "-" + hex.EncodeToString(digest[:12])
}

func normalizeDomainName(value string) string {
	value = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "."))
	if len(value) == 0 || len(value) > 253 || strings.ContainsAny(value, "/:@ ") {
		return ""
	}
	for _, label := range strings.Split(value, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return ""
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '-') {
				return ""
			}
		}
	}
	return value
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = security.Redact(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

var _ = netip.Addr{}
