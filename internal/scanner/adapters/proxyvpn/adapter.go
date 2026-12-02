package proxyvpn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"penta/internal/autodetect"
	panelcatalog "penta/internal/proxyvpn"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	panelModuleID = "panel-fingerprint"
	panelCategory = "http"
	panelMethod   = "HEAD"
	panelSource   = "PENTAGRA Proxy/VPN panel fingerprint"
	maxPanelIPs   = 4
)

type Detector interface {
	Detect(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error)
}

// PanelAdapter runs the scoped metadata detector and retains only the HTTP
// evidence needed to explain low-confidence management-panel candidates.
type PanelAdapter struct {
	Detector Detector
	Now      func() time.Time
}

func (adapter PanelAdapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "Proxy/VPN panel fingerprinting was cancelled before execution"}
	}
	endpoint, port, status, reason := validatePanelTask(task)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	detector := adapter.Detector
	if detector == nil {
		detector = autodetect.NewEngine()
	}
	var scopedDNS *scopedResolver
	detector = configureScopedDetector(detector, task, endpoint, port, adapter.Now, &scopedDNS)
	runCtx := ctx
	if task.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, task.Timeout)
		defer cancel()
	}
	detection, err := detector.Detect(runCtx, []target.Target{endpoint}, task.AuthorizedScope)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "Proxy/VPN panel fingerprinting was cancelled"}
		}
		if errors.Is(err, context.DeadlineExceeded) || runCtx.Err() == context.DeadlineExceeded {
			return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "Proxy/VPN panel fingerprinting exceeded the task timeout"}
		}
		var denied *scope.DeniedError
		if errors.As(err, &denied) {
			return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "Proxy/VPN panel fingerprinting was denied by the authorized scope"}
		}
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "scoped Proxy/VPN panel metadata collection could not be completed"}
	}
	scopeOmitted, budgetOmitted, allowedAddresses := 0, 0, 0
	if scopedDNS != nil {
		scopeOmitted, budgetOmitted, allowedAddresses = scopedDNS.omissions()
		if scopeOmitted > 0 && allowedAddresses == 0 {
			return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "DNS answers did not include an address permitted by the authorized panel audit scope"}
		}
	}
	targetResult, ok := matchingTargetResult(detection, endpoint)
	if !ok {
		return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "metadata detector returned no result for the planned panel target"}
	}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	evidenceMap := make(map[string]string, len(detection.Evidence))
	responseByStatus := make(map[int][]string)
	for _, sourceEvidence := range detection.Evidence {
		if sourceEvidence.Target != endpoint.Host || sourceEvidence.ID == "" {
			continue
		}
		if sourceEvidence.Kind != "http_response" && sourceEvidence.Kind != "http_header" {
			continue
		}
		content := security.Redact(sourceEvidence.Summary)
		evidenceID := panelEvidenceID(task, sourceEvidence.ID)
		summary := security.Redact(sourceEvidence.Summary)
		result.Evidence = append(result.Evidence, report.Evidence{
			ID: evidenceID, Kind: sourceEvidence.Kind, SourceTool: panelSource,
			Summary: summary, Content: content, CollectedAt: sourceEvidence.CollectedAt.UTC(), SHA256: contentDigest(content),
		})
		evidenceMap[sourceEvidence.ID] = evidenceID
		if sourceEvidence.Kind == "http_response" {
			for _, observation := range targetResult.HTTP {
				if observation.Status == autodetect.ProbeStatusComplete && observation.Target == endpoint.Host && observation.Port == port && observation.Method == "HEAD" {
					if strings.Contains(sourceEvidence.Summary, fmt.Sprintf("status code %d", observation.StatusCode)) {
						responseByStatus[observation.StatusCode] = append(responseByStatus[observation.StatusCode], evidenceID)
					}
				}
			}
		}
	}
	for _, observation := range targetResult.HTTP {
		if observation.Target != endpoint.Host || observation.Port != port || observation.Method != "HEAD" {
			continue
		}
		if observation.Status != autodetect.ProbeStatusComplete {
			result.Status = report.ExecutionPartial
			probeReason := "probe unavailable"
			if observation.Status == autodetect.ProbeStatusDenied {
				probeReason = "probe denied by scope"
			}
			content := marshalSafe(map[string]any{
				"target": endpoint.Host, "scheme": observation.Scheme, "port": observation.Port,
				"method": observation.Method, "status": observation.Status, "reason": probeReason,
			})
			evidenceID := stableID("proxyvpn-http-status", task.ID, observation.Scheme, strconv.Itoa(observation.Port), observation.Address, string(observation.Status))
			result.Evidence = append(result.Evidence, report.Evidence{
				ID: evidenceID, Kind: "http_probe_status", SourceTool: panelSource,
				Summary: "Scoped HTTP HEAD metadata probe did not complete.", Content: content,
				CollectedAt: observation.CollectedAt.UTC(), SHA256: contentDigest(content),
			})
			continue
		}
		responseIDs := responseByStatus[observation.StatusCode]
		var responseID string
		if len(responseIDs) > 0 {
			responseID = responseIDs[0]
		}
		if responseID == "" {
			content := marshalSafe(map[string]any{
				"target": endpoint.Host, "scheme": observation.Scheme, "port": observation.Port,
				"method": observation.Method, "status_code": observation.StatusCode, "body_read": false,
			})
			responseID = stableID("proxyvpn-http-response", task.ID, observation.Scheme, strconv.Itoa(observation.Port), observation.Address, strconv.Itoa(observation.StatusCode))
			result.Evidence = append(result.Evidence, report.Evidence{
				ID: responseID, Kind: "http_response", SourceTool: panelSource,
				Summary: "HTTP HEAD response metadata was collected; response body was not read.", Content: content,
				CollectedAt: observation.CollectedAt.UTC(), SHA256: contentDigest(content),
			})
		}
		if responseID != "" {
			hostID := panelHostID(endpoint)
			serviceID := stableID("proxyvpn-http-service", endpoint.Host, strconv.Itoa(port), "tcp")
			service := report.Service{
				ID: serviceID, Port: port, Protocol: "tcp", State: "open", Name: observation.Scheme + "-http",
				Source: panelSource, EvidenceIDs: []string{responseID},
			}
			appendPanelService(&result, hostID, endpoint, service, responseID)
		}
	}
	candidates := panelcatalog.ClassifyPanels(detection)
	for _, candidate := range candidates {
		if candidate.Target != endpoint.Host || candidate.ProductID == "" {
			continue
		}
		candidateEvidence := mapEvidenceIDs(candidate.EvidenceIDs, evidenceMap)
		if len(candidateEvidence) == 0 {
			continue
		}
		interpretation := "HTTP response header claims " + security.Redact(candidate.ProductName)
		for index := range result.Evidence {
			for _, evidenceID := range candidateEvidence {
				if result.Evidence[index].ID != evidenceID || result.Evidence[index].Kind != "http_header" {
					continue
				}
				result.Evidence[index].CollectorID = panelSource
				result.Evidence[index].SourceType = report.EvidenceSourceSelfReported
				result.Evidence[index].ObservationType = "http_header"
				result.Evidence[index].ObservedValue = security.Redact(candidate.ProductName)
				result.Evidence[index].Interpretation = interpretation
				result.Evidence[index].ConfidenceClass = candidate.ConfidenceClass
				result.Evidence[index].ConfidenceRationale = candidate.ConfidenceRationale
				result.Evidence[index].VerificationStatus = candidate.VerificationStatus
			}
		}
		candidateID := stableID("proxyvpn-panel-candidate", candidate.Target, candidate.ProductID)
		limitations := make([]string, len(candidate.Limitations))
		for index, limitation := range candidate.Limitations {
			limitations[index] = security.Redact(limitation)
		}
		result.Assets = append(result.Assets, report.Asset{
			ID: candidateID, Type: "management_panel_candidate", Name: security.Redact(candidate.ProductName),
			Description: "Low-confidence candidate based on a self-reported HTTP response header.",
			Source:      panelSource, ConfidenceClass: candidate.ConfidenceClass,
			ConfidenceRationale: candidate.ConfidenceRationale, VerificationStatus: candidate.VerificationStatus,
			EvidenceIDs: candidateEvidence,
			Metadata:    security.RedactMap(map[string]any{"product_id": candidate.ProductID, "method": candidate.Method, "limitations": limitations}),
		})
		serviceID := stableID("proxyvpn-http-service", endpoint.Host, strconv.Itoa(port), "tcp")
		appendPanelRelation(&result, report.Relation{
			ID:     stableID("proxyvpn-relation", serviceID, candidateID, string(report.RelationRuns), strings.Join(candidateEvidence, ",")),
			FromID: serviceID, ToID: candidateID, Type: report.RelationRuns, Source: panelSource,
			ConfidenceClass: candidate.ConfidenceClass, ConfidenceRationale: candidate.ConfidenceRationale,
			VerificationStatus: candidate.VerificationStatus, EvidenceIDs: candidateEvidence,
		})
	}
	complete := 0
	for _, observation := range targetResult.HTTP {
		if observation.Target == endpoint.Host && observation.Port == port && observation.Method == "HEAD" && observation.Status == autodetect.ProbeStatusComplete {
			complete++
		}
	}
	if scopeOmitted > 0 || budgetOmitted > 0 {
		result.Status = report.ExecutionPartial
		parts := make([]string, 0, 2)
		if scopeOmitted > 0 {
			parts = append(parts, fmt.Sprintf("%d DNS-resolved address(es) were outside scope and were not probed", scopeOmitted))
		}
		if budgetOmitted > 0 {
			parts = append(parts, fmt.Sprintf("%d in-scope DNS-resolved address(es) were omitted by max_hosts or max_resolved_addresses", budgetOmitted))
		}
		result.Reason = strings.Join(parts, "; ")
	}
	if complete == 0 {
		if targetResult.Status == "denied" {
			result.Status = report.ExecutionDeniedScope
			result.Reason = "all panel metadata probes were denied by the authorized scope"
			return result
		}
		result.Status = report.ExecutionPartial
		noResponseReason := "no scoped HTTP HEAD metadata probe completed; review the recorded probe status evidence"
		if result.Reason != "" {
			result.Reason += "; " + noResponseReason
		} else {
			result.Reason = noResponseReason
		}
	} else if result.Status == report.ExecutionPartial {
		if result.Reason == "" {
			result.Reason = "one or more scoped HTTP HEAD metadata probes were unavailable or denied; completed observations were retained"
		}
	}
	return result
}

