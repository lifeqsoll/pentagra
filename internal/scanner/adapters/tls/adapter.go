package tls

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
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
)

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type ProbePacer interface {
	Wait(context.Context) error
}

type Adapter struct {
	Resolver Resolver
	RootCAs  *x509.CertPool
	Pacer    ProbePacer
}

const (
	maxTLSResolvedAddresses = 1
	maxTLSProbes            = 10 // one verified baseline, four protocol probes, and five TLS 1.2 cipher probes
)

var tlsProtocolVersions = []uint16{tls.VersionTLS10, tls.VersionTLS11, tls.VersionTLS12, tls.VersionTLS13}

type cipherProbeSpec struct {
	ID       uint16
	Name     string
	Insecure bool
}

type tlsProbeOutcome struct {
	Version           string `json:"version,omitempty"`
	Suite             string `json:"suite,omitempty"`
	Result            string `json:"result"`
	NegotiatedVersion string `json:"negotiated_version,omitempty"`
	NegotiatedCipher  string `json:"negotiated_cipher,omitempty"`
	Insecure          bool   `json:"insecure,omitempty"`
	Detail            string `json:"detail,omitempty"`
}

type tlsProbeMatrix struct {
	Protocols    []tlsProbeOutcome `json:"protocols"`
	CipherSuites []tlsProbeOutcome `json:"cipher_suites"`
	ProbesUsed   int               `json:"probes_used"`
	Coverage     string            `json:"coverage"`
}

