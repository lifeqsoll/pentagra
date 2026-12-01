package nmap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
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

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Adapter struct {
	Runner   *scanner.ProcessRunner
	Resolver Resolver
}

const nmapScriptTimeout = "10s"

const nmapStandardScripts = "smb-protocols,smb2-security-mode,ssh2-enum-algos"
const nmapDeepScripts = "rdp-enum-encryption,smb-protocols,smb-security-mode,smb2-security-mode,ssh2-enum-algos"

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if task.Action != scope.ActionActive || task.Category != "network" || task.Method != "NETWORK_SERVICE_AUDIT" {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "Nmap requires an explicitly authorized network service audit action"}
	}
	if adapter.Runner == nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "Nmap process runner is unavailable"}
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "execution cancelled before Nmap target resolution"}
	}
	targets, omitted, status, reason := adapter.authorizedTargets(ctx, task)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	args, targets, err := BuildArgs(task, targets)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error())}
	}
	process := adapter.Runner.Run(ctx, "nmap", args, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 32 << 20})
	hosts, parseErr := ParseXML(process.Stdout)
	result := Normalize(task, hosts)
	if process.Status != report.ExecutionCompleted {
		result.Status = process.Status
		result.Reason = process.Reason
		if parseErr != nil && len(hosts) > 0 {
			result.Reason += "; partial Nmap XML was retained"
		}
		return result
	}
	if parseErr != nil {
		result.Status = report.ExecutionFailedParse
		result.Reason = "Nmap returned malformed or incomplete XML output"
		if len(hosts) > 0 {
			result.Reason += "; valid records decoded before the parse error were retained"
		}
		return result
	}
	result.Status = report.ExecutionCompleted
	if omitted > 0 {
		result.Reason = fmt.Sprintf("scanned %d explicitly scoped DNS addresses and omitted %d out-of-scope answers", len(targets), omitted)
	}
	return result
}

func (adapter Adapter) authorizedTargets(ctx context.Context, task scanner.Task) ([]string, int, report.ExecutionStatus, string) {
	if err := authorizeNmapHost(task, task.Target.Host, task.HostsRequested); err != nil {
		return nil, 0, report.ExecutionDeniedScope, "Nmap target is outside the authorized scope"
	}
	switch task.Target.Kind {
	case target.KindAddress:
		address, err := netip.ParseAddr(task.Target.Host)
		if err != nil {
			return nil, 0, report.ExecutionFailedStart, "Nmap target is not a valid IP address"
		}
		return []string{address.Unmap().String()}, 0, "", ""
	case target.KindNetwork:
		prefix, err := netip.ParsePrefix(task.Target.Host)
		if err != nil {
			return nil, 0, report.ExecutionFailedStart, "Nmap target is not a valid CIDR"
		}
		return []string{prefix.Masked().String()}, 0, "", ""
	case target.KindDomain:
		resolver := adapter.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		addresses, err := resolver.LookupNetIP(ctx, "ip", task.Target.Host)
		if err != nil {
			if ctx.Err() != nil {
				return nil, 0, report.ExecutionCancelled, "execution cancelled during DNS resolution"
			}
			return nil, 0, report.ExecutionFailedStart, "could not resolve the scoped domain to IP addresses"
		}
		allowed := filterAuthorizedAddresses(task, addresses)
		uniqueCount := len(uniqueAddresses(addresses))
		omitted := uniqueCount - len(allowed)
		if len(allowed) == 0 {
			return nil, omitted, report.ExecutionDeniedScope, "domain answers do not contain an explicitly scoped IP address"
		}
		baseCount := task.HostsRequested
		if baseCount < 1 {
			baseCount = 1
		}
		actualCount := baseCount - 1 + len(allowed)
		if actualCount > task.AuthorizedScope.Policy.MaxHosts {
			return nil, omitted, report.ExecutionDeniedScope, "resolved address count exceeds scope max_hosts"
		}
		for _, address := range allowed {
			if err := authorizeNmapHost(task, address, actualCount); err != nil {
				return nil, omitted, report.ExecutionDeniedScope, "resolved target set exceeds the authorized scope"
			}
		}
		return allowed, omitted, "", ""
	default:
		return nil, 0, report.ExecutionDeniedScope, "Nmap accepts only scoped IP, CIDR, or domain targets"
	}
}

