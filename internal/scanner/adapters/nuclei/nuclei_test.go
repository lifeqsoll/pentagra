package nuclei

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
	toolmanager "penta/internal/tools"
)

const nucleiFixture = `{"template-id":"penta-health-endpoint","info":{"name":"Public health endpoint","severity":"info","description":"Health metadata is publicly reachable"},"type":"http","host":"https://example.org","matched-at":"https://example.org/health?token=secret","matcher-name":"status","timestamp":"2026-11-30T00:00:00Z","curl-command":"curl https://example.org/health?token=secret","request":"secret request","response":"secret response"}`

func TestParseNucleiJSONLRetainsValidRecordsAndDropsRawFields(t *testing.T) {
	input := nucleiFixture + "\nnot-json\n{\"template-id\":\"penta-openapi\",\"info\":{\"name\":\"OpenAPI\",\"severity\":\"low\"},\"matched-at\":\"https://example.org/openapi.json\"}\n"
	records, err := ParseJSONL([]byte(input))
	if err == nil || len(records) != 2 {
		t.Fatalf("ParseJSONL() records=%#v err=%v", records, err)
	}
	if records[0].TemplateID != "penta-health-endpoint" || records[0].Info.Name != "Public health endpoint" || records[0].Info.Severity != "info" {
		t.Fatalf("Nuclei fields were not parsed: %#v", records[0])
	}
	if strings.Contains(records[0].MatchedAt, "token=") {
		t.Fatalf("raw secrets or query were retained: %#v", records[0])
	}
}

func TestNucleiArgsPinLocalTemplatesAndDisableUpdatesAndCallbacks(t *testing.T) {
	workspace := t.TempDir()
	root := filepath.Join(workspace, "templates", "nuclei-safe")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "health.yaml"), []byte(safeTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	args, err := BuildArgs(workspace, root, scanner.Task{
		Target: target.Target{Kind: target.KindDomain, Host: "example.org", Scheme: "https", Port: 443},
		Port:   443, Rate: 3, Concurrency: 2, Preset: "standard",
	}, "https://example.org", "penta-safe-v1")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, expected := range []string{"-u https://example.org", "-jsonl", "-t " + root, "-duc", "-no-interactsh", "-omit-raw", "-disable-redirects", "-rl 3", "-c 2", "-timeout 8", "-retries 0"} {
		if !strings.Contains(joined, expected) {
			t.Errorf("Nuclei args %q missing %q", joined, expected)
		}
	}
	for _, forbidden := range []string{"-update", "-ut", "interactsh-url", "-fuzz", "-headless"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("Nuclei args contain disallowed option %q: %s", forbidden, joined)
		}
	}
	if severity := args[findArg(t, args, "-severity")+1]; severity != "info,low" {
		t.Fatalf("standard Nuclei severity = %q, want info,low", severity)
	}
	deepTask := scanner.Task{
		Target: target.Target{Kind: target.KindDomain, Host: "example.org", Scheme: "https", Port: 443},
		Port:   443, Rate: 3, Concurrency: 2, Preset: "deep",
	}
	deepArgs, err := BuildArgs(workspace, root, deepTask, "https://example.org", "penta-safe-v1")
	if err != nil {
		t.Fatalf("BuildArgs(deep): %v", err)
	}
	if severity := deepArgs[findArg(t, deepArgs, "-severity")+1]; severity != "info,low,medium" {
		t.Fatalf("deep Nuclei severity = %q, want info,low,medium", severity)
	}
}

func findArg(t *testing.T, args []string, value string) int {
	t.Helper()
	for i, arg := range args {
		if arg == value {
			if i+1 >= len(args) {
				t.Fatalf("argument %q has no value in %v", value, args)
			}
			return i
		}
	}
	t.Fatalf("argument %q missing from %v", value, args)
	return -1
}

