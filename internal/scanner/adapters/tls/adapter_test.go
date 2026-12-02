package tls

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestAdapterCollectsVerifiedTLSMetadataAndGraphRelationsOnLoopback(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	port := server.Listener.Addr().(*net.TCPAddr).Port
	task := tlsTask(port)
	result := (Adapter{RootCAs: roots, Pacer: immediateTLSPacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Evidence) == 0 || len(result.Assets) < 3 {
		t.Fatalf("TLS audit result = %#v", result)
	}
	var terminates bool
	for _, relation := range result.Relations {
		terminates = terminates || relation.Type == report.RelationTerminatesTLS
	}
	if !terminates {
		t.Fatalf("TERMINATES_TLS relation missing: %#v", result.Relations)
	}
	serialized := report.Report{GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"localhost"}}, Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations}
	if err := report.WriteJSON(&strings.Builder{}, serialized); err != nil {
		t.Fatalf("TLS output violates report schema: %v", err)
	}
}

func TestAdapterRejectsOutOfScopeDNSAddresses(t *testing.T) {
	task := tlsTask(443)
	task.Target = target.Target{Kind: target.KindAddress, Host: "127.0.0.1", Scheme: "https", Port: 443}
	task.AuthorizedScope.Targets.Domains = nil
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.1"}
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope {
		t.Fatalf("out-of-scope TLS address status=%s reason=%q", result.Status, result.Reason)
	}
}

func TestAdapterRejectsOutOfScopeResolvedIPBeforeAnyTLSProbe(t *testing.T) {
	port := 443
	task := tlsTask(port)
	task.Target = target.Target{Kind: target.KindDomain, Host: "scan.example.test", Scheme: "https", Port: port}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"scan.example.test"}}
	pacer := &recordingTLSPacer{}
	result := (Adapter{Resolver: fixedTLSResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}, Pacer: pacer}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || pacer.calls != 0 {
		t.Fatalf("out-of-scope resolved IP status=%s calls=%d reason=%q", result.Status, pacer.calls, result.Reason)
	}
}

func TestAdapterReportsAuthorizedDNSAddressesBeyondPerTaskBound(t *testing.T) {
	server := newTLSMatrixServer(t, tls.VersionTLS12, tls.VersionTLS12, nil, nil)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	task := tlsTask(port)
	task.Target = target.Target{Kind: target.KindDomain, Host: "scan.example.test", Scheme: "https", Port: port}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"scan.example.test"}, IPs: []string{"127.0.0.1", "127.0.0.2"}}
	result := (Adapter{Resolver: fixedTLSResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.2"), netip.MustParseAddr("127.0.0.1")}}, Pacer: immediateTLSPacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "1 authorized TLS address") {
		t.Fatalf("multi-address TLS status=%s reason=%q", result.Status, result.Reason)
	}
}

func TestAdapterReportsProtocolAndCipherMatrix(t *testing.T) {
	server := newTLSMatrixServer(t, tls.VersionTLS12, tls.VersionTLS12, nil, nil)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	pacer := &recordingTLSPacer{}
	task := tlsTask(server.Listener.Addr().(*net.TCPAddr).Port)
	task.Timeout = 20 * time.Second
	result := (Adapter{RootCAs: roots, Pacer: pacer}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("TLS matrix status=%s reason=%q", result.Status, result.Reason)
	}
	content := tlsMatrixContent(t, result)
	for _, value := range []string{"TLS 1.0", "TLS 1.1", "TLS 1.2", "TLS 1.3", "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256", "protocols", "cipher_suites"} {
		if !strings.Contains(content, value) {
			t.Errorf("TLS matrix evidence does not contain %q: %s", value, content)
		}
	}
	if pacer.calls != 10 {
		t.Fatalf("TLS pacer called %d times, want bounded ten-probe matrix", pacer.calls)
	}
}

