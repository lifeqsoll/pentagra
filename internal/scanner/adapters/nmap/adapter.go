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
	args = append(args,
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

func graphRelation(from, to string, relationType report.RelationType, evidenceID string, confidence float64) report.Relation {
	id := stableID("relation", fmt.Sprintf("%s|%s|%s", from, relationType, to))
	return report.Relation{ID: id, FromID: from, ToID: to, Type: relationType, Source: "nmap", Confidence: confidence, EvidenceIDs: []string{evidenceID}}
}

func stableID(prefix, value string) string {
	digest := sha256.Sum256([]byte(value))
	return prefix + "-" + hex.EncodeToString(digest[:10])
}