func authorizeNmapHost(task scanner.Task, host string, hostsRequested int) error {
	if hostsRequested < 1 {
		hostsRequested = 1
	}
	return task.AuthorizedScope.Authorize(scope.Request{
		Host: host, Port: task.Port, Action: scope.ActionActive, Category: task.Category,
		Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency,
		HostsRequested: hostsRequested, At: time.Now(),
	})
}

func filterAuthorizedAddresses(task scanner.Task, addresses []netip.Addr) []string {
	unique := uniqueAddresses(addresses)
	allowed := make([]string, 0, len(unique))
	for _, address := range unique {
		if authorizeNmapHost(task, address.String(), 1) == nil {
			allowed = append(allowed, address.String())
		}
	}
	sort.Strings(allowed)
	return allowed
}

func uniqueAddresses(addresses []netip.Addr) []netip.Addr {
	seen := make(map[netip.Addr]struct{}, len(addresses))
	result := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		if !address.IsValid() {
			continue
		}
		address = address.Unmap()
		if _, exists := seen[address]; exists {
			continue
		}
		seen[address] = struct{}{}
		result = append(result, address)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Less(result[j]) })
	return result
}

func BuildArgs(task scanner.Task, requestedTargets []string) ([]string, []string, error) {
	if task.Port < 1 || task.Port > 65535 {
		return nil, nil, fmt.Errorf("authorized Nmap port is required")
	}
	if task.Rate < 1 || task.Rate > 1000 || task.Concurrency < 1 || task.Concurrency > 64 {
		return nil, nil, fmt.Errorf("Nmap rate and concurrency limits are invalid")
	}
	if task.Preset != "standard" && task.Preset != "deep" {
		return nil, nil, fmt.Errorf("Nmap preset is unsupported")
	}
	if len(requestedTargets) == 0 {
		return nil, nil, fmt.Errorf("at least one authorized Nmap target is required")
	}
	targets := make([]string, 0, len(requestedTargets))
	seen := make(map[string]struct{}, len(requestedTargets))
	for _, value := range requestedTargets {
		parsed, err := target.Parse(value)
		if err != nil || len(parsed) != 1 || (parsed[0].Kind != target.KindAddress && parsed[0].Kind != target.KindNetwork) || parsed[0].Port != 0 || parsed[0].Scheme != "" {
			return nil, nil, fmt.Errorf("Nmap target must be an IP address or CIDR")
		}
		if _, duplicate := seen[parsed[0].Host]; duplicate {
			continue
		}
		seen[parsed[0].Host] = struct{}{}
		targets = append(targets, parsed[0].Host)
	}
	sort.Strings(targets)
	args := []string{"-n", "-Pn", "--disable-arp-ping", "-sT", "-sV"}
	if task.Preset == "deep" {
		args = append(args, "--version-intensity", "7")
	} else {
		args = append(args, "--version-light")
	}
	scripts := nmapStandardScripts
	if task.Preset == "deep" {
		scripts = nmapDeepScripts
	}
	args = append(args,
		"--script", scripts, "--script-timeout", nmapScriptTimeout,
		"--max-rate", strconv.Itoa(task.Rate),
		"--max-parallelism", strconv.Itoa(task.Concurrency),
		"-p", strconv.Itoa(task.Port), "--reason", "-oX", "-", "--",
	)
	args = append(args, targets...)
	return args, targets, nil
}

