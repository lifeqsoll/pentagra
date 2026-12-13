package scope

import (
	"bytes"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const MaxScopeDocumentSize int64 = 1 << 20

// Parse reads at most MaxScopeDocumentSize bytes, then decodes and validates
// one YAML scope document. Empty safety policy limits receive conservative
// values; active scanning remains disabled.
func Parse(r io.Reader) (Scope, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxScopeDocumentSize+1))
	if err != nil {
		return Scope{}, fmt.Errorf("read scope: %w", err)
	}
	if int64(len(data)) > MaxScopeDocumentSize {
		return Scope{}, fmt.Errorf("scope document exceeds the maximum size of %d bytes", MaxScopeDocumentSize)
	}
	scope := Scope{Policy: Policy{Passive: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1}}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&scope); err != nil {
		return Scope{}, fmt.Errorf("decode scope: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Scope{}, fmt.Errorf("decode scope: multiple YAML documents are not supported")
		}
		return Scope{}, fmt.Errorf("decode scope: %w", err)
	}
	if err := normalizeScope(&scope); err != nil {
		return Scope{}, fmt.Errorf("validate scope: %w", err)
	}
	return scope, nil
}

// Validate checks a programmatically constructed scope without changing it.
func (s Scope) Validate() error {
	copy := cloneScope(s)
	return normalizeScope(&copy)
}

func cloneScope(s Scope) Scope {
	s.Targets.Domains = append([]string(nil), s.Targets.Domains...)
	s.Targets.IPs = append([]string(nil), s.Targets.IPs...)
	s.Targets.CIDRs = append([]string(nil), s.Targets.CIDRs...)
	s.Exclusions.Domains = append([]string(nil), s.Exclusions.Domains...)
	s.Exclusions.IPs = append([]string(nil), s.Exclusions.IPs...)
	s.Exclusions.CIDRs = append([]string(nil), s.Exclusions.CIDRs...)
	s.Exclusions.Ports = append([]int(nil), s.Exclusions.Ports...)
	s.Policy.AllowedPorts = append([]int(nil), s.Policy.AllowedPorts...)
	s.Policy.AllowedMethods = append([]string(nil), s.Policy.AllowedMethods...)
	s.Policy.AllowedCategories = append([]string(nil), s.Policy.AllowedCategories...)
	s.Policy.TimeWindows = append([]TimeWindow(nil), s.Policy.TimeWindows...)
	return s
}