func validatePanelTask(task scanner.Task) (target.Target, int, report.ExecutionStatus, string) {
	if task.ModuleID != panelModuleID || task.Action != scope.ActionActive || task.Category != panelCategory || task.Method != panelMethod || (task.Target.Kind != target.KindDomain && task.Target.Kind != target.KindAddress) {
		return target.Target{}, 0, report.ExecutionDeniedScope, "panel fingerprinting requires one planned scoped HTTP HEAD action"
	}
	port := task.Port
	if port == 0 {
		port = task.Target.EffectivePort()
	}
	if port < 1 || port > 65535 || task.Rate < 1 || task.Concurrency < 1 || task.HostsRequested < 1 {
		return target.Target{}, 0, report.ExecutionFailedStart, "panel fingerprinting task limits or port are invalid"
	}
	if err := task.AuthorizedScope.Authorize(scope.Request{
		Host: task.Target.Host, Port: port, Action: scope.ActionActive, Category: panelCategory, Method: panelMethod,
		Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: task.HostsRequested,
	}); err != nil {
		return target.Target{}, 0, report.ExecutionDeniedScope, "panel fingerprinting target or port is outside the authorized scope"
	}
	endpoint := task.Target
	endpoint.Port = port
	return endpoint, port, "", ""
}

func matchingTargetResult(detection autodetect.DetectionResult, endpoint target.Target) (autodetect.TargetDetection, bool) {
	for _, result := range detection.Targets {
		if result.Target.Host == endpoint.Host && result.Target.Kind == endpoint.Kind {
			return result, true
		}
	}
	return autodetect.TargetDetection{}, false
}

