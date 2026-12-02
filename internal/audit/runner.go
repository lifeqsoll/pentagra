package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/autodetect"
	"penta/internal/profiles"
	"penta/internal/proxyvpn"
	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/security"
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
	OS                  map[string]string         `json:"os,omitempty"`
	Kernel              string                    `json:"kernel,omitempty"`
	Architecture        string                    `json:"architecture,omitempty"`
	Interfaces          []LocalInterface          `json:"interfaces,omitempty"`
	Routes              []LocalRoute              `json:"routes,omitempty"`
	Listeners           []LocalListener           `json:"listeners,omitempty"`
	Processes           []LocalProcess            `json:"processes,omitempty"`
	Services            []LocalService            `json:"services,omitempty"`
	Firewalls           []FirewallState           `json:"firewalls,omitempty"`
	Containers          []LocalContainer          `json:"containers,omitempty"`
	Kubernetes          bool                      `json:"kubernetes_present,omitempty"`
	Configs             []LocalConfig             `json:"configs,omitempty"`
	Postgres            []LocalPostgresCheck      `json:"postgres_checks,omitempty"`
	KubernetesWorkloads []LocalKubernetesWorkload `json:"kubernetes_workloads,omitempty"`
	Sources             []LocalSourceStatus       `json:"source_statuses,omitempty"`
	Limitations         []string                  `json:"limitations,omitempty"`
}

type LocalSourceStatus struct {
	Source string `json:"source"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type LocalInterface struct {
	Name      string   `json:"name"`
	Addresses []string `json:"addresses,omitempty"`
}

type LocalRoute struct {
	Family       string `json:"family"`
	Destination  string `json:"destination"`
	SourcePrefix string `json:"source_prefix,omitempty"`
	Gateway      string `json:"gateway,omitempty"`
	Interface    string `json:"interface"`
	Metric       uint32 `json:"metric"`
}

type LocalListener struct {
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
}

type LocalProcess struct {
	PID       int      `json:"pid"`
	Name      string   `json:"name"`
	Binary    string   `json:"binary,omitempty"`
	Arguments []string `json:"arguments,omitempty"`
}

type LocalService struct {
	Name        string `json:"name"`
	Load        string `json:"load,omitempty"`
	Active      string `json:"active,omitempty"`
	State       string `json:"state,omitempty"`
	Description string `json:"description,omitempty"`
}

type FirewallState struct {
	Source  string `json:"source"`
	Active  bool   `json:"active"`
	Rules   int    `json:"rules,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type LocalContainer struct {
	Runtime                   string                `json:"runtime"`
	ID                        string                `json:"id"`
	Name                      string                `json:"name,omitempty"`
	Image                     string                `json:"image,omitempty"`
	State                     string                `json:"state,omitempty"`
	Ports                     string                `json:"ports,omitempty"`
	Inspected                 bool                  `json:"inspected"`
	Privileged                bool                  `json:"privileged,omitempty"`
	HostPID                   bool                  `json:"host_pid,omitempty"`
	HostNetwork               bool                  `json:"host_network,omitempty"`
	RunsAsRoot                bool                  `json:"runs_as_root,omitempty"`
	WritableRootFS            *bool                 `json:"writable_rootfs,omitempty"`
	UnconfinedSecurityProfile bool                  `json:"unconfined_security_profile,omitempty"`
	DangerousCapabilities     []string              `json:"dangerous_capabilities,omitempty"`
	PublishedOnAllInterfaces  bool                  `json:"published_on_all_interfaces,omitempty"`
	Mounts                    []LocalContainerMount `json:"mounts,omitempty"`
}

type LocalContainerMount struct {
	Type          string `json:"type,omitempty"`
	ReadWrite     bool   `json:"read_write"`
	Sensitive     bool   `json:"sensitive_path"`
	RuntimeSocket bool   `json:"runtime_socket,omitempty"`
}

