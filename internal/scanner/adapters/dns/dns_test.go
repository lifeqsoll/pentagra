package dns

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
	"penta/internal/tools"
)

const dnsxFixture = `{"host":"example.org","a":["192.0.2.10"],"aaaa":["2001:db8::10"],"cname":[],"ns":["ns1.example.org"],"mx":["10 mail.example.org"],"txt":["v=spf1 -all"],"soa":["ns1.example.org hostmaster.example.org 1 3600 600 604800 300"],"caa":["0 issue letsencrypt.org"]}`

func TestParseDNSXJSONLRetainsValidRecordsAroundMalformedLines(t *testing.T) {
	input := dnsxFixture + "\nnot-json\n{\"host\":\"empty.example.org\",\"a\":[]}\n"
	records, err := ParseDNSXJSONL([]byte(input))
	if err == nil || len(records) != 2 {
		t.Fatalf("ParseDNSXJSONL() records=%#v err=%v", records, err)
	}
	if records[0].Host != "example.org" || len(records[0].A) != 1 || len(records[0].AAAA) != 1 || len(records[0].TXT) != 1 || len(records[0].MX) != 1 {
		t.Fatalf("DNS record fields were not parsed: %#v", records[0])
	}
}

func TestDNSXBuildArgsUsesStructuredSafeQueries(t *testing.T) {
	args, err := DNSXArgs(5, 2)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, expected := range []string{"-l -", "-a", "-aaaa", "-cname", "-ns", "-mx", "-txt", "-soa", "-caa", "-j", "-omit-raw", "-duc", "-rl 5", "-t 2"} {
		if !strings.Contains(joined, expected) {
			t.Errorf("dnsx args %q missing %q", joined, expected)
		}
	}
	for _, forbidden := range []string{"-w", "-axfr", "-trace", "-wd"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("dnsx args contain disallowed option %q: %s", forbidden, joined)
		}
	}
}

func TestDNSAdaptersPropagatePerToolMissingStatus(t *testing.T) {
	for _, adapterCase := range []struct {
		name, module, method, tool string
		adapter                    scanner.Adapter
	}{
		{"dnsx", "dns-inventory", "DNS_QUERY", "dnsx", DNSXAdapter{Runner: missingToolRunner(t, "dnsx")}},
		{"subfinder", "passive-subdomain-discovery", "SUBDOMAIN_DISCOVERY", "subfinder", SubfinderAdapter{Runner: missingToolRunner(t, "subfinder")}},
	} {
		t.Run(adapterCase.name, func(t *testing.T) {
			task := scanner.Task{ModuleID: adapterCase.module, Target: target.Target{Kind: target.KindDomain, Host: "example.org"}, Action: scope.ActionPassive, Category: "dns", Method: adapterCase.method, Rate: 5, Concurrency: 1, HostsRequested: 1, MaxDiscoveredHosts: 7, AuthorizedScope: dnsScope()}
			result := adapterCase.adapter.Run(context.Background(), task)
			if result.Status != report.ExecutionSkippedMissingTool || !strings.Contains(result.Reason, "Tool Manager") {
				t.Fatalf("%s result = %#v, want explicit Tool Manager missing status", adapterCase.name, result)
			}
		})
	}
}

func TestDNSAdaptersMeasureProcessOutputParsingAndNormalization(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("shell helper fixture is Unix-specific")
	}
	for _, test := range []struct {
		name, module, method, tool, output string
		adapter                            func(*scanner.ProcessRunner) scanner.Adapter
	}{
		{name: "dnsx", module: "dns-inventory", method: "DNS_QUERY", tool: "dnsx", output: dnsxFixture, adapter: func(runner *scanner.ProcessRunner) scanner.Adapter { return DNSXAdapter{Runner: runner} }},
		{name: "subfinder", module: "passive-subdomain-discovery", method: "SUBDOMAIN_DISCOVERY", tool: "subfinder", output: `{"host":"api.example.org","source":"fixture"}`, adapter: func(runner *scanner.ProcessRunner) scanner.Adapter { return SubfinderAdapter{Runner: runner} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			binary := filepath.Join(workspace, test.tool+"-fixture")
			script := "#!/bin/sh\nprintf '%s\\n' '" + test.output + "'\n"
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			resolver := dnsInstalledToolResolver{id: test.tool, path: binary}
			runner := &scanner.ProcessRunner{Tools: resolver, Workspace: workspace}
			task := scanner.Task{
				ModuleID: test.module, Target: target.Target{Kind: target.KindDomain, Host: "example.org"},
				Action: scope.ActionPassive, Category: "dns", Method: test.method,
				Rate: 5, Concurrency: 1, HostsRequested: 1, MaxDiscoveredHosts: 7, Timeout: time.Second, AuthorizedScope: dnsScope(),
			}
			result := test.adapter(runner).Run(context.Background(), task)
			if result.Status != report.ExecutionCompleted || result.ParsingDuration <= 0 || result.NormalizationDuration <= 0 {
				t.Fatalf("%s output phase outcome = status %s, parse %s, normalize %s, reason %q", test.tool, result.Status, result.ParsingDuration, result.NormalizationDuration, result.Reason)
			}
		})
	}
}

