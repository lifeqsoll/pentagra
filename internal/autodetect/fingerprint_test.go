package autodetect

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"penta/internal/profiles"
	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/target"
	builtinprofiles "penta/profiles"
)

type noOpPacer struct{}

func (noOpPacer) Wait(context.Context) error { return nil }

type failingDialer struct{}

func (failingDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("test dial unavailable")
}

func TestFingerprintRequiresEvidence(t *testing.T) {
	fingerprints := fingerprintHTTP(HTTPObservation{
		Target: "example.org", Status: ProbeStatusComplete, StatusCode: http.StatusOK,
		Headers: map[string]string{"Server": "nginx/1.25"},
	}, "", nil)
	if len(fingerprints) != 0 {
		t.Fatalf("fingerprint without supporting evidence = %#v", fingerprints)
	}
}

func TestFingerprintRecordsLimitations(t *testing.T) {
	fingerprints := fingerprintHTTP(HTTPObservation{
		Target: "example.org", Status: ProbeStatusComplete, StatusCode: http.StatusOK,
		Headers: map[string]string{"Server": "nginx/1.25"},
	}, "ev-http-1", map[string]string{"Server": "ev-server-1"})
	for _, fingerprint := range fingerprints {
		if fingerprint.Name == "Nginx (self-reported)" {
			if len(fingerprint.EvidenceIDs) == 0 || len(fingerprint.Limitations) == 0 || !strings.Contains(strings.Join(fingerprint.Limitations, " "), "spoofed") {
				t.Fatalf("banner fingerprint must identify evidence and its limitation: %#v", fingerprint)
			}
			return
		}
	}
	t.Fatalf("no Nginx fingerprint: %#v", fingerprints)
}

func TestFingerprintUsesQualitativeConfidence(t *testing.T) {
	fingerprints := fingerprintHTTP(HTTPObservation{
		Target: "example.org", Status: ProbeStatusComplete, StatusCode: http.StatusOK,
		Headers: map[string]string{"Server": "nginx/1.25"},
	}, "ev-http-1", map[string]string{"Server": "ev-server-1"})
	for _, fingerprint := range fingerprints {
		if fingerprint.Confidence != 0 {
			t.Errorf("fingerprint retained an uncalibrated numeric score: %#v", fingerprint)
		}
		if fingerprint.Category == "web_server" && (fingerprint.ConfidenceClass != report.ConfidenceSelfReported || fingerprint.VerificationStatus != report.VerificationUnverified) {
			t.Errorf("self-reported server banner assessment = %#v", fingerprint)
		}
		if fingerprint.Category == "web_endpoint" && (fingerprint.ConfidenceClass != report.ConfidenceVerified || fingerprint.VerificationStatus != report.VerificationVerified) {
			t.Errorf("direct HTTP response assessment = %#v", fingerprint)
		}
	}
}