type LocalKubernetesWorkload struct {
	Kind        string                     `json:"kind"`
	Namespace   string                     `json:"namespace"`
	Name        string                     `json:"name"`
	HostPID     bool                       `json:"host_pid,omitempty"`
	HostNetwork bool                       `json:"host_network,omitempty"`
	HostIPC     bool                       `json:"host_ipc,omitempty"`
	Containers  []LocalKubernetesContainer `json:"containers,omitempty"`
}

type LocalKubernetesContainer struct {
	Name                      string                 `json:"name"`
	Image                     string                 `json:"image,omitempty"`
	Privileged                bool                   `json:"privileged,omitempty"`
	RunsAsRoot                bool                   `json:"runs_as_root,omitempty"`
	AllowPrivilegeEscalation  bool                   `json:"allow_privilege_escalation,omitempty"`
	WritableRootFS            *bool                  `json:"writable_rootfs,omitempty"`
	UnconfinedSecurityProfile bool                   `json:"unconfined_security_profile,omitempty"`
	DangerousCapabilities     []string               `json:"dangerous_capabilities,omitempty"`
	HostPorts                 []int                  `json:"host_ports,omitempty"`
	Mounts                    []LocalKubernetesMount `json:"mounts,omitempty"`
}

type LocalKubernetesMount struct {
	HostPath      bool `json:"host_path"`
	ReadWrite     bool `json:"read_write"`
	Sensitive     bool `json:"sensitive_path,omitempty"`
	RuntimeSocket bool `json:"runtime_socket,omitempty"`
}

type LocalConfig struct {
	Path   string             `json:"path"`
	Mode   string             `json:"mode,omitempty"`
	Size   int64              `json:"size,omitempty"`
	Issues []LocalConfigIssue `json:"issues,omitempty"`
}

type LocalConfigIssue struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Severity    string `json:"severity"`
	Remediation string `json:"remediation"`
}

