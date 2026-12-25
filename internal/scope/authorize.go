package scope

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// ExecutionDeadline returns the end of the continuous authorization interval
// containing now. It is used to cancel work that would otherwise outlive its
// engagement expiry or active time window. A false result means there is no
// active bounded interval; adapters still enforce authorization before acting.
func (s Scope) ExecutionDeadline(now time.Time) (time.Time, bool) {
	if now.IsZero() {
		now = time.Now()
	}
	var deadline time.Time
	if s.Engagement.ExpiresAt != "" {
		expiresAt, err := time.Parse(time.RFC3339, s.Engagement.ExpiresAt)
		if err != nil || !now.Before(expiresAt) {
			return time.Time{}, false
		}
		deadline = expiresAt
	}
	if len(s.Policy.TimeWindows) > 0 {
		windowEnd, ok := activeWindowEnd(s.Policy.TimeWindows, now)
		if !ok {
			return time.Time{}, false
		}
		if deadline.IsZero() || windowEnd.Before(deadline) {
			deadline = windowEnd
		}
	}
	return deadline, !deadline.IsZero()
}

func activeWindowEnd(windows []TimeWindow, now time.Time) (time.Time, bool) {
	type interval struct {
		start time.Time
		end   time.Time
	}
	intervals := make([]interval, 0, len(windows))
	for _, window := range windows {
		start, startErr := time.Parse(time.RFC3339, window.Start)
		end, endErr := time.Parse(time.RFC3339, window.End)
		if startErr == nil && endErr == nil && start.Before(end) {
			intervals = append(intervals, interval{start: start, end: end})
		}
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i].start.Before(intervals[j].start) })

	var activeEnd time.Time
	for _, interval := range intervals {
		if activeEnd.IsZero() {
			if interval.start.After(now) {
				break
			}
			if !now.Before(interval.end) {
				continue
			}
			activeEnd = interval.end
			continue
		}
		if interval.start.After(activeEnd) {
			break
		}
		if interval.end.After(activeEnd) {
			activeEnd = interval.end
		}
	}
	return activeEnd, !activeEnd.IsZero()
}

// Authorize checks one planned action against an explicit engagement scope.
// Call it immediately before every network or local-audit action.
func (s Scope) Authorize(req Request) error {
	deny := func(reason string) error { return &DeniedError{Host: req.Host, Reason: reason} }
	if err := s.Validate(); err != nil {
		return deny("invalid scope: " + err.Error())
	}
	if !s.Engagement.Authorized {
		return deny("engagement is not marked authorized")
	}
	now := req.At
	if now.IsZero() {
		now = time.Now()
	}
	if s.Engagement.ExpiresAt != "" {
		expiresAt, _ := time.Parse(time.RFC3339, s.Engagement.ExpiresAt)
		if !now.Before(expiresAt) {
			return deny("authorization scope has expired")
		}
	}
	if !withinTimeWindow(s.Policy.TimeWindows, now) {
		return deny("request is outside the authorized time window")
	}
	if !targetMatches(s.Targets, req.Host) {
		return deny("target is not explicitly included")
	}
	if targetExcluded(s.Exclusions, req.Host) {
		return deny("target matches an exclusion")
	}
	for _, port := range s.Exclusions.Ports {
		if req.Port != 0 && req.Port == port {
			return deny("port is excluded")
		}
	}
	if req.HostsRequested < 1 && req.Action != ActionPassive {
		return deny("requested host count must be positive")
	}
	if req.HostsRequested > s.Policy.MaxHosts {
		return deny("requested host count exceeds policy.max_hosts")
	}

	switch req.Action {
	case ActionPassive:
		if !s.Policy.Passive {
			return deny("passive collection is disabled by policy")
		}
		if strings.EqualFold(strings.TrimSpace(req.Method), "SUBDOMAIN_DISCOVERY") {
			if !s.Policy.SubdomainDiscovery {
				return deny("subdomain discovery is not authorized by policy")
			}
			if !hasExplicitDomainGrant(s.Targets, req.Host) {
				return deny("subdomain discovery requires an explicitly included domain root")
			}
		}
		if req.Category != "" && len(s.Policy.AllowedCategories) > 0 && !containsFold(s.Policy.AllowedCategories, req.Category) {
			return deny("category is not allowed")
		}
		return nil
	case ActionActive, ActionAuthenticated:
		if !s.Policy.ActiveScanning {
			return deny("active scanning is disabled by policy")
		}
		if req.Action == ActionAuthenticated && !s.Policy.AuthenticatedAudit {
			return deny("authenticated audit is not enabled by policy")
		}
		method := strings.ToUpper(strings.TrimSpace(req.Method))
		if method == "POST" && !s.Policy.AllowPost {
			return deny("POST is not authorized by policy")
		}
		if method == "POST" && !req.ConfirmPost {
			return deny("POST requires explicit operator confirmation")
		}
		if method == "PUT" || method == "PATCH" || method == "DELETE" {
			return deny(fmt.Sprintf("state-changing method %s is unsupported", method))
		}
		if req.Port < 1 || req.Port > 65535 || !containsPort(s.Policy.AllowedPorts, req.Port) {
			return deny("port is not allowed")
		}
		if req.Method == "" || !containsFold(s.Policy.AllowedMethods, req.Method) {
			return deny("method is not allowed")
		}
		if req.Category == "" || !containsFold(s.Policy.AllowedCategories, req.Category) {
			return deny("category is not allowed")
		}
		if req.Rate < 1 || req.Rate > s.Policy.MaxRate {
			return deny("requested rate exceeds policy.max_rate or is not specified")
		}
		if req.Concurrency < 1 || req.Concurrency > s.Policy.MaxConcurrency {
			return deny("requested concurrency exceeds policy.max_concurrency or is not specified")
		}
		if req.HostsRequested < 1 {
			return deny("requested host count must be positive")
		}
		return nil
	case ActionConfigRead:
		if !s.Policy.ActiveScanning {
			return deny("read-only configuration audit is not enabled by policy")
		}
		if req.Category == "" || !containsFold(s.Policy.AllowedCategories, req.Category) {
			return deny("category is not allowed")
		}
		if req.HostsRequested != 1 {
			return deny("local configuration audit must target one scoped host")
		}
		return nil
	default:
		return deny(fmt.Sprintf("action %q is unsupported", req.Action))
	}
}