type tlsHandshake struct {
	State     tls.ConnectionState
	Err       error
	Connected bool
	Status    report.ExecutionStatus
	Reason    string
}

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "TLS audit was cancelled before execution"}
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
	addresses, status, reason, excludedAddresses, budgetAddresses := adapter.authorizedAddresses(ctx, task, port)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	if len(addresses) == 0 {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "DNS answers do not include an explicitly scoped IP address"}
	}
	// Every matrix connection is pinned to the same explicitly scoped address so
	// DNS changes cannot redirect probes between authorization and connect.
	address := addresses[0]
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	evidenceID := stableID("evidence", fmt.Sprintf("tls|%s|%d|%s", task.Target.Host, port, address))
	matrixEvidenceID := stableID("evidence", fmt.Sprintf("tls-matrix|%s|%d|%s", task.Target.Host, port, address))
	hostID := stableID("asset", "host|"+task.Target.Host)
	serviceID := stableID("asset", fmt.Sprintf("tls-service|%s|%d", task.Target.Host, port))
	baseline := adapter.probe(ctx, task, address, port, tls.VersionTLS10, tls.VersionTLS13, nil, true)
	if baseline.Status != "" {
		return scanner.ModuleResult{Status: baseline.Status, Reason: baseline.Reason}
	}
	if !baseline.Connected {
		if baseline.Err != nil && timeoutError(baseline.Err) {
			return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "TLS baseline connection timed out"}
		}
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "could not connect to the authorized TLS endpoint"}
	}
	baselineState := baseline.State
	peerCertificates := tlsPeerCertificates(baseline)
	cert := firstPeerCertificate(peerCertificates)
	baselineContent := fmt.Sprintf("host=%s; port=%d; address=%s; result=%s", task.Target.Host, port, address, "negotiated")
	if baseline.Err != nil {
		baselineContent = fmt.Sprintf("host=%s; port=%d; address=%s; result=handshake_failed; detail=%s", task.Target.Host, port, address, classifyHandshakeError(baseline.Err))
	} else {
		baselineContent += fmt.Sprintf("; tls_version=%s; cipher=%s; alpn=%s", tlsVersion(baselineState.Version), tls.CipherSuiteName(baselineState.CipherSuite), security.Redact(baselineState.NegotiatedProtocol))
	}
	if cert != nil {
		fingerprint := sha256.Sum256(cert.Raw)
		baselineContent += fmt.Sprintf("; certificate_sha256=%x; subject=%s; issuer=%s; not_before=%s; not_after=%s; dns_sans=%s; peer_certificate_count=%d; verified_chain_count=%d", fingerprint, security.Redact(cert.Subject.String()), security.Redact(cert.Issuer.String()), cert.NotBefore.UTC().Format(time.RFC3339), cert.NotAfter.UTC().Format(time.RFC3339), strings.Join(safeDNSNames(cert.DNSNames), ","), len(peerCertificates), len(baselineState.VerifiedChains))
	}
	baselineContent = security.Redact(baselineContent)
	result.Evidence = append(result.Evidence, report.Evidence{ID: evidenceID, Kind: "tls_metadata", SourceTool: "penta-tls", Summary: fmt.Sprintf("TLS metadata for %s:%d", task.Target.Host, port), Content: baselineContent, CollectedAt: time.Now().UTC(), SHA256: sha256String(baselineContent)})
	if baseline.Err != nil && isCertificateError(baseline.Err) {
		findingID := stableID("finding", "tls-validation|"+task.Target.Host+"|"+fmt.Sprint(port))
		result.Findings = append(result.Findings, report.Finding{ID: findingID, Title: "TLS certificate validation failed", Description: "The TLS peer certificate did not pass system trust, validity, or hostname checks.", Rationale: "Clients that validate certificates may reject this endpoint or be exposed to a misleading identity if validation is bypassed.", Category: "tls-configuration", Severity: "medium", Asset: serviceID, EvidenceID: evidenceID, SourceTool: "penta-tls", Confidence: 0.95, Impact: "Users may be unable to verify the endpoint identity.", Remediation: "Install a valid certificate chain whose subject alternative names cover the service hostname."})
		result.Relations = append(result.Relations, relation(serviceID, findingID, report.RelationExposes, evidenceID))
	}

	matrix := tlsProbeMatrix{Protocols: make([]tlsProbeOutcome, 0, len(tlsProtocolVersions)), CipherSuites: make([]tlsProbeOutcome, 0, len(tlsCipherProbeSpecs())), Coverage: "One deterministically selected in-scope IP per task; native Go TLS probes test each listed TLS version and five selected TLS 1.2 cipher suites supported by this Go runtime. This bounded sample is not exhaustive server enumeration."}
	partialReasons := make([]string, 0)
	probeCount := 1
	for _, version := range tlsProtocolVersions {
		if probeCount >= maxTLSProbes {
			return matrixResult(result, report.ExecutionPartial, "TLS protocol probes reached the hard probe bound", matrix, evidenceID, hostID, serviceID, cert, baselineState, task, address, port)
		}
		if ctx.Err() != nil {
			return matrixResult(result, classifyContextStatus(ctx, ctx.Err()), "TLS audit stopped between protocol probes", matrix, evidenceID, hostID, serviceID, cert, baselineState, task, address, port)
		}
		probe := adapter.probe(ctx, task, address, port, version, version, nil, false)
		outcome, statusReason := outcomeForProbe(tlsVersion(version), "", false, probe)
		matrix.Protocols = append(matrix.Protocols, outcome)
		probeCount++
		if statusReason != "" {
			partialReasons = append(partialReasons, statusReason)
		}
		if probe.Status != "" {
			return matrixResult(result, probe.Status, probe.Reason, matrix, evidenceID, hostID, serviceID, cert, baselineState, task, address, port)
		}
		if outcome.Result == "supported" && version < tls.VersionTLS12 {
			findingID := stableID("finding", "tls-legacy-version|"+task.Target.Host+"|"+fmt.Sprint(port)+"|"+tlsVersion(version))
			result.Findings = append(result.Findings, report.Finding{ID: findingID, Title: "Legacy TLS protocol accepted", Description: "The endpoint completed a handshake using TLS 1.0 or TLS 1.1.", Rationale: "TLS 1.0 and TLS 1.1 are obsolete protocol versions and can prevent modern clients from meeting current cryptographic baselines.", Category: "tls-configuration", Severity: "medium", Asset: serviceID, EvidenceID: matrixEvidenceID, EvidenceIDs: []string{matrixEvidenceID}, SourceTool: "penta-tls", Confidence: 0.99, Remediation: "Disable TLS versions below 1.2 and prefer TLS 1.3 where supported."})
			result.Relations = append(result.Relations, relation(serviceID, findingID, report.RelationExposes, matrixEvidenceID))
		}
	}
	for _, spec := range tlsCipherProbeSpecs() {
		if probeCount >= maxTLSProbes {
			return matrixResult(result, report.ExecutionPartial, "TLS cipher probes reached the hard probe bound", matrix, evidenceID, hostID, serviceID, cert, baselineState, task, address, port)
		}
		if ctx.Err() != nil {
			return matrixResult(result, classifyContextStatus(ctx, ctx.Err()), "TLS audit stopped between cipher probes", matrix, evidenceID, hostID, serviceID, cert, baselineState, task, address, port)
		}
		probe := adapter.probe(ctx, task, address, port, tls.VersionTLS12, tls.VersionTLS12, []uint16{spec.ID}, false)
		outcome, statusReason := outcomeForProbe("", spec.Name, spec.Insecure, probe)
		matrix.CipherSuites = append(matrix.CipherSuites, outcome)
		probeCount++
		if statusReason != "" {
			partialReasons = append(partialReasons, statusReason)
		}
		if probe.Status != "" {
			return matrixResult(result, probe.Status, probe.Reason, matrix, evidenceID, hostID, serviceID, cert, baselineState, task, address, port)
		}
		if outcome.Result == "supported" && spec.Insecure {
			findingID := stableID("finding", "tls-weak-cipher|"+task.Target.Host+"|"+fmt.Sprint(port)+"|"+spec.Name)
			result.Findings = append(result.Findings, report.Finding{ID: findingID, Title: "Weak TLS cipher suite accepted", Description: "The endpoint completed a TLS 1.2 handshake using a cipher suite classified as insecure by the Go TLS runtime.", Rationale: "The negotiated suite uses cryptographic primitives or key-exchange properties that the runtime marks as having known security issues.", Category: "tls-configuration", Severity: "medium", Asset: serviceID, EvidenceID: matrixEvidenceID, EvidenceIDs: []string{matrixEvidenceID}, SourceTool: "penta-tls", Confidence: 0.98, Impact: "Clients that negotiate this suite may receive weaker transport protection.", Remediation: "Disable the reported cipher suite and retain modern AEAD suites with forward-secret key exchange."})
			result.Relations = append(result.Relations, relation(serviceID, findingID, report.RelationExposes, matrixEvidenceID))
		}
	}
	matrix.ProbesUsed = probeCount
	if probeCount > maxTLSProbes {
		return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "TLS probe matrix exceeded its hard probe bound"}
	}
	appendTLSMatrixArtifacts(&result, matrix, evidenceID, hostID, serviceID, cert, baselineState, task, address, port)
	if excludedAddresses > 0 {
		partialReasons = append(partialReasons, fmt.Sprintf("%d out-of-scope TLS address(es) were not probed", excludedAddresses))
	}
	if budgetAddresses > 0 {
		partialReasons = append(partialReasons, fmt.Sprintf("%d authorized TLS address(es) were omitted by the %d-address cap", budgetAddresses, maxTLSResolvedAddresses))
	}
	if len(partialReasons) > 0 {
		result.Status = report.ExecutionPartial
		result.Reason = strings.Join(uniqueStrings(partialReasons), "; ")
	}
	return result
}

