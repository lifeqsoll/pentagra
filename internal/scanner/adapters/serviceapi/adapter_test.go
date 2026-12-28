package serviceapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestSearchAPIStoresOnlyAllowlistedMetadataAndReportsUnauthenticatedRoot(t *testing.T) {
	secret := "secret-search-cluster-uuid"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Method != http.MethodGet || request.URL.Path != "/" || request.URL.RawQuery != "" {
			t.Errorf("request = %s %s, want GET /", request.Method, request.URL.RequestURI())
		}
		response.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(response, `{"name":"secret-node","cluster_name":"%s","cluster_uuid":"%s","version":{"distribution":"opensearch","number":"2.19.0","build_hash":"secret-build"},"tagline":"The OpenSearch Project"}`, secret, secret)
	}))
	defer server.Close()
	task := networkTask(t, "search-api-audit", "search", "SEARCH_API_GET", server.URL)
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 || len(result.Evidence) != 1 {
		t.Fatalf("search API result = %#v", result)
	}
	if requests.Load() != 1 {
		t.Fatalf("request count = %d, want one fixed GET", requests.Load())
	}
	assertNoSecret(t, result, secret, "secret-node", "secret-build")
	if err := report.WriteJSON(discardWriter{}, report.Report{
		GeneratedAt: time.Now().UTC(),
		Assets:      result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations,
	}); err != nil {
		t.Fatalf("normalized search API report is invalid: %v", err)
	}
}

func TestDockerAPIUsesOnlyVersionAndSingleContainerRead(t *testing.T) {
	secret := "secret-container-name"
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.Header.Get("Authorization") != "" {
			t.Errorf("request method/auth = %q/%q, want unauthenticated GET", request.Method, request.Header.Get("Authorization"))
		}
		paths = append(paths, request.URL.RequestURI())
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/version":
			_, _ = fmt.Fprint(response, `{"Version":"27.5.1","ApiVersion":"1.47","MinAPIVersion":"1.24","GitCommit":"secret-commit","Os":"linux","Arch":"amd64"}`)
		case "/v1.47/containers/json":
			if request.URL.Query().Get("all") != "0" || request.URL.Query().Get("limit") != "1" {
				t.Errorf("container-list query = %q, want all=0&limit=1", request.URL.RawQuery)
			}
			_, _ = fmt.Fprintf(response, `[{"Id":"secret-id","Names":["%s"],"Image":"secret-image","Ports":[{"PublicPort":8443}],"State":"running"}]`, secret)
		default:
			t.Errorf("unexpected Docker API path %q", request.URL.RequestURI())
			http.NotFound(response, request)
		}
	}))
	defer server.Close()
	task := networkTask(t, "docker-api-audit", "docker_api", "DOCKER_API_GET", server.URL)
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 || len(result.Evidence) != 2 {
		t.Fatalf("Docker API result = %#v", result)
	}
	if strings.Join(paths, ",") != "/version,/v1.47/containers/json?all=0&limit=1" {
		t.Fatalf("Docker API request paths = %v", paths)
	}
	assertNoSecret(t, result, secret, "secret-id", "secret-image", "secret-commit")
	if !strings.Contains(result.Evidence[1].Content, `"item_count":1`) || !strings.Contains(result.Evidence[1].Content, `"version":"27.5.1"`) {
		t.Fatalf("Docker API result lacks the normalized count/version: %s", result.Evidence[1].Content)
	}
}

func TestDockerVersionEndpointRejectsContainerListShape(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.URL.RequestURI())
		response.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(response, `[]`)
	}))
	defer server.Close()

	task := networkTask(t, dockerModule, "docker_api", "DOCKER_API_GET", server.URL)
	result := (Adapter{}).Run(context.Background(), task)
	if len(paths) != 1 || paths[0] != "/version" {
		t.Fatalf("Docker follow-up paths = %v, want only /version until valid version metadata is returned", paths)
	}
	if len(result.Findings) != 0 {
		t.Fatalf("invalid Docker version response produced findings: %#v", result.Findings)
	}
}

