package audit

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/autodetect"
	"penta/internal/netutil"
	"penta/internal/requestgate"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	defaultPostgresPort = 5432
	maxPostgresTargets  = 4
	postgresTimeout     = 3 * time.Second
	postgresPacing      = time.Second
	postgresSSLCode     = uint32(80877103)
	postgresGSSCode     = uint32(80877104)
)

type IPResolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

type ContextDialer interface {
	DialContext(context.Context, string, string) (net.Conn, error)
}

type PostgresObservation struct {
	Target           string                      `json:"target"`
	Address          string                      `json:"address"`
	Port             int                         `json:"port"`
	Capability       string                      `json:"tls_capability"`
	TLS              *PostgresTLSMetadata        `json:"tls,omitempty"`
	TLSVersionChecks []PostgresTLSVersionCheck   `json:"tls_version_checks,omitempty"`
	TLSCipherChecks  []PostgresTLSCipherCheck    `json:"tls_cipher_checks,omitempty"`
	GSSCapability    string                      `json:"gss_encryption_capability,omitempty"`
	GSSStatus        string                      `json:"gss_status,omitempty"`
	GSSReason        string                      `json:"gss_reason,omitempty"`
	Startup          *postgresStartupObservation `json:"startup_probe,omitempty"`
	Status           string                      `json:"status"`
	Collected        time.Time                   `json:"collected_at"`
	Error            string                      `json:"error,omitempty"`
	Limitations      []string                    `json:"limitations,omitempty"`
}

type PostgresTLSMetadata struct {
	Status           string    `json:"status"`
	Version          string    `json:"version,omitempty"`
	CipherSuite      string    `json:"cipher_suite,omitempty"`
	ServerName       string    `json:"server_name,omitempty"`
	Subject          string    `json:"subject,omitempty"`
	Issuer           string    `json:"issuer,omitempty"`
	DNSNames         []string  `json:"dns_names,omitempty"`
	IPAddresses      []string  `json:"ip_addresses,omitempty"`
	NotBefore        time.Time `json:"not_before,omitempty"`
	NotAfter         time.Time `json:"not_after,omitempty"`
	CertificateValid bool      `json:"certificate_valid"`
	ValidationIssue  string    `json:"validation_issue,omitempty"`
	Error            string    `json:"error,omitempty"`
}

type PostgresTLSVersionCheck struct {
	Version string `json:"version"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
}

type PostgresTLSCipherCheck struct {
	CipherSuite string `json:"cipher_suite"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
}

// PostgresProbe performs low-rate PostgreSQL protocol and TLS metadata checks
// for explicitly authorized endpoints. Its optional StartupMessage contains
// only a user and database; it never sends a password or authentication reply.
type PostgresProbe struct {
	Resolver          IPResolver
	Dialer            ContextDialer
	Timeout           time.Duration
	Pacer             autodetect.Pacer
	Now               func() time.Time
	TLSMetadata       bool
	CheckTLSVersions  bool
	CheckCipherSuites bool
	CheckGSSENC       bool
	StartupUser       string
	StartupDatabase   string
	MaxTargets        int
}

