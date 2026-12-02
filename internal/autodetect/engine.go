package autodetect

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"penta/internal/profiles"
	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
	builtinprofiles "penta/profiles"
)

const (
	maxEndpointAddresses  = 4
	defaultPacingInterval = time.Second
)

type Evidence struct {
	ID                  string                    `json:"id"`
	Kind                string                    `json:"kind"`
	Target              string                    `json:"target"`
	Source              string                    `json:"source"`
	CollectorID         string                    `json:"collector_id,omitempty"`
	SourceType          string                    `json:"source_type,omitempty"`
	ObservationType     string                    `json:"observation_type,omitempty"`
	ObservedValue       string                    `json:"observed_value,omitempty"`
	Interpretation      string                    `json:"interpretation,omitempty"`
	ConfidenceClass     report.ConfidenceClass    `json:"confidence_class,omitempty"`
	ConfidenceRationale string                    `json:"confidence_rationale,omitempty"`
	VerificationStatus  report.VerificationStatus `json:"verification_status,omitempty"`
	Summary             string                    `json:"summary"`
	CollectedAt         time.Time                 `json:"collected_at"`
}

type Fingerprint struct {
	Name                string                    `json:"name"`
	Target              string                    `json:"target"`
	Category            string                    `json:"category"`
	Confidence          float64                   `json:"confidence,omitempty"`
	ConfidenceClass     report.ConfidenceClass    `json:"confidence_class,omitempty"`
	ConfidenceRationale string                    `json:"confidence_rationale,omitempty"`
	VerificationStatus  report.VerificationStatus `json:"verification_status,omitempty"`
	EvidenceIDs         []string                  `json:"evidence_ids"`
	Source              string                    `json:"source"`
	Timestamp           time.Time                 `json:"timestamp"`
	Method              string                    `json:"method"`
	Limitations         []string                  `json:"limitations"`
}

type ProfileRecommendation struct {
	ProfileID           string                    `json:"profile_id"`
	Name                string                    `json:"name"`
	Status              string                    `json:"status"`
	Confidence          float64                   `json:"confidence,omitempty"`
	ConfidenceClass     report.ConfidenceClass    `json:"confidence_class,omitempty"`
	ConfidenceRationale string                    `json:"confidence_rationale,omitempty"`
	VerificationStatus  report.VerificationStatus `json:"verification_status,omitempty"`
	Reason              string                    `json:"reason"`
	EvidenceIDs         []string                  `json:"evidence_ids"`
	Ready               bool                      `json:"ready"`
}

type TargetDetection struct {
	Target      target.Target     `json:"target"`
	Status      string            `json:"status"`
	DNS         *DNSObservation   `json:"dns,omitempty"`
	TLS         []TLSObservation  `json:"tls,omitempty"`
	HTTP        []HTTPObservation `json:"http,omitempty"`
	Limitations []string          `json:"limitations,omitempty"`
}

type DetectionResult struct {
	GeneratedAt     time.Time               `json:"generated_at"`
	Targets         []TargetDetection       `json:"targets"`
	Evidence        []Evidence              `json:"evidence"`
	Fingerprints    []Fingerprint           `json:"fingerprints"`
	Recommendations []ProfileRecommendation `json:"recommendations"`
	Unknown         []string                `json:"unknown"`
	Limitations     []string                `json:"limitations"`
}

type Engine struct {
	Resolver     Resolver
	Prober       EndpointProber
	Profiles     *profiles.Registry
	Pacer        Pacer
	Interval     time.Duration
	MaxAddresses int
	Now          func() time.Time
}

func NewEngine() Engine {
	return Engine{Resolver: net.DefaultResolver, Interval: defaultPacingInterval}
}

