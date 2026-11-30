package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"penta/internal/autodetect"
	"penta/internal/profiles"
	"penta/internal/proxyvpn"
	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/target"
	toolmanager "penta/internal/tools"
	builtinprofiles "penta/profiles"
)

type Detector interface {
	Detect(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error)
}

type DNSResolver interface {
	autodetect.Resolver
}

type LocalInventory interface {
	Collect(context.Context) (LocalSnapshot, error)
}

type ToolStatusProvider interface {
	StatusForIDs(context.Context, []string) ([]toolmanager.ToolStatus, error)
}

type LocalSnapshot struct {
	OS           map[string]string `json:"os,omitempty"`
	Kernel       string            `json:"kernel,omitempty"`
	Architecture string            `json:"architecture,omitempty"`
	Interfaces   []LocalInterface  `json:"interfaces,omitempty"`
	Listeners    []LocalListener   `json:"listeners,omitempty"`
	Limitations  []string          `json:"limitations,omitempty"`
}

type LocalInterface struct {
	Name      string   `json:"name"`
	Addresses []string `json:"addresses,omitempty"`
}

type LocalListener struct {
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
}

type Runner struct {
	Detector   Detector
	Resolver   DNSResolver
	DNSPacer   autodetect.Pacer
	Postgres   PostgresProbe
	Local      LocalInventory
	ToolStatus ToolStatusProvider
	Profiles   *profiles.Registry
	Now        func() time.Time
}

func NewRunner() Runner {
	return Runner{Detector: autodetect.NewEngine(), Resolver: net.DefaultResolver}
}

// Run collects one supported profile for one normalized target. It returns a
// report containing observations only; this baseline does not create findings.
func (r Runner) Run(ctx context.Context, profileID string, endpoint target.Target, authorized scope.Scope, localMode bool) (report.Report, error) {
	registry := r.Profiles
	if registry == nil {
		var err error
		registry, err = profiles.LoadFS(builtinprofiles.Builtins)
		if err != nil {
			return report.Report{}, fmt.Errorf("load profile registry: %w", err)
		}
	}
	profile, ok := registry.Get(profileID)
	if !ok {
		return report.Report{}, fmt.Errorf("unknown profile %q", profileID)
	}
	if profile.Status != profiles.StatusImplemented {
		return report.Report{}, fmt.Errorf("profile %q is not implemented", profileID)
	}
	if err := authorized.Validate(); err != nil {
		return report.Report{}, fmt.Errorf("invalid scope: %w", err)
	}
	if !authorized.Engagement.Authorized {
		return report.Report{}, fmt.Errorf("scope engagement is not marked authorized")
	}

	if profileID == "proxy-vpn" && localMode {
		if endpoint.Kind != target.KindLocal {
			return report.Report{}, fmt.Errorf("profile %q local mode requires target local", profileID)
		}
		if err := authorized.Authorize(scope.Request{Host: "127.0.0.1", Action: scope.ActionConfigRead, Category: "local_inventory", Method: "LOCAL_READ", HostsRequested: 1}); err != nil {
			return report.Report{}, fmt.Errorf("authorize local inventory: %w", err)
		}
		if r.Local == nil {
			return report.Report{}, fmt.Errorf("local inventory collector is unavailable")
		}
		if r.ToolStatus == nil {
			return report.Report{}, fmt.Errorf("selected tool status provider is unavailable")
		}
		snapshot, err := r.Local.Collect(ctx)
		if err != nil {
			return report.Report{}, fmt.Errorf("collect local inventory: %w", err)
		}
		statuses, err := r.ToolStatus.StatusForIDs(ctx, proxyvpn.CoreToolIDs())
		if err != nil {
			return report.Report{}, fmt.Errorf("check selected proxy/VPN core versions: %w", err)
		}
		return r.proxyVPNLocalReport(profile, snapshot, statuses, authorized), nil
	}
	if isLocalProfile(profileID) {
		if !localMode || endpoint.Kind != target.KindLocal {
			return report.Report{}, fmt.Errorf("profile %q requires --local and target local", profileID)
		}
		if err := authorized.Authorize(scope.Request{Host: "127.0.0.1", Action: scope.ActionConfigRead, Category: "local_inventory", Method: "LOCAL_READ", HostsRequested: 1}); err != nil {
			return report.Report{}, fmt.Errorf("authorize local inventory: %w", err)
		}
		if r.Local == nil {
			return report.Report{}, fmt.Errorf("local inventory collector is unavailable")
		}
		snapshot, err := r.Local.Collect(ctx)
		if err != nil {
			return report.Report{}, fmt.Errorf("collect local inventory: %w", err)
		}
		return r.localReport(profile, snapshot, authorized), nil
	}
	if localMode || endpoint.Kind == target.KindLocal {
		return report.Report{}, fmt.Errorf("remote profile %q does not accept --local or a local target", profileID)
	}
	if !endpoint.Networkable() {
		return report.Report{}, fmt.Errorf("profile %q requires exactly one domain or IP target; CIDR expansion is disabled", profileID)
	}

	switch profileID {
	case "https-landing", "web-application", "rest-api":
		return r.runWeb(ctx, profile, endpoint, authorized)
	case "proxy-vpn":
		return r.runProxyVPNRemote(ctx, profile, endpoint, authorized)
	case "dns-server":
		return r.runDNS(ctx, profile, endpoint, authorized)
	case "postgresql":
		return r.runPostgres(ctx, profile, endpoint, authorized)
	default:
		return report.Report{}, fmt.Errorf("profile %q has no runnable profile adapter", profileID)
	}
}