func (p PostgresProbe) Check(ctx context.Context, endpoint target.Target, authorized scope.Scope) ([]PostgresObservation, error) {
	if !endpoint.Networkable() {
		return nil, fmt.Errorf("PostgreSQL capability check requires one domain or IP target; CIDR and local targets are unsupported")
	}
	port := endpoint.Port
	if port == 0 {
		port = defaultPostgresPort
	}
	if err := authorized.Validate(); err != nil {
		return nil, fmt.Errorf("invalid scope: %w", err)
	}
	if !authorized.Engagement.Authorized {
		return nil, fmt.Errorf("scope engagement is not marked authorized")
	}

	addresses, scopeOmitted, err := p.resolveWithLimit(ctx, endpoint, port, authorized)
	if err != nil {
		return nil, err
	}
	var limitMessages []string
	if scopeOmitted > 0 {
		limitName := "scope max_hosts"
		if p.MaxTargets > 0 && p.MaxTargets < authorized.Policy.MaxHosts {
			limitName = "planner max_resolved_addresses"
		}
		limitMessages = append(limitMessages, fmt.Sprintf("%s limited PostgreSQL checks to %d of %d explicitly scoped DNS addresses; %d address(es) were omitted", limitName, len(addresses), len(addresses)+scopeOmitted, scopeOmitted))
	}
	if len(addresses) > maxPostgresTargets {
		resolvedCount := len(addresses)
		addresses = addresses[:maxPostgresTargets]
		limitMessages = append(limitMessages, fmt.Sprintf("PostgreSQL checks were limited to %d of %d resolved addresses", maxPostgresTargets, resolvedCount))
	}
	addressLimitMessage := strings.Join(limitMessages, "; ")
	observations := make([]PostgresObservation, 0, len(addresses))
	if p.Pacer == nil {
		p.Pacer = &autodetect.IntervalPacer{Interval: postgresPacing}
	}
	for _, address := range addresses {
		if err := ctx.Err(); err != nil {
			return observations, fmt.Errorf("PostgreSQL probe canceled: %w", err)
		}
		address = address.Unmap()
		if err := p.authorize(authorized, endpoint.Host, address, port); err != nil {
			return observations, err
		}
		if err := p.wait(ctx); err != nil {
			return observations, fmt.Errorf("PostgreSQL probe canceled while pacing: %w", err)
		}
		if err := p.authorize(authorized, endpoint.Host, address, port); err != nil {
			return observations, err
		}
		observation := PostgresObservation{
			Target: endpoint.Host, Address: address.String(), Port: port,
			Capability: "unknown", Status: "unavailable", Collected: p.now().UTC(),
		}
		if addressLimitMessage != "" {
			observation.Limitations = []string{addressLimitMessage}
		}
		probeCtx, cancel := context.WithTimeout(ctx, p.timeout())
		connection, dialErr := p.dialer().DialContext(probeCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
		if dialErr != nil {
			observation.Error = safeError(dialErr)
			cancel()
			observation.skipFollowups("initial PostgreSQL connection failed")
			observations = append(observations, observation)
			continue
		}
		stopClose := netutil.CloseOnContextDone(probeCtx, connection)
		if err := ctx.Err(); err != nil {
			_ = connection.Close()
			stopClose()
			cancel()
			return observations, fmt.Errorf("PostgreSQL probe canceled: %w", err)
		}
		deadline, _ := probeCtx.Deadline()
		if err := connection.SetDeadline(deadline); err != nil {
			_ = connection.Close()
			stopClose()
			cancel()
			observation.Error = safeError(err)
			observations = append(observations, observation)
			continue
		}
		request := make([]byte, 8)
		binary.BigEndian.PutUint32(request[:4], 8)
		binary.BigEndian.PutUint32(request[4:], postgresSSLCode)
		if err := writeFull(connection, request); err != nil {
			observation.Error = safeError(err)
		} else {
			var response [1]byte
			if _, err := io.ReadFull(connection, response[:]); err != nil {
				observation.Error = safeError(err)
			} else {
				observation.Status = "complete"
				switch response[0] {
				case 'S':
					observation.Capability = "supported"
					if p.TLSMetadata {
						metadata := p.inspectTLS(probeCtx, connection, endpoint.Host)
						observation.TLS = &metadata
						connection = nil // inspectTLS closes the TLS-wrapped connection.
					}
				case 'N':
					observation.Capability = "unsupported"
				default:
					observation.Error = "server returned an unrecognized SSLRequest response"
				}
			}
		}
		if connection != nil {
			_ = connection.Close()
		}
		stopClose()
		cancel()
		if p.CheckTLSVersions {
			if observation.Capability == "supported" {
				observation.TLSVersionChecks = p.probeTLSVersions(ctx, authorized, endpoint.Host, address, port)
			} else {
				observation.TLSVersionChecks = skippedTLSVersionChecks("TLS version checks require an accepted SSLRequest")
			}
		}
		if p.CheckCipherSuites {
			if observation.Capability == "supported" {
				observation.TLSCipherChecks = p.probeTLSWeakCiphers(ctx, authorized, endpoint.Host, address, port)
			} else {
				observation.TLSCipherChecks = skippedTLSCipherChecks("cipher checks require an accepted SSLRequest")
			}
		}
		if p.CheckGSSENC {
			observation.GSSStatus, observation.GSSCapability, observation.GSSReason = p.probeGSSENC(ctx, authorized, endpoint.Host, address, port)
		}
		if p.StartupUser != "" || p.StartupDatabase != "" {
			startup, startupStatus, startupReason := p.probeStartup(ctx, authorized, endpoint.Host, address, port, p.StartupUser, p.StartupDatabase)
			if startupStatus != "" {
				startup = &postgresStartupObservation{Status: startupStatus, Error: startupReason}
			}
			observation.Startup = startup
		} else {
			observation.Startup = &postgresStartupObservation{Status: "skipped_missing_identity", Error: "explicit PGUSER and PGDATABASE values are required for this probe"}
		}
		observations = append(observations, observation)
	}
	return observations, nil
}

func (p PostgresProbe) resolve(ctx context.Context, endpoint target.Target, port int, authorized scope.Scope) ([]netip.Addr, error) {
	addresses, _, err := p.resolveWithLimit(ctx, endpoint, port, authorized)
	return addresses, err
}

func (p PostgresProbe) resolveWithLimit(ctx context.Context, endpoint target.Target, port int, authorized scope.Scope) ([]netip.Addr, int, error) {
	if endpoint.Kind == target.KindAddress {
		address, err := netip.ParseAddr(endpoint.Host)
		if err != nil {
			return nil, 0, fmt.Errorf("invalid PostgreSQL IP target")
		}
		if address.IsUnspecified() || address.IsMulticast() {
			return nil, 0, fmt.Errorf("PostgreSQL target IP address is not usable")
		}
		return []netip.Addr{address.Unmap()}, 0, nil
	}
	if err := authorized.Authorize(scope.Request{Host: endpoint.Host, Action: scope.ActionPassive, Category: "dns", HostsRequested: 1}); err != nil {
		return nil, 0, fmt.Errorf("authorize PostgreSQL target resolution: %w", err)
	}
	resolver := p.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	resolveCtx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	answers, err := resolver.LookupIPAddr(resolveCtx, endpoint.Host)
	if err != nil {
		return nil, 0, fmt.Errorf("resolve PostgreSQL target: %s", safeError(err))
	}
	addresses := make([]netip.Addr, 0, len(answers))
	for _, answer := range answers {
		address, ok := netip.AddrFromSlice(answer.IP)
		if !ok || !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
			continue
		}
		address = address.Unmap()
		if err := authorized.Authorize(scope.Request{
			Host: address.String(), Port: port, Action: scope.ActionActive,
			Category: "postgresql", Method: "PG_SSL_REQUEST", Rate: 1, Concurrency: 1, HostsRequested: 1,
		}); err != nil {
			continue
		}
		addresses = append(addresses, address)
	}
	sort.Slice(addresses, func(i, j int) bool { return addresses[i].Compare(addresses[j]) < 0 })
	unique := addresses[:0]
	for _, address := range addresses {
		if len(unique) == 0 || unique[len(unique)-1] != address {
			unique = append(unique, address)
		}
	}
	omitted := 0
	maxTargets := authorized.Policy.MaxHosts
	if p.MaxTargets > 0 && p.MaxTargets < maxTargets {
		maxTargets = p.MaxTargets
	}
	if maxTargets > 0 && len(unique) > maxTargets {
		omitted = len(unique) - maxTargets
		unique = unique[:maxTargets]
	}
	if len(unique) == 0 {
		return nil, omitted, fmt.Errorf("PostgreSQL target resolved to no explicitly scoped IP addresses")
	}
	return unique, omitted, nil
}

