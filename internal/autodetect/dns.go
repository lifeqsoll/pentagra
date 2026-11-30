package autodetect

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	defaultDNSQueryTimeout = 3 * time.Second
	maxDNSValues           = 64
	maxDNSErrorBytes       = 256
)

type DNSCollector struct {
	Resolver   Resolver
	Authorizer Authorizer
	Pacer      Pacer
	Timeout    time.Duration
	Now        func() time.Time
}

func (c DNSCollector) Collect(ctx context.Context, hostname string) DNSObservation {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	hostname = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostname), "."))
	result := DNSObservation{
		Host:        hostname,
		Status:      DNSStatusUnknown,
		Records:     []DNSRecord{{Type: "A"}, {Type: "AAAA"}, {Type: "CNAME"}, {Type: "NS"}, {Type: "MX"}},
		CollectedAt: now().UTC(),
	}
	if c.Resolver == nil {
		setAllRecordErrors(&result, "DNS resolver is unavailable")
		return result
	}
	if c.Authorizer == nil {
		result.Status = DNSStatusDenied
		setAllRecordErrors(&result, "scope authorizer is unavailable")
		return result
	}
	parsed, err := target.Parse(hostname)
	if err != nil || len(parsed) != 1 || parsed[0].Kind != target.KindDomain || parsed[0].Host != hostname {
		setAllRecordErrors(&result, "DNS lookup requires one normalized domain target")
		return result
	}

	failed := 0
	queries := []struct {
		name string
		fn   func(context.Context) ([]string, error)
	}{
		{name: "A", fn: func(ctx context.Context) ([]string, error) { return c.lookupIPs(ctx, "ip4", hostname) }},
		{name: "AAAA", fn: func(ctx context.Context) ([]string, error) { return c.lookupIPs(ctx, "ip6", hostname) }},
		{name: "CNAME", fn: func(ctx context.Context) ([]string, error) { return c.lookupCNAME(ctx, hostname) }},
		{name: "NS", fn: func(ctx context.Context) ([]string, error) { return c.lookupNS(ctx, hostname) }},
		{name: "MX", fn: func(ctx context.Context) ([]string, error) { return c.lookupMX(ctx, hostname) }},
	}
	for i, query := range queries {
		if err := ctx.Err(); err != nil {
			failed += len(queries) - i
			for j := i; j < len(result.Records); j++ {
				result.Records[j].Error = boundedError(err)
			}
			break
		}
		if err := c.Authorizer.Authorize(scope.Request{
			Host: hostname, Action: scope.ActionPassive, Category: "dns", HostsRequested: 1,
		}); err != nil {
			result.Status = DNSStatusDenied
			result.Records[i].Error = boundedError(err)
			for j := i + 1; j < len(result.Records); j++ {
				result.Records[j].Error = "not queried after scope denial"
			}
			return result
		}
		if c.Pacer != nil {
			if err := c.Pacer.Wait(ctx); err != nil {
				failed++
				result.Records[i].Error = boundedError(err)
				continue
			}
		}
		queryCtx, cancel := context.WithTimeout(ctx, c.queryTimeout())
		values, queryErr := query.fn(queryCtx)
		cancel()
		if queryErr != nil {
			failed++
			result.Records[i].Error = boundedError(queryErr)
			continue
		}
		result.Records[i].Values = normalizeValues(values)
	}
	if failed == len(queries) {
		result.Status = DNSStatusUnknown
	} else if failed > 0 {
		result.Status = DNSStatusPartial
	} else {
		result.Status = DNSStatusComplete
	}
	return result
}

func (c DNSCollector) lookupIPs(ctx context.Context, network, host string) ([]string, error) {
	addresses, err := c.Resolver.LookupIP(ctx, network, host)
	if err != nil {
		return nil, err
	}
	values := make([]string, 0, len(addresses))
	for _, raw := range addresses {
		if raw == nil {
			continue
		}
		if network == "ip4" {
			raw = raw.To4()
			if raw == nil {
				continue
			}
		} else {
			if raw.To4() != nil {
				continue
			}
			raw = raw.To16()
			if raw == nil {
				continue
			}
		}
		address, ok := netip.AddrFromSlice(raw)
		if !ok {
			continue
		}
		values = append(values, address.Unmap().String())
		if len(values) == maxDNSValues {
			break
		}
	}
	return values, nil
}

func (c DNSCollector) lookupCNAME(ctx context.Context, host string) ([]string, error) {
	canonical, err := c.Resolver.LookupCNAME(ctx, host)
	if err != nil {
		return nil, err
	}
	canonical = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(canonical), "."))
	if canonical == "" || canonical == host {
		return nil, nil
	}
	return []string{canonical}, nil
}

func (c DNSCollector) lookupNS(ctx context.Context, host string) ([]string, error) {
	records, err := c.Resolver.LookupNS(ctx, host)
	if err != nil {
		return nil, err
	}
	values := make([]string, 0, len(records))
	for _, record := range records {
		if record != nil {
			values = append(values, strings.ToLower(strings.TrimSuffix(strings.TrimSpace(record.Host), ".")))
		}
		if len(values) == maxDNSValues {
			break
		}
	}
	return values, nil
}

func (c DNSCollector) lookupMX(ctx context.Context, host string) ([]string, error) {
	records, err := c.Resolver.LookupMX(ctx, host)
	if err != nil {
		return nil, err
	}
	values := make([]string, 0, len(records))
	for _, record := range records {
		if record != nil {
			values = append(values, fmt.Sprintf("%d %s", record.Pref, strings.ToLower(strings.TrimSuffix(strings.TrimSpace(record.Host), "."))))
		}
		if len(values) == maxDNSValues {
			break
		}
	}
	return values, nil
}

func (c DNSCollector) queryTimeout() time.Duration {
	if c.Timeout <= 0 {
		return defaultDNSQueryTimeout
	}
	if c.Timeout > 10*time.Second {
		return 10 * time.Second
	}
	return c.Timeout
}

func setAllRecordErrors(observation *DNSObservation, message string) {
	for i := range observation.Records {
		observation.Records[i].Error = message
	}
}

func boundedError(err error) string {
	if err == nil {
		return ""
	}
	message := security.Redact(err.Error())
	if len(message) > maxDNSErrorBytes {
		message = message[:maxDNSErrorBytes]
	}
	return message
}

func normalizeValues(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = security.Redact(strings.TrimSpace(value))
		if value == "" || len(value) > 512 {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
		if len(result) == maxDNSValues {
			break
		}
	}
	sort.Strings(result)
	return result
}