// Detect performs bounded, scope-checked metadata collection for normalized
// targets. It never expands a CIDR or follows a DNS alias or HTTP redirect.
func (e Engine) Detect(ctx context.Context, targets []target.Target, authorized scope.Scope) (DetectionResult, error) {
	if len(targets) == 0 {
		return DetectionResult{}, fmt.Errorf("at least one target is required")
	}
	if len(targets) > target.MaxTargets {
		return DetectionResult{}, fmt.Errorf("target list exceeds the limit of %d entries", target.MaxTargets)
	}
	if err := authorized.Validate(); err != nil {
		return DetectionResult{}, fmt.Errorf("invalid scope: %w", err)
	}
	if !authorized.Engagement.Authorized {
		return DetectionResult{}, fmt.Errorf("scope engagement is not marked authorized")
	}
	if len(targets) > authorized.Policy.MaxHosts {
		return DetectionResult{}, fmt.Errorf("target count %d exceeds scope maximum of %d hosts", len(targets), authorized.Policy.MaxHosts)
	}
	registry := e.Profiles
	if registry == nil {
		var err error
		registry, err = profiles.LoadFS(builtinprofiles.Builtins)
		if err != nil {
			return DetectionResult{}, fmt.Errorf("load profile registry: %w", err)
		}
	}
	now := e.now()
	if deadline, bounded := authorized.ExecutionDeadline(now); bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	pacer := e.Pacer
	if pacer == nil {
		interval := e.Interval
		if interval == 0 {
			interval = defaultPacingInterval
		}
		pacer = &IntervalPacer{Interval: interval, Now: e.Now}
	}
	resolver := e.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	prober := e.Prober
	prober.Authorizer = authorized
	prober.Pacer = pacer
	if prober.Now == nil {
		prober.Now = e.Now
	}
	maxAddresses := e.MaxAddresses
	if maxAddresses <= 0 || maxAddresses > maxEndpointAddresses {
		maxAddresses = maxEndpointAddresses
	}

	result := DetectionResult{
		GeneratedAt: now.UTC(), Targets: make([]TargetDetection, 0, len(targets)),
		Evidence: []Evidence{}, Fingerprints: []Fingerprint{}, Recommendations: []ProfileRecommendation{},
	}
	unknown := map[string]struct{}{
		"database": {}, "vpn": {}, "operating_system": {}, "identity": {}, "cloud": {},
		"internal_network": {}, "management_panel": {}, "web_endpoint": {}, "tls_endpoint": {},
		"cms": {}, "api_protocol": {}, "graphql": {}, "soap": {}, "oauth_oidc_saml": {}, "websocket": {},
	}
	var collectedEvidence []Evidence
	var fingerprints []Fingerprint
	resolvedHostsUsed := 0
	limitations := []string{
		"Only DNS record metadata, TLS certificate metadata, and allowlisted HTTP HEAD response headers are collected; response bodies are never read.",
		"DNS aliases and HTTP redirects are recorded but not followed; CIDR targets are not expanded.",
		"Self-reported server headers and provider-related DNS aliases are indicators, not verified product identity.",
	}
	for targetIndex, endpoint := range targets {
		if err := ctx.Err(); err != nil {
			return DetectionResult{}, fmt.Errorf("detection canceled: %w", err)
		}
		item := TargetDetection{Target: endpoint, Status: "unknown"}
		switch endpoint.Kind {
		case target.KindLocal:
			item.Limitations = append(item.Limitations, "auto-detect does not collect local inventory; use an orchestrated local inventory profile")
			limitations = append(limitations, item.Limitations...)
		case target.KindNetwork:
			if err := authorized.Authorize(scope.Request{Host: endpoint.Host, Action: scope.ActionPassive, Category: "dns", HostsRequested: 1}); err != nil {
				item.Status = "denied"
				item.Limitations = append(item.Limitations, boundedError(err))
			} else {
				item.Limitations = append(item.Limitations, "CIDR target parsed and scope-checked; address expansion is not enabled")
			}
			limitations = append(limitations, item.Limitations...)
		case target.KindAddress, target.KindDomain:
			addresses, dnsEvidence := e.resolveEndpoint(ctx, endpoint, resolver, authorized, pacer, now, &collectedEvidence)
			item.DNS = dnsEvidence.observation
			fingerprints = append(fingerprints, fingerprintDNS(dnsEvidence.observation, dnsEvidence.evidenceByType)...)
			if dnsEvidence.observation != nil && dnsEvidence.observation.Status == DNSStatusDenied {
				item.Status = "denied"
				item.Limitations = append(item.Limitations, "DNS collection stopped after scope denied a query")
			}
			if endpoint.Kind == target.KindAddress {
				address, err := netip.ParseAddr(endpoint.Host)
				if err != nil {
					item.Limitations = append(item.Limitations, "target IP address could not be parsed")
				} else {
					addresses = []netip.Addr{address.Unmap()}
				}
			}
			authorizedAddresses := make([]netip.Addr, 0, len(addresses))
			for _, address := range addresses {
				if addressIsProbeAuthorized(authorized, endpoint, address) {
					authorizedAddresses = append(authorizedAddresses, address)
				}
			}
			if len(authorizedAddresses) < len(addresses) {
				item.Limitations = append(item.Limitations, fmt.Sprintf("scope excluded %d resolved address(es) before service probe budgeting", len(addresses)-len(authorizedAddresses)))
			}
			addresses = authorizedAddresses
			if len(addresses) > maxAddresses {
				item.Limitations = append(item.Limitations, fmt.Sprintf("service probes limited to %d of %d resolved addresses", maxAddresses, len(addresses)))
				addresses = addresses[:maxAddresses]
			}
			remainingHosts := max(0, authorized.Policy.MaxHosts-resolvedHostsUsed)
			futureTargets := len(targets) - targetIndex - 1
			scopeAddressLimit := max(0, remainingHosts-futureTargets)
			addressLimit := min(maxAddresses, scopeAddressLimit)
			if len(addresses) > addressLimit {
				limitation := fmt.Sprintf("scope max_hosts limited service probes to %d of %d resolved addresses", addressLimit, len(addresses))
				item.Limitations = append(item.Limitations, limitation)
				addresses = addresses[:addressLimit]
			}
			resolvedHostsUsed += len(addresses)
			for _, address := range addresses {
				for _, scheme := range probeSchemes(endpoint) {
					port := endpoint.Port
					if port == 0 {
						if scheme == "https" {
							port = 443
						} else {
							port = 80
						}
					}
					if scheme == "https" {
						tlsObservation := prober.ProbeTLS(ctx, endpoint, address, port)
						item.TLS = append(item.TLS, tlsObservation)
						if tlsObservation.Status == ProbeStatusComplete {
							id := addTLSEvidence(&collectedEvidence, endpoint.Host, tlsObservation)
							fingerprints = append(fingerprints, fingerprintTLS(tlsObservation, id)...)
							delete(unknown, "tls_endpoint")
						}
						if tlsObservation.Status != ProbeStatusComplete || !tlsObservation.Verified {
							item.Limitations = append(item.Limitations, "HTTPS metadata request skipped because certificate verification did not succeed")
							continue
						}
					}
					httpObservation := prober.ProbeHTTP(ctx, endpoint, address, scheme, port)
					item.HTTP = append(item.HTTP, httpObservation)
					if httpObservation.Status == ProbeStatusComplete {
						responseID, headerIDs := addHTTPEvidence(&collectedEvidence, endpoint.Host, httpObservation)
						fingerprints = append(fingerprints, fingerprintHTTP(httpObservation, responseID, headerIDs)...)
						delete(unknown, "web_endpoint")
					} else if httpObservation.Status == ProbeStatusDenied {
						item.Status = "denied"
					}
				}
			}
		default:
			return DetectionResult{}, fmt.Errorf("unsupported target kind %q", endpoint.Kind)
		}
		if item.Status != "denied" && (hasCompletedTLS(item.TLS) || hasCompletedHTTP(item.HTTP) || hasDNSValues(item.DNS)) {
			item.Status = "observed"
		}
		item.Limitations = uniqueSorted(item.Limitations)
		limitations = append(limitations, item.Limitations...)
		result.Targets = append(result.Targets, item)
	}
	if err := ctx.Err(); err != nil {
		return DetectionResult{}, fmt.Errorf("detection canceled: %w", err)
	}
	result.Evidence = collectedEvidence
	result.Fingerprints = mergeFingerprints(fingerprints)
	result.Recommendations = recommendProfiles(registry, result.Fingerprints)
	for value := range unknown {
		result.Unknown = append(result.Unknown, value)
	}
	result.Unknown = uniqueSorted(result.Unknown)
	result.Limitations = uniqueSorted(limitations)
	return result, nil
}

