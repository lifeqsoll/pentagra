package scope

import (
	"strings"
	"testing"
	"time"
)

func TestParseScope(t *testing.T) {
	input := `engagement:
  name: infrastructure-lab
  authorized: true
  expires_at: 2030-01-01T00:00:00Z
targets:
  domains: [example.org]
  ips: [192.0.2.10]
  cidrs: [192.0.2.0/24]
exclusions:
  ips: [192.0.2.20]
policy:
  passive: true
  active_scanning: true
  max_rate: 5
  max_concurrency: 3
  max_hosts: 64
  allowed_ports: [443]
  allowed_methods: [GET, HEAD]
  allowed_categories: [web, tls]
`
	scope, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if scope.Engagement.Name != "infrastructure-lab" || !scope.Engagement.Authorized {
		t.Fatalf("engagement = %+v", scope.Engagement)
	}
	if len(scope.Targets.Domains) != 1 || scope.Targets.Domains[0] != "example.org" {
		t.Fatalf("domains = %#v", scope.Targets.Domains)
	}
	if scope.Policy.MaxHosts != 64 || len(scope.Policy.AllowedPorts) != 1 || scope.Policy.AllowedPorts[0] != 443 {
		t.Fatalf("policy = %+v", scope.Policy)
	}
}

func TestParseRejectsUnknownFields(t *testing.T) {
	input := `engagement:
  name: lab
  authorized: true
  typo_field: true
targets:
  domains: [example.org]
`
	_, err := Parse(strings.NewReader(input))
	if err == nil || !strings.Contains(err.Error(), "typo_field") {
		t.Fatalf("Parse() error = %v, want unknown field error", err)
	}
}

func TestParsePreservesFractionalTimeWindowBounds(t *testing.T) {
	input := `engagement:
  name: timed lab
  authorized: true
targets:
  ips: [192.0.2.10]
policy:
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
  time_windows:
    - start: "2030-01-01T00:00:00.900Z"
      end: "2030-01-01T00:01:00.900Z"
`
	scope, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Parse(): %v", err)
	}
	if got := scope.Policy.TimeWindows[0].Start; got != "2030-01-01T00:00:00.9Z" {
		t.Fatalf("normalized start = %q, want fractional seconds preserved", got)
	}
	beforeStart := time.Date(2030, time.January, 1, 0, 0, 0, 500_000_000, time.UTC)
	if withinTimeWindow(scope.Policy.TimeWindows, beforeStart) {
		t.Fatal("time window admitted a request before its fractional start bound")
	}
}