func TestDockerContainerListEndpointRejectsVersionObjectShape(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.URL.RequestURI())
		response.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(response, `{"Version":"27.5.1","ApiVersion":"1.47"}`)
	}))
	defer server.Close()

	task := networkTask(t, dockerModule, "docker_api", "DOCKER_API_GET", server.URL)
	result := (Adapter{}).Run(context.Background(), task)
	if len(paths) != 2 || paths[0] != "/version" || paths[1] != "/v1.47/containers/json?all=0&limit=1" {
		t.Fatalf("Docker request paths = %v, want the fixed version then one versioned listing", paths)
	}
	if len(result.Findings) != 0 {
		t.Fatalf("version-shaped listing response produced a container-exposure finding: %#v", result.Findings)
	}
}

func TestDockerFollowUpRequestConsumesSchedulerAndModuleRateSlots(t *testing.T) {
	var requestTimes []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requestTimes = append(requestTimes, time.Now())
		response.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/version" {
			_, _ = fmt.Fprint(response, `{"Version":"27.5.1","ApiVersion":"1.47"}`)
			return
		}
		_, _ = fmt.Fprint(response, `[]`)
	}))
	defer server.Close()
	task := networkTask(t, "docker-api-audit", "docker_api", "DOCKER_API_GET", server.URL)
	task.ID = "docker-rate-check"
	task.Rate = 2
	plan := scanner.Plan{MaxRate: 10, MaxConcurrency: 1, Tasks: []scanner.Task{task}}
	result := (scanner.Scheduler{}).Run(context.Background(), plan, map[string]scanner.Adapter{"docker-api-audit": Adapter{}}, scanner.SchedulerLimits{Rate: 10, Concurrency: 1}, nil)
	if len(result.Tasks) != 1 || result.Tasks[0].Status != report.ExecutionCompleted {
		t.Fatalf("scheduled Docker API result = %#v", result.Tasks)
	}
	if len(requestTimes) != 2 {
		t.Fatalf("Docker API request count = %d, want version and one container-list request", len(requestTimes))
	}
	gap := requestTimes[1].Sub(requestTimes[0])
	if gap < 450*time.Millisecond {
		t.Fatalf("Docker API follow-up request gap = %s, want the 2 requests/second module limit to apply", gap)
	}
}

func TestKubernetesAPIUsesVersionAndOneNamespaceRead(t *testing.T) {
	secret := "secret-prod-namespace"
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.Header.Get("Authorization") != "" {
			t.Errorf("request method/auth = %q/%q, want unauthenticated GET", request.Method, request.Header.Get("Authorization"))
		}
		paths = append(paths, request.URL.RequestURI())
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/version":
			_, _ = fmt.Fprint(response, `{"major":"1","minor":"31","gitVersion":"v1.31.4","gitCommit":"secret-commit","platform":"linux/amd64"}`)
		case "/api/v1/namespaces":
			if request.URL.Query().Get("limit") != "1" {
				t.Errorf("namespace query = %q, want limit=1", request.URL.RawQuery)
			}
			_, _ = fmt.Fprintf(response, `{"apiVersion":"v1","kind":"NamespaceList","metadata":{"continue":"secret-page-token"},"items":[{"metadata":{"name":"%s","resourceVersion":"secret-resource-version"}}]}`, secret)
		default:
			t.Errorf("unexpected Kubernetes API path %q", request.URL.RequestURI())
			http.NotFound(response, request)
		}
	}))
	defer server.Close()
	task := networkTask(t, "kubernetes-api-audit", "kubernetes_api", "KUBERNETES_API_GET", server.URL)
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 || len(result.Evidence) != 2 {
		t.Fatalf("Kubernetes API result = %#v", result)
	}
	if strings.Join(paths, ",") != "/version,/api/v1/namespaces?limit=1" {
		t.Fatalf("Kubernetes API request paths = %v", paths)
	}
	assertNoSecret(t, result, secret, "secret-page-token", "secret-resource-version", "secret-commit")
	if !strings.Contains(result.Evidence[1].Content, `"item_count":1`) || !strings.Contains(result.Evidence[1].Content, `"version":"v1.31.4"`) {
		t.Fatalf("Kubernetes API result lacks normalized version/count: %s", result.Evidence[1].Content)
	}
}