func (p PostgresProbe) authorize(authorized scope.Scope, host string, address netip.Addr, port int) error {
	return p.authorizeMethod(authorized, host, address, port, "PG_SSL_REQUEST")
}

func (p PostgresProbe) authorizeMethod(authorized scope.Scope, host string, address netip.Addr, port int, method string) error {
	for _, candidate := range []string{host, address.String()} {
		if err := authorized.Authorize(scope.Request{
			Host: candidate, Port: port, Action: scope.ActionActive,
			Category: "postgresql", Method: method,
			Rate: 1, Concurrency: 1, HostsRequested: 1,
		}); err != nil {
			return fmt.Errorf("authorize PostgreSQL %s: %w", method, err)
		}
	}
	return nil
}

func (p PostgresProbe) probeGSSENC(ctx context.Context, authorized scope.Scope, host string, address netip.Addr, port int) (string, string, string) {
	if err := p.authorizeMethod(authorized, host, address, port, "PG_GSSENC_REQUEST"); err != nil {
		return "skipped_scope", "", "GSS encryption request is outside the authorized scope"
	}
	if err := p.wait(ctx); err != nil {
		return "cancelled", "", "GSS encryption request was cancelled while rate limiting"
	}
	if err := p.authorizeMethod(authorized, host, address, port, "PG_GSSENC_REQUEST"); err != nil {
		return "skipped_scope", "", "GSS encryption request is outside the authorized scope"
	}
	probeCtx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	connection, err := p.dialer().DialContext(probeCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
	if err != nil {
		return "failed", "", safeError(err)
	}
	stopClose := netutil.CloseOnContextDone(probeCtx, connection)
	defer stopClose()
	defer connection.Close()
	if deadline, ok := probeCtx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	}
	if err := writeProtocolRequest(connection, postgresGSSCode); err != nil {
		return "failed", "", safeError(err)
	}
	var response [1]byte
	if _, err := io.ReadFull(connection, response[:]); err != nil {
		return "failed", "", safeError(err)
	}
	switch response[0] {
	case 'G':
		return "complete", "supported", ""
	case 'N':
		return "complete", "unsupported", ""
	default:
		return "failed", "unknown", "server returned an unrecognized GSSENCRequest response"
	}
}