func TestAdapterReportsLegacyProtocolAcceptanceAndTLS13Support(t *testing.T) {
	server := newTLSMatrixServer(t, tls.VersionTLS10, tls.VersionTLS13, []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}, []tls.Certificate{newRSATLSCertificate(t)})
	result := (Adapter{Pacer: immediateTLSPacer{}}).Run(context.Background(), tlsTask(server.Listener.Addr().(*net.TCPAddr).Port))
	if !containsFinding(result.Findings, "Legacy TLS protocol accepted") {
		t.Fatalf("legacy TLS acceptance finding missing: %#v", result.Findings)
	}
	content := tlsMatrixContent(t, result)
	if !strings.Contains(content, `"version":"TLS 1.3","result":"supported"`) {
		t.Fatalf("TLS 1.3 support missing from matrix: %s", content)
	}
}

func TestAdapterClassifiesNonNegotiatedProtocolWithoutClaimingUnsupported(t *testing.T) {
	server := newTLSMatrixServer(t, tls.VersionTLS13, tls.VersionTLS13, nil, nil)
	result := (Adapter{Pacer: immediateTLSPacer{}}).Run(context.Background(), tlsTask(server.Listener.Addr().(*net.TCPAddr).Port))
	content := tlsMatrixContent(t, result)
	if !strings.Contains(content, `"version":"TLS 1.2","result":"not_negotiated"`) {
		t.Fatalf("TLS 1.2 non-negotiation was not recorded truthfully: %s", content)
	}
	if strings.Contains(content, `"version":"TLS 1.2","result":"unsupported"`) {
		t.Fatalf("probe made an unsupported claim from a generic handshake failure: %s", content)
	}
}

func TestAdapterReportsWeakTLS12CipherAcceptance(t *testing.T) {
	certificate := newRSATLSCertificate(t)
	server := newTLSMatrixServer(t, tls.VersionTLS12, tls.VersionTLS12, []uint16{tls.TLS_RSA_WITH_AES_128_CBC_SHA}, []tls.Certificate{certificate})
	result := (Adapter{Pacer: immediateTLSPacer{}}).Run(context.Background(), tlsTask(server.Listener.Addr().(*net.TCPAddr).Port))
	if !containsFinding(result.Findings, "Weak TLS cipher suite accepted") {
		t.Fatalf("weak cipher finding missing: %#v", result.Findings)
	}
	content := tlsMatrixContent(t, result)
	if !strings.Contains(content, `"suite":"TLS_RSA_WITH_AES_128_CBC_SHA","result":"supported"`) {
		t.Fatalf("weak cipher acceptance evidence missing: %s", content)
	}
	serialized := &strings.Builder{}
	if err := report.WriteJSON(serialized, report.Report{GeneratedAt: time.Now().UTC(), Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations}); err != nil {
		t.Fatalf("TLS weak-cipher result violates report schema: %v", err)
	}
}

func TestAdapterCancellationStopsTLSMatrixBetweenConnections(t *testing.T) {
	server := newTLSMatrixServer(t, tls.VersionTLS12, tls.VersionTLS13, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	pacer := &cancelOnSecondTLSPacer{cancel: cancel}
	result := (Adapter{Pacer: pacer}).Run(ctx, tlsTask(server.Listener.Addr().(*net.TCPAddr).Port))
	if result.Status != report.ExecutionCancelled || pacer.calls != 2 {
		t.Fatalf("cancelled TLS matrix status=%s calls=%d reason=%q", result.Status, pacer.calls, result.Reason)
	}
}

func TestAdapterTaskDeadlineStopsBeforeFirstTLSConnection(t *testing.T) {
	server := newTLSMatrixServer(t, tls.VersionTLS12, tls.VersionTLS13, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	result := (Adapter{Pacer: contextWaitTLSPacer{}}).Run(ctx, tlsTask(server.Listener.Addr().(*net.TCPAddr).Port))
	if result.Status != report.ExecutionFailedTimeout {
		t.Fatalf("TLS task deadline status=%s reason=%q", result.Status, result.Reason)
	}
}

func TestAdapterReportsSANMismatchAndPeerCertificateMetadata(t *testing.T) {
	certificate := newRSATLSCertificateWith(t, []string{"present.example.test"}, time.Now().Add(24*time.Hour))
	server := newTLSMatrixServer(t, tls.VersionTLS12, tls.VersionTLS12, nil, []tls.Certificate{certificate})
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	port := server.Listener.Addr().(*net.TCPAddr).Port
	task := tlsTask(port)
	task.Target = target.Target{Kind: target.KindDomain, Host: "requested.example.test", Scheme: "https", Port: port}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"requested.example.test"}, IPs: []string{"127.0.0.1"}}
	result := (Adapter{Resolver: fixedTLSResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}, RootCAs: roots, Pacer: immediateTLSPacer{}}).Run(context.Background(), task)
	if !containsFinding(result.Findings, "TLS certificate validation failed") {
		t.Fatalf("SAN mismatch did not produce a certificate validation finding: result=%#v", result)
	}
	content := tlsEvidenceContent(t, result)
	for _, want := range []string{"certificate_hostname_mismatch", "dns_sans=present.example.test", "peer_certificate_count=1", "verified_chain_count=0"} {
		if !strings.Contains(content, want) {
			t.Errorf("TLS evidence does not contain %q: %s", want, content)
		}
	}
}

