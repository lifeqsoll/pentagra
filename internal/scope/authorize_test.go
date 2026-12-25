package scope

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestPrefixesOverlapHandlesNestedDisjointAndMixedFamilies(t *testing.T) {
	prefix := func(value string) netip.Prefix {
		t.Helper()
		parsed, err := netip.ParsePrefix(value)
		if err != nil {
			t.Fatalf("ParsePrefix(%q): %v", value, err)
		}
		return parsed
	}
	for _, test := range []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{name: "nested IPv4", a: "10.0.0.0/8", b: "10.2.0.0/16", want: true},
		{name: "reverse nested IPv4", a: "10.2.0.0/16", b: "10.0.0.0/8", want: true},
		{name: "disjoint IPv4", a: "10.0.0.0/8", b: "192.0.2.0/24", want: false},
		{name: "overlapping IPv6", a: "2001:db8::/32", b: "2001:db8:1::/48", want: true},
		{name: "mixed address families", a: "0.0.0.0/0", b: "::/0", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := prefixesOverlap(prefix(test.a), prefix(test.b)); got != test.want {
				t.Fatalf("prefixesOverlap(%s, %s)=%t, want %t", test.a, test.b, got, test.want)
			}
		})
	}
}

func TestDeniedErrorFormatsMissingAndPresentHosts(t *testing.T) {
	if got := (&DeniedError{Reason: "invalid scope"}).Error(); got != "scope denied: invalid scope" {
		t.Fatalf("hostless DeniedError=%q", got)
	}
	if got := (&DeniedError{Host: "192.0.2.10", Reason: "not authorized"}).Error(); got != "scope denied for 192.0.2.10: not authorized" {
		t.Fatalf("host DeniedError=%q", got)
	}
}

func TestAuthorizeRequiresAuthorizedEngagement(t *testing.T) {
	scope := testScope()
	scope.Engagement.Authorized = false
	if err := scope.Authorize(activeRequest("example.org")); err == nil || !strings.Contains(err.Error(), "authorized") {
		t.Fatalf("Authorize() error = %v, want unauthorized denial", err)
	}
}

func TestAuthorizeRequiresDomainExactOrExplicitWildcard(t *testing.T) {
	scope := testScope()
	scope.Targets.Domains = []string{"example.org"}
	if err := scope.Authorize(activeRequest("example.org")); err != nil {
		t.Fatalf("exact domain denied: %v", err)
	}
	for _, host := range []string{"www.example.org", "notexample.org"} {
		if err := scope.Authorize(activeRequest(host)); err == nil {
			t.Errorf("host %q was authorized without a matching grant", host)
		}
	}

	scope.Targets.Domains = []string{"*.example.org"}
	if err := scope.Authorize(activeRequest("WWW.Example.Org.")); err != nil {
		t.Fatalf("explicit wildcard should match case-insensitively with trailing dot: %v", err)
	}
	for _, host := range []string{"example.org", "badexample.org", "example.org.attacker.test"} {
		if err := scope.Authorize(activeRequest(host)); err == nil {
			t.Errorf("wildcard unexpectedly authorized %q", host)
		}
	}
}

func TestAuthorizeRequiresExplicitSubdomainDiscoveryPermission(t *testing.T) {
	scope := testScope()
	scope.Targets.Domains = []string{"example.org", "*.example.org"}
	scope.Policy.AllowedCategories = append(scope.Policy.AllowedCategories, "dns")
	request := activeRequest("example.org")
	request.Action = ActionPassive
	request.Port = 0
	request.Category = "dns"
	request.Method = "SUBDOMAIN_DISCOVERY"

	if err := scope.Authorize(request); err == nil || !strings.Contains(err.Error(), "subdomain discovery") {
		t.Fatalf("Authorize() error = %v, want explicit subdomain discovery permission denial", err)
	}
}