func (p PostgresProbe) probeStartup(ctx context.Context, authorized scope.Scope, host string, address netip.Addr, port int, user, database string) (*postgresStartupObservation, string, string) {
	startupMessage, err := buildPostgresStartupMessage(user, database)
	if err != nil {
		return nil, "skipped_invalid_identity", "startup probe requires valid explicit user and database values"
	}
	if err := p.authorizeMethod(authorized, host, address, port, "PG_STARTUP_PROBE"); err != nil {
		return nil, "skipped_scope", "passwordless startup probe is outside the authorized scope"
	}
	if err := p.wait(ctx); err != nil {
		return nil, "cancelled", "startup probe was cancelled while rate limiting"
	}
	if err := p.authorizeMethod(authorized, host, address, port, "PG_STARTUP_PROBE"); err != nil {
		return nil, "skipped_scope", "passwordless startup probe is outside the authorized scope"
	}
	probeCtx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	connection, err := p.dialer().DialContext(probeCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
	if err != nil {
		return nil, "failed", safeError(err)
	}
	stopClose := netutil.CloseOnContextDone(probeCtx, connection)
	defer stopClose()
	defer connection.Close()
	if deadline, ok := probeCtx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	}
	if err := writeProtocolRequest(connection, postgresSSLCode); err != nil {
		return nil, "failed", safeError(err)
	}
	var response [1]byte
	if _, err := io.ReadFull(connection, response[:]); err != nil {
		return nil, "failed", safeError(err)
	}
	var protocolConnection net.Conn = connection
	transportTLS := false
	if response[0] == 'S' {
		tlsConnection := tls.Client(connection, postgresTLSConfig(host, tls.VersionTLS12, tls.VersionTLS13))
		if err := tlsConnection.HandshakeContext(probeCtx); err != nil {
			return nil, "tls_failed", "TLS negotiation failed before the passwordless startup probe"
		}
		protocolConnection = tlsConnection
		transportTLS = true
	} else if response[0] != 'N' {
		return nil, "failed", "server returned an unrecognized SSLRequest response"
	}
	if err := writeFull(protocolConnection, startupMessage); err != nil {
		return nil, "failed", safeError(err)
	}
	observation, err := parsePostgresStartupResponse(protocolConnection)
	if err != nil {
		return nil, "failed_parse", safeError(err)
	}
	observation.TransportTLS = transportTLS
	return &observation, "", ""
}