func TestDuplicateObservationsDoNotInflateConfidence(t *testing.T) {
	duplicate := Fingerprint{
		Name: "HTTP endpoint", Target: "example.org", Category: "web_endpoint", ConfidenceClass: report.ConfidenceVerified,
		VerificationStatus: report.VerificationVerified,
		EvidenceIDs:        []string{"ev-0001"}, Source: "HTTP HEAD response",
	}
	merged := mergeFingerprints([]Fingerprint{duplicate, duplicate})
	if len(merged) != 1 || merged[0].Confidence != 0 || merged[0].ConfidenceClass != report.ConfidenceVerified || len(merged[0].EvidenceIDs) != 1 {
		t.Fatalf("duplicate fingerprint changed confidence or evidence: %#v", merged)
	}
	registry, err := profiles.LoadFS(builtinprofiles.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	secondTarget := duplicate
	secondTarget.Target = "other.example"
	recommendations := recommendProfiles(registry, []Fingerprint{duplicate, secondTarget})
	if len(recommendations) != 1 || recommendations[0].ProfileID != "web-application" {
		t.Fatalf("generic HTTP evidence should recommend only the matching profile: %#v", recommendations)
	}
	for _, recommendation := range recommendations {
		if recommendation.Confidence != 0 || recommendation.ConfidenceClass != report.ConfidenceVerified {
			t.Errorf("duplicate endpoints changed qualitative assessment for %s: %#v", recommendation.ProfileID, recommendation)
		}
	}
}

func TestEngineEvidenceIDsAreGloballyUnique(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer second.Close()
	port := func(serverURL string) int {
		_, portText, err := net.SplitHostPort(strings.TrimPrefix(serverURL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		value, err := strconv.Atoi(portText)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	firstPort, secondPort := port(first.URL), port(second.URL)
	targets := []target.Target{
		{Kind: target.KindAddress, Host: "127.0.0.1", Port: firstPort},
		{Kind: target.KindAddress, Host: "127.0.0.1", Port: secondPort},
	}
	auditScope := authorizedScope([]string{"127.0.0.1"}, nil, []int{firstPort, secondPort}, []string{"http"}, []string{"HEAD"})
	engine := Engine{Prober: EndpointProber{Dialer: &net.Dialer{Timeout: time.Second}}, Pacer: noOpPacer{}}
	result, err := engine.Detect(context.Background(), targets, auditScope)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, evidence := range result.Evidence {
		if seen[evidence.ID] {
			t.Fatalf("duplicate evidence ID %q: %#v", evidence.ID, result.Evidence)
		}
		seen[evidence.ID] = true
	}
	if len(seen) < 2 {
		t.Fatalf("expected evidence from both loopback services, got %#v", result.Evidence)
	}
}

func TestEnginePreservesUnknownInfrastructure(t *testing.T) {
	address := netip.MustParseAddr("192.0.2.33")
	auditScope := authorizedScope([]string{"192.0.2.33"}, nil, []int{80, 443}, []string{"http", "tls", "dns"}, []string{"HEAD", "TLS_HANDSHAKE"})
	engine := Engine{Prober: EndpointProber{Dialer: failingDialer{}}, Pacer: noOpPacer{}}
	result, err := engine.Detect(context.Background(), []target.Target{{Kind: target.KindAddress, Host: address.String()}}, auditScope)
	if err != nil {
		t.Fatal(err)
	}
	for _, unknown := range []string{"database", "vpn", "operating_system", "identity", "cloud", "cms", "api_protocol", "graphql", "soap", "oauth_oidc_saml", "websocket"} {
		if !containsString(result.Unknown, unknown) {
			t.Errorf("unknown category %q was dropped: %#v", unknown, result.Unknown)
		}
	}
}

func TestEngineCancelsProbesAtScopeDeadline(t *testing.T) {
	now := time.Now().UTC()
	authorized := authorizedScope([]string{"127.0.0.1"}, nil, []int{80, 443}, []string{"http", "tls"}, []string{"HEAD", "TLS_HANDSHAKE"})
	authorized.Policy.TimeWindows = []scope.TimeWindow{{
		Start: now.Add(-time.Second).Format(time.RFC3339Nano),
		End:   now.Add(50 * time.Millisecond).Format(time.RFC3339Nano),
	}}
	var dialCalls int
	engine := Engine{
		Prober: EndpointProber{Dialer: countingFailedDialer{calls: &dialCalls}},
		Pacer:  delayedContextPacer{delay: 100 * time.Millisecond},
	}
	if _, err := engine.Detect(context.Background(), []target.Target{{Kind: target.KindAddress, Host: "127.0.0.1"}}, authorized); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Detect(): %v", err)
	}
	if dialCalls != 0 {
		t.Fatalf("probe dialed %d time(s) after waiting past the scope deadline", dialCalls)
	}
}

func TestEngineCapsResolvedAddressesToScopeHostBudget(t *testing.T) {
	resolver := &fakeResolver{ips: []net.IP{
		net.ParseIP("198.51.100.10"),
		net.ParseIP("198.51.100.11"),
		net.ParseIP("198.51.100.12"),
	}}
	dialer := &recordingDialer{inner: failingDialer{}}
	authorized := authorizedScope([]string{"example.test"}, []string{"198.51.100.0/24"}, []int{80, 443}, []string{"dns", "http", "tls"}, []string{"HEAD", "TLS_HANDSHAKE"})
	authorized.Policy.MaxHosts = 1
	engine := Engine{Resolver: resolver, Prober: EndpointProber{Dialer: dialer}, Pacer: noOpPacer{}}
	endpoint, err := target.Parse("example.test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Detect(context.Background(), endpoint, authorized); err != nil {
		t.Fatalf("Detect(): %v", err)
	}
	probedHosts := make(map[string]struct{})
	for _, address := range dialer.addresses {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			t.Fatalf("split probed endpoint %q: %v", address, err)
		}
		probedHosts[host] = struct{}{}
	}
	if len(probedHosts) > authorized.Policy.MaxHosts {
		t.Fatalf("probed %d resolved hosts with max_hosts=%d: %#v", len(probedHosts), authorized.Policy.MaxHosts, dialer.addresses)
	}
}

type countingFailedDialer struct{ calls *int }

func (dialer countingFailedDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	*dialer.calls++
	return nil, errors.New("test dial unavailable")
}

type delayedContextPacer struct{ delay time.Duration }

func (pacer delayedContextPacer) Wait(ctx context.Context) error {
	timer := time.NewTimer(pacer.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func TestEngineRecommendsOnlyRegisteredProfiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Server", "nginx/1.25.2")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	parsed, err := target.Parse(strings.Replace(server.URL, "127.0.0.1", "detect.example", 1))
	if err != nil {
		t.Fatal(err)
	}
	port := parsed[0].Port
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("127.0.0.1")}}
	profileRegistry, err := profiles.LoadFS(builtinprofiles.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	auditScope := authorizedScope([]string{"detect.example", "127.0.0.1"}, nil, []int{port}, []string{"dns", "http"}, []string{"HEAD"})
	engine := Engine{
		Resolver: resolver,
		Prober:   EndpointProber{Dialer: &net.Dialer{Timeout: time.Second}},
		Profiles: profileRegistry,
		Pacer:    noOpPacer{},
	}
	result, err := engine.Detect(context.Background(), parsed, auditScope)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Recommendations) != 1 || result.Recommendations[0].ProfileID != "web-application" {
		t.Fatalf("recommendations = %#v", result.Recommendations)
	}
	for _, recommendation := range result.Recommendations {
		if recommendation.Status != "implemented" || !recommendation.Ready {
			t.Fatalf("implemented profile should be presented as runnable: %#v", recommendation)
		}
	}
	if len(result.Fingerprints) == 0 || len(result.Evidence) == 0 {
		t.Fatalf("real loopback HTTP evidence did not produce a fingerprint: %#v", result)
	}
	evidenceIDs := make(map[string]bool, len(result.Evidence))
	for _, evidence := range result.Evidence {
		evidenceIDs[evidence.ID] = true
	}
	for _, fingerprint := range result.Fingerprints {
		if len(fingerprint.EvidenceIDs) == 0 {
			t.Errorf("fingerprint has no evidence: %#v", fingerprint)
		}
		for _, id := range fingerprint.EvidenceIDs {
			if !evidenceIDs[id] {
				t.Errorf("fingerprint references missing evidence %q: %#v", id, fingerprint)
			}
		}
	}
	for _, recommendation := range result.Recommendations {
		for _, id := range recommendation.EvidenceIDs {
			if !evidenceIDs[id] {
				t.Errorf("recommendation references missing evidence %q: %#v", id, recommendation)
			}
		}
	}
}

func TestProfileRecommendationsRequireMatchingObservedCategory(t *testing.T) {
	registry, err := profiles.LoadFS(builtinprofiles.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	webOnly := recommendProfiles(registry, []Fingerprint{{
		Name: "HTTP endpoint", Target: "api.example.test", Category: "web_endpoint", ConfidenceClass: report.ConfidenceVerified,
		EvidenceIDs: []string{"http-1"},
	}})
	if len(webOnly) != 1 || webOnly[0].ProfileID != "web-application" || strings.Contains(webOnly[0].Reason, "TLS") {
		t.Fatalf("HTTP-only observation produced unsupported recommendation(s): %#v", webOnly)
	}
	tlsOnly := recommendProfiles(registry, []Fingerprint{{
		Name: "TLS endpoint", Target: "api.example.test", Category: "tls_endpoint", ConfidenceClass: report.ConfidenceVerified,
		EvidenceIDs: []string{"tls-1"},
	}})
	if len(tlsOnly) != 1 || tlsOnly[0].ProfileID != "https-landing" || len(tlsOnly[0].EvidenceIDs) != 1 || tlsOnly[0].EvidenceIDs[0] != "tls-1" {
		t.Fatalf("TLS-only observation produced unsupported recommendation(s): %#v", tlsOnly)
	}
	if got := recommendProfiles(registry, []Fingerprint{{
		Name: "HTTP endpoint", Target: "api.example.test", Category: "web_endpoint", ConfidenceClass: report.ConfidenceVerified,
		EvidenceIDs: []string{"http-1"},
	}}); len(got) > 0 && got[0].ProfileID == "rest-api" {
		t.Fatalf("generic HTTP observation must not classify a REST API: %#v", got)
	}
}

func TestEngineDoesNotFollowDNSAliases(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	parsed, err := target.Parse(strings.Replace(server.URL, "127.0.0.1", "root.example", 1))
	if err != nil {
		t.Fatal(err)
	}
	port := parsed[0].Port
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("127.0.0.1")}, cname: "alias.example."}
	engine := Engine{Resolver: resolver, Prober: EndpointProber{Dialer: &net.Dialer{Timeout: time.Second}}, Pacer: noOpPacer{}}
	auditScope := authorizedScope([]string{"root.example", "127.0.0.1"}, nil, []int{port}, []string{"dns", "http"}, []string{"HEAD"})
	_, err = engine.Detect(context.Background(), parsed, auditScope)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range resolver.hosts {
		if host != "root.example" {
			t.Fatalf("resolver followed an out-of-scope DNS alias: %q; queries=%#v", host, resolver.hosts)
		}
	}
}