func (r Runner) runProxyVPNRemote(ctx context.Context, profile profiles.Profile, endpoint target.Target, authorized scope.Scope) (report.Report, error) {
	detector := r.Detector
	if detector == nil {
		detector = autodetect.NewEngine()
	}
	result, err := detector.Detect(ctx, []target.Target{endpoint}, authorized)
	if err != nil {
		return report.Report{}, fmt.Errorf("collect scoped Proxy/VPN metadata: %w", err)
	}
	auditReport := r.baseReport(profile, []string{displayTarget(endpoint)}, authorized, "Scoped DNS, TLS, and root HTTP HEAD metadata only; no response body, redirect following, or management-route requests.")
	auditReport.Title = "Proxy & VPN Intelligence Report"
	auditReport.Summary = "Self-reported panel candidates and scoped metadata; no core, service, or vulnerability is inferred from remote headers."
	auditReport.Appendix = append(auditReport.Appendix, result.Limitations...)
	for _, item := range result.Evidence {
		auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
			ID: item.ID, Kind: item.Kind, SourceTool: item.Source,
			Summary: item.Summary, CollectedAt: item.CollectedAt,
		})
	}
	candidates := proxyvpn.ClassifyPanels(result)
	candidateContent, err := json.Marshal(candidates)
	if err != nil {
		return report.Report{}, fmt.Errorf("encode Proxy/VPN panel candidates: %w", err)
	}
	summary := "No supported panel signature was observed in the allowlisted root HTTP response headers. This does not establish that a panel is absent."
	if len(candidates) > 0 {
		summary = fmt.Sprintf("Observed %d low-confidence self-reported panel candidate(s) in allowlisted root HTTP response headers.", len(candidates))
	}
	auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
		ID: "proxyvpn-panel-candidates-1", Kind: "proxyvpn_panel_candidates", SourceTool: "PENTA ProxyVPN Intelligence",
		Summary: summary, Content: string(candidateContent), CollectedAt: result.GeneratedAt,
	})
	for _, observation := range result.Targets {
		auditReport.Assets = append(auditReport.Assets, report.Asset{Type: "endpoint", Name: observation.Target.Host, Address: observation.Target.Host, Description: observation.Status})
	}
	return auditReport, nil
}