func (p PostgresProbe) inspectTLS(ctx context.Context, connection net.Conn, host string) PostgresTLSMetadata {
	metadata := PostgresTLSMetadata{Status: "failed"}
	tlsConnection := tls.Client(connection, postgresTLSConfig(host, tls.VersionTLS12, tls.VersionTLS13))
	if err := tlsConnection.HandshakeContext(ctx); err != nil {
		metadata.Error = "TLS handshake failed"
		_ = tlsConnection.Close()
		return metadata
	}
	state := tlsConnection.ConnectionState()
	metadata.Status = "complete"
	metadata.Version = tlsVersionName(state.Version)
	metadata.CipherSuite = tls.CipherSuiteName(state.CipherSuite)
	metadata.ServerName = boundedPostgresValue(host, 253)
	if len(state.PeerCertificates) > 0 {
		certificate := state.PeerCertificates[0]
		metadata.Subject = boundedPostgresValue(certificate.Subject.String(), 256)
		metadata.Issuer = boundedPostgresValue(certificate.Issuer.String(), 256)
		metadata.NotBefore = certificate.NotBefore.UTC()
		metadata.NotAfter = certificate.NotAfter.UTC()
		metadata.DNSNames = boundedPostgresStrings(certificate.DNSNames, 32, 253)
		for _, ip := range certificate.IPAddresses {
			if len(metadata.IPAddresses) == 32 {
				break
			}
			metadata.IPAddresses = append(metadata.IPAddresses, ip.String())
		}
		metadata.CertificateValid, metadata.ValidationIssue = validatePostgresCertificate(host, state.PeerCertificates, time.Now())
	} else {
		metadata.ValidationIssue = "server did not provide a certificate"
	}
	_ = tlsConnection.Close()
	return metadata
}