func normalizeScope(s *Scope) error {
	s.Engagement.Name = strings.TrimSpace(s.Engagement.Name)
	if s.Engagement.Name == "" {
		return fmt.Errorf("engagement.name is required")
	}
	if len(s.Targets.Domains)+len(s.Targets.IPs)+len(s.Targets.CIDRs) == 0 {
		return fmt.Errorf("at least one target domain, IP, or CIDR is required")
	}
	if s.Engagement.ExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339, s.Engagement.ExpiresAt); err != nil {
			return fmt.Errorf("engagement.expires_at must be RFC3339: %w", err)
		}
	}
	if s.Policy.MaxRate < 1 || s.Policy.MaxRate > 1000 {
		return fmt.Errorf("policy.max_rate must be between 1 and 1000")
	}
	if s.Policy.MaxConcurrency < 1 || s.Policy.MaxConcurrency > 64 {
		return fmt.Errorf("policy.max_concurrency must be between 1 and 64")
	}
	if s.Policy.MaxHosts < 1 || s.Policy.MaxHosts > 1_000_000 {
		return fmt.Errorf("policy.max_hosts must be between 1 and 1000000")
	}
	if s.Policy.Exploitation {
		return fmt.Errorf("policy.exploitation is unsupported and must remain false")
	}
	if s.Policy.DoS {
		return fmt.Errorf("policy.dos is unsupported and must remain false")
	}
	if s.Policy.CredentialAttacks {
		return fmt.Errorf("policy.credential_attacks is unsupported and must remain false")
	}
	if err := normalizeDomains("targets.domains", s.Targets.Domains, true); err != nil {
		return err
	}
	if err := normalizeDomains("exclusions.domains", s.Exclusions.Domains, true); err != nil {
		return err
	}
	var err error
	if s.Targets.IPs, err = normalizeIPs("targets.ips", s.Targets.IPs); err != nil {
		return err
	}
	if s.Exclusions.IPs, err = normalizeIPs("exclusions.ips", s.Exclusions.IPs); err != nil {
		return err
	}
	if s.Targets.CIDRs, err = normalizeCIDRs("targets.cidrs", s.Targets.CIDRs); err != nil {
		return err
	}
	if s.Exclusions.CIDRs, err = normalizeCIDRs("exclusions.cidrs", s.Exclusions.CIDRs); err != nil {
		return err
	}
	if err := validatePorts("policy.allowed_ports", s.Policy.AllowedPorts); err != nil {
		return err
	}
	if err := validatePorts("exclusions.ports", s.Exclusions.Ports); err != nil {
		return err
	}
	for i, method := range s.Policy.AllowedMethods {
		method = strings.ToUpper(strings.TrimSpace(method))
		if method == "" || strings.ContainsAny(method, " \t\r\n") {
			return fmt.Errorf("policy.allowed_methods[%d] is invalid", i)
		}
		s.Policy.AllowedMethods[i] = method
	}
	for i, category := range s.Policy.AllowedCategories {
		category = strings.ToLower(strings.TrimSpace(category))
		if category == "" || strings.ContainsAny(category, " \t\r\n") {
			return fmt.Errorf("policy.allowed_categories[%d] is invalid", i)
		}
		s.Policy.AllowedCategories[i] = category
	}
	for i, window := range s.Policy.TimeWindows {
		start, err := time.Parse(time.RFC3339, window.Start)
		if err != nil {
			return fmt.Errorf("policy.time_windows[%d].start must be RFC3339: %w", i, err)
		}
		end, err := time.Parse(time.RFC3339, window.End)
		if err != nil {
			return fmt.Errorf("policy.time_windows[%d].end must be RFC3339: %w", i, err)
		}
		if !start.Before(end) {
			return fmt.Errorf("policy.time_windows[%d] end must be after start", i)
		}
		s.Policy.TimeWindows[i] = TimeWindow{Start: start.Format(time.RFC3339Nano), End: end.Format(time.RFC3339Nano)}
	}
	return nil
}

func normalizeDomains(field string, domains []string, allowWildcard bool) error {
	for i, domain := range domains {
		normalized, err := normalizeDomain(domain, allowWildcard)
		if err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
		domains[i] = normalized
	}
	return nil
}

func normalizeDomain(value string, allowWildcard bool) (string, error) {
	domain := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(value, ".")))
	wildcard := strings.HasPrefix(domain, "*.")
	if wildcard {
		if !allowWildcard {
			return "", fmt.Errorf("wildcards are not allowed")
		}
		domain = strings.TrimPrefix(domain, "*.")
	}
	if domain == "" || len(domain) > 253 || strings.Contains(domain, "*") {
		return "", fmt.Errorf("invalid domain %q", value)
	}
	for _, label := range strings.Split(domain, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("invalid domain %q", value)
		}
		for _, c := range label {
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return "", fmt.Errorf("invalid domain %q; use ASCII or punycode labels", value)
			}
		}
	}
	if wildcard {
		return "*." + domain, nil
	}
	return domain, nil
}

func normalizeIPs(field string, values []string) ([]string, error) {
	result := make([]string, len(values))
	for i, value := range values {
		addr, err := netip.ParseAddr(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("%s[%d] is not an IP address: %w", field, i, err)
		}
		result[i] = addr.Unmap().String()
	}
	return result, nil
}

func normalizeCIDRs(field string, values []string) ([]string, error) {
	result := make([]string, len(values))
	for i, value := range values {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("%s[%d] is not a CIDR: %w", field, i, err)
		}
		addr := prefix.Addr()
		if addr.Is4In6() {
			if prefix.Bits() < 96 {
				return nil, fmt.Errorf("%s[%d] has an ambiguous IPv4-mapped CIDR", field, i)
			}
			prefix = netip.PrefixFrom(addr.Unmap(), prefix.Bits()-96)
		}
		result[i] = prefix.Masked().String()
	}
	return result, nil
}

func validatePorts(field string, ports []int) error {
	for i, port := range ports {
		if port < 1 || port > 65535 {
			return fmt.Errorf("%s[%d] must be between 1 and 65535", field, i)
		}
	}
	return nil
}