func (r Runner) proxyVPNLocalReport(profile profiles.Profile, snapshot LocalSnapshot, statuses []toolmanager.ToolStatus, authorized scope.Scope) report.Report {
	auditReport := r.baseReport(profile, []string{"local"}, authorized, "Allowlisted local OS, interface, and listener metadata plus fixed, bounded version checks for selected Proxy/VPN core binaries.")
	generatedAt := auditReport.GeneratedAt
	auditReport.Title = "Proxy & VPN Intelligence Report"
	auditReport.Summary = "Local binary version status and listener metadata; listener ports alone do not identify a product or vulnerability."
	auditReport.Methodology = append(auditReport.Methodology, "No process arguments, service configurations, user files, credentials, subscriptions, or private keys were read.")
	auditReport.Appendix = append(auditReport.Appendix, snapshot.Limitations...)
	auditReport.Appendix = append(auditReport.Appendix,
		"A detected binary version does not establish that the service is running.",
		"Listener ports are inventory metadata only and are not used to infer VPN or proxy products.",
	)
	localContent, _ := json.Marshal(struct {
		OS           map[string]string `json:"os,omitempty"`
		Kernel       string            `json:"kernel,omitempty"`
		Architecture string            `json:"architecture,omitempty"`
		Interfaces   []LocalInterface  `json:"interfaces,omitempty"`
		Listeners    []LocalListener   `json:"listeners,omitempty"`
	}{snapshot.OS, snapshot.Kernel, snapshot.Architecture, snapshot.Interfaces, snapshot.Listeners})
	auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
		ID: "proxyvpn-local-inventory-1", Kind: "proxyvpn_local_inventory", SourceTool: "PENTA Linux inventory",
		Summary: "Allowlisted local OS, interface, and listener metadata; ports are not product fingerprints.", Content: string(localContent), CollectedAt: generatedAt,
	})

	statusByID := make(map[string]toolmanager.ToolStatus, len(statuses))
	for _, status := range statuses {
		statusByID[status.ToolID] = status
	}
	coreStatuses := make([]proxyvpn.CoreBinaryStatus, 0, len(proxyvpn.CoreToolIDs()))
	for _, id := range proxyvpn.CoreToolIDs() {
		status, ok := statusByID[id]
		if !ok {
			coreStatuses = append(coreStatuses, proxyvpn.CoreBinaryStatus{ToolID: id, Status: "unknown"})
			continue
		}
		coreStatuses = append(coreStatuses, proxyvpn.CoreBinaryStatus{ToolID: id, Status: string(status.Status), Version: status.Version})
	}
	coreContent, _ := json.Marshal(coreStatuses)
	auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
		ID: "proxyvpn-core-status-1", Kind: "proxyvpn_core_status", SourceTool: "PENTA Tool Manager",
		Summary: "Status and bounded version strings for the six selected Proxy/VPN core tool IDs; executable paths and tool output are omitted.",
		Content: string(coreContent), CollectedAt: generatedAt,
	})
	auditReport.Assets = append(auditReport.Assets, report.Asset{Type: "host", Name: "local", Description: "read-only Proxy/VPN metadata inventory"})
	return auditReport
}

func (r Runner) runWeb(ctx context.Context, profile profiles.Profile, endpoint target.Target, authorized scope.Scope) (report.Report, error) {
	detector := r.Detector
	if detector == nil {
		detector = autodetect.NewEngine()
	}
	result, err := detector.Detect(ctx, []target.Target{endpoint}, authorized)
	if err != nil {
		return report.Report{}, fmt.Errorf("collect scoped web metadata: %w", err)
	}
	auditReport := r.baseReport(profile, []string{displayTarget(endpoint)}, authorized, "Scoped DNS, TLS certificate, and HTTP HEAD metadata; no body or redirect following.")
	auditReport.Appendix = append(auditReport.Appendix, result.Limitations...)
	for _, item := range result.Evidence {
		auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
			ID: item.ID, Kind: item.Kind, SourceTool: item.Source,
			Summary: item.Summary, CollectedAt: item.CollectedAt,
		})
	}
	for _, observation := range result.Targets {
		content, marshalErr := json.Marshal(observation)
		if marshalErr != nil {
			return report.Report{}, fmt.Errorf("encode web observations: %w", marshalErr)
		}
		auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
			ID: "profile-observation-1", Kind: "profile_observation", SourceTool: "PENTA Auto-Detect",
			Summary: "Scoped profile observations and per-check status.", Content: string(content), CollectedAt: result.GeneratedAt,
		})
		auditReport.Assets = append(auditReport.Assets, report.Asset{Type: "endpoint", Name: observation.Target.Host, Address: observation.Target.Host, Description: observation.Status})
	}
	return auditReport, nil
}