type dnsCollection struct {
	observation    *DNSObservation
	evidenceByType map[string]string
}

func addressIsProbeAuthorized(authorized scope.Scope, endpoint target.Target, address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
		return false
	}
	for _, scheme := range probeSchemes(endpoint) {
		port := endpoint.Port
		if port == 0 {
			if scheme == "https" {
				port = 443
			} else {
				port = 80
			}
		}
		checks := []struct{ category, method string }{{category: "http", method: "HEAD"}}
		if scheme == "https" {
			checks = append(checks, struct{ category, method string }{category: "tls", method: "TLS_HANDSHAKE"})
		}
		allowed := true
		for _, check := range checks {
			for _, host := range []string{endpoint.Host, address.String()} {
				if authorized.Authorize(scope.Request{Host: host, Port: port, Action: scope.ActionActive, Category: check.category, Method: check.method, Rate: 1, Concurrency: 1, HostsRequested: 1}) != nil {
					allowed = false
					break
				}
			}
			if !allowed {
				break
			}
		}
		if allowed {
			return true
		}
	}
	return false
}

func (e Engine) resolveEndpoint(ctx context.Context, endpoint target.Target, resolver Resolver, authorized scope.Scope, pacer Pacer, now time.Time, evidence *[]Evidence) ([]netip.Addr, dnsCollection) {
	if endpoint.Kind != target.KindDomain {
		return nil, dnsCollection{}
	}
	collector := DNSCollector{Resolver: resolver, Authorizer: authorized, Pacer: pacer, Now: func() time.Time { return now }}
	observation := collector.Collect(ctx, endpoint.Host)
	collection := dnsCollection{observation: &observation, evidenceByType: make(map[string]string)}
	for _, record := range observation.Records {
		if len(record.Values) == 0 {
			continue
		}
		id := addEvidence(evidence, "dns_"+strings.ToLower(record.Type), endpoint.Host, "DNS resolver", record.Type+" records: "+strings.Join(record.Values, ", "), now)
		collection.evidenceByType[record.Type] = id
	}
	var addresses []netip.Addr
	for _, record := range observation.Records {
		if record.Type != "A" && record.Type != "AAAA" {
			continue
		}
		for _, value := range record.Values {
			address, err := netip.ParseAddr(value)
			if err == nil {
				addresses = append(addresses, address.Unmap())
			}
		}
	}
	sort.Slice(addresses, func(i, j int) bool { return addresses[i].Compare(addresses[j]) < 0 })
	return uniqueAddresses(addresses), collection
}

