package autodetect

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"penta/internal/scope"
	"penta/internal/target"
)

type recordingDialer struct {
	addresses []string
	inner     ContextDialer
}

func (d *recordingDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.addresses = append(d.addresses, address)
	return d.inner.DialContext(ctx, network, address)
}

type blockingDialer struct{}

func (blockingDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func endpointForTest(t *testing.T, endpoint string) (target.Target, netip.Addr, int) {
	t.Helper()
	parsed, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	host, portText, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		t.Fatal(err)
	}
	return target.Target{Kind: target.KindAddress, Host: ip.String(), Scheme: parsed.Scheme}, ip, port
}

func TestHTTPProbeSendsHEADWithoutBody(t *testing.T) {
	var method, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		requestBody, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		body = string(requestBody)
		w.Header().Set("Server", "nginx/1.25.2")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	targetValue, ip, port := endpointForTest(t, server.URL)
	dialer := &recordingDialer{inner: &net.Dialer{Timeout: time.Second}}
	got := (EndpointProber{Authorizer: &fakeAuthorizer{}, Dialer: dialer}).ProbeHTTP(context.Background(), targetValue, ip, "http", port)
	if got.Status != ProbeStatusComplete || got.StatusCode != http.StatusOK {
		t.Fatalf("HTTP observation = %#v", got)
	}
	if method != http.MethodHead || body != "" {
		t.Fatalf("request method/body = %q/%q", method, body)
	}
	if got.Headers["Server"] != "nginx/1.25.2" {
		t.Errorf("allowlisted Server header missing: %#v", got.Headers)
	}
	if len(dialer.addresses) != 1 || !strings.HasPrefix(dialer.addresses[0], "127.0.0.1:") {
		t.Fatalf("probe did not pin dial to loopback IP: %#v", dialer.addresses)
	}
}

func TestHTTPProbeDoesNotFollowRedirect(t *testing.T) {
	secondRequests := 0
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { secondRequests++ }))
	defer second.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		http.Redirect(w, request, second.URL+"/next?token=redirect-secret", http.StatusFound)
	}))
	defer first.Close()
	targetValue, ip, port := endpointForTest(t, first.URL)
	got := (EndpointProber{Authorizer: &fakeAuthorizer{}}).ProbeHTTP(context.Background(), targetValue, ip, "http", port)
	if got.StatusCode != http.StatusFound || secondRequests != 0 {
		t.Fatalf("redirect status/target requests = %d/%d", got.StatusCode, secondRequests)
	}
	if strings.Contains(got.RedirectURL, "redirect-secret") || !strings.Contains(got.RedirectURL, "[REDACTED]") {
		t.Fatalf("redirect evidence was not redacted: %q", got.RedirectURL)
	}
}

func TestHTTPProbePinsAllowedIP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	targetValue, ip, port := endpointForTest(t, server.URL)
	dialer := &recordingDialer{inner: &net.Dialer{Timeout: time.Second}}
	got := (EndpointProber{Authorizer: &fakeAuthorizer{}, Dialer: dialer}).ProbeHTTP(context.Background(), targetValue, ip, "http", port)
	if got.Status != ProbeStatusComplete || len(dialer.addresses) != 1 {
		t.Fatalf("probe/dials = %#v/%v", got, dialer.addresses)
	}
	want := net.JoinHostPort(ip.String(), strconv.Itoa(port))
	if dialer.addresses[0] != want {
		t.Fatalf("dialed %q, want pinned %q", dialer.addresses[0], want)
	}
}

func TestProbeDenialPreventsDial(t *testing.T) {
	dialer := &recordingDialer{inner: &net.Dialer{Timeout: time.Second}}
	targetValue := target.Target{Kind: target.KindAddress, Host: "192.0.2.50", Scheme: "http"}
	got := (EndpointProber{Authorizer: &fakeAuthorizer{denyAt: 1}, Dialer: dialer}).ProbeHTTP(
		context.Background(), targetValue, netip.MustParseAddr("192.0.2.50"), "http", 80,
	)
	if got.Status != ProbeStatusDenied || len(dialer.addresses) != 0 {
		t.Fatalf("denied probe performed network I/O: %#v dials=%v", got, dialer.addresses)
	}
}

