package scope

import (
	"bytes"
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

func TestParseScopeReadsExplicitSubdomainAndPOSTPermissions(t *testing.T) {
	input := `engagement:
  name: authorized web engagement
  authorized: true
targets:
  domains: [example.org, '*.example.org']
policy:
  passive: true
  active_scanning: true
  subdomain_discovery: true
  allow_post: true
  max_rate: 2
  max_concurrency: 1
  max_hosts: 10
  allowed_ports: [443]
  allowed_methods: [GET, HEAD, POST]
  allowed_categories: [dns, web]
`
	parsed, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Parse() rejected valid explicit permissions: %v", err)
	}
	if !parsed.Policy.SubdomainDiscovery || !parsed.Policy.AllowPost {
		t.Fatalf("parsed permissions = subdomain:%t POST:%t, want both explicit grants", parsed.Policy.SubdomainDiscovery, parsed.Policy.AllowPost)
	}
}

func TestParseScopeLeavesNewRiskPermissionsDisabledByDefault(t *testing.T) {
	parsed, err := Parse(strings.NewReader(`engagement:
  name: conservative engagement
  authorized: true
targets:
  domains: [example.org]
policy:
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
`))
	if err != nil {
		t.Fatalf("Parse() with omitted optional permissions: %v", err)
	}
	if parsed.Policy.SubdomainDiscovery || parsed.Policy.AllowPost {
		t.Fatalf("omitted permissions defaulted on: subdomain:%t POST:%t", parsed.Policy.SubdomainDiscovery, parsed.Policy.AllowPost)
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

func TestParseRejectsOversizedScopeWithoutReadingWholeInput(t *testing.T) {
	const maxScopeDocumentSize = 1 << 20
	validScope := []byte("engagement:\n  name: lab\n  authorized: true\ntargets:\n  ips: [192.0.2.10]\n#")
	input := append(validScope, bytes.Repeat([]byte("x"), maxScopeDocumentSize)...)
	reader := bytes.NewReader(input)

	_, err := Parse(reader)

	if err == nil {
		t.Fatal("Parse() accepted a scope document larger than 1 MiB")
	}
	if consumed := len(input) - reader.Len(); consumed > maxScopeDocumentSize+1 {
		t.Fatalf("Parse() read %d bytes before rejecting an oversized document; maximum bounded read is %d", consumed, maxScopeDocumentSize+1)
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

func TestValidateRejectsMalformedAndUnsafeScopeControls(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Scope)
	}{
		{name: "missing engagement", mutate: func(s *Scope) { s.Engagement.Name = " " }},
		{name: "no targets", mutate: func(s *Scope) { s.Targets = Targets{} }},
		{name: "invalid expiry", mutate: func(s *Scope) { s.Engagement.ExpiresAt = "tomorrow" }},
		{name: "rate above bound", mutate: func(s *Scope) { s.Policy.MaxRate = 1001 }},
		{name: "concurrency above bound", mutate: func(s *Scope) { s.Policy.MaxConcurrency = 65 }},
		{name: "host budget above bound", mutate: func(s *Scope) { s.Policy.MaxHosts = 1_000_001 }},
		{name: "exploitation unsupported", mutate: func(s *Scope) { s.Policy.Exploitation = true }},
		{name: "dos unsupported", mutate: func(s *Scope) { s.Policy.DoS = true }},
		{name: "credential attacks unsupported", mutate: func(s *Scope) { s.Policy.CredentialAttacks = true }},
		{name: "invalid target domain", mutate: func(s *Scope) { s.Targets.Domains = []string{"invalid domain"} }},
		{name: "invalid exclusion domain", mutate: func(s *Scope) { s.Exclusions.Domains = []string{"-bad.example"} }},
		{name: "invalid target IP", mutate: func(s *Scope) { s.Targets.IPs = []string{"192.0.2.999"} }},
		{name: "invalid exclusion IP", mutate: func(s *Scope) { s.Exclusions.IPs = []string{"not-an-ip"} }},
		{name: "invalid target CIDR", mutate: func(s *Scope) { s.Targets.CIDRs = []string{"192.0.2.1/99"} }},
		{name: "invalid exclusion CIDR", mutate: func(s *Scope) { s.Exclusions.CIDRs = []string{"bad-cidr"} }},
		{name: "invalid allowed port", mutate: func(s *Scope) { s.Policy.AllowedPorts = []int{65536} }},
		{name: "invalid excluded port", mutate: func(s *Scope) { s.Exclusions.Ports = []int{0} }},
		{name: "empty method", mutate: func(s *Scope) { s.Policy.AllowedMethods = []string{" "} }},
		{name: "method with whitespace", mutate: func(s *Scope) { s.Policy.AllowedMethods = []string{"GET POST"} }},
		{name: "empty category", mutate: func(s *Scope) { s.Policy.AllowedCategories = []string{" "} }},
		{name: "category with whitespace", mutate: func(s *Scope) { s.Policy.AllowedCategories = []string{"web audit"} }},
		{name: "invalid window start", mutate: func(s *Scope) { s.Policy.TimeWindows = []TimeWindow{{Start: "invalid", End: "2030-01-01T01:00:00Z"}} }},
		{name: "invalid window end", mutate: func(s *Scope) { s.Policy.TimeWindows = []TimeWindow{{Start: "2030-01-01T00:00:00Z", End: "invalid"}} }},
		{name: "reversed window", mutate: func(s *Scope) {
			s.Policy.TimeWindows = []TimeWindow{{Start: "2030-01-01T01:00:00Z", End: "2030-01-01T00:00:00Z"}}
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			candidate := testScope()
			test.mutate(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatal("Validate() accepted malformed or unsupported scope controls")
			}
		})
	}
}
