package audit

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"penta/internal/autodetect"
	"penta/internal/proxyvpn"
	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/target"
	toolmanager "penta/internal/tools"
)

func TestRunnerMapsWebObservationsToEvidenceWithoutFindings(t *testing.T) {
	endpoint := target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}
	collectedAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	runner := Runner{
		Detector: detectorFunc(func(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error) {
			return autodetect.DetectionResult{
				GeneratedAt: collectedAt,
				Targets:     []autodetect.TargetDetection{{Target: endpoint, Status: "observed", HTTP: []autodetect.HTTPObservation{{Target: endpoint.Host, Method: "HEAD", Status: autodetect.ProbeStatusComplete, StatusCode: 200}}}},
				Evidence:    []autodetect.Evidence{{ID: "http-1", Kind: "http_response", Target: endpoint.Host, Source: "PENTA Auto-Detect", Summary: "HTTP HEAD response", CollectedAt: collectedAt}},
				Limitations: []string{"response body not collected"},
			}, nil
		}),
		Now: func() time.Time { return collectedAt },
	}
	auditReport, err := runner.Run(context.Background(), "web-application", endpoint, authorizedScope("127.0.0.1", "http", "HEAD", 80), false)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(auditReport.Evidence) != 2 || len(auditReport.Findings) != 0 {
		t.Fatalf("report evidence/findings = %d/%d, want 2/0", len(auditReport.Evidence), len(auditReport.Findings))
	}
	if auditReport.Evidence[1].Content == "" || auditReport.GeneratedAt != collectedAt {
		t.Fatalf("report did not preserve the observation and timestamp: %#v", auditReport)
	}
	restrictions := auditReport.Scope.Restrictions
	if restrictions == nil || !restrictions.Passive || !restrictions.ActiveScanning || restrictions.MaxRate != 1 || restrictions.MaxConcurrency != 1 || restrictions.MaxHosts != 1 ||
		len(restrictions.AllowedPorts) != 1 || restrictions.AllowedPorts[0] != 80 || len(restrictions.AllowedMethods) != 1 || restrictions.AllowedMethods[0] != "HEAD" ||
		len(restrictions.AllowedCategories) != 1 || restrictions.AllowedCategories[0] != "http" {
		t.Fatalf("audit report omitted authorized scope restrictions: %#v", restrictions)
	}
}

func TestRunnerLocalProfileRequiresExplicitScopeBeforeCollection(t *testing.T) {
	collector := &localInventoryStub{}
	runner := Runner{Local: collector}
	localTarget := target.Target{Kind: target.KindLocal, Host: "local"}
	if _, err := runner.Run(context.Background(), "linux-vps", localTarget, authorizedScope("127.0.0.1", "other", "", 0), true); err == nil {
		t.Fatal("Run() accepted a local profile without local_inventory authorization")
	}
	if collector.calls != 0 {
		t.Fatalf("local collector calls = %d after denied scope, want 0", collector.calls)
	}
	if _, err := runner.Run(context.Background(), "linux-vps", localTarget, authorizedScope("127.0.0.1", "local_inventory", "", 0), false); err == nil {
		t.Fatal("Run() accepted a local profile without explicit --local mode")
	}
	if collector.calls != 0 {
		t.Fatalf("local collector calls = %d after missing --local, want 0", collector.calls)
	}
}

func TestRunnerUsesProfileSpecificLocalCollectorWhenAvailable(t *testing.T) {
	collector := &profileLocalInventoryStub{}
	runner := Runner{Local: collector}
	localTarget := target.Target{Kind: target.KindLocal, Host: "local"}
	if _, err := runner.Run(context.Background(), "internal-network", localTarget, authorizedScope("127.0.0.1", "local_inventory", "", 0), true); err != nil {
		t.Fatalf("Run() internal-network: %v", err)
	}
	if collector.profile != "internal-network" || collector.profileCalls != 1 || collector.defaultCalls != 0 {
		t.Fatalf("collector dispatch profile=%q profileCalls=%d defaultCalls=%d", collector.profile, collector.profileCalls, collector.defaultCalls)
	}
}