func TestDNSAdaptersDenyOutOfScopeTargetBeforeToolResolution(t *testing.T) {
	for _, adapterCase := range []struct {
		name, module, method string
		adapter              func(*scanner.ProcessRunner) scanner.Adapter
	}{
		{name: "dnsx", module: "dns-inventory", method: "DNS_QUERY", adapter: func(runner *scanner.ProcessRunner) scanner.Adapter { return DNSXAdapter{Runner: runner} }},
		{name: "subfinder", module: "passive-subdomain-discovery", method: "SUBDOMAIN_DISCOVERY", adapter: func(runner *scanner.ProcessRunner) scanner.Adapter { return SubfinderAdapter{Runner: runner} }},
	} {
		t.Run(adapterCase.name, func(t *testing.T) {
			resolver := &countingToolStatusResolver{}
			runner := &scanner.ProcessRunner{Tools: resolver, Workspace: t.TempDir()}
			task := scanner.Task{
				ModuleID: adapterCase.module, Target: target.Target{Kind: target.KindDomain, Host: "outside.example.test"},
				Action: scope.ActionPassive, Category: "dns", Method: adapterCase.method,
				Rate: 5, Concurrency: 1, HostsRequested: 1, MaxDiscoveredHosts: 7, AuthorizedScope: dnsScope(),
			}
			result := adapterCase.adapter(runner).Run(context.Background(), task)
			if result.Status != report.ExecutionDeniedScope || resolver.calls != 0 {
				t.Fatalf("out-of-scope DNS target reached Tool Manager: status=%s calls=%d reason=%q", result.Status, resolver.calls, result.Reason)
			}
		})
	}
}

func TestSubfinderRequiresSubdomainPolicyBeforeToolResolution(t *testing.T) {
	resolver := &countingToolStatusResolver{}
	runner := &scanner.ProcessRunner{Tools: resolver, Workspace: t.TempDir()}
	authorized := dnsScope()
	authorized.Policy.SubdomainDiscovery = false
	task := scanner.Task{
		ModuleID: "passive-subdomain-discovery", Target: target.Target{Kind: target.KindDomain, Host: "example.org"},
		Action: scope.ActionPassive, Category: "dns", Method: "SUBDOMAIN_DISCOVERY",
		Rate: 5, Concurrency: 1, HostsRequested: 1, MaxDiscoveredHosts: 7, AuthorizedScope: authorized,
	}

	result := (SubfinderAdapter{Runner: runner}).Run(context.Background(), task)

	if result.Status != report.ExecutionDeniedScope || resolver.calls != 0 {
		t.Fatalf("subfinder ran without subdomain discovery permission: status=%s calls=%d reason=%q", result.Status, resolver.calls, result.Reason)
	}
}

type countingToolStatusResolver struct{ calls int }

func (resolver *countingToolStatusResolver) StatusForIDs(_ context.Context, ids []string) ([]tools.ToolStatus, error) {
	resolver.calls++
	if len(ids) != 1 {
		return nil, fmt.Errorf("unexpected Tool Manager IDs: %v", ids)
	}
	return []tools.ToolStatus{{ToolID: ids[0], Status: tools.StatusMissing}}, nil
}

type missingToolResolver struct{ id string }

type dnsInstalledToolResolver struct{ id, path string }

func (resolver dnsInstalledToolResolver) StatusForIDs(_ context.Context, ids []string) ([]tools.ToolStatus, error) {
	if len(ids) != 1 || ids[0] != resolver.id {
		return nil, fmt.Errorf("unexpected Tool Manager IDs: %v", ids)
	}
	return []tools.ToolStatus{{ToolID: resolver.id, Status: tools.StatusInstalled, Version: "fixture-1", Path: resolver.path}}, nil
}