func (r Runner) runDNS(ctx context.Context, profile profiles.Profile, endpoint target.Target, authorized scope.Scope) (report.Report, error) {
	if endpoint.Kind != target.KindDomain {
		return report.Report{}, fmt.Errorf("DNS Server profile requires a domain target")
	}
	resolver := r.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	pacer := r.DNSPacer
	if pacer == nil {
		pacer = &autodetect.IntervalPacer{Interval: time.Second}
	}
	collector := autodetect.DNSCollector{
		Resolver: resolver, Authorizer: authorized,
		Pacer: pacer, Now: r.Now,
	}
	observation := collector.Collect(ctx, endpoint.Host)
	auditReport := r.baseReport(profile, []string{displayTarget(endpoint)}, authorized, "Scoped DNS A, AAAA, CNAME, NS, and MX metadata; no address expansion or service probes.")
	content, err := json.Marshal(observation)
	if err != nil {
		return report.Report{}, fmt.Errorf("encode DNS observation: %w", err)
	}
	auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
		ID: "dns-observation-1", Kind: "dns_observation", SourceTool: "PENTA DNS collector",
		Summary: "DNS record observations with per-query status.", Content: string(content), CollectedAt: observation.CollectedAt,
	})
	auditReport.Assets = append(auditReport.Assets, report.Asset{Type: "domain", Name: endpoint.Host, Address: endpoint.Host, Description: string(observation.Status)})
	return auditReport, nil
}

func (r Runner) runPostgres(ctx context.Context, profile profiles.Profile, endpoint target.Target, authorized scope.Scope) (report.Report, error) {
	var dnsEvidence report.Evidence
	if endpoint.Kind == target.KindDomain {
		resolver := r.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		pacer := r.DNSPacer
		if pacer == nil {
			pacer = &autodetect.IntervalPacer{Interval: time.Second}
		}
		observation := (autodetect.DNSCollector{Resolver: resolver, Authorizer: authorized, Pacer: pacer, Now: r.Now}).Collect(ctx, endpoint.Host)
		content, marshalErr := json.Marshal(observation)
		if marshalErr != nil {
			return report.Report{}, fmt.Errorf("encode PostgreSQL target DNS observation: %w", marshalErr)
		}
		dnsEvidence = report.Evidence{
			ID: "postgres-dns-observation-1", Kind: "dns_observation", SourceTool: "PENTA DNS collector",
			Summary: "Scoped DNS record observations for the PostgreSQL target.", Content: string(content), CollectedAt: observation.CollectedAt,
		}
	}
	probe := r.Postgres
	if probe.Resolver == nil && probe.Dialer == nil && probe.Timeout == 0 && probe.Now == nil {
		probe.Resolver = net.DefaultResolver
	}
	observations, err := probe.Check(ctx, endpoint, authorized)
	if err != nil {
		return report.Report{}, err
	}
	auditReport := r.baseReport(profile, []string{displayTarget(endpoint)}, authorized, "One scoped PostgreSQL SSLRequest per approved endpoint; no startup packet, authentication, SQL, or follow-up data.")
	if dnsEvidence.ID != "" {
		auditReport.Evidence = append(auditReport.Evidence, dnsEvidence)
	}
	for i, observation := range observations {
		auditReport.Appendix = append(auditReport.Appendix, observation.Limitations...)
		content, marshalErr := json.Marshal(observation)
		if marshalErr != nil {
			return report.Report{}, fmt.Errorf("encode PostgreSQL observation: %w", marshalErr)
		}
		auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
			ID: fmt.Sprintf("postgres-capability-%d", i+1), Kind: "postgres_ssl_capability",
			SourceTool: "PENTA PostgreSQL SSLRequest", Summary: "Observed PostgreSQL TLS negotiation capability.",
			Content: string(content), CollectedAt: observation.Collected,
		})
		auditReport.Assets = append(auditReport.Assets, report.Asset{
			Type: "service", Name: "PostgreSQL endpoint", Address: observation.Address,
			Services: []report.Service{{Port: observation.Port, Protocol: "tcp", Name: "postgresql"}},
		})
	}
	return auditReport, nil
}