func Normalize(task scanner.Task, hosts []Host) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	collectedAt := time.Now().UTC()
	assetIndex := make(map[string]int)
	domainAssetID := ""
	if task.Target.Kind == target.KindDomain {
		domainAssetID = stableID("asset", "domain|"+task.Target.Host)
	}
	normalizedHosts := mergeAndSortHosts(hosts)
	if domainAssetID != "" && len(normalizedHosts) > 0 {
		result.Assets = append(result.Assets, report.Asset{
			ID: domainAssetID, Type: "domain", Name: task.Target.Host, Address: task.Target.Host,
			Source: "nmap", Confidence: 0.95,
		})
		assetIndex[domainAssetID] = 0
	}
	for _, host := range normalizedHosts {
		hostID := stableID("asset", "host|"+host.Address)
		hostEvidenceID := stableID("evidence", "host|"+host.Address+"|"+host.State)
		hostEvidence := report.Evidence{
			ID: hostEvidenceID, Kind: "nmap_host", SourceTool: "nmap",
			Summary: "Nmap observed host " + host.Address + " state " + host.State,
			Content: security.Redact(fmt.Sprintf("address=%s; state=%s", host.Address, host.State)), CollectedAt: collectedAt,
		}
		result.Evidence = append(result.Evidence, hostEvidence)
		hostAsset := report.Asset{
			ID: hostID, Type: "host", Address: host.Address, Source: "nmap", Confidence: 0.99,
			EvidenceIDs: []string{hostEvidenceID}, Metadata: map[string]any{"state": host.State},
		}
		if len(host.Hostnames) > 0 {
			hostAsset.Name = host.Hostnames[0]
		}
		for _, script := range host.Scripts {
			if evidence, ok := nmapScriptEvidence(host.Address, 0, script, collectedAt); ok {
				result.Evidence = append(result.Evidence, evidence)
				hostAsset.EvidenceIDs = append(hostAsset.EvidenceIDs, evidence.ID)
				addNmapScriptFindings(&result, hostID, host.Address, 0, script, evidence.ID)
			}
		}
		for _, port := range host.Ports {
			serviceName := port.Service
			if serviceName == "" {
				serviceName = port.Product
			}
			versionParts := make([]string, 0, 3)
			for _, part := range []string{port.Product, port.Version, port.ExtraInfo} {
				if part = strings.TrimSpace(part); part != "" {
					versionParts = append(versionParts, part)
				}
			}
			version := security.Redact(strings.Join(versionParts, " "))
			content := fmt.Sprintf("%s/%d state=%s", port.Protocol, port.Port, port.State)
			if port.Reason != "" {
				content += " reason=" + port.Reason
			}
			if serviceName != "" {
				content += " service=" + serviceName
			}
			if version != "" {
				content += " version=" + version
			}
			evidenceID := stableID("evidence", fmt.Sprintf("port|%s|%s|%d|%s", host.Address, port.Protocol, port.Port, content))
			result.Evidence = append(result.Evidence, report.Evidence{
				ID: evidenceID, Kind: "nmap_port", SourceTool: "nmap",
				Summary: fmt.Sprintf("Nmap reported %s/%d %s", port.Protocol, port.Port, port.State),
				Content: security.Redact(content), CollectedAt: collectedAt,
			})
			confidence := 0.9
			if port.Service != "" || port.Product != "" {
				confidence = 0.95
			}
			serviceID := stableID("service", fmt.Sprintf("%s|%s|%d", host.Address, port.Protocol, port.Port))
			service := report.Service{
				ID: serviceID, Port: port.Port, Protocol: port.Protocol, State: port.State,
				Name: security.Redact(serviceName), Version: version, Source: "nmap", Confidence: confidence,
				EvidenceIDs: []string{evidenceID},
			}
			for _, script := range port.Scripts {
				if scriptEvidence, ok := nmapScriptEvidence(host.Address, port.Port, script, collectedAt); ok {
					result.Evidence = append(result.Evidence, scriptEvidence)
					service.EvidenceIDs = append(service.EvidenceIDs, scriptEvidence.ID)
					hostAsset.EvidenceIDs = append(hostAsset.EvidenceIDs, scriptEvidence.ID)
					addNmapScriptFindings(&result, hostID, host.Address, port.Port, script, scriptEvidence.ID)
				}
			}
			hostAsset.Services = append(hostAsset.Services, service)
			hostAsset.EvidenceIDs = append(hostAsset.EvidenceIDs, evidenceID)
			if port.State == "open" {
				result.Relations = append(result.Relations, graphRelation(hostID, serviceID, report.RelationExposes, evidenceID, 0.95))
				if serviceName != "" {
					result.Relations = append(result.Relations, graphRelation(hostID, serviceID, report.RelationRuns, evidenceID, confidence))
				}
			}
		}
		result.Assets = append(result.Assets, hostAsset)
		if domainAssetID != "" {
			resolutionEvidenceID := stableID("evidence", "resolution|"+task.Target.Host+"|"+host.Address)
			result.Evidence = append(result.Evidence, report.Evidence{
				ID: resolutionEvidenceID, Kind: "nmap_resolution", SourceTool: "nmap",
				Summary: "Nmap scanned an explicitly scoped address resolved for " + task.Target.Host,
				Content: fmt.Sprintf("%s resolves to explicitly scoped address %s", task.Target.Host, host.Address), CollectedAt: collectedAt,
			})
			asset := &result.Assets[assetIndex[domainAssetID]]
			asset.EvidenceIDs = append(asset.EvidenceIDs, resolutionEvidenceID)
			result.Relations = append(result.Relations, graphRelation(domainAssetID, hostID, report.RelationResolvesTo, resolutionEvidenceID, 0.95))
		}
	}
	return result
}