func TestProxyVPNLocalScopeDenialStopsBeforeProviders(t *testing.T) {
	collector := &localInventoryStub{}
	provider := &toolStatusProviderStub{}
	runner := Runner{Local: collector, ToolStatus: provider}
	localTarget := target.Target{Kind: target.KindLocal, Host: "local"}
	if _, err := runner.Run(context.Background(), "proxy-vpn", localTarget, authorizedScope("127.0.0.1", "other", "", 0), true); err == nil {
		t.Fatal("Run() accepted a local Proxy/VPN profile without local_inventory authorization")
	}
	if collector.calls != 0 || provider.calls != 0 {
		t.Fatalf("providers called after scope denial: local=%d tool_status=%d", collector.calls, provider.calls)
	}
}

func TestLocalReportIncludesGraphEntitiesAndEvidenceBackedConfigFindings(t *testing.T) {
	collector := &localInventoryStub{snapshot: LocalSnapshot{
		Kernel:     "linux",
		Processes:  []LocalProcess{{PID: 123, Name: "xray", Binary: "/usr/bin/xray", Arguments: []string{"xray", "--token=[REDACTED]"}}},
		Services:   []LocalService{{Name: "xray.service", Active: "active", State: "running"}},
		Listeners:  []LocalListener{{Protocol: "tcp", Port: 443}},
		Containers: []LocalContainer{{Runtime: "docker", ID: "container-1", Name: "api", Image: "example/api:1", Mounts: []LocalContainerMount{{Sensitive: true, RuntimeSocket: true, ReadWrite: true}}}},
		Configs:    []LocalConfig{{Path: "etc/ssh/sshd_config", Issues: []LocalConfigIssue{{ID: "root-login", Title: "SSH permits direct root login", Description: "PermitRootLogin is set to yes.", Severity: "medium", Remediation: "Disable direct root login."}}}},
		Postgres:   []LocalPostgresCheck{{Path: "var/lib/postgresql/16/main/server.key", Mode: "0644", Status: "review", Reason: "server.key permissions differ from 0600"}},
	}}
	runner := Runner{Local: collector}
	auditReport, err := runner.Run(context.Background(), "linux-vps", target.Target{Kind: target.KindLocal, Host: "local"}, authorizedScope("127.0.0.1", "local_inventory", "", 0), true)
	if err != nil {
		t.Fatalf("Run() local profile: %v", err)
	}
	if len(auditReport.Findings) != 2 || len(auditReport.Relations) != 4 {
		t.Fatalf("local findings/relations = %d/%d", len(auditReport.Findings), len(auditReport.Relations))
	}
	var serialized strings.Builder
	if err := report.WriteJSON(&serialized, auditReport); err != nil {
		t.Fatalf("local report graph does not validate: %v", err)
	}
	if !strings.Contains(serialized.String(), `"type": "RUNS"`) || !strings.Contains(serialized.String(), `"type": "EXPOSES"`) {
		t.Fatalf("local report lacks normalized relations: %s", serialized.String())
	}
	if strings.Contains(serialized.String(), "actual-secret") {
		t.Fatalf("local report leaked process/config secret: %s", serialized.String())
	}
}

func TestProxyVPNLocalReportUsesFixedToolsAndOmitsExecutablePaths(t *testing.T) {
	collector := &localInventoryStub{snapshot: LocalSnapshot{
		Kernel: "test-kernel", Listeners: []LocalListener{{Protocol: "udp", Port: 51820}},
	}}
	provider := &toolStatusProviderStub{statuses: []toolmanager.ToolStatus{
		{ToolID: "xray-core", Name: "Xray-core", Status: toolmanager.StatusInstalled, Version: "1.2.3", Path: "/outside/private/xray", Message: "do-not-export-this"},
	}}
	runner := Runner{Local: collector, ToolStatus: provider}
	auditReport, err := runner.Run(context.Background(), "proxy-vpn", target.Target{Kind: target.KindLocal, Host: "local"}, authorizedScope("127.0.0.1", "local_inventory", "", 0), true)
	if err != nil {
		t.Fatalf("Run() local Proxy/VPN profile: %v", err)
	}
	wantIDs := []string{"xray-core", "sing-box", "hysteria", "wireguard-tools", "amneziawg-tools", "openvpn-tools"}
	if strings.Join(provider.ids, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("requested tool IDs = %v, want %v", provider.ids, wantIDs)
	}
	if len(auditReport.Findings) != 0 || auditReport.Title != "Proxy & VPN Intelligence Report" {
		t.Fatalf("unexpected local report title/findings: %q, %#v", auditReport.Title, auditReport.Findings)
	}
	encoded, err := json.Marshal(auditReport)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"/outside/private/xray", "do-not-export-this", "low_confidence_port_indicator"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("local report contains excluded data %q: %s", forbidden, encoded)
		}
	}
	if !strings.Contains(string(encoded), `\"port\":51820`) || !strings.Contains(string(encoded), `\"version\":\"1.2.3\"`) {
		t.Fatalf("report omitted listener or selected binary version metadata: %s", encoded)
	}
}