func withinTimeWindow(windows []TimeWindow, now time.Time) bool {
	if len(windows) == 0 {
		return true
	}
	for _, window := range windows {
		start, _ := time.Parse(time.RFC3339, window.Start)
		end, _ := time.Parse(time.RFC3339, window.End)
		if !now.Before(start) && now.Before(end) {
			return true
		}
	}
	return false
}

func targetMatches(targets Targets, rawHost string) bool {
	host := strings.TrimSpace(rawHost)
	if prefix, err := netip.ParsePrefix(host); err == nil {
		prefix = normalizePrefix(prefix)
		for _, raw := range targets.CIDRs {
			allowed, _ := netip.ParsePrefix(raw)
			if prefixWithin(normalizePrefix(allowed), prefix) {
				return true
			}
		}
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		for _, raw := range targets.IPs {
			allowed, _ := netip.ParseAddr(raw)
			if addr == allowed.Unmap() {
				return true
			}
		}
		for _, raw := range targets.CIDRs {
			allowed, _ := netip.ParsePrefix(raw)
			if normalizePrefix(allowed).Contains(addr) {
				return true
			}
		}
		return false
	}
	normalized, err := normalizeDomain(host, false)
	if err != nil {
		return false
	}
	for _, grant := range targets.Domains {
		if domainMatches(normalized, grant) {
			return true
		}
	}
	return false
}

func hasExplicitDomainGrant(targets Targets, rawHost string) bool {
	host, err := normalizeDomain(rawHost, false)
	if err != nil {
		return false
	}
	for _, grant := range targets.Domains {
		normalized, err := normalizeDomain(grant, true)
		if err == nil && !strings.HasPrefix(normalized, "*.") && normalized == host {
			return true
		}
	}
	return false
}

func targetExcluded(exclusions Exclusions, rawHost string) bool {
	host := strings.TrimSpace(rawHost)
	if prefix, err := netip.ParsePrefix(host); err == nil {
		prefix = normalizePrefix(prefix)
		for _, raw := range exclusions.IPs {
			addr, _ := netip.ParseAddr(raw)
			if prefix.Contains(addr.Unmap()) {
				return true
			}
		}
		for _, raw := range exclusions.CIDRs {
			excluded, _ := netip.ParsePrefix(raw)
			if prefixesOverlap(prefix, normalizePrefix(excluded)) {
				return true
			}
		}
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		for _, raw := range exclusions.IPs {
			excluded, _ := netip.ParseAddr(raw)
			if addr == excluded.Unmap() {
				return true
			}
		}
		for _, raw := range exclusions.CIDRs {
			excluded, _ := netip.ParsePrefix(raw)
			if normalizePrefix(excluded).Contains(addr) {
				return true
			}
		}
		return false
	}
	normalized, err := normalizeDomain(host, false)
	if err != nil {
		return false
	}
	for _, exclusion := range exclusions.Domains {
		if domainMatches(normalized, exclusion) {
			return true
		}
	}
	return false
}

func domainMatches(host, grant string) bool {
	grant = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(grant), "."))
	if strings.HasPrefix(grant, "*.") {
		suffix := strings.TrimPrefix(grant, "*.")
		return host != suffix && strings.HasSuffix(host, "."+suffix)
	}
	return host == grant
}

func normalizePrefix(prefix netip.Prefix) netip.Prefix {
	addr := prefix.Addr()
	if addr.Is4In6() && prefix.Bits() >= 96 {
		return netip.PrefixFrom(addr.Unmap(), prefix.Bits()-96).Masked()
	}
	return prefix.Masked()
}

func prefixWithin(allowed, requested netip.Prefix) bool {
	return allowed.Addr().Is4() == requested.Addr().Is4() && requested.Bits() >= allowed.Bits() && allowed.Contains(requested.Addr())
}

func prefixesOverlap(a, b netip.Prefix) bool {
	return a.Addr().Is4() == b.Addr().Is4() && (a.Contains(b.Addr()) || b.Contains(a.Addr()))
}

func containsPort(ports []int, requested int) bool {
	for _, port := range ports {
		if port == requested {
			return true
		}
	}
	return false
}

func containsFold(values []string, requested string) bool {
	requested = strings.ToLower(strings.TrimSpace(requested))
	for _, value := range values {
		if strings.ToLower(strings.TrimSpace(value)) == requested {
			return true
		}
	}
	return false
}