func TestDockerAuthenticationRequiredSkipsContainerListing(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.URL.Path)
		response.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(response, `{"message":"secret auth backend details"}`)
	}))
	defer server.Close()
	result := (Adapter{}).Run(context.Background(), networkTask(t, "docker-api-audit", "docker_api", "DOCKER_API_GET", server.URL))
	if result.Status != report.ExecutionCompleted || len(result.Evidence) != 1 || len(result.Findings) != 0 {
		t.Fatalf("authentication-required result = %#v", result)
	}
	if strings.Join(paths, ",") != "/version" {
		t.Fatalf("requested paths = %v, must stop after authentication is required", paths)
	}
	assertNoSecret(t, result, "secret auth backend details")
	if !strings.Contains(result.Evidence[0].Content, "authentication_required") {
		t.Fatalf("evidence does not classify authentication requirement: %#v", result.Evidence[0])
	}
}

func TestAdapterCategorizesAuthorizationDeniedWithoutRetainingServerBody(t *testing.T) {
	secret := "secret-forbidden-policy"
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(response, `{"message":%q}`, secret)
	}))
	defer server.Close()
	result := (Adapter{}).Run(context.Background(), networkTask(t, "search-api-audit", "search", "SEARCH_API_GET", server.URL))
	if result.Status != report.ExecutionCompleted || len(result.Evidence) != 1 || len(result.Findings) != 0 {
		t.Fatalf("authorization-denied result = %#v", result)
	}
	if !strings.Contains(result.Evidence[0].Content, "authorization_denied") {
		t.Fatalf("authorization denial was not classified: %#v", result.Evidence[0])
	}
	assertNoSecret(t, result, secret)
}

func TestAdapterBoundsSuccessfulResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{"version":{"number":"8.17.1"},"tagline":"You Know, for Search","padding":"` + strings.Repeat("x", maxAPIResponse+1) + `"}`))
	}))
	defer server.Close()
	result := (Adapter{}).Run(context.Background(), networkTask(t, "search-api-audit", "search", "SEARCH_API_GET", server.URL))
	if result.Status != report.ExecutionPartial || len(result.Evidence) != 1 || len(result.Findings) != 0 {
		t.Fatalf("oversized response result = %#v", result)
	}
	if !strings.Contains(result.Evidence[0].Content, "response_too_large") || strings.Contains(result.Evidence[0].Content, strings.Repeat("x", 64)) {
		t.Fatalf("oversized response was not bounded and categorized: %s", result.Evidence[0].Content)
	}
}

func TestAdapterReportsTaskTimeoutSeparatelyFromHTTPStatus(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		started <- struct{}{}
		<-request.Context().Done()
	}))
	defer server.Close()
	task := networkTask(t, "search-api-audit", "search", "SEARCH_API_GET", server.URL)
	task.Timeout = 40 * time.Millisecond
	result := (Adapter{}).Run(context.Background(), task)
	select {
	case <-started:
	default:
		t.Fatal("timeout test did not send the fixed request")
	}
	if result.Status != report.ExecutionFailedTimeout || len(result.Findings) != 0 {
		t.Fatalf("timed-out result = %#v, want failed_timeout without a finding", result)
	}
}

func TestAdapterDoesNotFollowRedirects(t *testing.T) {
	var destinationCalls atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { destinationCalls.Add(1) }))
	defer destination.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		http.Redirect(response, request, destination.URL+"/outside", http.StatusFound)
	}))
	defer origin.Close()
	result := (Adapter{}).Run(context.Background(), networkTask(t, "search-api-audit", "search", "SEARCH_API_GET", origin.URL))
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 0 || len(result.Evidence) != 1 {
		t.Fatalf("redirect result = %#v", result)
	}
	if destinationCalls.Load() != 0 {
		t.Fatalf("redirect destination was contacted %d times", destinationCalls.Load())
	}
	assertNoSecret(t, result, destination.URL, "/outside")
	if !strings.Contains(result.Evidence[0].Content, "redirect_not_followed") {
		t.Fatalf("redirect outcome missing from evidence: %#v", result.Evidence[0])
	}
}

func TestAdapterRejectsUnauthorizedResolvedAddressBeforeDial(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	task := scanner.Task{
		ModuleID: "search-api-audit", ProfileID: "search-api",
		Target: target.Target{Kind: target.KindDomain, Host: "search.scope.test", Scheme: "http", Port: port},
		Port:   port, Action: scope.ActionActive, Method: "SEARCH_API_GET", Category: "search",
		Rate: 10, Concurrency: 1, HostsRequested: 1, Timeout: time.Second,
		AuthorizedScope: authorizedScope("search.scope.test", port, "search", "SEARCH_API_GET"),
	}
	adapter := Adapter{Resolver: fixedResolver{addresses: []netip.Addr{netip.MustParseAddr("198.51.100.99")}}}
	result := adapter.Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || hits.Load() != 0 {
		t.Fatalf("out-of-scope DNS result=%#v, handler calls=%d", result, hits.Load())
	}
}

func TestAdapterPinsAuthorizedDNSAddressAndPreservesHTTPHost(t *testing.T) {
	var requests atomic.Int32
	expectedHost := ""
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Host != expectedHost {
			t.Errorf("HTTP Host = %q, want original scoped domain and selected port", request.Host)
		}
		response.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(response, `{"version":{"number":"8.17.1"},"tagline":"You Know, for Search"}`)
	}))
	defer server.Close()
	parsed, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(parsed.Port())
	expectedHost = "search.scope.test:" + strconv.Itoa(port)
	resolver := &countingResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}
	task := scanner.Task{
		ModuleID: "search-api-audit", ProfileID: "search-api",
		Target: target.Target{Kind: target.KindDomain, Host: "search.scope.test", Scheme: "http", Port: port},
		Port:   port, Action: scope.ActionActive, Method: "SEARCH_API_GET", Category: "search",
		Rate: 10, Concurrency: 1, HostsRequested: 1, Timeout: time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "test", Authorized: true},
			Targets:    scope.Targets{Domains: []string{"search.scope.test"}, IPs: []string{"127.0.0.1"}},
			Policy: scope.Policy{ActiveScanning: true, MaxRate: 10, MaxConcurrency: 1, MaxHosts: 2,
				AllowedPorts: []int{port}, AllowedMethods: []string{"SEARCH_API_GET"}, AllowedCategories: []string{"search"}},
		},
	}
	result := (Adapter{Resolver: resolver}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || requests.Load() != 1 || resolver.calls.Load() != 1 {
		t.Fatalf("pinned DNS result=%#v, HTTP calls=%d, DNS lookups=%d", result, requests.Load(), resolver.calls.Load())
	}
}

func TestHTTPSProbeRecordsNegotiatedTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(response, `{"version":{"number":"8.17.1"},"tagline":"You Know, for Search"}`)
	}))
	defer server.Close()
	task := networkTask(t, "search-api-audit", "search", "SEARCH_API_GET", server.URL)
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Evidence) != 1 {
		t.Fatalf("HTTPS result = %#v", result)
	}
	if !strings.Contains(result.Evidence[0].Content, `"tls_version":"TLS 1.2"`) && !strings.Contains(result.Evidence[0].Content, `"tls_version":"TLS 1.3"`) {
		t.Fatalf("negotiated TLS metadata missing: %s", result.Evidence[0].Content)
	}
}

func TestPayloadParsersRejectMalformedDuplicateAndUnexpectedData(t *testing.T) {
	tests := []struct {
		name, module, path string
		body               string
	}{
		{name: "search duplicate field", module: "search-api-audit", path: "/", body: `{"version":{"number":"8.1.0"},"version":{"number":"8.2.0"},"tagline":"You Know, for Search"}`},
		{name: "search malformed version", module: "search-api-audit", path: "/", body: `{"version":{"number":"8.x"},"tagline":"You Know, for Search"}`},
		{name: "docker non-array listing", module: "docker-api-audit", path: "/v1.47/containers/json", body: `{"items":[]}`},
		{name: "kubernetes wrong kind", module: "kubernetes-api-audit", path: "/api/v1/namespaces", body: `{"apiVersion":"v1","kind":"PodList","items":[]}`},
		{name: "malformed JSON", module: "kubernetes-api-audit", path: "/version", body: `{"kind":`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parsePayload(test.module, test.path, []byte(test.body)); err == nil {
				t.Fatal("parsePayload() accepted an invalid response")
			}
		})
	}
}

func TestAdapterCancellationStopsPendingRequest(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		started <- struct{}{}
		<-request.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan scanner.ModuleResult, 1)
	go func() {
		done <- (Adapter{}).Run(ctx, networkTask(t, "search-api-audit", "search", "SEARCH_API_GET", server.URL))
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("request did not reach the fixture")
	}
	cancel()
	select {
	case result := <-done:
		if result.Status != report.ExecutionCancelled {
			t.Fatalf("cancelled adapter status = %q, want cancelled (%s)", result.Status, result.Reason)
		}
	case <-time.After(time.Second):
		t.Fatal("adapter did not stop after context cancellation")
	}
}

func TestNetworkTaskRequiresExplicitSchemeAndPort(t *testing.T) {
	for _, raw := range []string{"search.scope.test", "http://search.scope.test"} {
		t.Run(raw, func(t *testing.T) {
			targets, err := target.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			task := scanner.Task{
				ModuleID: "search-api-audit", ProfileID: "search-api", Target: targets[0],
				Port: targets[0].EffectivePort(), Action: scope.ActionActive, Method: "SEARCH_API_GET", Category: "search",
				Rate: 10, Concurrency: 1, HostsRequested: 1, Timeout: time.Second,
				AuthorizedScope: authorizedScope(targets[0].Host, targets[0].EffectivePort(), "search", "SEARCH_API_GET"),
			}
			resolver := &countingResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.44")}}
			result := (Adapter{Resolver: resolver}).Run(context.Background(), task)
			if result.Status != report.ExecutionDeniedScope && result.Status != report.ExecutionFailedStart {
				t.Fatalf("target without an explicit allowed service endpoint status = %q", result.Status)
			}
			if targets[0].Scheme == "" && resolver.calls.Load() != 0 {
				t.Fatalf("scheme-less target reached DNS resolver %d times", resolver.calls.Load())
			}
			if result.Status == report.ExecutionDeniedScope && resolver.calls.Load() > 0 && len(result.Evidence) != 0 {
				t.Fatalf("out-of-scope fixture address produced evidence: %#v", result.Evidence)
			}
		})
	}
}

func networkTask(t *testing.T, module, category, method, rawURL string) scanner.Task {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	host := parsed.Hostname()
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	targetKind := target.KindDomain
	if net.ParseIP(host) != nil {
		targetKind = target.KindAddress
	}
	return scanner.Task{
		ModuleID: module, ProfileID: "service-api", Target: target.Target{Kind: targetKind, Host: host, Scheme: parsed.Scheme, Port: port},
		Port: port, Action: scope.ActionActive, Method: method, Category: category,
		Rate: 100, Concurrency: 1, HostsRequested: 1, Timeout: 2 * time.Second,
		AuthorizedScope: authorizedScope(host, port, category, method),
	}
}

func authorizedScope(host string, port int, category, method string) scope.Scope {
	targets := scope.Targets{}
	if net.ParseIP(host) != nil {
		targets.IPs = []string{host}
	} else {
		targets.Domains = []string{host}
	}
	return scope.Scope{
		Engagement: scope.Engagement{Name: "service API fixture", Authorized: true},
		Targets:    targets,
		Policy: scope.Policy{ActiveScanning: true, MaxRate: 100, MaxConcurrency: 1, MaxHosts: 4,
			AllowedPorts: []int{port}, AllowedMethods: []string{method}, AllowedCategories: []string{category}},
	}
}

type fixedResolver struct{ addresses []netip.Addr }

func (resolver fixedResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return append([]netip.Addr(nil), resolver.addresses...), nil
}

type countingResolver struct {
	addresses []netip.Addr
	calls     atomic.Int32
}

func (resolver *countingResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	resolver.calls.Add(1)
	return append([]netip.Addr(nil), resolver.addresses...), nil
}

func assertNoSecret(t *testing.T, value any, secrets ...string) {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(string(encoded), secret) {
			t.Errorf("result leaked %q: %s", secret, encoded)
		}
	}
}

type discardWriter struct{}

func (discardWriter) Write(value []byte) (int, error) { return len(value), nil }