func (resolver missingToolResolver) StatusForIDs(_ context.Context, ids []string) ([]tools.ToolStatus, error) {
	if len(ids) != 1 || ids[0] != resolver.id {
		return nil, fmt.Errorf("unexpected Tool Manager ID: %v", ids)
	}
	return []tools.ToolStatus{{ToolID: resolver.id, Status: tools.StatusMissing}}, nil
}

func missingToolRunner(t *testing.T, toolID string) *scanner.ProcessRunner {
	t.Helper()
	return &scanner.ProcessRunner{Tools: missingToolResolver{id: toolID}, Workspace: t.TempDir()}
}

func TestParseSubfinderJSONLAndRejectOutOfScopeNamesDuringNormalization(t *testing.T) {
	input := "{\"host\":\"api.example.org\",\"sources\":[\"crtsh\",\"dnsdumpster\"]}\n{\"host\":\"outside.test\",\"source\":\"crtsh\"}\n"
	records, err := ParseSubfinderJSONL([]byte(input))
	if err != nil || len(records) != 2 || len(records[0].Sources) != 2 {
		t.Fatalf("ParseSubfinderJSONL() records=%#v err=%v", records, err)
	}
	task := scanner.Task{
		Target: target.Target{Kind: target.KindDomain, Host: "example.org"}, Action: scope.ActionPassive,
		Category: "dns", Method: "SUBDOMAIN_DISCOVERY", Rate: 5, Concurrency: 1, HostsRequested: 1, MaxDiscoveredHosts: 7,
		AuthorizedScope: dnsScope(),
	}
	result := NormalizeSubdomains(task, records)
	if result.Status != report.ExecutionCompleted || len(result.Assets) != 1 || result.Assets[0].Name != "api.example.org" {
		t.Fatalf("out-of-scope names were not filtered: %#v", result)
	}
	if len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Content, "crtsh") {
		t.Fatalf("source evidence missing: %#v", result.Evidence)
	}
}

func TestNormalizeSubdomainsKeepsRootWithinScopeMaxHosts(t *testing.T) {
	task := scanner.Task{
		Target: target.Target{Kind: target.KindDomain, Host: "example.org"}, Action: scope.ActionPassive,
		Category: "dns", Method: "SUBDOMAIN_DISCOVERY", Rate: 5, Concurrency: 1, HostsRequested: 1, MaxDiscoveredHosts: 7,
		AuthorizedScope: dnsScope(),
	}
	records := make([]Subdomain, 8)
	for i := range records {
		records[i] = Subdomain{Host: fmt.Sprintf("host-%d.example.org", i)}
	}
	result := NormalizeSubdomains(task, records)
	if len(result.Assets) != 7 || result.Reason == "" {
		t.Fatalf("max_hosts=8 should leave room for the root target: assets=%d reason=%q", len(result.Assets), result.Reason)
	}
}

func TestNormalizeDNSXCreatesResolutionRelationsAndReportValidEvidence(t *testing.T) {
	task := scanner.Task{ModuleID: "dns-inventory", Target: target.Target{Kind: target.KindDomain, Host: "example.org"}}
	parsed, err := ParseDNSXJSONL([]byte(dnsxFixture))
	if err != nil {
		t.Fatal(err)
	}
	result := NormalizeDNSX(task, parsed)
	if len(result.Assets) < 3 || len(result.Evidence) == 0 || len(result.Relations) < 2 {
		t.Fatalf("normalized DNS result is incomplete: %#v", result)
	}
	var resolutions int
	for _, relation := range result.Relations {
		if relation.Type == report.RelationResolvesTo {
			resolutions++
		}
	}
	if resolutions < 2 {
		t.Fatalf("A/AAAA relations missing: %#v", result.Relations)
	}
	reportValue := report.Report{GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"example.org"}}, Assets: result.Assets, Evidence: result.Evidence, Relations: result.Relations}
	if err := report.WriteJSON(&strings.Builder{}, reportValue); err != nil {
		t.Fatalf("normalized result violates report schema: %v", err)
	}
}

func dnsScope() scope.Scope {
	return scope.Scope{
		Engagement: scope.Engagement{Name: "DNS fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"example.org", "*.example.org"}},
		Policy:     scope.Policy{Passive: true, ActiveScanning: true, SubdomainDiscovery: true, MaxRate: 5, MaxConcurrency: 2, MaxHosts: 8, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "TLS_HANDSHAKE", "NUCLEI_HTTP_SAFE"}, AllowedCategories: []string{"dns", "http", "tls", "vulnerability"}},
	}
}