func TestAuthorizeLimitsSubdomainDiscoveryToExplicitDomainRoots(t *testing.T) {
	scope := testScope()
	scope.Targets.Domains = []string{"example.org", "*.example.org"}
	scope.Policy.SubdomainDiscovery = true
	scope.Policy.AllowedCategories = append(scope.Policy.AllowedCategories, "dns")
	request := activeRequest("example.org")
	request.Action = ActionPassive
	request.Port = 0
	request.Category = "dns"
	request.Method = "SUBDOMAIN_DISCOVERY"
	if err := scope.Authorize(request); err != nil {
		t.Fatalf("explicit domain root was denied for subdomain discovery: %v", err)
	}

	request.Host = "www.example.org"
	if err := scope.Authorize(request); err == nil || !strings.Contains(err.Error(), "domain root") {
		t.Fatalf("subdomain was allowed to start another root discovery: %v", err)
	}
}

func TestAuthorizeRejectsPOSTWithoutSeparatePolicyPermission(t *testing.T) {
	scope := testScope()
	scope.Policy.AllowedMethods = append(scope.Policy.AllowedMethods, "POST")
	request := activeRequest("example.org")
	request.Method = "POST"

	if err := scope.Authorize(request); err == nil || !strings.Contains(err.Error(), "POST") {
		t.Fatalf("Authorize() error = %v, want separate POST permission denial", err)
	}
}

func TestAuthorizeRequiresSeparatePOSTConfirmationForEachRun(t *testing.T) {
	scope := testScope()
	scope.Policy.AllowPost = true
	scope.Policy.AllowedMethods = append(scope.Policy.AllowedMethods, "POST")
	request := activeRequest("example.org")
	request.Method = "POST"

	if err := scope.Authorize(request); err == nil || !strings.Contains(err.Error(), "confirmation") {
		t.Fatalf("Authorize() error = %v, want per-run POST confirmation denial", err)
	}

	request.ConfirmPost = true
	if err := scope.Authorize(request); err != nil {
		t.Fatalf("explicitly confirmed scoped POST denied: %v", err)
	}
}

func TestAuthorizeRejectsStateChangingMethodsOutsidePOSTGate(t *testing.T) {
	for _, method := range []string{"PUT", "PATCH", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			scope := testScope()
			scope.Policy.AllowedMethods = append(scope.Policy.AllowedMethods, method)
			request := activeRequest("example.org")
			request.Method = method
			if err := scope.Authorize(request); err == nil {
				t.Fatalf("Authorize() accepted %s without a dedicated supported action", method)
			}
		})
	}
}

func TestAuthorizeHonorsIPCIDRAndExclusions(t *testing.T) {
	scope := testScope()
	if err := scope.Authorize(activeRequest("10.0.0.8")); err != nil {
		t.Fatalf("address in allowed CIDR denied: %v", err)
	}
	if err := scope.Authorize(activeRequest("192.0.2.10")); err != nil {
		t.Fatalf("explicit IP denied: %v", err)
	}
	for _, host := range []string{"10.0.0.9", "10.0.1.10", "198.51.100.1"} {
		if err := scope.Authorize(activeRequest(host)); err == nil {
			t.Errorf("excluded/out-of-scope address %q was authorized", host)
		}
	}

	cidrRequest := activeRequest("10.0.0.0/24")
	cidrRequest.HostsRequested = 10
	if err := scope.Authorize(cidrRequest); err == nil {
		t.Fatal("CIDR overlapping an excluded address should be denied")
	}
}

func TestAuthorizeRejectsDisallowedPortAndAction(t *testing.T) {
	scope := testScope()
	request := activeRequest("example.org")
	request.Port = 80
	if err := scope.Authorize(request); err == nil || !strings.Contains(err.Error(), "port") {
		t.Fatalf("port denial error = %v", err)
	}

	request = activeRequest("example.org")
	request.Method = "DELETE"
	if err := scope.Authorize(request); err == nil || !strings.Contains(err.Error(), "method") {
		t.Fatalf("method denial error = %v", err)
	}

	request = activeRequest("example.org")
	request.Category = "wireless"
	if err := scope.Authorize(request); err == nil || !strings.Contains(err.Error(), "category") {
		t.Fatalf("category denial error = %v", err)
	}

	request = activeRequest("example.org")
	request.Action = Action("dos")
	if err := scope.Authorize(request); err == nil {
		t.Fatal("unsupported destructive action was authorized")
	}
}

