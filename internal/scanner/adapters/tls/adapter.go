package tls

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Adapter struct {
	Resolver Resolver
	RootCAs  *x509.CertPool
}

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if task.Action != scope.ActionActive || task.Category != "tls" || task.Method != "TLS_HANDSHAKE" || !task.Target.Networkable() {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "TLS audit requires an explicitly authorized TLS handshake"}
	}
	port := task.Port
	if port == 0 {
		port = task.Target.EffectivePort()
	}
	if port < 1 || port > 65535 {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "TLS target port is not explicitly selected"}
	}
	if err := authorize(task, task.Target.Host, port); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "TLS target is outside the authorized scope"}
	}
	addresses, status, reason := adapter.authorizedAddresses(ctx, task, port)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	if len(addresses) == 0 {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "DNS answers do not include an explicitly scoped IP address"}
	}
	// One task opens one pinned TCP connection. This prevents DNS changes between
	// authorization and connect from redirecting the probe to another address.
	address := addresses[0]
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	evidenceID := stableID("evidence", fmt.Sprintf("tls|%s|%d|%s", task.Target.Host, port, address))
	hostID := stableID("asset", "host|"+task.Target.Host)
	serviceID := stableID("asset", fmt.Sprintf("tls-service|%s|%d", task.Target.Host, port))
	connectTimeout := task.Timeout
	if connectTimeout <= 0 {
		connectTimeout = 10 * time.Second
	}
	dialer := &net.Dialer{Timeout: connectTimeout}
	connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(address.String(), fmt.Sprint(port)))
	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "TLS connection exceeded the task timeout"}
			}
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "TLS connection was cancelled"}
		}
		if timeoutError(err) {
			return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "TLS connection exceeded the task timeout"}
		}
		return scanner.ModuleResult{Status: report.ExecutionCompleted, Reason: "TCP connection failed before TLS negotiation", Evidence: []report.Evidence{{ID: evidenceID, Kind: "tls_probe", SourceTool: "penta-tls", Summary: "TLS service could not be reached on the authorized endpoint", Content: fmt.Sprintf("host=%s; port=%d; result=tcp_connection_failed", task.Target.Host, port), CollectedAt: time.Now().UTC()}}}
	}
	defer connection.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	} else {
		_ = connection.SetDeadline(time.Now().Add(connectTimeout))
	}
	serverName := task.Target.Host
	if ip, parseErr := netip.ParseAddr(serverName); parseErr == nil {
		serverName = ip.String()
	}
	config := &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS13, RootCAs: adapter.RootCAs, NextProtos: []string{"h2", "http/1.1"}}
	secureConn := tls.Client(connection, config)
	handshakeErr := secureConn.HandshakeContext(ctx)
	state := secureConn.ConnectionState()
	if handshakeErr != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "TLS handshake exceeded the task timeout"}
			}
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "TLS handshake was cancelled"}
		}
		if timeoutError(handshakeErr) {
			return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "TLS handshake exceeded the task timeout"}
		}
		result.Evidence = append(result.Evidence, report.Evidence{ID: evidenceID, Kind: "tls_probe", SourceTool: "penta-tls", Summary: "TLS negotiation did not complete", Content: fmt.Sprintf("host=%s; port=%d; result=%s", task.Target.Host, port, classifyHandshakeError(handshakeErr)), CollectedAt: time.Now().UTC()})
		result.Assets = append(result.Assets,
			report.Asset{ID: hostID, Type: "host", Name: task.Target.Host, Address: task.Target.Host, Source: "penta-tls", Confidence: 0.99, EvidenceIDs: []string{evidenceID}},
			report.Asset{ID: serviceID, Type: "tls_service", Name: "TLS", Address: net.JoinHostPort(task.Target.Host, fmt.Sprint(port)), Source: "penta-tls", Confidence: 0.85, EvidenceIDs: []string{evidenceID}},
		)
		result.Relations = append(result.Relations, relation(hostID, serviceID, report.RelationExposes, evidenceID))
		if isCertificateError(handshakeErr) {
			findingID := stableID("finding", "tls-validation|"+task.Target.Host+"|"+fmt.Sprint(port))
			result.Findings = append(result.Findings, report.Finding{ID: findingID, Title: "TLS certificate validation failed", Description: "The TLS peer certificate did not pass system trust, validity, or hostname checks.", Rationale: "Clients that validate certificates may reject this endpoint or be exposed to a misleading identity if validation is bypassed.", Category: "tls-configuration", Severity: "medium", Asset: serviceID, EvidenceID: evidenceID, SourceTool: "penta-tls", Confidence: 0.95, Impact: "Users may be unable to verify the endpoint identity.", Remediation: "Install a valid certificate chain whose subject alternative names cover the service hostname."})
			result.Relations = append(result.Relations, relation(serviceID, findingID, report.RelationExposes, evidenceID))
		}
		return result
	}
	cert := firstPeerCertificate(state.PeerCertificates)
	content := fmt.Sprintf("host=%s; port=%d; address=%s; tls_version=%s; cipher=%s; alpn=%s", task.Target.Host, port, address, tlsVersion(state.Version), tls.CipherSuiteName(state.CipherSuite), security.Redact(state.NegotiatedProtocol))
	if cert != nil {
		fingerprint := sha256.Sum256(cert.Raw)
		content += fmt.Sprintf("; certificate_sha256=%x; subject=%s; issuer=%s; not_before=%s; not_after=%s; dns_sans=%s; chain_length=%d", fingerprint, security.Redact(cert.Subject.String()), security.Redact(cert.Issuer.String()), cert.NotBefore.UTC().Format(time.RFC3339), cert.NotAfter.UTC().Format(time.RFC3339), strings.Join(safeDNSNames(cert.DNSNames), ","), len(state.PeerCertificates))
	}
	result.Evidence = append(result.Evidence, report.Evidence{ID: evidenceID, Kind: "tls_metadata", SourceTool: "penta-tls", Summary: fmt.Sprintf("TLS %s negotiated with %s:%d", tlsVersion(state.Version), task.Target.Host, port), Content: security.Redact(content), CollectedAt: time.Now().UTC()})
	result.Assets = append(result.Assets,
		report.Asset{ID: hostID, Type: "host", Name: task.Target.Host, Address: task.Target.Host, Source: "penta-tls", Confidence: 0.99, EvidenceIDs: []string{evidenceID}},
		report.Asset{ID: serviceID, Type: "tls_service", Name: "TLS", Address: net.JoinHostPort(task.Target.Host, fmt.Sprint(port)), Source: "penta-tls", Confidence: 0.99, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"version": tlsVersion(state.Version), "cipher": tls.CipherSuiteName(state.CipherSuite)}},
	)
	result.Relations = append(result.Relations, relation(hostID, serviceID, report.RelationExposes, evidenceID))
	if cert != nil {
		fingerprint := sha256.Sum256(cert.Raw)
		certificateID := stableID("asset", "certificate|"+hex.EncodeToString(fingerprint[:]))
		result.Assets = append(result.Assets, report.Asset{ID: certificateID, Type: "certificate", Name: security.Redact(cert.Subject.CommonName), Source: "penta-tls", Confidence: 0.99, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"sha256": hex.EncodeToString(fingerprint[:]), "not_after": cert.NotAfter.UTC().Format(time.RFC3339), "dns_sans": safeDNSNames(cert.DNSNames)}})
		result.Relations = append(result.Relations, relation(serviceID, certificateID, report.RelationTerminatesTLS, evidenceID))
		if remaining := time.Until(cert.NotAfter); remaining <= 30*24*time.Hour {
			severity := "low"
			if remaining < 0 {
				severity = "medium"
			}
			findingID := stableID("finding", "tls-expiry|"+hex.EncodeToString(fingerprint[:]))
			result.Findings = append(result.Findings, report.Finding{ID: findingID, Title: "TLS certificate expires soon", Description: "The leaf certificate expires within 30 days or is already expired.", Rationale: "An expired certificate causes normal clients to reject the service identity.", Category: "tls-certificate", Severity: severity, Asset: certificateID, EvidenceID: evidenceID, SourceTool: "penta-tls", Confidence: 0.99, Impact: "Clients may show certificate errors or refuse connections.", Remediation: "Renew the certificate and verify automated renewal and deployment."})
			result.Relations = append(result.Relations, relation(certificateID, findingID, report.RelationExposes, evidenceID))
		}
	}
	if state.Version < tls.VersionTLS12 {
		findingID := stableID("finding", "tls-legacy-version|"+task.Target.Host+"|"+fmt.Sprint(port)+"|"+tlsVersion(state.Version))
		result.Findings = append(result.Findings, report.Finding{ID: findingID, Title: "Legacy TLS protocol negotiated", Description: "The endpoint negotiated TLS 1.0 or TLS 1.1.", Rationale: "TLS 1.0 and TLS 1.1 are obsolete protocol versions and can prevent modern clients from meeting current cryptographic baselines.", Category: "tls-configuration", Severity: "medium", Asset: serviceID, EvidenceID: evidenceID, SourceTool: "penta-tls", Confidence: 0.99, Remediation: "Disable TLS versions below 1.2 and prefer TLS 1.3 where supported."})
		result.Relations = append(result.Relations, relation(serviceID, findingID, report.RelationExposes, evidenceID))
	}
	return result
}

