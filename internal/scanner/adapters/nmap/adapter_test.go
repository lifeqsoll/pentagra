package nmap

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/requestgate"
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
      <port protocol="tcp" portid="443"><state state="closed" reason="reset"/><service name="https" tunnel="ssl"/></port>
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

type countingRequestGate struct{ calls int }

func (gate *countingRequestGate) Wait(ctx context.Context) error {
	gate.calls++
	return ctx.Err()
}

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
	if ports[443].Tunnel != "ssl" {
		t.Fatalf("Nmap TLS tunnel metadata was not parsed: %#v", ports[443])
	}
}

func TestParseXMLPreservesHostAndPortScriptResults(t *testing.T) {
	fixture := `<?xml version="1.0"?>
<nmaprun scanner="nmap">
  <host>
    <status state="up"/>
    <address addr="192.0.2.15" addrtype="ipv4"/>
    <ports>
      <port protocol="tcp" portid="445">
        <state state="open"/>
        <service name="microsoft-ds"/>
        <script id="smb2-security-mode" output="3.1.1:&#10;Message signing enabled but not required"/>
      </port>
    </ports>
    <hostscript>
      <script id="smb-protocols" output="NT LM 0.12 (SMBv1)"/>
    </hostscript>
  </host>
</nmaprun>`
	hosts, err := ParseXML([]byte(fixture))
	if err != nil {
		t.Fatalf("ParseXML(): %v", err)
	}
	if len(hosts) != 1 || len(hosts[0].Ports) != 1 {
		t.Fatalf("parsed hosts = %#v", hosts)
	}
	var hostJSON, portJSON map[string]json.RawMessage
	encodedHost, err := json.Marshal(hosts[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encodedHost, &hostJSON); err != nil {
		t.Fatal(err)
	}
	encodedPort, err := json.Marshal(hosts[0].Ports[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encodedPort, &portJSON); err != nil {
		t.Fatal(err)
	}
	hostScripts := decodeTestScripts(t, hostJSON["Scripts"])
	portScripts := decodeTestScripts(t, portJSON["Scripts"])
	if len(hostScripts) != 1 || hostScripts[0].ID != "smb-protocols" || !strings.Contains(hostScripts[0].Output, "SMBv1") {
		t.Fatalf("host script results = %#v", hostScripts)
	}
	if len(portScripts) != 1 || portScripts[0].ID != "smb2-security-mode" || !strings.Contains(portScripts[0].Output, "not required") {
		t.Fatalf("port script results = %#v", portScripts)
	}
}

func TestParseXMLBoundsAndRedactsScriptOutput(t *testing.T) {
	output := "Bearer bearer-secret-value; token=token-secret-value; " + strings.Repeat("x", 4096)
	fixture := fmt.Sprintf(`<nmaprun><host><status state="up"/><address addr="192.0.2.16" addrtype="ipv4"/><hostscript><script id="smb-protocols" output="%s"/></hostscript></host></nmaprun>`, output)
	hosts, err := ParseXML([]byte(fixture))
	if err != nil {
		t.Fatalf("ParseXML(): %v", err)
	}
	if len(hosts) != 1 {
		t.Fatalf("hosts = %#v", hosts)
	}
	encoded, err := json.Marshal(hosts[0])
	if err != nil {
		t.Fatal(err)
	}
	var hostJSON map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &hostJSON); err != nil {
		t.Fatal(err)
	}
	scripts := decodeTestScripts(t, hostJSON["Scripts"])
	if len(scripts) != 1 {
		t.Fatalf("scripts = %#v", scripts)
	}
	if len([]rune(scripts[0].Output)) > 2048 {
		t.Fatalf("script output has %d runes, limit is 2048", len([]rune(scripts[0].Output)))
	}
	if strings.Contains(scripts[0].Output, "bearer-secret-value") || strings.Contains(scripts[0].Output, "token-secret-value") || !strings.Contains(scripts[0].Output, "[REDACTED]") {
		t.Fatalf("script output was not safely redacted: %q", scripts[0].Output)
	}
}

func TestNormalizeScriptResultsCreateEvidenceAndConfirmedFindings(t *testing.T) {
	fixture := `<?xml version="1.0"?>
<nmaprun scanner="nmap">
  <host>
    <status state="up"/>
    <address addr="192.0.2.17" addrtype="ipv4"/>
    <ports>
      <port protocol="tcp" portid="445"><state state="open"/><service name="microsoft-ds"/><script id="smb2-security-mode" output="3.1.1: Message signing enabled but not required"/></port>
      <port protocol="tcp" portid="22"><state state="open"/><service name="ssh"/><script id="ssh2-enum-algos" output="diffie-hellman-group1-sha1 aes128-ctr"/></port>
      <port protocol="tcp" portid="3389"><state state="open"/><service name="ms-wbt-server"/><script id="rdp-enum-encryption" output="40-bit RC4: SUCCESS"/></port>
      <port protocol="tcp" portid="8080"><state state="open"/><service name="http"/><script id="unrecognized-test-script" output="SMBv1 is not evidence for this script"/></port>
    </ports>
    <hostscript><script id="smb-protocols" output="NT LM 0.12 (SMBv1)"/></hostscript>
  </host>
</nmaprun>`
	hosts, err := ParseXML([]byte(fixture))
	if err != nil {
		t.Fatalf("ParseXML(): %v", err)
	}
	task := scanner.Task{ModuleID: "network-service-audit", Target: target.Target{Kind: target.KindAddress, Host: "192.0.2.17"}}
	result := Normalize(task, hosts)
	if len(result.Findings) != 4 {
		t.Fatalf("Nmap script findings = %#v, want four confirmed findings", result.Findings)
	}
	evidence := make(map[string]report.Evidence, len(result.Evidence))
	for _, item := range result.Evidence {
		evidence[item.ID] = item
	}
	var hostID string
	for _, asset := range result.Assets {
		if asset.Type == "host" && asset.Address == "192.0.2.17" {
			hostID = asset.ID
		}
	}
	if hostID == "" {
		t.Fatalf("host asset missing: %#v", result.Assets)
	}
	for _, finding := range result.Findings {
		if finding.Asset != hostID || finding.EvidenceID == "" || finding.EvidenceID != evidence[finding.EvidenceID].ID || finding.SourceTool != "nmap" || finding.Confidence <= 0 || finding.Remediation == "" {
			t.Errorf("script finding lacks host, evidence, provenance, confidence or remediation: %#v", finding)
		}
		if finding.CVE != "" || finding.CVSS != nil {
			t.Errorf("Nmap script finding invented CVE/CVSS: %#v", finding)
		}
	}
	allOutput, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(allOutput), "unrecognized-test-script") {
		t.Errorf("unknown scripts must not produce normalized records or findings: %s", allOutput)
	}
}