func TestAuthorizeEnforcesActionSpecificPoliciesAndExcludedPorts(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Scope, *Request)
	}{
		{name: "active disabled", mutate: func(s *Scope, _ *Request) { s.Policy.ActiveScanning = false }},
		{name: "authenticated audit disabled", mutate: func(s *Scope, r *Request) { r.Action = ActionAuthenticated }},
		{name: "excluded port", mutate: func(s *Scope, _ *Request) { s.Exclusions.Ports = []int{443} }},
		{name: "host count missing", mutate: func(_ *Scope, r *Request) { r.HostsRequested = 0 }},
		{name: "rate missing", mutate: func(_ *Scope, r *Request) { r.Rate = 0 }},
		{name: "concurrency missing", mutate: func(_ *Scope, r *Request) { r.Concurrency = 0 }},
		{name: "passive disabled", mutate: func(s *Scope, r *Request) { s.Policy.Passive = false; r.Action = ActionPassive }},
		{name: "config read disabled", mutate: func(s *Scope, r *Request) { s.Policy.ActiveScanning = false; r.Action = ActionConfigRead }},
		{name: "config read multiple hosts", mutate: func(_ *Scope, r *Request) { r.Action = ActionConfigRead; r.HostsRequested = 2 }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			candidate := testScope()
			request := activeRequest("example.org")
			test.mutate(&candidate, &request)
			if err := candidate.Authorize(request); err == nil {
				t.Fatal("Authorize() accepted a request outside the action-specific policy")
			}
		})
	}

	passive := activeRequest("example.org")
	passive.Action = ActionPassive
	passive.Rate, passive.Concurrency = 0, 0
	if err := testScope().Authorize(passive); err != nil {
		t.Fatalf("authorized passive collection incorrectly required active rate limits: %v", err)
	}
	configRead := activeRequest("192.0.2.10")
	configRead.Action = ActionConfigRead
	configRead.Port = 0
	if err := testScope().Authorize(configRead); err != nil {
		t.Fatalf("one-host configuration read was denied: %v", err)
	}
}

func TestAuthorizeRejectsExpiredScope(t *testing.T) {
	scope := testScope()
	scope.Engagement.ExpiresAt = "2026-11-29T00:00:00Z"
	request := activeRequest("example.org")
	request.At = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	if err := scope.Authorize(request); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("Authorize() error = %v, want expired scope denial", err)
	}
}

func TestAuthorizeEnforcesTimeWindowsAndResourceLimits(t *testing.T) {
	scope := testScope()
	scope.Policy.TimeWindows = []TimeWindow{{Start: "2026-11-30T10:00:00Z", End: "2026-11-30T11:00:00Z"}}
	request := activeRequest("example.org")
	request.At = time.Date(2026, 11, 30, 9, 59, 59, 0, time.UTC)
	if err := scope.Authorize(request); err == nil || !strings.Contains(err.Error(), "time window") {
		t.Fatalf("outside-window error = %v", err)
	}

	request.At = time.Date(2026, 11, 30, 10, 30, 0, 0, time.UTC)
	for name, mutate := range map[string]func(*Request){
		"rate":        func(r *Request) { r.Rate = 6 },
		"concurrency": func(r *Request) { r.Concurrency = 4 },
		"host count":  func(r *Request) { r.HostsRequested = 65 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := request
			mutate(&bad)
			if err := scope.Authorize(bad); err == nil {
				t.Fatalf("Authorize() accepted request above %s limit", name)
			}
		})
	}
}