func panelAddressLimit(task scanner.Task) int {
	limit := task.MaxResolvedAddresses
	if limit <= 0 {
		limit = task.AuthorizedScope.Policy.MaxHosts - task.HostsRequested + 1
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxPanelIPs {
		limit = maxPanelIPs
	}
	return limit
}

func configureScopedDetector(detector Detector, task scanner.Task, endpoint target.Target, port int, now func() time.Time, output **scopedResolver) Detector {
	configure := func(engine *autodetect.Engine) {
		resolver := engine.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		filtered := &scopedResolver{
			Resolver: resolver, Task: task, Endpoint: endpoint, Port: port, MaxAddresses: panelAddressLimit(task),
			Seen: make(map[netip.Addr]struct{}),
		}
		engine.Resolver = filtered
		engine.MaxAddresses = panelAddressLimit(task)
		if engine.Interval <= 0 {
			engine.Interval = time.Second / time.Duration(task.Rate)
			if engine.Interval < time.Millisecond {
				engine.Interval = time.Millisecond
			}
		}
		if task.Timeout > 0 && (engine.Prober.Timeout <= 0 || engine.Prober.Timeout > task.Timeout) {
			engine.Prober.Timeout = task.Timeout
		}
		if now != nil {
			engine.Now = now
			engine.Prober.Now = now
		}
		*output = filtered
	}
	switch engine := detector.(type) {
	case autodetect.Engine:
		configure(&engine)
		return engine
	case *autodetect.Engine:
		if engine == nil {
			defaultEngine := autodetect.NewEngine()
			configure(&defaultEngine)
			return defaultEngine
		}
		configure(engine)
		return engine
	default:
		return detector
	}
}

type scopedResolver struct {
	Resolver     autodetect.Resolver
	Task         scanner.Task
	Endpoint     target.Target
	Port         int
	MaxAddresses int

	mu            sync.Mutex
	Seen          map[netip.Addr]struct{}
	ScopeOmitted  int
	BudgetOmitted int
}

func (resolver *scopedResolver) LookupIP(ctx context.Context, network, host string) ([]net.IP, error) {
	if resolver.Resolver == nil || host != resolver.Endpoint.Host {
		return nil, nil
	}
	answers, err := resolver.Resolver.LookupIP(ctx, network, host)
	if err != nil {
		return nil, err
	}
	addresses := make([]netip.Addr, 0, len(answers))
	for _, answer := range answers {
		address, ok := netip.AddrFromSlice(answer)
		if ok && address.IsValid() && !address.IsUnspecified() && !address.IsMulticast() {
			addresses = append(addresses, address.Unmap())
		}
	}
	sort.Slice(addresses, func(i, j int) bool { return addresses[i].Less(addresses[j]) })
	result := make([]net.IP, 0, len(addresses))
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	for _, address := range addresses {
		if _, exists := resolver.Seen[address]; exists {
			continue
		}
		if err := resolver.Task.AuthorizedScope.Authorize(scope.Request{
			Host: address.String(), Port: resolver.Port, Action: scope.ActionActive, Category: panelCategory,
			Method: panelMethod, Rate: resolver.Task.Rate, Concurrency: resolver.Task.Concurrency,
			HostsRequested: resolver.Task.HostsRequested + len(resolver.Seen),
		}); err != nil {
			resolver.ScopeOmitted++
			continue
		}
		if len(resolver.Seen) >= resolver.MaxAddresses {
			resolver.BudgetOmitted++
			continue
		}
		resolver.Seen[address] = struct{}{}
		result = append(result, net.IP(address.AsSlice()))
	}
	return result, nil
}

func (resolver *scopedResolver) omissions() (scopeOmitted, budgetOmitted, allowedAddresses int) {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	return resolver.ScopeOmitted, resolver.BudgetOmitted, len(resolver.Seen)
}

func (resolver *scopedResolver) LookupCNAME(ctx context.Context, host string) (string, error) {
	return resolver.Resolver.LookupCNAME(ctx, host)
}

func (resolver *scopedResolver) LookupNS(ctx context.Context, host string) ([]*net.NS, error) {
	return resolver.Resolver.LookupNS(ctx, host)
}

func (resolver *scopedResolver) LookupMX(ctx context.Context, host string) ([]*net.MX, error) {
	return resolver.Resolver.LookupMX(ctx, host)
}

func panelHostID(endpoint target.Target) string {
	kind := "host"
	if endpoint.Kind == target.KindDomain {
		kind = "domain"
	}
	return stableID("proxyvpn-panel-host", kind, endpoint.Host)
}

func appendPanelService(result *scanner.ModuleResult, hostID string, endpoint target.Target, service report.Service, evidenceID string) {
	assetType := "host"
	if endpoint.Kind == target.KindDomain {
		assetType = "domain"
	}
	assetIndex := -1
	for index := range result.Assets {
		if result.Assets[index].ID == hostID {
			assetIndex = index
			break
		}
	}
	if assetIndex == -1 {
		result.Assets = append(result.Assets, report.Asset{
			ID: hostID, Type: assetType, Name: endpoint.Host, Address: endpoint.Host,
			Source: panelSource,
		})
		assetIndex = len(result.Assets) - 1
	}
	asset := &result.Assets[assetIndex]
	asset.EvidenceIDs = uniqueIDs(append(asset.EvidenceIDs, evidenceID))
	serviceFound := false
	for index := range asset.Services {
		if asset.Services[index].ID == service.ID {
			asset.Services[index].EvidenceIDs = uniqueIDs(append(asset.Services[index].EvidenceIDs, service.EvidenceIDs...))
			serviceFound = true
			break
		}
	}
	if !serviceFound {
		asset.Services = append(asset.Services, service)
	}
	appendPanelRelation(result, report.Relation{
		ID:     stableID("proxyvpn-relation", hostID, service.ID, string(report.RelationExposes), evidenceID),
		FromID: hostID, ToID: service.ID, Type: report.RelationExposes, Source: panelSource, EvidenceIDs: []string{evidenceID},
	})
}

func appendPanelRelation(result *scanner.ModuleResult, relation report.Relation) {
	for _, existing := range result.Relations {
		if existing.ID == relation.ID {
			return
		}
	}
	result.Relations = append(result.Relations, relation)
}

func panelEvidenceID(task scanner.Task, sourceID string) string {
	return stableID("proxyvpn-evidence", task.ID, sourceID)
}

func mapEvidenceIDs(sourceIDs []string, mapping map[string]string) []string {
	var result []string
	for _, sourceID := range sourceIDs {
		if id := mapping[sourceID]; id != "" {
			result = append(result, id)
		}
	}
	return uniqueIDs(result)
}

func marshalSafe(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	var decoded any
	if json.Unmarshal(encoded, &decoded) == nil {
		switch object := decoded.(type) {
		case map[string]any:
			decoded = security.RedactMap(object)
		case []any:
			decoded = security.RedactMap(map[string]any{"values": object})["values"]
		}
		if safe, marshalErr := json.Marshal(decoded); marshalErr == nil {
			return string(safe)
		}
	}
	return security.Redact(string(encoded))
}

func stableID(prefix string, parts ...string) string {
	joined := prefix + "\x00" + strings.Join(parts, "\x00")
	digest := sha256.Sum256([]byte(joined))
	return prefix + "-" + hex.EncodeToString(digest[:8])
}

func contentDigest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func uniqueIDs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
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

var _ scanner.Adapter = PanelAdapter{}