func (adapter Adapter) authorizedAddresses(ctx context.Context, task scanner.Task, port int) ([]netip.Addr, report.ExecutionStatus, string) {
	if address, err := netip.ParseAddr(task.Target.Host); err == nil {
		if authorize(task, address.String(), port) != nil {
			return nil, report.ExecutionDeniedScope, "TLS address is outside the authorized scope"
		}
		return []netip.Addr{address.Unmap()}, "", ""
	}
	resolver := adapter.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addresses, err := resolver.LookupNetIP(ctx, "ip", task.Target.Host)
	if err != nil {
		if ctx.Err() != nil {
			return nil, report.ExecutionCancelled, "execution cancelled during TLS target resolution"
		}
		return nil, report.ExecutionFailedStart, "could not resolve TLS target"
	}
	allowed := make([]netip.Addr, 0, len(addresses))
	seen := make(map[netip.Addr]struct{})
	for _, address := range addresses {
		if !address.IsValid() {
			continue
		}
		address = address.Unmap()
		if authorize(task, address.String(), port) != nil {
			continue
		}
		if _, exists := seen[address]; exists {
			continue
		}
		seen[address] = struct{}{}
		allowed = append(allowed, address)
	}
	sort.Slice(allowed, func(i, j int) bool { return allowed[i].Less(allowed[j]) })
	if len(allowed) == 0 {
		return nil, report.ExecutionDeniedScope, "DNS answers do not include an explicitly scoped IP address"
	}
	return allowed, "", ""
}

