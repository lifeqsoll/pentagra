package audit

import (
	"context"
	"net"
	"testing"
	"time"

	"penta/internal/autodetect"
	"penta/internal/scope"
	"penta/internal/target"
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

type localInventoryStub struct{ calls int }

func (s *localInventoryStub) Collect(context.Context) (LocalSnapshot, error) {
	s.calls++
	return LocalSnapshot{Kernel: "test"}, nil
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
