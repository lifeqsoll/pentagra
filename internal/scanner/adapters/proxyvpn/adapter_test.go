package proxyvpn

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"penta/internal/autodetect"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestPanelAdapterLinksLowConfidenceCandidateToExactHeaderEvidence(t *testing.T) {
	endpoint := target.Target{Kind: target.KindDomain, Host: "panel.example.test"}
	result := fixtureDetection(endpoint, "X-Powered-By", "Marzban panel", true)
	adapter := PanelAdapter{Detector: detectionFunc(func(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error) {
		return result, nil
	})}

	got := adapter.Run(context.Background(), panelTask(endpoint))
	if got.Status != report.ExecutionCompleted {
		t.Fatalf("Run() status = %s, reason %q", got.Status, got.Reason)
	}
	if len(got.Assets) != 2 || len(got.Assets[0].Services) != 1 || got.Assets[1].Type != "management_panel_candidate" {
		t.Fatalf("panel graph assets = %#v", got.Assets)
	}
	candidate := got.Assets[1]
	if candidate.Name != "Marzban" || candidate.Confidence != 0 || candidate.ConfidenceClass != report.ConfidenceSelfReported || candidate.VerificationStatus != report.VerificationUnverified || candidate.ConfidenceRationale == "" || candidate.Source == "" || len(candidate.EvidenceIDs) != 1 {
		t.Fatalf("panel candidate provenance/confidence = %#v", candidate)
	}
	if len(got.Evidence) != 2 || got.Evidence[0].Kind != "http_response" || got.Evidence[1].Kind != "http_header" {
		t.Fatalf("panel evidence = %#v", got.Evidence)
	}
	if candidate.EvidenceIDs[0] != got.Evidence[1].ID {
		t.Fatalf("candidate is not linked to its exact header evidence: candidate=%#v evidence=%#v", candidate, got.Evidence)
	}
	if got.Evidence[1].SourceType != report.EvidenceSourceSelfReported || got.Evidence[1].CollectorID == "" || got.Evidence[1].ConfidenceClass != report.ConfidenceSelfReported {
		t.Fatalf("candidate header evidence lacks self-reported provenance: %#v", got.Evidence[1])
	}
	if len(got.Relations) < 2 {
		t.Fatalf("panel graph relations = %#v", got.Relations)
	}
	if err := report.WriteJSON(&bytes.Buffer{}, report.Report{GeneratedAt: time.Now().UTC(), Assets: got.Assets, Evidence: got.Evidence, Relations: got.Relations}); err != nil {
		t.Fatalf("normalized panel graph is invalid: %v", err)
	}
}

func TestPanelAdapterDoesNotInferCandidateWithoutMatchingEvidence(t *testing.T) {
	endpoint := target.Target{Kind: target.KindDomain, Host: "panel.example.test"}
	detection := fixtureDetection(endpoint, "Server", "3x-ui", false)
	adapter := PanelAdapter{Detector: detectionFunc(func(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error) {
		return detection, nil
	})}

	got := adapter.Run(context.Background(), panelTask(endpoint))
	if got.Status != report.ExecutionCompleted {
		t.Fatalf("Run() status = %s, reason %q", got.Status, got.Reason)
	}
	for _, asset := range got.Assets {
		if asset.Type == "management_panel_candidate" {
			t.Fatalf("candidate was inferred without exact header evidence: %#v", asset)
		}
	}
}

func TestPanelAdapterRedactsHeaderSecretsAndReportsUnavailableProbeAsPartial(t *testing.T) {
	endpoint := target.Target{Kind: target.KindDomain, Host: "panel.example.test"}
	result := fixtureDetection(endpoint, "X-Powered-By", "Marzban token=fixture-panel-secret", true)
	result.Targets[0].HTTP[0].Status = autodetect.ProbeStatusUnavailable
	result.Targets[0].HTTP[0].Error = "header token=fixture-panel-secret"
	adapter := PanelAdapter{Detector: detectionFunc(func(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error) {
		return result, nil
	})}

	got := adapter.Run(context.Background(), panelTask(endpoint))
	if got.Status != report.ExecutionPartial {
		t.Fatalf("Run() status = %s, want partial for unavailable HTTP probe", got.Status)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "fixture-panel-secret") {
		t.Fatalf("panel report leaked secret header content: %s", encoded)
	}
}

func TestPanelAdapterValidatesTaskBeforeCallingDetector(t *testing.T) {
	called := false
	adapter := PanelAdapter{Detector: detectionFunc(func(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error) {
		called = true
		return autodetect.DetectionResult{}, nil
	})}
	task := panelTask(target.Target{Kind: target.KindDomain, Host: "panel.example.test"})
	task.AuthorizedScope.Policy.AllowedPorts = nil

	got := adapter.Run(context.Background(), task)
	if got.Status != report.ExecutionDeniedScope || called {
		t.Fatalf("Run() = %#v, detector called=%t; want scope denial before detection", got, called)
	}
}