func TestAdapterReportsNearExpiryAndVerifiedChainMetadata(t *testing.T) {
	host := "expiry.example.test"
	certificate := newRSATLSCertificateWith(t, []string{host}, time.Now().Add(48*time.Hour))
	server := newTLSMatrixServer(t, tls.VersionTLS12, tls.VersionTLS12, nil, []tls.Certificate{certificate})
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	port := server.Listener.Addr().(*net.TCPAddr).Port
	task := tlsTask(port)
	task.Target = target.Target{Kind: target.KindDomain, Host: host, Scheme: "https", Port: port}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{host}, IPs: []string{"127.0.0.1"}}
	result := (Adapter{Resolver: fixedTLSResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}, RootCAs: roots, Pacer: immediateTLSPacer{}}).Run(context.Background(), task)
	if !containsFinding(result.Findings, "TLS certificate expires soon") {
		t.Fatalf("near-expiry certificate finding missing: %#v", result.Findings)
	}
	content := tlsEvidenceContent(t, result)
	for _, want := range []string{"not_after=", "dns_sans=" + host, "peer_certificate_count=1", "verified_chain_count=1"} {
		if !strings.Contains(content, want) {
			t.Errorf("TLS certificate metadata does not contain %q: %s", want, content)
		}
	}
}

func TestAdapterReportsExpiredCertificateAndUnverifiedPeerMetadata(t *testing.T) {
	host := "expired.example.test"
	certificate := newRSATLSCertificateWith(t, []string{host}, time.Now().Add(-time.Hour))
	server := newTLSMatrixServer(t, tls.VersionTLS12, tls.VersionTLS12, nil, []tls.Certificate{certificate})
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	port := server.Listener.Addr().(*net.TCPAddr).Port
	task := tlsTask(port)
	task.Target = target.Target{Kind: target.KindDomain, Host: host, Scheme: "https", Port: port}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{host}, IPs: []string{"127.0.0.1"}}
	result := (Adapter{Resolver: fixedTLSResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}, RootCAs: roots, Pacer: immediateTLSPacer{}}).Run(context.Background(), task)
	if !containsFinding(result.Findings, "TLS certificate validation failed") || !containsFinding(result.Findings, "TLS certificate expires soon") {
		t.Fatalf("expired certificate findings missing: %#v", result.Findings)
	}
	content := tlsEvidenceContent(t, result)
	if !strings.Contains(content, "detail=certificate_expired") || !strings.Contains(content, "dns_sans="+host) || !strings.Contains(content, "peer_certificate_count=1") {
		t.Fatalf("expired peer certificate metadata was not retained: %s", content)
	}
}

