package nmap

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
	toolmanager "penta/internal/tools"
)

const nmapFixture = `<?xml version="1.0"?>
<nmaprun scanner="nmap">
  <host><status state="up"/><address addr="192.0.2.10" addrtype="ipv4"/>
    <hostnames><hostname name="app.example.org" type="PTR"/></hostnames>
    <ports>
      <port protocol="tcp" portid="80"><state state="open" reason="syn-ack"/><service name="http" product="nginx" version="1.25.2"/></port>
      <port protocol="tcp" portid="443"><state state="closed" reason="reset"/><service name="https"/></port>
      <port protocol="udp" portid="53"><state state="filtered" reason="no-response"/></port>
    </ports>
  </host>
  <host><status state="up"/><address addr="2001:db8::10" addrtype="ipv6"/>
    <ports><port protocol="tcp" portid="22"><state state="open"/><service name="ssh" product="OpenSSH" version="9.8"/></port></ports>
  </host>
</nmaprun>`

type resolverStub struct {
	addresses []netip.Addr
	err       error
}

type statusResolverStub struct{ status toolmanager.ToolStatus }

func (resolver statusResolverStub) StatusForIDs(_ context.Context, ids []string) ([]toolmanager.ToolStatus, error) {
	if len(ids) != 1 || ids[0] != "nmap" {
		return nil, fmt.Errorf("unexpected tool resolution request: %v", ids)
	}
	return []toolmanager.ToolStatus{resolver.status}, nil
}

func (resolver resolverStub) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return resolver.addresses, resolver.err
}

func TestParseXMLReadsIPv4IPv6PortStatesAndServiceMetadata(t *testing.T) {
	hosts, err := ParseXML([]byte(nmapFixture))
	if err != nil {
		t.Fatalf("ParseXML(): %v", err)
	}
	if len(hosts) != 2 || hosts[0].Address != "192.0.2.10" || hosts[1].Address != "2001:db8::10" {
		t.Fatalf("parsed hosts = %#v", hosts)
	}
	if len(hosts[0].Hostnames) != 1 || hosts[0].Hostnames[0] != "app.example.org" || len(hosts[0].Ports) != 3 {
		t.Fatalf("first host metadata = %#v", hosts[0])
	}
	ports := make(map[int]Port)
	for _, port := range hosts[0].Ports {
		ports[port.Port] = port
	}
	if ports[80].State != "open" || ports[80].Service != "http" || ports[80].Product != "nginx" || ports[80].Version != "1.25.2" {
		t.Fatalf("open service = %#v", ports[80])
	}
	if ports[443].State != "closed" || ports[53].State != "filtered" {
		t.Fatalf("closed/filtered states were lost: %#v", hosts[0].Ports)
	}
}

func TestParseXMLReturnsPartialRecordsOnTruncation(t *testing.T) {
	truncated := strings.TrimSuffix(nmapFixture, "</nmaprun>") + "<host>"
	hosts, err := ParseXML([]byte(truncated))
	if err == nil || len(hosts) != 2 {
		t.Fatalf("ParseXML() partial result count=%d err=%v", len(hosts), err)
	}
}

func TestBuildArgsUsesScopedConnectAndStructuredOutput(t *testing.T) {
	task := scanner.Task{
		Target: target.Target{Kind: target.KindAddress, Host: "192.0.2.10"},
		Port:   443, Rate: 5, Concurrency: 2, Preset: "deep",
	}
	args, targets, err := BuildArgs(task, []string{"192.0.2.10"})
	if err != nil {
		t.Fatalf("BuildArgs(): %v", err)
	}
	joined := strings.Join(args, " ")
	for _, expected := range []string{"-n", "-Pn", "--disable-arp-ping", "-sT", "-sV", "--version-intensity 7", "--max-rate 5", "--max-parallelism 2", "-p 443", "-oX -"} {
		if !strings.Contains(joined, expected) {
			t.Errorf("arguments %q do not contain %q", joined, expected)
		}
	}
	if strings.Contains(joined, "-A") || strings.Contains(joined, "--script") || len(targets) != 1 || targets[0] != "192.0.2.10" {
		t.Fatalf("unexpected intrusive arguments or targets: %q %v", joined, targets)
	}
	standardTask := task
	standardTask.Preset = "standard"
	standardArgs, _, err := BuildArgs(standardTask, []string{"192.0.2.10"})
	if err != nil {
		t.Fatalf("BuildArgs(standard): %v", err)
	}
	if !strings.Contains(strings.Join(standardArgs, " "), "-Pn") || !strings.Contains(strings.Join(standardArgs, " "), "--disable-arp-ping") || !strings.Contains(strings.Join(standardArgs, " "), "--version-light") || strings.Contains(strings.Join(standardArgs, " "), "--version-intensity") {
		t.Fatalf("standard Nmap preset did not use light service detection: %v", standardArgs)
	}
}