func (adapter Adapter) authorizedAddresses(ctx context.Context, task scanner.Task, port int) ([]netip.Addr, report.ExecutionStatus, string, int, int) {
	if address, err := netip.ParseAddr(task.Target.Host); err == nil {
		if authorize(task, address.String(), port) != nil {
			return nil, report.ExecutionDeniedScope, "TLS address is outside the authorized scope", 0, 0
		}
		return []netip.Addr{address.Unmap()}, "", "", 0, 0
	}
	resolver := adapter.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addresses, err := resolver.LookupNetIP(ctx, "ip", task.Target.Host)
	if err != nil {
		if ctx.Err() != nil {
			return nil, report.ExecutionCancelled, "execution cancelled during TLS target resolution", 0, 0
		}
		return nil, report.ExecutionFailedStart, "could not resolve TLS target", 0, 0
	}
	candidates := make([]netip.Addr, 0, len(addresses))
	seen := make(map[netip.Addr]struct{})
	for _, address := range addresses {
		if !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
			continue
		}
		address = address.Unmap()
		if _, exists := seen[address]; exists {
			continue
		}
		seen[address] = struct{}{}
		candidates = append(candidates, address)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Less(candidates[j]) })
	allowed := make([]netip.Addr, 0, min(len(candidates), maxTLSResolvedAddresses))
	excluded, budget := 0, 0
	for _, address := range candidates {
		if authorize(task, address.String(), port) != nil {
			excluded++
			continue
		}
		if len(allowed) >= maxTLSResolvedAddresses {
			budget++
			continue
		}
		allowed = append(allowed, address)
	}
	if len(allowed) == 0 {
		if budget > 0 {
			return nil, report.ExecutionDeniedScope, "authorized TLS addresses exceeded the bounded address cap", excluded, budget
		}
		return nil, report.ExecutionDeniedScope, "DNS answers do not include an explicitly scoped IP address", excluded, budget
	}
	return allowed, "", "", excluded, budget
}