func TestValidateTemplateRootRejectsOutsideAndUnsafeTemplates(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "bad.yaml"), []byte(safeTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateTemplateRoot(workspace, outside); err == nil {
		t.Fatal("template root outside workspace was accepted")
	}
	root := filepath.Join(workspace, "templates")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	unsafe := strings.Replace(safeTemplate, "method: HEAD", "method: POST", 1)
	if err := os.WriteFile(filepath.Join(root, "unsafe.yaml"), []byte(unsafe), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateTemplateRoot(workspace, root); err == nil {
		t.Fatal("unsafe template method was accepted")
	}
}

func TestNucleiRejectsTemplateWorkspaceDifferentFromRunnerWorkspace(t *testing.T) {
	workspace := t.TempDir()
	otherWorkspace := t.TempDir()
	result := (Adapter{Runner: &scanner.ProcessRunner{Workspace: workspace}, Workspace: otherWorkspace}).Run(context.Background(), scanner.Task{})
	if result.Status != report.ExecutionFailedStart || !strings.Contains(result.Reason, "workspace") {
		t.Fatalf("Nuclei accepted mismatched workspaces: %#v", result)
	}
}

func TestNucleiAdapterMeasuresFixtureParsingAndNormalization(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("shell helper fixture is Unix-specific")
	}
	workspace := t.TempDir()
	root := filepath.Join(workspace, "templates", "nuclei-safe")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "health.yaml"), []byte(safeTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(workspace, "nuclei-fixture")
	output := `{"template-id":"penta-health-endpoint","info":{"name":"Health endpoint","severity":"info"},"type":"http","host":"127.0.0.1","matched-at":"http://127.0.0.1/health"}`
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' '"+output+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	task := scanner.Task{
		ModuleID: "web-template-audit", Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1", Scheme: "http", Port: 80},
		Port: 80, Action: scope.ActionActive, Method: "NUCLEI_HTTP_SAFE", Category: "vulnerability",
		Rate: 1, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "local Nuclei timing fixture", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{80}, AllowedMethods: []string{"NUCLEI_HTTP_SAFE"}, AllowedCategories: []string{"vulnerability"}},
		},
	}
	result := (Adapter{
		Runner:    &scanner.ProcessRunner{Tools: nucleiInstalledToolResolver{path: binary}, Workspace: workspace},
		Workspace: workspace, TemplateRoot: root,
	}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || result.ParsingDuration <= 0 || result.NormalizationDuration <= 0 {
		t.Fatalf("Nuclei fixture outcome = status %s, parse %s, normalize %s, reason %q", result.Status, result.ParsingDuration, result.NormalizationDuration, result.Reason)
	}
}

func TestNucleiDeniesOutOfScopeTargetAndDNSAnswerBeforeToolStart(t *testing.T) {
	workspace := t.TempDir()
	root := filepath.Join(workspace, "templates", "nuclei-safe")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "health.yaml"), []byte(safeTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name              string
		host              string
		resolvedAddresses []netip.Addr
		wantResolveCalls  int
	}{
		{name: "domain excluded by current scope", host: "outside.example.test"},
		{name: "DNS answer excluded by current scope", host: "example.org", resolvedAddresses: []netip.Addr{netip.MustParseAddr("192.0.2.11")}, wantResolveCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			toolResolver := &nucleiToolResolverProbe{}
			resolver := &nucleiResolverProbe{addresses: test.resolvedAddresses}
			adapter := Adapter{
				Runner: &scanner.ProcessRunner{Tools: toolResolver, Workspace: workspace}, Resolver: resolver,
				Workspace: workspace, TemplateRoot: root,
			}
			task := scanner.Task{
				ModuleID: "web-template-audit", Target: target.Target{Kind: target.KindDomain, Host: test.host, Scheme: "https", Port: 443},
				Port: 443, Action: scope.ActionActive, Method: "NUCLEI_HTTP_SAFE", Category: "vulnerability",
				Rate: 5, Concurrency: 2, HostsRequested: 1, Preset: "standard", Timeout: 5 * time.Second,
				AuthorizedScope: scope.Scope{
					Engagement: scope.Engagement{Name: "Nuclei scope fixture", Authorized: true},
					Targets:    scope.Targets{Domains: []string{"example.org"}, IPs: []string{"192.0.2.10"}},
					Policy:     scope.Policy{ActiveScanning: true, MaxRate: 5, MaxConcurrency: 2, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"NUCLEI_HTTP_SAFE"}, AllowedCategories: []string{"vulnerability"}},
				},
			}
			result := adapter.Run(context.Background(), task)
			if result.Status != report.ExecutionDeniedScope || resolver.calls != test.wantResolveCalls || toolResolver.calls != 0 {
				t.Fatalf("scope denial reached an unauthorized phase: status=%s resolver_calls=%d tool_calls=%d reason=%q", result.Status, resolver.calls, toolResolver.calls, result.Reason)
			}
		})
	}
}

type nucleiResolverProbe struct {
	addresses []netip.Addr
	calls     int
}

func (resolver *nucleiResolverProbe) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	resolver.calls++
	return append([]netip.Addr(nil), resolver.addresses...), nil
}

type nucleiToolResolverProbe struct{ calls int }

type nucleiInstalledToolResolver struct{ path string }

func (resolver nucleiInstalledToolResolver) StatusForIDs(_ context.Context, ids []string) ([]toolmanager.ToolStatus, error) {
	if len(ids) != 1 || ids[0] != "nuclei" {
		return nil, fmt.Errorf("unexpected Tool Manager IDs: %v", ids)
	}
	return []toolmanager.ToolStatus{{ToolID: "nuclei", Status: toolmanager.StatusInstalled, Version: "fixture-1", Path: resolver.path}}, nil
}

func (resolver *nucleiToolResolverProbe) StatusForIDs(_ context.Context, ids []string) ([]toolmanager.ToolStatus, error) {
	resolver.calls++
	if len(ids) != 1 || ids[0] != "nuclei" {
		return nil, fmt.Errorf("unexpected Tool Manager IDs: %v", ids)
	}
	return []toolmanager.ToolStatus{{ToolID: "nuclei", Status: toolmanager.StatusInstalled}}, nil
}