func (p PostgresProbe) probeTLSVersions(ctx context.Context, authorized scope.Scope, host string, address netip.Addr, port int) []PostgresTLSVersionCheck {
	versions := []struct {
		value uint16
		name  string
	}{{tls.VersionTLS10, "TLS 1.0"}, {tls.VersionTLS11, "TLS 1.1"}, {tls.VersionTLS12, "TLS 1.2"}, {tls.VersionTLS13, "TLS 1.3"}}
	results := make([]PostgresTLSVersionCheck, 0, len(versions))
	if err := p.authorizeMethod(authorized, host, address, port, "PG_TLS_NEGOTIATION"); err != nil {
		return skippedTLSVersionChecks("TLS version negotiation is outside the authorized scope")
	}
	for _, version := range versions {
		check := PostgresTLSVersionCheck{Version: version.name, Status: "failed"}
		if err := p.wait(ctx); err != nil {
			check.Status = "cancelled"
			check.Reason = "rate-limit wait was cancelled"
			results = append(results, check)
			break
		}
		if err := p.authorizeMethod(authorized, host, address, port, "PG_TLS_NEGOTIATION"); err != nil {
			check.Status = "skipped_scope"
			check.Reason = "TLS version negotiation is outside the authorized scope"
			results = append(results, check)
			break
		}
		probeCtx, cancel := context.WithTimeout(ctx, p.timeout())
		connection, err := p.dialer().DialContext(probeCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
		if err == nil {
			stopClose := netutil.CloseOnContextDone(probeCtx, connection)
			if deadline, ok := probeCtx.Deadline(); ok {
				_ = connection.SetDeadline(deadline)
			}
			err = writeProtocolRequest(connection, postgresSSLCode)
			if err == nil {
				var response [1]byte
				_, err = io.ReadFull(connection, response[:])
				if err == nil && response[0] != 'S' {
					err = fmt.Errorf("TLS is unavailable")
				}
				if err == nil {
					config := postgresTLSConfig(host, version.value, version.value)
					config.CipherSuites = []uint16{
						tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
						tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
						tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
						tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
						tls.TLS_RSA_WITH_AES_128_CBC_SHA,
					}
					tlsConnection := tls.Client(connection, config)
					err = tlsConnection.HandshakeContext(probeCtx)
					if err == nil {
						_ = tlsConnection.Close()
					}
				}
			}
			_ = connection.Close()
			stopClose()
		}
		cancel()
		if err == nil {
			check.Status = "supported"
		} else if strings.Contains(strings.ToLower(err.Error()), "tls: protocol version not supported") || strings.Contains(strings.ToLower(err.Error()), "tls: server selected unsupported protocol version") || strings.Contains(strings.ToLower(err.Error()), "alert protocol version") {
			check.Status = "unsupported"
		} else {
			check.Reason = "TLS negotiation did not complete for the requested version"
		}
		results = append(results, check)
	}
	return results
}

func skippedTLSVersionChecks(reason string) []PostgresTLSVersionCheck {
	return []PostgresTLSVersionCheck{
		{Version: "TLS 1.0", Status: "skipped", Reason: reason},
		{Version: "TLS 1.1", Status: "skipped", Reason: reason},
		{Version: "TLS 1.2", Status: "skipped", Reason: reason},
		{Version: "TLS 1.3", Status: "skipped", Reason: reason},
	}
}

var postgresWeakCipherSuites = []uint16{
	tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA,
	tls.TLS_RSA_WITH_AES_128_CBC_SHA,
	tls.TLS_RSA_WITH_AES_256_CBC_SHA,
	tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
}

func skippedTLSCipherChecks(reason string) []PostgresTLSCipherCheck {
	checks := make([]PostgresTLSCipherCheck, 0, len(postgresWeakCipherSuites))
	for _, cipher := range postgresWeakCipherSuites {
		checks = append(checks, PostgresTLSCipherCheck{CipherSuite: tls.CipherSuiteName(cipher), Status: "skipped", Reason: reason})
	}
	return checks
}

func (p PostgresProbe) probeTLSWeakCiphers(ctx context.Context, authorized scope.Scope, host string, address netip.Addr, port int) []PostgresTLSCipherCheck {
	if err := p.authorizeMethod(authorized, host, address, port, "PG_TLS_NEGOTIATION"); err != nil {
		return skippedTLSCipherChecks("weak cipher negotiation is outside the authorized scope")
	}
	checks := make([]PostgresTLSCipherCheck, 0, len(postgresWeakCipherSuites))
	for _, cipher := range postgresWeakCipherSuites {
		check := PostgresTLSCipherCheck{CipherSuite: tls.CipherSuiteName(cipher), Status: "failed"}
		if err := p.wait(ctx); err != nil {
			check.Status, check.Reason = "cancelled", "rate-limit wait was cancelled"
			checks = append(checks, check)
			break
		}
		if err := p.authorizeMethod(authorized, host, address, port, "PG_TLS_NEGOTIATION"); err != nil {
			check.Status, check.Reason = "skipped_scope", "weak cipher negotiation is outside the authorized scope"
			checks = append(checks, check)
			break
		}
		probeCtx, cancel := context.WithTimeout(ctx, p.timeout())
		connection, err := p.dialer().DialContext(probeCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
		if err == nil {
			stopClose := netutil.CloseOnContextDone(probeCtx, connection)
			if deadline, ok := probeCtx.Deadline(); ok {
				_ = connection.SetDeadline(deadline)
			}
			err = writeProtocolRequest(connection, postgresSSLCode)
			if err == nil {
				var response [1]byte
				_, err = io.ReadFull(connection, response[:])
				if err == nil && response[0] != 'S' {
					check.Status = "unsupported"
				}
				if err == nil && response[0] == 'S' {
					config := postgresTLSConfig(host, tls.VersionTLS12, tls.VersionTLS12)
					config.CipherSuites = []uint16{cipher}
					tlsConnection := tls.Client(connection, config)
					err = tlsConnection.HandshakeContext(probeCtx)
					if err == nil {
						_ = tlsConnection.Close()
						check.Status = "supported"
					}
				}
			}
			_ = connection.Close()
			stopClose()
		}
		cancel()
		if err != nil {
			lower := strings.ToLower(err.Error())
			if strings.Contains(lower, "no cipher suite supported") || strings.Contains(lower, "alert handshake failure") || strings.Contains(lower, "alert insufficient security") {
				check.Status = "unsupported"
			} else {
				check.Reason = "cipher negotiation did not complete"
			}
		}
		checks = append(checks, check)
	}
	return checks
}

func (observation *PostgresObservation) skipFollowups(reason string) {
	observation.GSSStatus, observation.GSSReason = "skipped_connection_failure", reason
	observation.TLSVersionChecks = skippedTLSVersionChecks(reason)
	observation.TLSCipherChecks = skippedTLSCipherChecks(reason)
	observation.Startup = &postgresStartupObservation{Status: "skipped_connection_failure", Error: reason}
}

func (p PostgresProbe) wait(ctx context.Context) error {
	if paced, err := requestgate.Wait(ctx); paced || err != nil {
		return err
	}
	pacer := p.Pacer
	if pacer == nil {
		pacer = &autodetect.IntervalPacer{Interval: postgresPacing}
	}
	return pacer.Wait(ctx)
}

func writeProtocolRequest(writer io.Writer, code uint32) error {
	request := make([]byte, 8)
	binary.BigEndian.PutUint32(request[:4], 8)
	binary.BigEndian.PutUint32(request[4:], code)
	return writeFull(writer, request)
}

func postgresTLSConfig(serverName string, minVersion, maxVersion uint16) *tls.Config {
	return &tls.Config{ServerName: serverName, MinVersion: minVersion, MaxVersion: maxVersion, InsecureSkipVerify: true} // External probe collects certificate metadata; it sends no credentials.
}

func validatePostgresCertificate(serverName string, certificates []*x509.Certificate, now time.Time) (bool, string) {
	if len(certificates) == 0 {
		return false, "server did not provide a certificate"
	}
	leaf := certificates[0]
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return false, "certificate is outside its validity period"
	}
	if err := leaf.VerifyHostname(serverName); err != nil {
		return false, "certificate does not match the target name"
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		return false, "system trust store is unavailable"
	}
	intermediates := x509.NewCertPool()
	for _, certificate := range certificates[1:] {
		intermediates.AddCert(certificate)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: serverName, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return false, "certificate is not trusted by the system trust store"
	}
	return true, ""
}

func tlsVersionName(version uint16) string {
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

func boundedPostgresStrings(values []string, limit, maxLength int) []string {
	result := make([]string, 0, min(len(values), limit))
	for _, value := range values {
		if len(result) >= limit {
			break
		}
		result = append(result, boundedPostgresValue(value, maxLength))
	}
	return result
}

func (p PostgresProbe) timeout() time.Duration {
	if p.Timeout <= 0 || p.Timeout > postgresTimeout {
		return postgresTimeout
	}
	return p.Timeout
}

func (p PostgresProbe) dialer() ContextDialer {
	if p.Dialer != nil {
		return p.Dialer
	}
	return &net.Dialer{Timeout: p.timeout()}
}

func (p PostgresProbe) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func writeFull(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := writer.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func safeError(err error) string {
	if err == nil {
		return ""
	}
	message := security.Redact(err.Error())
	if len(message) > 256 {
		message = message[:256]
	}
	return message
}