func (adapter Adapter) probe(ctx context.Context, task scanner.Task, address netip.Addr, port int, minVersion, maxVersion uint16, cipherSuites []uint16, verifyCertificate bool) tlsHandshake {
	if err := waitForTLSProbe(ctx, adapter.Pacer, task.Rate); err != nil {
		return tlsHandshake{Status: classifyContextStatus(ctx, err), Reason: "TLS probe pacing stopped before the connection"}
	}
	if err := authorize(task, task.Target.Host, port); err != nil {
		return tlsHandshake{Status: report.ExecutionDeniedScope, Reason: "TLS hostname is outside the authorized scope before a matrix connection"}
	}
	if err := authorize(task, address.String(), port); err != nil {
		return tlsHandshake{Status: report.ExecutionDeniedScope, Reason: "pinned TLS address is outside the authorized scope before a matrix connection"}
	}
	timeout := task.Timeout
	if timeout <= 0 || timeout > 5*time.Second {
		timeout = 5 * time.Second
	}
	dialer := &net.Dialer{Timeout: timeout}
	connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(address.String(), fmt.Sprint(port)))
	if err != nil {
		if ctx.Err() != nil {
			return tlsHandshake{Status: classifyContextStatus(ctx, ctx.Err()), Reason: "TLS probe was stopped by its task context", Err: err}
		}
		return tlsHandshake{Err: err}
	}
	defer connection.Close()
	deadline := time.Now().Add(timeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	_ = connection.SetDeadline(deadline)
	serverName := task.Target.Host
	if ip, parseErr := netip.ParseAddr(serverName); parseErr == nil {
		serverName = ip.String()
	}
	config := &tls.Config{
		ServerName: serverName, MinVersion: minVersion, MaxVersion: maxVersion,
		CipherSuites: cipherSuites, RootCAs: adapter.RootCAs,
		InsecureSkipVerify: !verifyCertificate, // Matrix probes measure negotiation; the separate baseline validates the certificate.
		NextProtos:         []string{"h2", "http/1.1"},
	}
	secureConnection := tls.Client(connection, config)
	err = secureConnection.HandshakeContext(ctx)
	if ctx.Err() != nil {
		return tlsHandshake{Status: classifyContextStatus(ctx, ctx.Err()), Reason: "TLS handshake was stopped by its task context", Err: err, Connected: true, State: secureConnection.ConnectionState()}
	}
	return tlsHandshake{Err: err, Connected: true, State: secureConnection.ConnectionState()}
}

