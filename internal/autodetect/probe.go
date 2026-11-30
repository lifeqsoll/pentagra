package autodetect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const defaultProbeTimeout = 5 * time.Second

var metadataHeaders = []string{
	"Content-Length", "Content-Type", "Server", "Via", "X-Cache", "X-Powered-By", "CF-Ray",
}

type ContextDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

type EndpointProber struct {
	Authorizer Authorizer
	Pacer      Pacer
	Dialer     ContextDialer
	Timeout    time.Duration
	Roots      *x509.CertPool
	Now        func() time.Time
}

func (p EndpointProber) ProbeTLS(ctx context.Context, endpoint target.Target, address netip.Addr, port int) TLSObservation {
	now := p.now()
	address = address.Unmap()
	observation := TLSObservation{
		Target: endpoint.Host, Address: ipString(address), Port: port,
		Status: ProbeStatusUnavailable, CollectedAt: now.UTC(),
	}
	if err := p.authorizeEndpoint(endpoint, address, port, "tls", "TLS_HANDSHAKE"); err != nil {
		observation.Status = ProbeStatusDenied
		observation.Error = boundedError(err)
		return observation
	}
	if endpoint.Scheme == "http" || endpoint.Kind == target.KindNetwork || endpoint.Kind == target.KindLocal {
		observation.Error = "TLS probe requires a domain, IP address, or HTTPS target"
		return observation
	}
	probeCtx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	if p.Pacer != nil {
		if err := p.Pacer.Wait(probeCtx); err != nil {
			observation.Error = boundedError(err)
			return observation
		}
	}
	connection, err := p.dialer().DialContext(probeCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
	if err != nil {
		observation.Error = boundedError(err)
		return observation
	}
	defer connection.Close()

	verifyError := error(nil)
	serverName := endpoint.Host
	config := &tls.Config{
		ServerName: serverName,
		MinVersion: tls.VersionTLS10,
		// This connection is used only to read the peer certificate. VerifyConnection
		// performs standard X.509 chain and hostname verification; the socket is closed
		// before any application data is sent, including when verification fails.
		InsecureSkipVerify: true, // #nosec G402 -- see VerifyConnection above
		VerifyConnection: func(state tls.ConnectionState) error {
			captureTLSMetadata(&observation, state)
			verifyError = verifyPeerCertificate(state.PeerCertificates, serverName, p.Roots, now)
			if verifyError != nil {
				observation.VerifyError = boundedError(verifyError)
				observation.Verified = false
			} else {
				observation.Verified = true
			}
			return nil
		},
	}
	client := tls.Client(connection, config)
	if err := client.HandshakeContext(probeCtx); err != nil {
		observation.Error = boundedError(err)
		return observation
	}
	if len(client.ConnectionState().PeerCertificates) == 0 {
		observation.Error = "TLS peer did not provide a certificate"
		return observation
	}
	if verifyError != nil {
		observation.Status = ProbeStatusComplete
		return observation
	}
	observation.Status = ProbeStatusComplete
	return observation
}

func (p EndpointProber) ProbeHTTP(ctx context.Context, endpoint target.Target, address netip.Addr, scheme string, port int) HTTPObservation {
	now := p.now()
	address = address.Unmap()
	observation := HTTPObservation{
		Target: endpoint.Host, Address: ipString(address), Scheme: scheme, Port: port,
		Method: http.MethodHead, Status: ProbeStatusUnavailable, CollectedAt: now.UTC(),
	}
	if scheme != "http" && scheme != "https" {
		observation.Error = "HTTP probe scheme must be http or https"
		return observation
	}
	if endpoint.Scheme != "" && endpoint.Scheme != scheme {
		observation.Error = "probe scheme does not match the explicit target URL"
		return observation
	}
	if scheme == "https" {
		if err := p.authorizeEndpoint(endpoint, address, port, "tls", "TLS_HANDSHAKE"); err != nil {
			observation.Status = ProbeStatusDenied
			observation.Error = boundedError(err)
			return observation
		}
	}
	if err := p.authorizeEndpoint(endpoint, address, port, "http", http.MethodHead); err != nil {
		observation.Status = ProbeStatusDenied
		observation.Error = boundedError(err)
		return observation
	}
	probeCtx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	portText := strconv.Itoa(port)
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(endpoint.Host, portText), Path: "/"}
	request, err := http.NewRequestWithContext(probeCtx, http.MethodHead, u.String(), nil)
	if err != nil {
		observation.Error = boundedError(err)
		return observation
	}
	request.Header.Set("User-Agent", "PENTA-AutoDetect/1")
	var authorizationErr error
	transport := &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
		ResponseHeaderTimeout: p.timeout(),
		TLSClientConfig: &tls.Config{
			ServerName: endpoint.Host,
			MinVersion: tls.VersionTLS12,
			RootCAs:    p.Roots,
		},
		DialContext: func(dialCtx context.Context, network, _ string) (net.Conn, error) {
			if scheme == "https" {
				if authorizationErr = p.authorizeEndpoint(endpoint, address, port, "tls", "TLS_HANDSHAKE"); authorizationErr != nil {
					return nil, authorizationErr
				}
			}
			if authorizationErr = p.authorizeEndpoint(endpoint, address, port, "http", http.MethodHead); authorizationErr != nil {
				return nil, authorizationErr
			}
			if p.Pacer != nil {
				if err := p.Pacer.Wait(dialCtx); err != nil {
					return nil, err
				}
			}
			return p.dialer().DialContext(dialCtx, network, net.JoinHostPort(address.String(), portText))
		},
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		if authorizationErr != nil {
			observation.Status = ProbeStatusDenied
			observation.Error = boundedError(authorizationErr)
		} else {
			observation.Error = boundedError(err)
		}
		transport.CloseIdleConnections()
		return observation
	}
	defer response.Body.Close()
	defer transport.CloseIdleConnections()
	observation.Status = ProbeStatusComplete
	observation.StatusCode = response.StatusCode
	observation.Headers = make(map[string]string)
	for _, name := range metadataHeaders {
		if value := response.Header.Get(name); value != "" {
			observation.Headers[name] = boundedHeader(value)
		}
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		observation.RedirectURL = boundedHeader(security.Redact(response.Header.Get("Location")))
	}
	if response.TLS != nil {
		observation.TLS = &TLSObservation{
			Target: endpoint.Host, Address: ipString(address), Port: port,
			Status: ProbeStatusComplete, Verified: true, Protocol: tlsVersionName(response.TLS.Version),
			CipherSuite: tls.CipherSuiteName(response.TLS.CipherSuite), CollectedAt: now.UTC(),
		}
		if len(response.TLS.PeerCertificates) > 0 {
			fillCertificate(observation.TLS, response.TLS.PeerCertificates[0])
		}
	}
	return observation
}