func TestRepositorySafeTemplateSetIsExplicitAndVersioned(t *testing.T) {
	workspace, err := filepath.Abs("../../../../")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(workspace, "templates", "nuclei-safe")
	version, err := TemplateVersion(workspace, root)
	if err != nil {
		t.Fatalf("repository templates rejected: %v", err)
	}
	if !strings.HasPrefix(version, "penta-safe-") {
		t.Fatalf("template version = %q", version)
	}
}

func TestNucleiAdapterRunsPinnedTemplatesAgainstLoopbackWhenToolAvailable(t *testing.T) {
	workspace := t.TempDir()
	root := filepath.Join(workspace, "templates", "nuclei-safe")
	if err := copyTemplateSet(root); err != nil {
		t.Fatal(err)
	}
	var allHead atomic.Bool
	allHead.Store(true)
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requestCount.Add(1)
		if request.Method != http.MethodHead {
			allHead.Store(false)
		}
		if request.URL.Path == "/health" {
			response.WriteHeader(http.StatusOK)
			return
		}
		response.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	parsed, err := target.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port := parsed[0].Port
	registry, err := toolmanager.LoadFS(toolmanager.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	manager := &toolmanager.Manager{Registry: registry, Root: workspace, ManagedDir: filepath.Join(workspace, ".local", "tools")}
	statuses, err := manager.StatusForIDs(context.Background(), []string{"nuclei"})
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Status != toolmanager.StatusInstalled {
		t.Skip("Nuclei is not installed and verified by Tool Manager")
	}
	scanScope := scope.Scope{
		Engagement: scope.Engagement{Name: "Nuclei loopback", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 5, MaxConcurrency: 2, MaxHosts: 1, AllowedPorts: []int{port}, AllowedMethods: []string{"NUCLEI_HTTP_SAFE"}, AllowedCategories: []string{"vulnerability"}},
	}
	task := scanner.Task{ModuleID: "web-template-audit", Target: parsed[0], Port: port, Action: scope.ActionActive, Method: "NUCLEI_HTTP_SAFE", Category: "vulnerability", Rate: 5, Concurrency: 2, HostsRequested: 1, Preset: "standard", Timeout: 20 * time.Second, AuthorizedScope: scanScope}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	result := (Adapter{Runner: &scanner.ProcessRunner{Tools: manager, Workspace: workspace}, Workspace: workspace, TemplateRoot: root}).Run(ctx, task)
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Nuclei loopback status=%s reason=%q", result.Status, result.Reason)
	}
	if !allHead.Load() || requestCount.Load() == 0 {
		t.Fatalf("Nuclei did not limit requests to HEAD; count=%d allHead=%v", requestCount.Load(), allHead.Load())
	}
	if len(result.Findings) == 0 || len(result.Evidence) == 0 {
		t.Fatalf("Nuclei loopback returned no normalized findings: %#v", result)
	}
}

func copyTemplateSet(destination string) error {
	workspace, err := filepath.Abs("../../../../")
	if err != nil {
		return err
	}
	source := filepath.Join(workspace, "templates", "nuclei-safe")
	entries, err := os.ReadDir(source)
	if err != nil {
		return fmt.Errorf("read repository template set: %w", err)
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(source, entry.Name()))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(destination, entry.Name()), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func TestNormalizeNucleiDropsQueriesAndRawOutputAndLinksFinding(t *testing.T) {
	records, err := ParseJSONL([]byte(nucleiFixture))
	if err != nil {
		t.Fatal(err)
	}
	result := Normalize(scanner.Task{ModuleID: "web-template-audit", Target: target.Target{Kind: target.KindDomain, Host: "example.org", Scheme: "https", Port: 443}}, records, "penta-safe-v1")
	if len(result.Findings) != 1 || len(result.Evidence) != 1 || len(result.Relations) == 0 {
		t.Fatalf("Nuclei output is incomplete: %#v", result)
	}
	if strings.Contains(result.Evidence[0].Content+result.Evidence[0].Summary, "secret") || strings.Contains(result.Findings[0].Description, "secret") {
		t.Fatalf("Nuclei raw or query data leaked: %#v", result)
	}
	serialized := report.Report{GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"https://example.org"}}, Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations}
	if err := report.WriteJSON(&strings.Builder{}, serialized); err != nil {
		t.Fatalf("Nuclei normalized output violates report schema: %v", err)
	}
}

const safeTemplate = `id: penta-health-endpoint
info:
  name: Public health endpoint
  author: PENTA
  severity: info
  description: Health metadata endpoint is publicly reachable
http:
  - method: HEAD
    path:
      - "{{BaseURL}}/health"
    matchers:
      - type: status
        status:
          - 200
`