func TestNormalizeCreatesEvidenceAndGraphRelations(t *testing.T) {
	hosts, err := ParseXML([]byte(nmapFixture))
	if err != nil {
		t.Fatal(err)
	}
	task := scanner.Task{ModuleID: "network-service-audit", Target: target.Target{Kind: target.KindDomain, Host: "example.org"}, Port: 80}
	result := Normalize(task, hosts)
	if result.Status != report.ExecutionCompleted || len(result.Assets) != 3 || len(result.Evidence) < 3 || len(result.Relations) < 4 {
		t.Fatalf("normalized output = %#v", result)
	}
	var exposed, running, resolves bool
	for _, relation := range result.Relations {
		switch relation.Type {
		case report.RelationExposes:
			exposed = true
		case report.RelationRuns:
			running = true
		case report.RelationResolvesTo:
			resolves = true
		}
	}
	if !exposed || !running || !resolves {
		t.Fatalf("expected EXPOSES, RUNS, RESOLVES_TO relations: %#v", result.Relations)
	}
	serialized := report.Report{
		GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"example.org"}},
		Assets: result.Assets, Evidence: result.Evidence, Relations: result.Relations,
	}
	if err := report.WriteJSON(&strings.Builder{}, serialized); err != nil {
		t.Fatalf("normalized evidence/relations fail report validation: %v", err)
	}
}

func TestNmapAdapterRunsAgainstLoopbackWhenToolIsAvailable(t *testing.T) {
	registry, err := toolmanager.LoadFS(toolmanager.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	manager := &toolmanager.Manager{Registry: registry, Root: workspace, ManagedDir: filepath.Join(workspace, ".local", "tools")}
	statuses, err := manager.StatusForIDs(context.Background(), []string{"nmap"})
	if err != nil {
		t.Fatalf("Tool Manager status: %v", err)
	}
	installed := false
	for _, status := range statuses {
		if status.ToolID == "nmap" && status.Status == toolmanager.StatusInstalled {
			installed = true
		}
	}
	if !installed {
		t.Skip("Nmap is not installed and verified by Tool Manager")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			_, _ = connection.Write([]byte("SSH-2.0-PENTA-test\r\n"))
			_ = connection.Close()
		}
	}()
	scanScope := scope.Scope{
		Engagement: scope.Engagement{Name: "loopback adapter integration", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{port}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"},
			AllowedCategories: []string{"network"},
		},
	}
	task := scanner.Task{
		ID: "loopback-nmap", ModuleID: "network-service-audit",
		Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1"},
		Port:   port, Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 2, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: 20 * time.Second,
		AuthorizedScope: scanScope,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	result := (Adapter{Runner: &scanner.ProcessRunner{Tools: manager, Workspace: workspace}}).Run(ctx, task)
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("loopback nmap status=%s reason=%q", result.Status, result.Reason)
	}
	if len(result.Assets) == 0 || len(result.Evidence) == 0 {
		t.Fatalf("loopback nmap returned no normalized evidence: %#v", result)
	}
	for _, asset := range result.Assets {
		for _, service := range asset.Services {
			if service.Port == port && service.State == "open" {
				_ = listener.Close()
				<-finished
				return
			}
		}
	}
	t.Fatalf("Nmap did not identify the loopback listener as open on %d: %#v", port, result.Assets)
}

func TestAuthorizedAddressFilterUsesOnlyExplicitlyScopedIPs(t *testing.T) {
	addresses := []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("198.51.100.4")}
	allowed := scope.Scope{
		Engagement: scope.Engagement{Name: "address filter", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"192.0.2.10"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"},
			AllowedCategories: []string{"network"},
		},
	}
	task := scanner.Task{Target: target.Target{Kind: target.KindDomain, Host: "edge.example.org"}, Port: 443,
		Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network", Rate: 1, Concurrency: 1,
		HostsRequested: 1, AuthorizedScope: allowed}
	resolved := filterAuthorizedAddresses(task, addresses)
	if len(resolved) != 1 || resolved[0] != "192.0.2.10" {
		t.Fatalf("authorized targets = %v", resolved)
	}
}

func TestNmapDomainResolutionScansOnlyExplicitlyScopedAnswers(t *testing.T) {
	task := scanner.Task{
		Target: target.Target{Kind: target.KindDomain, Host: "edge.example.org"},
		Port:   443, Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 1, Concurrency: 1, HostsRequested: 1,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "domain and IP scope", Authorized: true},
			Targets:    scope.Targets{Domains: []string{"edge.example.org"}, IPs: []string{"192.0.2.10"}},
			Policy: scope.Policy{
				ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1,
				AllowedPorts: []int{443}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"},
				AllowedCategories: []string{"network"},
			},
		},
	}
	adapter := Adapter{Resolver: resolverStub{addresses: []netip.Addr{netip.MustParseAddr("198.51.100.4"), netip.MustParseAddr("192.0.2.10")}}}
	got, omitted, status, reason := adapter.authorizedTargets(context.Background(), task)
	if status != "" || reason != "" || omitted != 1 || len(got) != 1 || got[0] != "192.0.2.10" {
		t.Fatalf("authorized resolved targets = %v omitted=%d status=%s reason=%q", got, omitted, status, reason)
	}
}

func TestNmapAdapterPreservesMissingToolStatus(t *testing.T) {
	task := scanner.Task{
		ModuleID: "network-service-audit", Target: target.Target{Kind: target.KindAddress, Host: "192.0.2.10"},
		Port: 443, Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 1, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "missing tool scope", Authorized: true}, Targets: scope.Targets{IPs: []string{"192.0.2.10"}},
			Policy: scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"}, AllowedCategories: []string{"network"}},
		},
	}
	processRunner := &scanner.ProcessRunner{
		Tools:     statusResolverStub{status: toolmanager.ToolStatus{ToolID: "nmap", Status: toolmanager.StatusMissing}},
		Workspace: t.TempDir(),
	}
	result := (Adapter{Runner: processRunner}).Run(context.Background(), task)
	if result.Status != report.ExecutionSkippedMissingTool || result.Reason == "" || len(result.Assets) != 0 {
		t.Fatalf("missing Nmap result = %#v", result)
	}
}