func TestHTTPSProbeRechecksScopeImmediatelyBeforeDial(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	targetValue, ip, port := endpointForTest(t, server.URL)
	dialer := &recordingDialer{inner: &net.Dialer{Timeout: time.Second}}
	// The first two checks are preflight; deny the repeated HTTP check made
	// inside DialContext immediately before the socket is opened.
	authorizer := &fakeAuthorizer{denyAt: 4}
	got := (EndpointProber{Authorizer: authorizer, Dialer: dialer}).ProbeHTTP(context.Background(), targetValue, ip, "https", port)
	if got.Status != ProbeStatusDenied || len(dialer.addresses) != 0 {
		t.Fatalf("probe did not recheck scope before its dial: %#v dials=%v", got, dialer.addresses)
	}
}

func TestProbeRejectsOutOfScopeResolvedIP(t *testing.T) {
	port := 8080
	auditScope := scope.Scope{
		Engagement: scope.Engagement{Name: "test", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"allowed.example"}},
		Policy: scope.Policy{
			Passive: true, ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{port}, AllowedMethods: []string{"HEAD"}, AllowedCategories: []string{"http"},
		},
	}
	dialer := &recordingDialer{inner: &net.Dialer{Timeout: time.Second}}
	targetValue := target.Target{Kind: target.KindDomain, Host: "allowed.example", Scheme: "http"}
	got := (EndpointProber{Authorizer: auditScope, Dialer: dialer}).ProbeHTTP(
		context.Background(), targetValue, netip.MustParseAddr("192.0.2.100"), "http", port,
	)
	if got.Status != ProbeStatusDenied || len(dialer.addresses) != 0 {
		t.Fatalf("out-of-scope DNS answer was probed: %#v dials=%v", got, dialer.addresses)
	}
}

func TestTLSProbeRecordsCertificateValidity(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	targetValue, ip, port := endpointForTest(t, server.URL)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	got := (EndpointProber{Authorizer: &fakeAuthorizer{}, Roots: roots}).ProbeTLS(context.Background(), targetValue, ip, port)
	if got.Status != ProbeStatusComplete || !got.Verified {
		t.Fatalf("trusted TLS observation = %#v", got)
	}
	if got.Protocol == "" || got.CipherSuite == "" || got.NotAfter.IsZero() || len(got.IPAddresses) == 0 {
		t.Fatalf("TLS metadata is incomplete: %#v", got)
	}
}

func TestTLSProbeRecordsInvalidCertificateWithoutTrustingIt(t *testing.T) {
	applicationRequests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		applicationRequests++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	targetValue, ip, port := endpointForTest(t, server.URL)
	got := (EndpointProber{Authorizer: &fakeAuthorizer{}}).ProbeTLS(context.Background(), targetValue, ip, port)
	if got.Status != ProbeStatusComplete || got.Verified || got.VerifyError == "" || got.NotAfter.IsZero() || applicationRequests != 0 {
		t.Fatalf("invalid certificate should be recorded with metadata and a failed verification: %#v", got)
	}
}

func TestProbeHasBoundedTimeout(t *testing.T) {
	targetValue := target.Target{Kind: target.KindAddress, Host: "192.0.2.51", Scheme: "https"}
	started := time.Now()
	got := (EndpointProber{Authorizer: &fakeAuthorizer{}, Dialer: blockingDialer{}, Timeout: 50 * time.Millisecond}).ProbeTLS(
		context.Background(), targetValue, netip.MustParseAddr("192.0.2.51"), 443,
	)
	if got.Status != ProbeStatusUnavailable || time.Since(started) > time.Second {
		t.Fatalf("probe timeout was not bounded: elapsed=%v observation=%#v", time.Since(started), got)
	}
}