func TestAdapterPinsTLSMatrixToInitialAuthorizedDNSAddress(t *testing.T) {
	host := "pinned.example.test"
	certificate := newRSATLSCertificateWith(t, []string{host}, time.Now().Add(24*time.Hour))
	server := newTLSMatrixServer(t, tls.VersionTLS12, tls.VersionTLS12, nil, []tls.Certificate{certificate})
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	port := server.Listener.Addr().(*net.TCPAddr).Port
	task := tlsTask(port)
	task.Target = target.Target{Kind: target.KindDomain, Host: host, Scheme: "https", Port: port}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{host}, IPs: []string{"127.0.0.1"}}
	resolver := &changingTLSResolver{}
	result := (Adapter{Resolver: resolver, RootCAs: roots, Pacer: immediateTLSPacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || resolver.calls != 1 {
		t.Fatalf("TLS matrix did not stay pinned to its initial authorized DNS answer: status=%s reason=%q lookups=%d", result.Status, result.Reason, resolver.calls)
	}
}

func tlsMatrixContent(t *testing.T, result scanner.ModuleResult) string {
	t.Helper()
	for _, evidence := range result.Evidence {
		if evidence.Kind == "tls_probe_matrix" {
			return evidence.Content
		}
	}
	t.Fatalf("TLS probe-matrix evidence missing: %#v", result.Evidence)
	return ""
}

func tlsEvidenceContent(t *testing.T, result scanner.ModuleResult) string {
	t.Helper()
	for _, evidence := range result.Evidence {
		if evidence.Kind == "tls_metadata" {
			return evidence.Content
		}
	}
	t.Fatalf("TLS metadata evidence missing: %#v", result.Evidence)
	return ""
}

func newTLSMatrixServer(t *testing.T, minVersion, maxVersion uint16, cipherSuites []uint16, certificates []tls.Certificate) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.TLS = &tls.Config{MinVersion: minVersion, MaxVersion: maxVersion, CipherSuites: cipherSuites, Certificates: certificates}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func newRSATLSCertificate(t *testing.T) tls.Certificate {
	return newRSATLSCertificateWith(t, []string{"localhost"}, time.Now().Add(time.Hour))
}

func newRSATLSCertificateWith(t *testing.T, dnsNames []string, notAfter time.Time) tls.Certificate {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "legacy-cn.example.test"}, DNSNames: append([]string(nil), dnsNames...),
		NotBefore: now.Add(-time.Hour), NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey, Leaf: leaf}
}

type changingTLSResolver struct{ calls int }

func (resolver *changingTLSResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	resolver.calls++
	if resolver.calls == 1 {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	return []netip.Addr{netip.MustParseAddr("198.51.100.10")}, nil
}

func containsFinding(findings []report.Finding, title string) bool {
	for _, finding := range findings {
		if finding.Title == title {
			return true
		}
	}
	return false
}

type immediateTLSPacer struct{}

func (immediateTLSPacer) Wait(ctx context.Context) error { return ctx.Err() }

type contextWaitTLSPacer struct{}

func (contextWaitTLSPacer) Wait(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

type recordingTLSPacer struct{ calls int }

func (pacer *recordingTLSPacer) Wait(ctx context.Context) error {
	pacer.calls++
	return ctx.Err()
}

type cancelOnSecondTLSPacer struct {
	calls  int
	cancel context.CancelFunc
}

type fixedTLSResolver struct{ addresses []netip.Addr }

func (resolver fixedTLSResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return resolver.addresses, nil
}

func (pacer *cancelOnSecondTLSPacer) Wait(ctx context.Context) error {
	pacer.calls++
	if pacer.calls == 2 {
		pacer.cancel()
	}
	return ctx.Err()
}

func tlsTask(port int) scanner.Task {
	return scanner.Task{
		ModuleID: "tls-audit", Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1", Scheme: "https", Port: port},
		Port: port, Action: scope.ActionActive, Method: "TLS_HANDSHAKE", Category: "tls", Rate: 1, Concurrency: 1, HostsRequested: 1, Timeout: 3 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "TLS loopback", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{port}, AllowedMethods: []string{"TLS_HANDSHAKE"}, AllowedCategories: []string{"tls"}},
		},
	}
}