func TestExecutionDeadlineUsesActiveWindowAndEngagementExpiry(t *testing.T) {
	scope := testScope()
	scope.Engagement.ExpiresAt = "2030-01-01T10:45:00Z"
	scope.Policy.TimeWindows = []TimeWindow{
		{Start: "2030-01-01T10:00:00Z", End: "2030-01-01T10:30:00Z"},
		{Start: "2030-01-01T10:25:00Z", End: "2030-01-01T10:40:00Z"},
	}

	deadline, ok := scope.ExecutionDeadline(time.Date(2030, 1, 1, 10, 20, 0, 0, time.UTC))
	if !ok || !deadline.Equal(time.Date(2030, 1, 1, 10, 40, 0, 0, time.UTC)) {
		t.Fatalf("ExecutionDeadline() = %v, %v; want continuous window end 10:40Z", deadline, ok)
	}

	deadline, ok = scope.ExecutionDeadline(time.Date(2030, 1, 1, 10, 35, 0, 0, time.UTC))
	if !ok || !deadline.Equal(time.Date(2030, 1, 1, 10, 40, 0, 0, time.UTC)) {
		t.Fatalf("ExecutionDeadline() = %v, %v; want earlier than engagement expiry", deadline, ok)
	}

	scope.Engagement.ExpiresAt = "2030-01-01T10:37:00Z"
	deadline, ok = scope.ExecutionDeadline(time.Date(2030, 1, 1, 10, 35, 0, 0, time.UTC))
	if !ok || !deadline.Equal(time.Date(2030, 1, 1, 10, 37, 0, 0, time.UTC)) {
		t.Fatalf("ExecutionDeadline() = %v, %v; want engagement expiry 10:37Z", deadline, ok)
	}
}

func TestExecutionDeadlineUnavailableOutsideWindowOrWithoutTimeLimits(t *testing.T) {
	scope := testScope()
	if deadline, ok := scope.ExecutionDeadline(time.Date(2030, 1, 1, 10, 0, 0, 0, time.UTC)); ok || !deadline.IsZero() {
		t.Fatalf("unbounded scope deadline = %v, %v; want no deadline", deadline, ok)
	}
	scope.Policy.TimeWindows = []TimeWindow{{Start: "2030-01-01T10:00:00Z", End: "2030-01-01T11:00:00Z"}}
	if deadline, ok := scope.ExecutionDeadline(time.Date(2030, 1, 1, 9, 59, 59, 0, time.UTC)); ok || !deadline.IsZero() {
		t.Fatalf("out-of-window deadline = %v, %v; want no deadline", deadline, ok)
	}
}

func TestAuthorizeDoesNotMutateScope(t *testing.T) {
	scope := testScope()
	scope.Policy.AllowedMethods[0] = "get"
	scope.Policy.AllowedCategories[0] = "Web"
	if err := scope.Authorize(activeRequest("example.org")); err != nil {
		t.Fatalf("Authorize() error = %v", err)
	}
	if scope.Policy.AllowedMethods[0] != "get" || scope.Policy.AllowedCategories[0] != "Web" {
		t.Fatalf("Authorize() mutated shared scope slices: methods=%q categories=%q", scope.Policy.AllowedMethods, scope.Policy.AllowedCategories)
	}
}

func testScope() Scope {
	return Scope{
		Engagement: Engagement{Name: "lab", Authorized: true},
		Targets: Targets{
			Domains: []string{"example.org"},
			IPs:     []string{"192.0.2.10"},
			CIDRs:   []string{"10.0.0.0/24"},
		},
		Exclusions: Exclusions{
			IPs:   []string{"10.0.0.9"},
			CIDRs: []string{"10.0.1.0/24"},
		},
		Policy: Policy{
			Passive:           true,
			ActiveScanning:    true,
			MaxRate:           5,
			MaxConcurrency:    3,
			MaxHosts:          64,
			AllowedPorts:      []int{443},
			AllowedMethods:    []string{"GET", "HEAD", "TCP_CONNECT"},
			AllowedCategories: []string{"web", "tls", "network"},
		},
	}
}

func activeRequest(host string) Request {
	return Request{
		Host:           host,
		Port:           443,
		Action:         ActionActive,
		Category:       "web",
		Method:         "GET",
		Rate:           2,
		Concurrency:    2,
		HostsRequested: 1,
	}
}