func (p EndpointProber) authorizeEndpoint(endpoint target.Target, address netip.Addr, port int, category, method string) error {
	if p.Authorizer == nil {
		return fmt.Errorf("scope authorizer is unavailable")
	}
	address = address.Unmap()
	if !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
		return fmt.Errorf("resolved endpoint address is invalid")
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("endpoint port is invalid")
	}
	if !endpoint.Networkable() {
		return fmt.Errorf("endpoint type %q is not supported by remote probes", endpoint.Kind)
	}
	if endpoint.Kind == target.KindAddress {
		targetAddress, err := netip.ParseAddr(endpoint.Host)
		if err != nil || targetAddress.Unmap() != address {
			return fmt.Errorf("resolved endpoint does not match the explicit IP target")
		}
	}
	now := p.now()
	requests := []string{endpoint.Host}
	if endpoint.Kind == target.KindDomain {
		requests = append(requests, address.String())
	}
	for _, host := range requests {
		if err := p.Authorizer.Authorize(scope.Request{
			Host: host, Port: port, Action: scope.ActionActive, Category: category, Method: method,
			Rate: 1, Concurrency: 1, HostsRequested: 1, At: now,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (p EndpointProber) timeout() time.Duration {
	if p.Timeout <= 0 {
		return defaultProbeTimeout
	}
	if p.Timeout > 30*time.Second {
		return 30 * time.Second
	}
	return p.Timeout
}

func (p EndpointProber) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p EndpointProber) dialer() ContextDialer {
	if p.Dialer != nil {
		return p.Dialer
	}
	return &net.Dialer{Timeout: p.timeout()}
}

func verifyPeerCertificate(certificates []*x509.Certificate, serverName string, roots *x509.CertPool, now time.Time) error {
	if len(certificates) == 0 {
		return fmt.Errorf("TLS peer did not provide a certificate")
	}
	intermediates := x509.NewCertPool()
	for _, certificate := range certificates[1:] {
		intermediates.AddCert(certificate)
	}
	_, err := certificates[0].Verify(x509.VerifyOptions{
		DNSName: serverName, Roots: roots, Intermediates: intermediates,
		CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err
}

func captureTLSMetadata(observation *TLSObservation, state tls.ConnectionState) {
	observation.Protocol = tlsVersionName(state.Version)
	observation.CipherSuite = tls.CipherSuiteName(state.CipherSuite)
	if len(state.PeerCertificates) > 0 {
		fillCertificate(observation, state.PeerCertificates[0])
	}
}

func fillCertificate(observation *TLSObservation, certificate *x509.Certificate) {
	if certificate == nil {
		return
	}
	observation.CommonName = boundedHeader(security.Redact(certificate.Subject.CommonName))
	observation.Issuer = boundedHeader(security.Redact(certificate.Issuer.CommonName))
	observation.NotBefore = certificate.NotBefore.UTC()
	observation.NotAfter = certificate.NotAfter.UTC()
	observation.DNSNames = normalizeCertificateNames(certificate.DNSNames)
	addresses := make([]string, 0, len(certificate.IPAddresses))
	for _, raw := range certificate.IPAddresses {
		if address, ok := netip.AddrFromSlice(raw); ok {
			addresses = append(addresses, address.Unmap().String())
		}
	}
	observation.IPAddresses = normalizeCertificateNames(addresses)
}

func tlsVersionName(version uint16) string {
	if name, ok := map[uint16]string{
		tls.VersionSSL30: "SSL 3.0", tls.VersionTLS10: "TLS 1.0", tls.VersionTLS11: "TLS 1.1",
		tls.VersionTLS12: "TLS 1.2", tls.VersionTLS13: "TLS 1.3",
	}[version]; ok {
		return name
	}
	return fmt.Sprintf("unknown (0x%04x)", version)
}

func boundedHeader(value string) string {
	value = security.Redact(strings.TrimSpace(value))
	if len(value) > 1024 {
		value = value[:1024]
	}
	return value
}

func normalizeCertificateNames(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = boundedHeader(value)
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