func (r Runner) localReport(profile profiles.Profile, snapshot LocalSnapshot, authorized scope.Scope) report.Report {
	content, _ := json.Marshal(snapshot)
	auditReport := r.baseReport(profile, []string{"local"}, authorized, "Allowlisted local read-only OS, kernel, interface, and listener metadata.")
	auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
		ID: "local-inventory-1", Kind: "local_inventory", SourceTool: "PENTA Linux inventory",
		Summary: "Allowlisted local infrastructure metadata.", Content: string(content), CollectedAt: r.now().UTC(),
	})
	auditReport.Appendix = append(auditReport.Appendix, snapshot.Limitations...)
	auditReport.Assets = append(auditReport.Assets, report.Asset{Type: "host", Name: "local", Description: "local read-only inventory"})
	if profile.ID == "vpn" || profile.ID == "proxy-infrastructure" {
		ports := localIndicatorPorts(profile.ID, snapshot.Listeners)
		if len(ports) == 0 {
			auditReport.Appendix = append(auditReport.Appendix, "No configured low-confidence listener port indicators were observed.")
		} else {
			auditReport.Appendix = append(auditReport.Appendix, "Common listener ports are low-confidence indicators only and do not identify a VPN or proxy product.")
			for _, port := range ports {
				auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
					ID: fmt.Sprintf("local-port-indicator-%d", port), Kind: "low_confidence_port_indicator",
					SourceTool: "PENTA local listener inventory", Summary: fmt.Sprintf("Potential %s-related listener port %d; low confidence.", strings.TrimSuffix(profile.ID, "-infrastructure"), port),
					CollectedAt: r.now().UTC(),
				})
			}
		}
	}
	return auditReport
}

func (r Runner) baseReport(profile profiles.Profile, targets []string, authorized scope.Scope, methodology string) report.Report {
	generatedAt := r.now().UTC()
	return report.Report{
		ID:    fmt.Sprintf("penta-%s-%s", profile.ID, generatedAt.Format("20060102T150405.000000000Z")),
		Title: profile.Name + " profile report", Summary: "Evidence-backed read-only observations; no vulnerability findings are inferred from metadata.",
		GeneratedAt: generatedAt, Scope: report.AuditScope{Engagement: authorized.Engagement.Name, Targets: targets, Exclusions: scopeExclusions(authorized)},
		Methodology: []string{methodology}, Appendix: []string{profile.Description},
		Assets: []report.Asset{}, Evidence: []report.Evidence{}, Findings: []report.Finding{},
	}
}

func (r Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func isLocalProfile(id string) bool {
	switch id {
	case "linux-vps", "internal-network", "vpn", "proxy-infrastructure":
		return true
	default:
		return false
	}
}

func displayTarget(endpoint target.Target) string {
	host := endpoint.Host
	if endpoint.Port > 0 {
		host = net.JoinHostPort(endpoint.Host, fmt.Sprint(endpoint.Port))
	}
	if endpoint.Scheme != "" {
		return endpoint.Scheme + "://" + host
	}
	return host
}

func scopeExclusions(authorized scope.Scope) []string {
	values := make([]string, 0, len(authorized.Exclusions.Domains)+len(authorized.Exclusions.IPs)+len(authorized.Exclusions.CIDRs)+len(authorized.Exclusions.Ports))
	for _, value := range authorized.Exclusions.Domains {
		values = append(values, "domain:"+value)
	}
	for _, value := range authorized.Exclusions.IPs {
		values = append(values, "ip:"+value)
	}
	for _, value := range authorized.Exclusions.CIDRs {
		values = append(values, "cidr:"+value)
	}
	for _, value := range authorized.Exclusions.Ports {
		values = append(values, fmt.Sprintf("port:%d", value))
	}
	sort.Strings(values)
	return values
}