func TestPanelAdapterRunsScopedHTTPHEADOnLoopback(t *testing.T) {
	var method string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		method = request.Method
		writer.Header().Set("X-Powered-By", "Remnawave")
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := target.Target{Kind: target.KindDomain, Host: "panel.example.test"}
	task := panelTask(endpoint)
	task.Port = port
	task.AuthorizedScope.Targets.IPs = []string{"127.0.0.1"}
	task.AuthorizedScope.Policy.Passive = true
	task.AuthorizedScope.Policy.AllowedPorts = []int{port}
	task.MaxResolvedAddresses = 1
	engine := autodetect.NewEngine()
	engine.Resolver = loopbackResolver{}
	engine.Pacer = immediatePacer{}
	engine.Interval = 0
	result := (PanelAdapter{Detector: engine}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial {
		t.Fatalf("loopback panel scan status = %s, want partial because one DNS answer is out of scope; reason %q", result.Status, result.Reason)
	}
	if method != http.MethodHead {
		t.Fatalf("loopback request method = %q, want HEAD", method)
	}
	if len(result.Assets) < 2 || result.Assets[len(result.Assets)-1].Type != "management_panel_candidate" || result.Assets[len(result.Assets)-1].Name != "Remnawave" {
		t.Fatalf("loopback response did not produce evidence-backed Remnawave candidate: %#v", result.Assets)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "10.0.0.1") {
		t.Fatalf("out-of-scope DNS answer was retained in panel report: %s", encoded)
	}
}

func TestPanelAdapterDeniesWhenDNSHasNoInScopeAddress(t *testing.T) {
	endpoint := target.Target{Kind: target.KindDomain, Host: "panel.example.test"}
	task := panelTask(endpoint)
	task.AuthorizedScope.Policy.Passive = true
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.25"}
	engine := autodetect.NewEngine()
	engine.Resolver = outOfScopeResolver{}
	engine.Pacer = immediatePacer{}
	result := (PanelAdapter{Detector: engine}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope {
		t.Fatalf("panel scan with no in-scope DNS answer = %s / %q, want denied_scope", result.Status, result.Reason)
	}
}

func fixtureDetection(endpoint target.Target, header, value string, withEvidence bool) autodetect.DetectionResult {
	collectedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	result := autodetect.DetectionResult{
		GeneratedAt: collectedAt,
		Targets: []autodetect.TargetDetection{{Target: endpoint, Status: "observed", HTTP: []autodetect.HTTPObservation{{
			Target: endpoint.Host, Address: "192.0.2.15", Scheme: "https", Port: 443, Method: "HEAD", Status: autodetect.ProbeStatusComplete,
			StatusCode: 200, Headers: map[string]string{header: value}, CollectedAt: collectedAt,
		}}}},
	}
	if withEvidence {
		result.Evidence = []autodetect.Evidence{
			{ID: "ev-0001", Kind: "http_response", Target: endpoint.Host, Source: "HTTP HEAD", Summary: "HTTP HEAD returned status code 200; response body was not read", CollectedAt: collectedAt},
			{ID: "ev-0002", Kind: "http_header", Target: endpoint.Host, Source: "HTTP response header", Summary: header + " header reports " + value, CollectedAt: collectedAt},
		}
	}
	return result
}

type detectionFunc func(context.Context, []target.Target, scope.Scope) (autodetect.DetectionResult, error)

func (function detectionFunc) Detect(ctx context.Context, targets []target.Target, authorized scope.Scope) (autodetect.DetectionResult, error) {
	return function(ctx, targets, authorized)
}

func panelTask(endpoint target.Target) scanner.Task {
	return scanner.Task{
		ID: "panel-task", ModuleID: "panel-fingerprint", ProfileID: "proxy-vpn", Target: endpoint, Port: 443,
		Action: scope.ActionActive, Category: "http", Method: "HEAD", Rate: 1, Concurrency: 1, HostsRequested: 1,
		Timeout: 15 * time.Second, AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "authorized panel fixture", Authorized: true},
			Targets:    scope.Targets{Domains: []string{endpoint.Host}},
			Policy: scope.Policy{ActiveScanning: true, MaxHosts: 4, MaxRate: 1, MaxConcurrency: 1,
				AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "TLS_HANDSHAKE"}, AllowedCategories: []string{"http", "tls", "dns"}},
		},
	}
}

type loopbackResolver struct{}

func (loopbackResolver) LookupIP(_ context.Context, network, _ string) ([]net.IP, error) {
	if network == "ip6" {
		return nil, nil
	}
	return []net.IP{net.ParseIP("10.0.0.1"), net.ParseIP("127.0.0.1")}, nil
}

func (loopbackResolver) LookupCNAME(context.Context, string) (string, error) { return "", nil }
func (loopbackResolver) LookupNS(context.Context, string) ([]*net.NS, error) { return nil, nil }
func (loopbackResolver) LookupMX(context.Context, string) ([]*net.MX, error) { return nil, nil }

type outOfScopeResolver struct{}

func (outOfScopeResolver) LookupIP(context.Context, string, string) ([]net.IP, error) {
	return []net.IP{net.ParseIP("10.0.0.10")}, nil
}

func (outOfScopeResolver) LookupCNAME(context.Context, string) (string, error) { return "", nil }
func (outOfScopeResolver) LookupNS(context.Context, string) ([]*net.NS, error) { return nil, nil }
func (outOfScopeResolver) LookupMX(context.Context, string) ([]*net.MX, error) { return nil, nil }

type immediatePacer struct{}

func (immediatePacer) Wait(ctx context.Context) error { return ctx.Err() }