func decodeTestScripts(t *testing.T, raw json.RawMessage) []struct {
	ID     string
	Output string
} {
	t.Helper()
	var scripts []struct {
		ID     string
		Output string
	}
	if len(raw) == 0 {
		t.Fatal("script results are missing")
	}
	if err := json.Unmarshal(raw, &scripts); err != nil {
		t.Fatalf("decode script results: %v", err)
	}
	return scripts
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
	if strings.Contains(joined, "-A") || len(targets) != 1 || targets[0] != "192.0.2.10" {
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

func TestBuildArgsEnablesIPv6ScanningForIPv6Targets(t *testing.T) {
	task := scanner.Task{
		Target: target.Target{Kind: target.KindAddress, Host: "2001:db8::10"},
		Port:   443, Rate: 5, Concurrency: 2, Preset: "standard",
	}
	args, targets, err := BuildArgs(task, []string{"2001:db8::10"})
	if err != nil {
		t.Fatalf("BuildArgs(): %v", err)
	}
	if !containsArg(args, "-6") {
		t.Fatalf("IPv6 Nmap invocation is missing -6: %v", args)
	}
	if len(targets) != 1 || targets[0] != "2001:db8::10" {
		t.Fatalf("IPv6 targets = %v, want the authorized IPv6 endpoint", targets)
	}

	task.Target = target.Target{Kind: target.KindAddress, Host: "192.0.2.10"}
	ipv4Args, _, err := BuildArgs(task, []string{"192.0.2.10"})
	if err != nil {
		t.Fatalf("BuildArgs(IPv4): %v", err)
	}
	if containsArg(ipv4Args, "-6") {
		t.Fatalf("IPv4 Nmap invocation unexpectedly enables IPv6: %v", ipv4Args)
	}
}

func TestBuildArgsRejectsMixedIPFamiliesForOneNmapInvocation(t *testing.T) {
	task := scanner.Task{
		Target: target.Target{Kind: target.KindAddress, Host: "192.0.2.10"},
		Port:   443, Rate: 5, Concurrency: 2, Preset: "standard",
	}
	if _, _, err := BuildArgs(task, []string{"192.0.2.10", "2001:db8::10"}); err == nil || !strings.Contains(err.Error(), "address families") {
		t.Fatalf("BuildArgs(mixed IP families) error = %v, want an explicit family separation error", err)
	}
}

func containsArg(args []string, wanted string) bool {
	for _, arg := range args {
		if arg == wanted {
			return true
		}
	}
	return false
}

func TestBuildArgsSelectsFixedNSEScriptsByPreset(t *testing.T) {
	tests := []struct {
		name    string
		preset  string
		scripts string
	}{
		{name: "standard", preset: "standard", scripts: "smb-protocols,smb2-security-mode,ssh2-enum-algos"},
		{name: "deep", preset: "deep", scripts: "rdp-enum-encryption,smb-protocols,smb-security-mode,smb2-security-mode,ssh2-enum-algos"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			task := scanner.Task{
				Target: target.Target{Kind: target.KindAddress, Host: "192.0.2.10"},
				Port:   445, Rate: 5, Concurrency: 2, Preset: test.preset,
			}
			args, _, err := BuildArgs(task, []string{"192.0.2.10"})
			if err != nil {
				t.Fatalf("BuildArgs(): %v", err)
			}
			if got := argValue(args, "--script"); got != test.scripts {
				t.Errorf("Nmap selected scripts = %q, want exact allowlist %q", got, test.scripts)
			}
			if got := argValue(args, "--script-timeout"); got != "10s" {
				t.Errorf("script timeout = %q, want 10s", got)
			}
			for _, arg := range args {
				if arg == "-sC" || arg == "--script-args" || arg == "--script-args-file" {
					t.Errorf("Nmap args contain an unreviewed script selector or argument option %q", arg)
				}
			}
			if args[len(args)-1] != "192.0.2.10" || args[len(args)-2] != "--" {
				t.Fatalf("targets are not separated from options: %v", args)
			}
		})
	}
}

func argValue(args []string, name string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			return args[i+1]
		}
	}
	return ""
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
	for _, evidence := range result.Evidence {
		if strings.Contains(evidence.Content, "tcp/80") && strings.Count(evidence.Content, "version=") != 1 {
			t.Fatalf("Nmap service version was duplicated in evidence: %q", evidence.Content)
		}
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

func TestAdapterRunsIPv4AndIPv6TargetsInSeparateNmapInvocations(t *testing.T) {
	workspace := t.TempDir()
	argsPath := filepath.Join(workspace, "nmap-args.txt")
	binaryPath := filepath.Join(workspace, "nmap")
	fixture := `<nmaprun scanner="nmap">
<host><status state="up"/><address addr="192.0.2.10" addrtype="ipv4"/><ports><port protocol="tcp" portid="80"><state state="open"/><service name="http"/></port></ports></host>
<host><status state="up"/><address addr="2001:db8::10" addrtype="ipv6"/><ports><port protocol="tcp" portid="80"><state state="open"/><service name="http"/></port></ports></host>
</nmaprun>`
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\ncat <<'PENTAGRA_XML'\n%s\nPENTAGRA_XML\n", argsPath, fixture)
	if err := os.WriteFile(binaryPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	toolStatus := toolmanager.ToolStatus{ToolID: "nmap", Status: toolmanager.StatusInstalled, Version: "7.95", Path: binaryPath}
	runner := &scanner.ProcessRunner{Tools: statusResolverStub{status: toolStatus}, Workspace: workspace}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "dual-stack Nmap test", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"dual.example.test"}, IPs: []string{"192.0.2.10", "2001:db8::10"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 5, MaxConcurrency: 1, MaxHosts: 2,
			AllowedPorts: []int{80}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"}, AllowedCategories: []string{"network"},
		},
	}
	task := scanner.Task{
		ModuleID: "network-service-audit", Target: target.Target{Kind: target.KindDomain, Host: "dual.example.test"},
		Port: 80, Action: scope.ActionActive, Category: "network", Method: "NETWORK_SERVICE_AUDIT",
		Rate: 1, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: 5 * time.Second,
		AuthorizedScope: authorized,
	}
	gate := &countingRequestGate{}
	ctx := requestgate.With(context.Background(), gate)
	result := (Adapter{Runner: runner, Resolver: resolverStub{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("2001:db8::10")}}}).Run(ctx, task)
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("dual-stack Nmap status=%s reason=%q", result.Status, result.Reason)
	}
	seenHosts := map[string]bool{}
	for _, asset := range result.Assets {
		if asset.Type == "host" {
			seenHosts[asset.Address] = true
		}
	}
	if len(seenHosts) != 2 || !seenHosts["192.0.2.10"] || !seenHosts["2001:db8::10"] {
		t.Fatalf("dual-stack Nmap host assets = %#v, want both authorized addresses", seenHosts)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatalf("read invocation arguments: %v", err)
	}
	invocations := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(invocations) != 2 {
		t.Fatalf("Nmap invocation count = %d, want one per address family: %q", len(invocations), data)
	}
	if gate.calls != 1 {
		t.Errorf("shared request gate consumed %d times between address-family invocations, want 1", gate.calls)
	}
	if strings.Contains(invocations[0], "-6") || !strings.Contains(invocations[0], "192.0.2.10") {
		t.Errorf("IPv4 invocation arguments = %q", invocations[0])
	}
	if !strings.Contains(" "+invocations[1]+" ", " -6 ") || !strings.Contains(invocations[1], "2001:db8::10") {
		t.Errorf("IPv6 invocation arguments = %q", invocations[1])
	}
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

func TestNmapDomainResolutionHonorsPerTaskResolvedAddressBudget(t *testing.T) {
	task := scanner.Task{
		Target: target.Target{Kind: target.KindDomain, Host: "edge.example.org"},
		Port:   443, Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 1, Concurrency: 1, HostsRequested: 1, MaxResolvedAddresses: 1,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "bounded domain resolution", Authorized: true},
			Targets:    scope.Targets{Domains: []string{"edge.example.org"}, IPs: []string{"192.0.2.10", "192.0.2.11", "192.0.2.12"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 5, AllowedPorts: []int{443}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"}, AllowedCategories: []string{"network"}},
		},
	}
	adapter := Adapter{Resolver: resolverStub{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11"), netip.MustParseAddr("192.0.2.12")}}}
	got, omitted, status, reason := adapter.authorizedTargets(context.Background(), task)
	if status != "" || reason != "" || omitted != 2 || len(got) != 1 || got[0] != "192.0.2.10" {
		t.Fatalf("resolved targets = %v omitted=%d status=%s reason=%q, want one scoped address within budget", got, omitted, status, reason)
	}
}