func nmapScriptEvidence(address string, port int, script ScriptResult, collectedAt time.Time) (report.Evidence, bool) {
	scriptID := strings.TrimSpace(script.ID)
	output := safeNmapScriptOutput(script.Output)
	if !knownNmapScript(scriptID) || output == "" {
		return report.Evidence{}, false
	}
	location := "host"
	if port > 0 {
		location = fmt.Sprintf("TCP port %d", port)
	}
	content := fmt.Sprintf("script=%s; output=%s", scriptID, output)
	id := stableID("evidence", fmt.Sprintf("nmap-script|%s|%d|%s|%s", address, port, scriptID, output))
	return report.Evidence{
		ID: id, Kind: "nmap_script", SourceTool: "nmap",
		Summary: fmt.Sprintf("Nmap %s script returned metadata for %s on %s", scriptID, address, location),
		Content: security.Redact(content), CollectedAt: collectedAt,
	}, true
}

func knownNmapScript(id string) bool {
	switch id {
	case "smb-protocols", "smb2-security-mode", "ssh2-enum-algos", "smb-security-mode", "rdp-enum-encryption":
		return true
	default:
		return false
	}
}

type nmapScriptObservation struct {
	rule        string
	title       string
	observed    string
	impact      string
	severity    string
	remediation string
}

func addNmapScriptFindings(result *scanner.ModuleResult, hostID, address string, port int, script ScriptResult, evidenceID string) {
	for _, observation := range nmapScriptObservations(script) {
		detail := fmt.Sprintf("Nmap script %s observed %s on %s", script.ID, observation.observed, address)
		if port > 0 {
			detail += fmt.Sprintf(" port %d", port)
		}
		result.Findings = append(result.Findings, report.Finding{
			ID:    stableID("nmap-script-finding", fmt.Sprintf("%s|%d|%s|%s", address, port, script.ID, observation.rule)),
			Title: observation.title, Description: detail + ". " + observation.impact,
			Rationale: detail + ". " + observation.impact, Category: "network_service_configuration",
			Severity: observation.severity, Asset: hostID, EvidenceID: evidenceID,
			EvidenceIDs: []string{evidenceID}, SourceTool: "nmap", Confidence: 0.98,
			Remediation: observation.remediation,
		})
	}
}

