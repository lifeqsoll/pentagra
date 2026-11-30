// Package target parses and normalizes explicit infrastructure targets. It
// performs no network or filesystem access.
package target

import (
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
)

const (
	MaxTargets    = 256
	maxInputBytes = 1 << 20
)

type Kind string

const (
	KindDomain  Kind = "domain"
	KindAddress Kind = "ip"
	KindNetwork Kind = "cidr"
	KindLocal   Kind = "local"
)

// Target holds only normalized endpoint data. URL paths, queries, fragments,
// and user-supplied userinfo are never retained.
type Target struct {
	Kind   Kind   `json:"kind"`
	Host   string `json:"host"`
	Scheme string `json:"scheme,omitempty"`
	Port   int    `json:"port,omitempty"`
}

func (t Target) EffectivePort() int {
	if t.Port != 0 {
		return t.Port
	}
	switch t.Scheme {
	case "http":
		return 80
	case "https":
		return 443
	default:
		return 0
	}
}

func (t Target) Networkable() bool { return t.Kind == KindDomain || t.Kind == KindAddress }

// Parse accepts one or more targets separated by commas or newlines. It
// canonicalizes host names and addresses, strips non-endpoint URL data, and
// returns targets in first-seen order without duplicates.
func Parse(input string) ([]Target, error) {
	if len(input) > maxInputBytes {
		return nil, fmt.Errorf("target input exceeds %d bytes", maxInputBytes)
	}
	parts := strings.FieldsFunc(input, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' })
	if len(parts) == 0 {
		return nil, fmt.Errorf("at least one target is required")
	}
	if len(parts) > MaxTargets {
		return nil, fmt.Errorf("target list exceeds the limit of %d entries", MaxTargets)
	}

	result := make([]Target, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		value := strings.TrimSpace(part)
		if value == "" {
			continue
		}
		parsed, err := parseOne(value)
		if err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%s|%s|%s|%d", parsed.Kind, parsed.Scheme, parsed.Host, parsed.Port)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, parsed)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("at least one target is required")
	}
	return result, nil
}

func parseOne(value string) (Target, error) {
	if strings.EqualFold(value, "local") {
		return Target{Kind: KindLocal, Host: "local"}, nil
	}
	if strings.Contains(value, "://") {
		return parseURL(value)
	}
	if prefix, err := netip.ParsePrefix(value); err == nil {
		return Target{Kind: KindNetwork, Host: prefix.Masked().String()}, nil
	}
	if address, err := netip.ParseAddr(value); err == nil {
		return Target{Kind: KindAddress, Host: address.Unmap().String()}, nil
	}

	host, port, err := splitBareHostPort(value)
	if err != nil {
		return Target{}, err
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	if address, err := netip.ParseAddr(host); err == nil {
		return Target{Kind: KindAddress, Host: address.Unmap().String(), Port: port}, nil
	}
	if port != 0 && strings.Contains(host, ":") {
		return Target{}, fmt.Errorf("invalid target address")
	}
	domain, err := normalizeDomain(host)
	if err != nil {
		return Target{}, err
	}
	return Target{Kind: KindDomain, Host: domain, Port: port}, nil
}

func parseURL(raw string) (Target, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return Target{}, fmt.Errorf("invalid target URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return Target{}, fmt.Errorf("target URL scheme must be http or https")
	}
	if parsed.User != nil {
		return Target{}, fmt.Errorf("target URL must not contain userinfo")
	}
	if parsed.Fragment != "" {
		return Target{}, fmt.Errorf("target URL fragments are not supported")
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return Target{}, fmt.Errorf("target URL must include a host")
	}
	port := 0
	if portText := parsed.Port(); portText != "" {
		port, err = strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return Target{}, fmt.Errorf("target URL port must be between 1 and 65535")
		}
	}
	host, kind, err := normalizeHost(parsed.Hostname())
	if err != nil {
		return Target{}, err
	}
	return Target{Kind: kind, Host: host, Scheme: parsed.Scheme, Port: port}, nil
}

func splitBareHostPort(value string) (string, int, error) {
	if strings.HasPrefix(value, "[") {
		if host, portText, found := strings.Cut(value, "]:"); found {
			port, parseErr := parsePort(portText)
			return host + "]", port, parseErr
		}
		if strings.HasSuffix(value, "]") {
			return value, 0, nil
		}
		return "", 0, fmt.Errorf("invalid target address")
	}
	if strings.Count(value, ":") == 1 {
		colon := strings.LastIndexByte(value, ':')
		if colon <= 0 {
			return "", 0, fmt.Errorf("invalid target address")
		}
		portText := value[colon+1:]
		if portText == "" || !allDigits(portText) {
			return "", 0, fmt.Errorf("invalid target port")
		}
		port, err := parsePort(portText)
		if err != nil {
			return "", 0, err
		}
		return value[:colon], port, nil
	}
	return value, 0, nil
}

func parsePort(value string) (int, error) {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("target port must be between 1 and 65535")
	}
	return port, nil
}

func normalizeHost(host string) (string, Kind, error) {
	if address, err := netip.ParseAddr(host); err == nil {
		return address.Unmap().String(), KindAddress, nil
	}
	if strings.Contains(host, ":") {
		return "", "", fmt.Errorf("invalid target address")
	}
	domain, err := normalizeDomain(host)
	if err != nil {
		return "", "", err
	}
	return domain, KindDomain, nil
}

func normalizeDomain(host string) (string, error) {
	host = strings.TrimSpace(strings.TrimSuffix(host, "."))
	if host == "" || strings.Contains(host, "*") {
		return "", fmt.Errorf("invalid target domain")
	}
	domain, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", fmt.Errorf("invalid target domain")
	}
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	if len(domain) == 0 || len(domain) > 253 {
		return "", fmt.Errorf("invalid target domain")
	}
	labels := strings.Split(domain, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("invalid target domain")
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '-') {
				return "", fmt.Errorf("invalid target domain")
			}
		}
	}
	allNumeric := len(labels) > 1
	for _, label := range labels {
		if strings.Trim(label, "0123456789") != "" {
			allNumeric = false
		}
	}
	if allNumeric {
		return "", fmt.Errorf("invalid target domain")
	}
	return domain, nil
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if !unicode.IsDigit(char) || char > unicode.MaxASCII {
			return false
		}
	}
	return true
}