func waitForTLSProbe(ctx context.Context, pacer ProbePacer, rate int) error {
	if paced, err := scanner.WaitForAdditionalRequest(ctx); paced || err != nil {
		return err
	}
	if pacer != nil {
		return pacer.Wait(ctx)
	}
	if rate < 1 {
		rate = 1
	}
	interval := time.Second / time.Duration(rate)
	if interval < time.Millisecond {
		interval = time.Millisecond
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func classifyContextStatus(ctx context.Context, err error) report.ExecutionStatus {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return report.ExecutionFailedTimeout
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return report.ExecutionCancelled
	}
	return report.ExecutionFailedStart
}

func tlsCipherProbeSpecs() []cipherProbeSpec {
	wanted := []string{
		"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		"TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
		"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
		"TLS_RSA_WITH_AES_128_CBC_SHA",
		"TLS_RSA_WITH_AES_128_GCM_SHA256",
	}
	available := make(map[string]*tls.CipherSuite)
	for _, suite := range append(tls.CipherSuites(), tls.InsecureCipherSuites()...) {
		for _, version := range suite.SupportedVersions {
			if version == tls.VersionTLS12 {
				available[suite.Name] = suite
				break
			}
		}
	}
	probes := make([]cipherProbeSpec, 0, len(wanted))
	for _, name := range wanted {
		if suite := available[name]; suite != nil {
			probes = append(probes, cipherProbeSpec{ID: suite.ID, Name: suite.Name, Insecure: suite.Insecure})
		}
	}
	return probes
}

func outcomeForProbe(version, suite string, insecure bool, probe tlsHandshake) (tlsProbeOutcome, string) {
	outcome := tlsProbeOutcome{Version: version, Suite: suite, Insecure: insecure}
	if probe.Status != "" {
		outcome.Result = strings.ReplaceAll(string(probe.Status), "failed_", "")
		outcome.Detail = probe.Reason
		return outcome, probe.Reason
	}
	if probe.Err == nil && probe.Connected {
		outcome.Result = "supported"
		outcome.NegotiatedVersion = tlsVersion(probe.State.Version)
		outcome.NegotiatedCipher = tls.CipherSuiteName(probe.State.CipherSuite)
		return outcome, ""
	}
	if !probe.Connected {
		outcome.Result = "connection_failed"
		outcome.Detail = "tcp_connection_failed"
		if timeoutError(probe.Err) {
			outcome.Detail = "tcp_connection_timeout"
		}
		return outcome, "one or more TLS matrix connections failed before negotiation"
	}
	if timeoutError(probe.Err) {
		outcome.Result = "timeout"
		outcome.Detail = "handshake_timeout"
		return outcome, "one or more TLS handshakes timed out"
	}
	outcome.Result = "not_negotiated"
	outcome.Detail = "peer_did_not_complete_this_client_offer"
	return outcome, ""
}

func matrixResult(result scanner.ModuleResult, status report.ExecutionStatus, reason string, matrix tlsProbeMatrix, evidenceID, hostID, serviceID string, cert *x509.Certificate, state tls.ConnectionState, task scanner.Task, address netip.Addr, port int) scanner.ModuleResult {
	appendTLSMatrixArtifacts(&result, matrix, evidenceID, hostID, serviceID, cert, state, task, address, port)
	result.Status = status
	result.Reason = reason
	return result
}

func appendTLSMatrixArtifacts(result *scanner.ModuleResult, matrix tlsProbeMatrix, evidenceID, hostID, serviceID string, cert *x509.Certificate, state tls.ConnectionState, task scanner.Task, address netip.Addr, port int) {
	matrix.ProbesUsed = 1 + len(matrix.Protocols) + len(matrix.CipherSuites)
	encoded, _ := json.Marshal(matrix)
	matrixEvidenceID := stableID("evidence", fmt.Sprintf("tls-matrix|%s|%d|%s", task.Target.Host, port, address))
	content := security.Redact(string(encoded))
	result.Evidence = append(result.Evidence, report.Evidence{ID: matrixEvidenceID, Kind: "tls_probe_matrix", SourceTool: "penta-tls", Summary: "Bounded TLS protocol and cipher negotiation outcomes", Content: content, CollectedAt: time.Now().UTC(), SHA256: sha256String(content)})
	result.Assets = append(result.Assets,
		report.Asset{ID: hostID, Type: "host", Name: task.Target.Host, Address: address.String(), Source: "penta-tls", Confidence: 0.99, EvidenceIDs: []string{evidenceID, matrixEvidenceID}},
		report.Asset{ID: serviceID, Type: "tls_service", Name: "TLS", Address: net.JoinHostPort(task.Target.Host, fmt.Sprint(port)), Source: "penta-tls", Confidence: 0.99, EvidenceIDs: []string{evidenceID, matrixEvidenceID}, Metadata: map[string]any{"version": tlsVersion(state.Version), "cipher": tls.CipherSuiteName(state.CipherSuite), "protocol_probes": matrix.Protocols, "cipher_probes": matrix.CipherSuites}},
	)
	serviceRelation := relation(hostID, serviceID, report.RelationExposes, evidenceID)
	serviceRelation.EvidenceIDs = []string{evidenceID, matrixEvidenceID}
	result.Relations = append(result.Relations, serviceRelation)
	if cert != nil {
		appendTLSCertificate(result, cert, evidenceID, serviceID)
	}
}

func appendTLSCertificate(result *scanner.ModuleResult, cert *x509.Certificate, evidenceID, serviceID string) {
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

func sha256String(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	sort.Strings(unique)
	return unique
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

func tlsPeerCertificates(probe tlsHandshake) []*x509.Certificate {
	if len(probe.State.PeerCertificates) > 0 {
		return probe.State.PeerCertificates
	}
	var verificationError *tls.CertificateVerificationError
	if errors.As(probe.Err, &verificationError) {
		return verificationError.UnverifiedCertificates
	}
	return nil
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
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) {
		if invalid.Reason == x509.Expired {
			return "certificate_expired"
		}
		return "certificate_invalid"
	}
	var hostname x509.HostnameError
	if errors.As(err, &hostname) {
		return "certificate_hostname_mismatch"
	}
	var authority x509.UnknownAuthorityError
	if errors.As(err, &authority) {
		return "certificate_untrusted"
	}
	return "tls_negotiation_failed"
}

func isCertificateError(err error) bool {
	var invalid x509.CertificateInvalidError
	var hostname x509.HostnameError
	var authority x509.UnknownAuthorityError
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