func probeSchemes(endpoint target.Target) []string {
	if endpoint.Scheme == "http" || endpoint.Scheme == "https" {
		return []string{endpoint.Scheme}
	}
	return []string{"https", "http"}
}

func hasCompletedTLS(observations []TLSObservation) bool {
	for _, observation := range observations {
		if observation.Status == ProbeStatusComplete {
			return true
		}
	}
	return false
}

func hasCompletedHTTP(observations []HTTPObservation) bool {
	for _, observation := range observations {
		if observation.Status == ProbeStatusComplete {
			return true
		}
	}
	return false
}

func hasDNSValues(observation *DNSObservation) bool {
	if observation == nil {
		return false
	}
	for _, record := range observation.Records {
		if len(record.Values) > 0 {
			return true
		}
	}
	return false
}

func addEvidence(evidence *[]Evidence, kind, host, source, summary string, collectedAt time.Time) string {
	id := fmt.Sprintf("ev-%04d", len(*evidence)+1)
	sourceType := "resolver_observation"
	confidenceClass := report.ConfidenceInferred
	verificationStatus := report.VerificationUnverified
	if strings.HasPrefix(kind, "http_header") {
		sourceType = report.EvidenceSourceSelfReported
		confidenceClass = report.ConfidenceSelfReported
	} else if kind == "http_response" || kind == "tls_metadata" {
		sourceType = "verification"
		confidenceClass = report.ConfidenceVerified
		verificationStatus = report.VerificationVerified
	}
	*evidence = append(*evidence, Evidence{
		ID: id, Kind: security.Redact(kind), Target: security.Redact(host), Source: security.Redact(source),
		CollectorID: "penta-autodetect", SourceType: sourceType, ObservationType: security.Redact(kind),
		ObservedValue: boundedHeader(summary), Interpretation: boundedHeader(summary),
		ConfidenceClass: confidenceClass, ConfidenceRationale: report.ConfidenceRationale(confidenceClass),
		VerificationStatus: verificationStatus, Summary: boundedHeader(summary), CollectedAt: collectedAt.UTC(),
	})
	return id
}

func addTLSEvidence(evidence *[]Evidence, host string, observation TLSObservation) string {
	verification := "verification failed"
	if observation.Verified {
		verification = "certificate verified"
	}
	summary := fmt.Sprintf("%s negotiated; %s; certificate expiry %s", observation.Protocol, verification, observation.NotAfter.UTC().Format(time.RFC3339))
	if !observation.Verified && observation.VerifyError != "" {
		summary += "; " + observation.VerifyError
	}
	return addEvidence(evidence, "tls_metadata", host, "TLS handshake", summary, observation.CollectedAt)
}

func addHTTPEvidence(evidence *[]Evidence, host string, observation HTTPObservation) (string, map[string]string) {
	responseID := addEvidence(evidence, "http_response", host, "HTTP HEAD", fmt.Sprintf("HTTP HEAD returned status code %d; response body was not read", observation.StatusCode), observation.CollectedAt)
	headerIDs := make(map[string]string)
	for _, header := range []string{"Server", "X-Powered-By", "Via", "X-Cache", "CF-Ray"} {
		if value := observation.Headers[header]; value != "" {
			headerIDs[header] = addEvidence(evidence, "http_header", host, "HTTP response header", header+" header reports "+value, observation.CollectedAt)
		}
	}
	return responseID, headerIDs
}

func uniqueAddresses(addresses []netip.Addr) []netip.Addr {
	result := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		if len(result) == 0 || result[len(result)-1] != address {
			result = append(result, address)
		}
	}
	return result
}

func uniqueSorted(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(security.Redact(value))
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func (e Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}