func nmapScriptObservations(script ScriptResult) []nmapScriptObservation {
	output := safeNmapScriptOutput(script.Output)
	lower := strings.ToLower(output)
	if output == "" {
		return nil
	}
	switch script.ID {
	case "smb-protocols":
		if strings.Contains(lower, "smbv1") || strings.Contains(lower, "nt lm 0.12") {
			return []nmapScriptObservation{{
				rule: "smbv1-enabled", title: "SMBv1 protocol is enabled", observed: "the SMBv1 dialect",
				impact: "SMBv1 is obsolete and exposes the service to well-known protocol weaknesses.", severity: "high",
				remediation: "Disable SMBv1 and verify clients use SMBv2 or SMBv3.",
			}}
		}
	case "smb2-security-mode", "smb-security-mode":
		normalized := strings.ReplaceAll(lower, "_", " ")
		if strings.Contains(normalized, "message signing disabled") || strings.Contains(normalized, "message signing enabled but not required") || strings.Contains(normalized, "message signing supported but not required") {
			return []nmapScriptObservation{{
				rule: "smb-signing-not-required", title: "SMB message signing is not required", observed: "SMB message signing disabled or not required",
				impact: "Clients may negotiate unsigned SMB messages, increasing exposure to relay and on-path tampering risks.", severity: "medium",
				remediation: "Require SMB message signing on the server and verify client compatibility.",
			}}
		}
	case "ssh2-enum-algos":
		weak := weakSSHAlgorithms(output)
		observations := make([]nmapScriptObservation, 0, len(weak))
		for _, algorithm := range weak {
			observations = append(observations, nmapScriptObservation{
				rule:     "weak-ssh-algorithm-" + strings.ToLower(algorithm),
				title:    "SSH offers a deprecated cryptographic algorithm",
				observed: "SSH algorithm " + algorithm,
				impact:   "Deprecated SSH algorithms can weaken confidentiality or integrity when negotiated by a compatible client.",
				severity: "medium", remediation: "Disable deprecated SSH key, key-exchange, cipher, and MAC algorithms; keep only currently supported strong options.",
			})
		}
		return observations
	case "rdp-enum-encryption":
		observed := ""
		for _, cipher := range []string{"40-bit rc4", "56-bit rc4"} {
			if strings.Contains(lower, cipher+": success") {
				if observed != "" {
					observed += ", "
				}
				observed += cipher
			}
		}
		if observed == "" && strings.Contains(lower, "rdp encryption level: low") {
			observed = "low RDP encryption level"
		}
		if observed != "" {
			return []nmapScriptObservation{{
				rule: "weak-rdp-encryption", title: "RDP accepts weak encryption",
				observed: observed, impact: "Weak RDP encryption may not provide adequate confidentiality for remote sessions.",
				severity: "medium", remediation: "Disable weak RDP encryption options and require a strong security layer and encryption level.",
			}}
		}
	}
	return nil
}

func weakSSHAlgorithms(output string) []string {
	known := map[string]struct{}{
		"arcfour": {}, "arcfour128": {}, "arcfour256": {}, "blowfish-cbc": {}, "cast128-cbc": {},
		"diffie-hellman-group1-sha1": {}, "3des-cbc": {}, "hmac-md5": {}, "hmac-md5-96": {}, "ssh-dss": {}, "ssh-rsa": {},
	}
	matched := make(map[string]struct{})
	for _, field := range strings.Fields(strings.ToLower(output)) {
		algorithm := strings.Trim(field, "[](){}:;,.")
		if _, ok := known[algorithm]; ok {
			matched[algorithm] = struct{}{}
		}
	}
	result := make([]string, 0, len(matched))
	for algorithm := range matched {
		result = append(result, algorithm)
	}
	sort.Strings(result)
	return result
}

func graphRelation(from, to string, relationType report.RelationType, evidenceID string, confidence float64) report.Relation {
	id := stableID("relation", fmt.Sprintf("%s|%s|%s", from, relationType, to))
	return report.Relation{ID: id, FromID: from, ToID: to, Type: relationType, Source: "nmap", Confidence: confidence, EvidenceIDs: []string{evidenceID}}
}

func stableID(prefix, value string) string {
	digest := sha256.Sum256([]byte(value))
	return prefix + "-" + hex.EncodeToString(digest[:10])
}