func TestProxyVPNRemoteReportLinksOnlyExplicitHeaderEvidence(t *testing.T) {
	endpoint := target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}
	collectedAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	runner := Runner{
		Detector: detectorFunc(func(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error) {
			return autodetect.DetectionResult{
				GeneratedAt: collectedAt,
				Targets: []autodetect.TargetDetection{{Target: endpoint, Status: "observed", HTTP: []autodetect.HTTPObservation{{
					Target: endpoint.Host, Method: "HEAD", Status: autodetect.ProbeStatusComplete,
					Headers: map[string]string{"X-Powered-By": "Remnawave"},
				}}}},
				Evidence: []autodetect.Evidence{{ID: "header-1", Kind: "http_header", Target: endpoint.Host, Source: "HTTP response header", Summary: "X-Powered-By header reports Remnawave", CollectedAt: collectedAt}},
			}, nil
		}),
		Now: func() time.Time { return collectedAt },
	}
	auditReport, err := runner.Run(context.Background(), "proxy-vpn", endpoint, authorizedScope("127.0.0.1", "http", "HEAD", 80), false)
	if err != nil {
		t.Fatalf("Run() remote Proxy/VPN profile: %v", err)
	}
	if len(auditReport.Findings) != 0 || auditReport.Title != "Proxy & VPN Intelligence Report" {
		t.Fatalf("unexpected remote report title/findings: %q, %#v", auditReport.Title, auditReport.Findings)
	}
	var found bool
	for _, evidence := range auditReport.Evidence {
		if evidence.Kind != "proxyvpn_panel_candidates" {
			continue
		}
		found = true
		var candidates []proxyvpn.PanelCandidate
		if err := json.Unmarshal([]byte(evidence.Content), &candidates); err != nil {
			t.Fatalf("decode panel candidates: %v", err)
		}
		if len(candidates) != 1 || candidates[0].ProductID != "remnawave" || candidates[0].ConfidenceClass != report.ConfidenceSelfReported || candidates[0].VerificationStatus != report.VerificationUnverified || len(candidates[0].EvidenceIDs) != 1 || candidates[0].EvidenceIDs[0] != "header-1" {
			t.Fatalf("panel candidate = %#v", candidates)
		}
	}
	if !found {
		t.Fatal("remote report omitted panel candidate evidence")
	}
}

func TestProxyVPNGenericHTTPHeaderDoesNotCreatePanelCandidate(t *testing.T) {
	endpoint := target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}
	runner := Runner{Detector: detectorFunc(func(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error) {
		return autodetect.DetectionResult{
			Targets: []autodetect.TargetDetection{{Target: endpoint, Status: "observed", HTTP: []autodetect.HTTPObservation{{
				Target: endpoint.Host, Status: autodetect.ProbeStatusComplete, Headers: map[string]string{"Server": "nginx"},
			}}}},
			Evidence: []autodetect.Evidence{{ID: "header-2", Kind: "http_header", Target: endpoint.Host, Summary: "Server header reports nginx"}},
		}, nil
	})}
	auditReport, err := runner.Run(context.Background(), "proxy-vpn", endpoint, authorizedScope("127.0.0.1", "http", "HEAD", 80), false)
	if err != nil {
		t.Fatalf("Run() generic header profile: %v", err)
	}
	for _, evidence := range auditReport.Evidence {
		if evidence.Kind == "proxyvpn_panel_candidates" && evidence.Content != "null" && evidence.Content != "[]" {
			var candidates []proxyvpn.PanelCandidate
			if err := json.Unmarshal([]byte(evidence.Content), &candidates); err != nil {
				t.Fatal(err)
			}
			if len(candidates) != 0 {
				t.Fatalf("generic server header produced panel candidate: %#v", candidates)
			}
		}
	}
}

