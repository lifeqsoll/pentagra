package scope

import (
	"strings"
	"testing"
	"time"
)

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