type LocalPostgresCheck struct {
	Path   string `json:"path"`
	Mode   string `json:"mode,omitempty"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type Runner struct {
	Detector            Detector
	Resolver            DNSResolver
	DNSPacer            autodetect.Pacer
	Postgres            PostgresProbe
	PostgresCatalog     PostgresCatalogAuditor
	PostgresCredentials *PostgresCredentials
	Local               LocalInventory
	ToolStatus          ToolStatusProvider
	Profiles            *profiles.Registry
	Now                 func() time.Time
}

func NewRunner() Runner {
	return Runner{Detector: autodetect.NewEngine(), Resolver: net.DefaultResolver}
}

func (r Runner) collectLocalProfile(ctx context.Context, profileID string) (LocalSnapshot, error) {
	if collector, ok := r.Local.(interface {
		CollectProfile(context.Context, string) (LocalSnapshot, error)
	}); ok {
		return collector.CollectProfile(ctx, profileID)
	}
	return r.Local.Collect(ctx)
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
		snapshot, err := r.collectLocalProfile(ctx, profileID)
		if err != nil {
			return report.Report{}, fmt.Errorf("collect local inventory: %w", err)
		}
		var statuses []toolmanager.ToolStatus
		statusCheckFailed := r.ToolStatus == nil
		if r.ToolStatus != nil {
			var statusErr error
			statuses, statusErr = r.ToolStatus.StatusForIDs(ctx, proxyvpn.CoreToolIDs())
			statusCheckFailed = statusErr != nil
		}
		auditReport := r.proxyVPNLocalReport(profile, snapshot, statuses, authorized)
		if statusCheckFailed {
			auditReport.Appendix = append(auditReport.Appendix, "Proxy/VPN binary version checks were unavailable; local inventory completed and tool status is recorded as unknown.")
		}
		return auditReport, nil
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
		snapshot, err := r.collectLocalProfile(ctx, profileID)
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
		ID: "proxyvpn-panel-candidates-1", Kind: "proxyvpn_panel_candidates", SourceTool: "PENTAGRA ProxyVPN Intelligence",
		Summary: summary, Content: string(candidateContent), CollectedAt: result.GeneratedAt,
	})
	for _, observation := range result.Targets {
		auditReport.Assets = append(auditReport.Assets, report.Asset{Type: "endpoint", Name: observation.Target.Host, Address: observation.Target.Host, Description: observation.Status})
	}
	return auditReport, nil
}

func (r Runner) proxyVPNLocalReport(profile profiles.Profile, snapshot LocalSnapshot, statuses []toolmanager.ToolStatus, authorized scope.Scope) report.Report {
	auditReport := r.localReport(profile, snapshot, authorized)
	generatedAt := auditReport.GeneratedAt
	auditReport.Title = "Proxy & VPN Intelligence Report"
	auditReport.Summary = "Local service, process, firewall, container, configuration, and binary metadata; listener ports alone do not identify a product or vulnerability."
	auditReport.Methodology = append(auditReport.Methodology, "Only fixed local configuration paths were read; command arguments and config values are redacted before persistence, and credential/key values are never copied into evidence.")
	auditReport.Appendix = append(auditReport.Appendix,
		"A detected binary version does not establish that the service is running.",
		"Listener ports are inventory metadata only and are not used to infer VPN or proxy products.",
	)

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
		ID: "proxyvpn-core-status-1", Kind: "proxyvpn_core_status", SourceTool: "PENTAGRA Tool Manager",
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
	probe.TLSMetadata = true
	probe.CheckTLSVersions = true
	probe.CheckCipherSuites = true
	probe.CheckGSSENC = true
	observations, err := probe.Check(ctx, endpoint, authorized)
	if err != nil {
		return report.Report{}, err
	}
	auditReport := r.baseReport(profile, []string{displayTarget(endpoint)}, authorized, "Scoped PostgreSQL SSL/TLS negotiation, optional GSSENCRequest, and passwordless StartupMessage; authenticated mode uses only fixed pg_catalog read-only queries in read-only transactions.")
	auditReport.Summary = "External PostgreSQL checks send no password. Optional authenticated checks use the configured credential only for fixed system-catalog queries inside read-only transactions; user tables are not read."
	if dnsEvidence.ID != "" {
		auditReport.Evidence = append(auditReport.Evidence, dnsEvidence)
	}
	addresses := make([]netip.Addr, 0, len(observations))
	for _, observation := range observations {
		addresses = append(addresses, netip.MustParseAddr(observation.Address))
		auditReport.Appendix = append(auditReport.Appendix, observation.Limitations...)
		content, marshalErr := json.Marshal(observation)
		if marshalErr != nil {
			return report.Report{}, fmt.Errorf("encode PostgreSQL observation: %w", marshalErr)
		}
		endpointKey := postgresIDSuffix(observation.Target, observation.Address, strconv.Itoa(observation.Port))
		evidenceID := "postgres-external-" + endpointKey
		auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
			ID: evidenceID, Kind: "postgres_external_observation", SourceTool: "PENTA PostgreSQL protocol audit",
			Summary: "PostgreSQL SSL/TLS, GSS encryption, and passwordless startup metadata.",
			Content: security.Redact(string(content)), CollectedAt: observation.Collected,
		})
		hostID := "postgres-host-" + endpointKey
		serviceID := "postgres-service-" + endpointKey
		service := report.Service{ID: serviceID, Port: observation.Port, Protocol: "tcp", State: observation.Status, Name: "postgresql", Source: "PENTA PostgreSQL protocol audit", Confidence: 0.95, EvidenceIDs: []string{evidenceID}}
		if observation.Startup != nil {
			service.Version = observation.Startup.ServerVersion
		}
		auditReport.Assets = append(auditReport.Assets,
			report.Asset{ID: hostID, Type: "host", Name: observation.Target, Address: observation.Address, Services: []report.Service{service}, Source: "PENTA PostgreSQL protocol audit", Confidence: 0.95, EvidenceIDs: []string{evidenceID}},
		)
		auditReport.Relations = append(auditReport.Relations, report.Relation{ID: "postgres-exposes-" + endpointKey, FromID: hostID, ToID: serviceID, Type: report.RelationExposes, Source: "PENTA PostgreSQL protocol audit", Confidence: 0.95, EvidenceIDs: []string{evidenceID}})
		if observation.TLS != nil && observation.TLS.Subject != "" {
			certificateID := "postgres-certificate-" + endpointKey
			auditReport.Assets = append(auditReport.Assets, report.Asset{ID: certificateID, Type: "tls_certificate", Name: observation.TLS.Subject, Address: observation.Address, Description: observation.TLS.Issuer, Source: "PENTA PostgreSQL TLS audit", Confidence: 0.95, EvidenceIDs: []string{evidenceID}})
			auditReport.Relations = append(auditReport.Relations, report.Relation{ID: "postgres-terminates-tls-" + endpointKey, FromID: serviceID, ToID: certificateID, Type: report.RelationTerminatesTLS, Source: "PENTA PostgreSQL TLS audit", Confidence: 0.95, EvidenceIDs: []string{evidenceID}})
		}
		auditReport.Findings = append(auditReport.Findings, postgresExternalFindings(observation, evidenceID, serviceID)...)
	}
	if r.PostgresCredentials != nil && len(addresses) > 0 {
		for i, address := range addresses {
			catalog, catalogErr := r.PostgresCatalog.Audit(ctx, endpoint, address, postgresObservationPort(observations, i), authorized, *r.PostgresCredentials)
			if catalogErr != nil {
				auditReport.Appendix = append(auditReport.Appendix, "Authenticated PostgreSQL catalog audit not completed: "+security.Redact(catalogErr.Error()))
				continue
			}
			endpointKey := postgresIDSuffix(catalog.Target, catalog.Address, strconv.Itoa(catalog.Port))
			serviceID := "postgres-service-" + endpointKey
			if catalog.Version != "" {
				for assetIndex := range auditReport.Assets {
					for serviceIndex := range auditReport.Assets[assetIndex].Services {
						service := &auditReport.Assets[assetIndex].Services[serviceIndex]
						if service.ID == serviceID {
							service.Version = catalog.Version
						}
					}
				}
				auditReport.Appendix = append(auditReport.Appendix, "PostgreSQL server version was recorded from pg_catalog; no verified local CVE advisory dataset is configured, so no CVE/CVSS mapping was asserted.")
			}
			for _, query := range catalog.Queries {
				raw, ok := catalog.Sections[query.ID]
				if !ok {
					auditReport.Appendix = append(auditReport.Appendix, "PostgreSQL catalog source "+query.ID+" "+query.Status+": "+query.Reason)
					continue
				}
				sectionEvidenceID := fmt.Sprintf("postgres-catalog-%s-%s", endpointKey, query.ID)
				auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
					ID: sectionEvidenceID, Kind: "postgres_catalog_" + query.ID, SourceTool: "PENTA PostgreSQL read-only catalog audit",
					Summary: "Allowlisted PostgreSQL system catalog observations for " + query.ID + ".",
					Content: security.Redact(string(raw)), CollectedAt: r.now().UTC(),
				})
			}
			if _, hasRoles := catalog.Sections["roles"]; hasRoles {
				if _, hasMemberships := catalog.Sections["memberships"]; hasMemberships {
					chainContent, marshalErr := json.Marshal(catalog.RoleMembershipChains)
					if marshalErr != nil {
						return report.Report{}, fmt.Errorf("encode PostgreSQL role inheritance chains")
					}
					auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
						ID: "postgres-catalog-" + endpointKey + "-role-chains", Kind: "postgres_role_membership_chains",
						SourceTool: "PENTA PostgreSQL read-only catalog audit", Summary: "Direct and transitive role membership chains derived from pg_roles and pg_auth_members.",
						Content: security.Redact(string(chainContent)), CollectedAt: r.now().UTC(),
					})
				}
			}
			evidenceBySection := make(map[string]string, len(catalog.Sections))
			for section := range catalog.Sections {
				endpointKey := postgresIDSuffix(catalog.Target, catalog.Address, strconv.Itoa(catalog.Port))
				evidenceBySection[section] = fmt.Sprintf("postgres-catalog-%s-%s", endpointKey, section)
			}
			auditReport.Findings = append(auditReport.Findings, postgresCatalogFindings(catalog, evidenceBySection, serviceID)...)
		}
	} else {
		auditReport.Appendix = append(auditReport.Appendix, "Authenticated PostgreSQL catalog checks were skipped because PGUSER, PGDATABASE, and a non-empty PGPASSWORD were not configured.")
	}
	return auditReport, nil
}

func postgresObservationPort(observations []PostgresObservation, index int) int {
	if index < 0 || index >= len(observations) {
		return defaultPostgresPort
	}
	return observations[index].Port
}

func postgresExternalFindings(observation PostgresObservation, evidenceID, serviceID string) []report.Finding {
	findings := make([]report.Finding, 0, 4)
	add := func(id, title, description, severity, remediation string) {
		findings = append(findings, report.Finding{
			ID: id + "-" + postgresIDSuffix(observation.Target, observation.Address, strconv.Itoa(observation.Port)), Title: title, Description: description, Rationale: description, Category: "postgresql_transport",
			Severity: severity, Asset: serviceID, Service: serviceID, EvidenceID: evidenceID,
			SourceTool: "PENTA PostgreSQL protocol audit", Confidence: 0.95, Remediation: remediation,
		})
	}
	if observation.TLS != nil {
		tlsMetadata := observation.TLS
		if tlsMetadata.Status == "complete" && !tlsMetadata.CertificateValid && tlsMetadata.ValidationIssue != "system trust store is unavailable" {
			severity := "medium"
			if tlsMetadata.ValidationIssue == "certificate is outside its validity period" {
				severity = "high"
			}
			add("postgres-tls-certificate-validation", "PostgreSQL TLS certificate validation failed", "The observed server certificate could not be validated for the target: "+tlsMetadata.ValidationIssue+".", severity, "Install a currently valid certificate whose SAN matches the authorized PostgreSQL target and whose chain is trusted by clients.")
		}
	}
	for _, check := range observation.TLSVersionChecks {
		if check.Status == "supported" && (check.Version == "TLS 1.0" || check.Version == "TLS 1.1") {
			add("postgres-legacy-"+strings.ReplaceAll(check.Version, " ", "-"), "PostgreSQL accepts a legacy TLS version", "The authorized protocol check completed a TLS handshake using "+check.Version+".", "medium", "Disable TLS 1.0 and TLS 1.1 after checking client compatibility.")
		}
	}
	for _, check := range observation.TLSCipherChecks {
		if check.Status == "supported" {
			severity := "medium"
			if strings.Contains(strings.ToUpper(check.CipherSuite), "3DES") || strings.Contains(strings.ToUpper(check.CipherSuite), "RC4") {
				severity = "high"
			}
			cipherID := strings.NewReplacer("_", "-", "/", "-").Replace(strings.ToLower(check.CipherSuite))
			add("postgres-weak-cipher-"+cipherID, "PostgreSQL accepts a legacy TLS cipher suite", "The authorized TLS negotiation completed using the legacy cipher suite "+check.CipherSuite+".", severity, "Remove weak TLS cipher suites from ssl_ciphers and retain currently supported AEAD suites.")
		}
	}
	if observation.Startup != nil {
		switch observation.Startup.AuthenticationMethod {
		case "trust":
			add("postgres-startup-trust", "PostgreSQL accepted the requested role without authentication", "The server returned AuthenticationOk after the passwordless StartupMessage, which indicates trust-style authentication for the requested database and role.", "high", "Use a password, certificate, or another explicit authentication method for remote clients.")
		case "CleartextPassword":
			severity := "high"
			if observation.Startup.TransportTLS {
				severity = "medium"
			}
			add("postgres-startup-cleartext-auth", "PostgreSQL requests cleartext password authentication", "The server requests a cleartext password message; PENTA did not send one. Transport encryption is required to protect credentials.", severity, "Prefer SCRAM-SHA-256 and require verified TLS for remote connections.")
		case "MD5":
			add("postgres-startup-md5-auth", "PostgreSQL requests legacy MD5 authentication", "The server requests legacy MD5 challenge-response authentication; PENTA did not send a password response.", "medium", "Migrate roles to SCRAM-SHA-256 and update client authentication rules.")
		}
	}
	return findings
}

// PostgresExternalFindings converts a passwordless protocol observation into
// evidence-backed transport findings for module adapters.
func PostgresExternalFindings(observation PostgresObservation, evidenceID, serviceID string) []report.Finding {
	return postgresExternalFindings(observation, evidenceID, serviceID)
}

func (r Runner) localReport(profile profiles.Profile, snapshot LocalSnapshot, authorized scope.Scope) report.Report {
	content, _ := json.Marshal(snapshot)
	auditReport := r.baseReport(profile, []string{"local"}, authorized, "Allowlisted local read-only OS, kernel, interface, listener, process, service, firewall, container, and service-configuration inventory with per-source status.")
	auditReport.Evidence = append(auditReport.Evidence, report.Evidence{
		ID: "local-inventory-1", Kind: "local_inventory", SourceTool: "PENTA Linux inventory",
		Summary: "Allowlisted local infrastructure metadata with redacted process arguments, config-derived findings, and source-level collection statuses.", Content: string(content), CollectedAt: r.now().UTC(),
	})
	auditReport.Appendix = append(auditReport.Appendix, snapshot.Limitations...)
	const evidenceID = "local-inventory-1"
	const hostID = "local-host"
	host := report.Asset{ID: hostID, Type: "host", Name: "local", Description: "local read-only inventory", Source: "PENTA Linux inventory", Confidence: 1, EvidenceIDs: []string{evidenceID}}
	for _, listener := range snapshot.Listeners {
		serviceID := localEntityID("local-listener", listener.Protocol, strconv.Itoa(listener.Port))
		host.Services = append(host.Services, report.Service{
			ID: serviceID, Port: listener.Port, Protocol: listener.Protocol, State: "listening", Name: "local listener",
			Source: "PENTA Linux inventory", Confidence: 0.99, EvidenceIDs: []string{evidenceID},
		})
		auditReport.Relations = append(auditReport.Relations, report.Relation{
			ID: localEntityID("relation", hostID, serviceID, string(report.RelationExposes)), FromID: hostID, ToID: serviceID,
			Type: report.RelationExposes, Source: "PENTA Linux inventory", Confidence: 0.99, EvidenceIDs: []string{evidenceID},
		})
	}
	for _, process := range snapshot.Processes {
		processID := localEntityID("local-process", strconv.Itoa(process.PID), process.Name, process.Binary)
		auditReport.Assets = append(auditReport.Assets, report.Asset{ID: processID, Type: "process", Name: process.Name, Description: "PID " + strconv.Itoa(process.PID), Source: "PENTA procfs inventory", Confidence: 0.95, EvidenceIDs: []string{evidenceID}})
		auditReport.Relations = append(auditReport.Relations, report.Relation{
			ID: localEntityID("relation", hostID, processID, string(report.RelationRuns)), FromID: hostID, ToID: processID,
			Type: report.RelationRuns, Source: "PENTA procfs inventory", Confidence: 0.95, EvidenceIDs: []string{evidenceID},
		})
	}
	for _, service := range snapshot.Services {
		serviceID := localEntityID("local-systemd", service.Name)
		auditReport.Assets = append(auditReport.Assets, report.Asset{ID: serviceID, Type: "service", Name: service.Name, Description: service.Active + "/" + service.State, Source: "systemd local inventory", Confidence: 0.99, EvidenceIDs: []string{evidenceID}})
		auditReport.Relations = append(auditReport.Relations, report.Relation{
			ID: localEntityID("relation", hostID, serviceID, string(report.RelationRuns)), FromID: hostID, ToID: serviceID,
			Type: report.RelationRuns, Source: "systemd local inventory", Confidence: 0.99, EvidenceIDs: []string{evidenceID},
		})
	}
	for _, container := range snapshot.Containers {
		containerID := localEntityID("local-container", container.Runtime, container.ID, container.Name)
		auditReport.Assets = append(auditReport.Assets, report.Asset{ID: containerID, Type: "container", Name: container.Name, Description: container.Runtime + " container " + container.State, Source: container.Runtime + " local inventory", Confidence: 0.99, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"image": container.Image, "ports": container.Ports, "mounts": container.Mounts}})
		auditReport.Relations = append(auditReport.Relations, report.Relation{
			ID: localEntityID("relation", hostID, containerID, string(report.RelationRuns)), FromID: hostID, ToID: containerID,
			Type: report.RelationRuns, Source: container.Runtime + " local inventory", Confidence: 0.99, EvidenceIDs: []string{evidenceID},
		})
	}
	auditReport.Assets = append([]report.Asset{host}, auditReport.Assets...)
	for _, config := range snapshot.Configs {
		for _, issue := range config.Issues {
			auditReport.Findings = append(auditReport.Findings, localFinding(config.Path, issue, hostID, evidenceID))
		}
	}
	for _, check := range snapshot.Postgres {
		if check.Status == "review" {
			severity := "medium"
			if strings.Contains(check.Path, "server.key") {
				severity = "high"
			}
			issue := LocalConfigIssue{
				ID:    "permission-" + strings.Trim(strings.ReplaceAll(check.Path, "/", "-"), "-"),
				Title: "PostgreSQL local path permissions need review", Description: check.Path + " has mode " + check.Mode + ": " + check.Reason + ".",
				Severity: severity, Remediation: "Restrict PostgreSQL data, key, WAL, backup, and configuration paths to the database service account and authorized administrators.",
			}
			auditReport.Findings = append(auditReport.Findings, localFinding(check.Path, issue, hostID, evidenceID))
		}
		if check.Path == "environment:PGPASSWORD" && check.Status == "present" {
			issue := LocalConfigIssue{ID: "pgpassword-environment", Title: "PostgreSQL password is present in the process environment", Description: "PGPASSWORD is set in the current process environment. Its value was not collected; environment variables may be visible to privileged local processes or included in diagnostics.", Severity: "low", Remediation: "Prefer a protected password file or secret provider and limit environment inheritance for database client processes."}
			auditReport.Findings = append(auditReport.Findings, localFinding(check.Path, issue, hostID, evidenceID))
		}
		if check.Path == "environment:PGPASSFILE" && check.Status == "present" {
			issue := LocalConfigIssue{ID: "pgpassfile-environment", Title: "PostgreSQL password-file override is configured", Description: "PGPASSFILE is set. Its value and target path were not collected because they are outside the fixed local path allowlist.", Severity: "informational", Remediation: "Review the configured password file separately and restrict its path and permissions."}
			auditReport.Findings = append(auditReport.Findings, localFinding(check.Path, issue, hostID, evidenceID))
		}
		if check.Path == "~/.pgpass" && check.Status == "present" {
			issue := LocalConfigIssue{ID: "pgpass-present", Title: "PostgreSQL password file is present", Description: "The current user's ~/.pgpass exists. Its credential values were not collected; the file mode is recorded separately.", Severity: "informational", Remediation: "Keep the file limited to the intended client account and ensure it uses mode 0600."}
			auditReport.Findings = append(auditReport.Findings, localFinding(check.Path, issue, hostID, evidenceID))
		}
		if check.Path == "~/.pgpass" && check.Status == "present" && strings.Contains(check.Reason, "permissions differ") {
			issue := LocalConfigIssue{ID: "pgpass-permissions", Title: "PostgreSQL password file permissions differ from 0600", Description: "The current user's ~/.pgpass file is present with mode " + check.Mode + "; its contents were not read into the report.", Severity: "medium", Remediation: "Set ~/.pgpass permissions to 0600 and restrict its ownership to the database client user."}
			auditReport.Findings = append(auditReport.Findings, localFinding(check.Path, issue, hostID, evidenceID))
		}
	}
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

func localFinding(path string, issue LocalConfigIssue, hostID, evidenceID string) report.Finding {
	description := issue.Description
	if description == "" {
		description = issue.Title
	}
	return report.Finding{
		ID: localEntityID("local-finding", path, issue.ID), Title: issue.Title, Description: description, Rationale: description,
		Category: "local_configuration", Severity: issue.Severity, Asset: hostID, EvidenceID: evidenceID,
		SourceTool: "PENTA Linux inventory", Confidence: 0.9, Remediation: issue.Remediation,
	}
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