func authorize(task scanner.Task, host string, port int) error {
	return task.AuthorizedScope.Authorize(scope.Request{Host: host, Port: port, Action: scope.ActionActive, Category: "tls", Method: "TLS_HANDSHAKE", Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()})
}

func firstPeerCertificate(certificates []*x509.Certificate) *x509.Certificate {
	if len(certificates) == 0 {
		return nil
	}
	return certificates[0]
}

func safeDNSNames(names []string) []string {
	if len(names) > 32 {
		names = names[:32]
	}
	result := make([]string, 0, len(names))
	for _, name := range names {
		name = security.Redact(strings.ToLower(strings.TrimSpace(name)))
		if name != "" && len(name) <= 253 {
			result = append(result, name)
		}
	}
	sort.Strings(result)
	return result
}

func tlsVersion(version uint16) string {
	switch version {
	case tls.VersionTLS10:
		return "TLS 1.0"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS13:
		return "TLS 1.3"
	default:
		return "unknown"
	}
}

func classifyHandshakeError(err error) string {
	var invalid *x509.CertificateInvalidError
	if errors.As(err, &invalid) {
		if invalid.Reason == x509.Expired {
			return "certificate_expired"
		}
		return "certificate_invalid"
	}
	var hostname *x509.HostnameError
	if errors.As(err, &hostname) {
		return "certificate_hostname_mismatch"
	}
	var authority *x509.UnknownAuthorityError
	if errors.As(err, &authority) {
		return "certificate_untrusted"
	}
	return "tls_negotiation_failed"
}

func isCertificateError(err error) bool {
	var invalid *x509.CertificateInvalidError
	var hostname *x509.HostnameError
	var authority *x509.UnknownAuthorityError
	return errors.As(err, &invalid) || errors.As(err, &hostname) || errors.As(err, &authority)
}

func timeoutError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func relation(from, to string, relationType report.RelationType, evidenceID string) report.Relation {
	return report.Relation{ID: stableID("relation", from+"|"+string(relationType)+"|"+to), FromID: from, ToID: to, Type: relationType, Source: "penta-tls", Confidence: 0.99, EvidenceIDs: []string{evidenceID}}
}

func stableID(kind, value string) string {
	digest := sha256.Sum256([]byte(value))
	return kind + "-" + hex.EncodeToString(digest[:12])
}

var _ = target.KindDomain