func TestEngineRedactsSensitiveValues(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/next?token=should-not-appear", http.StatusFound)
	}))
	defer server.Close()
	parsed, err := target.Parse(strings.Replace(server.URL, "127.0.0.1", "redact.example", 1))
	if err != nil {
		t.Fatal(err)
	}
	port := parsed[0].Port
	engine := Engine{
		Resolver: &fakeResolver{ips: []net.IP{net.ParseIP("127.0.0.1")}},
		Prober:   EndpointProber{Dialer: &net.Dialer{Timeout: time.Second}},
		Pacer:    noOpPacer{},
	}
	auditScope := authorizedScope([]string{"redact.example", "127.0.0.1"}, nil, []int{port}, []string{"dns", "http"}, []string{"HEAD"})
	result, err := engine.Detect(context.Background(), parsed, auditScope)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "should-not-appear") {
		t.Fatalf("secret query value leaked from redirect evidence: %s", encoded)
	}
}

func authorizedScope(targets, cidrs []string, ports []int, categories, methods []string) scope.Scope {
	domains, ips := []string{}, []string{}
	for _, value := range targets {
		if net.ParseIP(value) != nil {
			ips = append(ips, value)
		} else {
			domains = append(domains, value)
		}
	}
	return scope.Scope{
		Engagement: scope.Engagement{Name: "local-test", Authorized: true},
		Targets:    scope.Targets{Domains: domains, IPs: ips, CIDRs: cidrs},
		Policy: scope.Policy{
			Passive: true, ActiveScanning: true, MaxRate: 5, MaxConcurrency: 1, MaxHosts: 8,
			AllowedPorts: ports, AllowedMethods: methods, AllowedCategories: categories,
		},
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func TestEngineFiltersOutOfScopeAnswersBeforeHostBudgetAllocation(t *testing.T) {
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("198.51.100.10"), net.ParseIP("198.51.100.11")}}
	dialer := &recordingDialer{inner: failingDialer{}}
	authorized := authorizedScope([]string{"example.test", "198.51.100.11"}, nil, []int{80}, []string{"dns", "http"}, []string{"DNS_QUERY", "HEAD"})
	authorized.Policy.MaxHosts = 1
	engine := Engine{Resolver: resolver, Prober: EndpointProber{Dialer: dialer}, Pacer: noOpPacer{}}
	endpoint, err := target.Parse("http://example.test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Detect(context.Background(), endpoint, authorized); err != nil {
		t.Fatalf("Detect(): %v", err)
	}
	if len(dialer.addresses) != 1 || !strings.HasPrefix(dialer.addresses[0], "198.51.100.11:") {
		t.Fatalf("service probes = %v; scope budget was consumed before filtering unauthorized answers", dialer.addresses)
	}
}