func TestRunnerCollectsDNSOnlyForDNSServerProfile(t *testing.T) {
	endpoint, err := target.Parse("example.test")
	if err != nil {
		t.Fatal(err)
	}
	resolver := &dnsResolverStub{}
	runner := Runner{Resolver: resolver, DNSPacer: &autodetect.IntervalPacer{}}
	auditReport, err := runner.Run(context.Background(), "dns-server", endpoint[0], authorizedScope("example.test", "dns", "", 0), false)
	if err != nil {
		t.Fatalf("Run() DNS profile: %v", err)
	}
	if resolver.calls != 5 {
		t.Fatalf("DNS resolver calls = %d, want five record lookups", resolver.calls)
	}
	if len(auditReport.Evidence) != 1 || len(auditReport.Findings) != 0 {
		t.Fatalf("DNS report evidence/findings = %d/%d", len(auditReport.Evidence), len(auditReport.Findings))
	}
}

type detectorFunc func(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error)

func (fn detectorFunc) Detect(ctx context.Context, targets []target.Target, authorized scope.Scope) (autodetect.DetectionResult, error) {
	return fn(ctx, targets, authorized)
}

type localInventoryStub struct {
	calls    int
	snapshot LocalSnapshot
}

type profileLocalInventoryStub struct {
	profile      string
	profileCalls int
	defaultCalls int
}

func (s *profileLocalInventoryStub) Collect(context.Context) (LocalSnapshot, error) {
	s.defaultCalls++
	return LocalSnapshot{Kernel: "default"}, nil
}

func (s *profileLocalInventoryStub) CollectProfile(_ context.Context, profile string) (LocalSnapshot, error) {
	s.profile = profile
	s.profileCalls++
	return LocalSnapshot{Kernel: "profiled"}, nil
}

func (s *localInventoryStub) Collect(context.Context) (LocalSnapshot, error) {
	s.calls++
	if s.snapshot.Kernel == "" {
		return LocalSnapshot{Kernel: "test"}, nil
	}
	return s.snapshot, nil
}

type toolStatusProviderStub struct {
	calls    int
	ids      []string
	statuses []toolmanager.ToolStatus
}

func (s *toolStatusProviderStub) StatusForIDs(_ context.Context, ids []string) ([]toolmanager.ToolStatus, error) {
	s.calls++
	s.ids = append([]string(nil), ids...)
	return append([]toolmanager.ToolStatus(nil), s.statuses...), nil
}

type dnsResolverStub struct{ calls int }

func (s *dnsResolverStub) LookupIP(context.Context, string, string) ([]net.IP, error) {
	s.calls++
	return []net.IP{net.ParseIP("192.0.2.10")}, nil
}

func (s *dnsResolverStub) LookupCNAME(context.Context, string) (string, error) {
	s.calls++
	return "example.test.", nil
}

func (s *dnsResolverStub) LookupNS(context.Context, string) ([]*net.NS, error) {
	s.calls++
	return []*net.NS{{Host: "ns.example.test."}}, nil
}

func (s *dnsResolverStub) LookupMX(context.Context, string) ([]*net.MX, error) {
	s.calls++
	return []*net.MX{{Host: "mail.example.test.", Pref: 10}}, nil
}

func authorizedScope(targetValue, category, method string, port int) scope.Scope {
	result := scope.Scope{
		Engagement: scope.Engagement{Name: "test", Authorized: true},
		Policy:     scope.Policy{Passive: true, ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1},
	}
	if parsed, err := target.Parse(targetValue); err == nil {
		for _, endpoint := range parsed {
			switch endpoint.Kind {
			case target.KindDomain:
				result.Targets.Domains = append(result.Targets.Domains, endpoint.Host)
			case target.KindAddress:
				result.Targets.IPs = append(result.Targets.IPs, endpoint.Host)
			}
		}
	}
	if category != "" {
		result.Policy.AllowedCategories = []string{category}
	}
	if method != "" {
		result.Policy.AllowedMethods = []string{method}
	}
	if port > 0 {
		result.Policy.AllowedPorts = []int{port}
	}
	return result
}
