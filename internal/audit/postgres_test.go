package audit

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"penta/internal/scope"
	"penta/internal/target"
)

func TestPostgresProbeSendsOnlySSLRequestAndRecordsResponse(t *testing.T) {
	for _, response := range []byte{'S', 'N'} {
		t.Run(string(response), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			serverErr := make(chan error, 1)
			go func() {
				connection, acceptErr := listener.Accept()
				if acceptErr != nil {
					serverErr <- acceptErr
					return
				}
				defer connection.Close()
				_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
				request := make([]byte, 8)
				if _, readErr := io.ReadFull(connection, request); readErr != nil {
					serverErr <- readErr
					return
				}
				if want := []byte{0, 0, 0, 8, 4, 210, 22, 47}; !bytes.Equal(request, want) {
					serverErr <- fmt.Errorf("request = %v, want only SSLRequest %v", request, want)
					return
				}
				if _, writeErr := connection.Write([]byte{response}); writeErr != nil {
					serverErr <- writeErr
					return
				}
				var extra [1]byte
				n, readErr := connection.Read(extra[:])
				if n != 0 || readErr == nil {
					serverErr <- fmt.Errorf("unexpected follow-up protocol data: n=%d err=%v", n, readErr)
					return
				}
				if ne, ok := readErr.(net.Error); ok && ne.Timeout() {
					serverErr <- fmt.Errorf("client did not close after the one-byte response")
					return
				}
				serverErr <- nil
			}()
			port := listener.Addr().(*net.TCPAddr).Port
			targets, err := target.Parse("127.0.0.1:" + strconv.Itoa(port))
			if err != nil {
				t.Fatal(err)
			}
			observations, err := (PostgresProbe{}).Check(context.Background(), targets[0], postgresScope(port))
			if err != nil {
				t.Fatalf("Check() error = %v", err)
			}
			if len(observations) != 1 {
				t.Fatalf("observations = %#v, want one endpoint", observations)
			}
			wantCapability := "supported"
			if response == 'N' {
				wantCapability = "unsupported"
			}
			if observations[0].Capability != wantCapability {
				t.Fatalf("Capability = %q, want %q", observations[0].Capability, wantCapability)
			}
			if err := <-serverErr; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPostgresFollowupProbeUsesSharedDefaultPacing(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	requestTimes := make(chan time.Time, 2)
	go func() {
		for index, code := range []uint32{postgresSSLCode, postgresGSSCode} {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				serverErr <- acceptErr
				return
			}
			requestTimes <- time.Now()
			request := make([]byte, 8)
			if _, readErr := io.ReadFull(connection, request); readErr != nil {
				_ = connection.Close()
				serverErr <- readErr
				return
			}
			if got := binary.BigEndian.Uint32(request[4:]); got != code {
				_ = connection.Close()
				serverErr <- fmt.Errorf("request %d code = %d, want %d", index, got, code)
				return
			}
			if _, writeErr := connection.Write([]byte{'N'}); writeErr != nil {
				_ = connection.Close()
				serverErr <- writeErr
				return
			}
			_ = connection.Close()
		}
		serverErr <- nil
	}()

	port := listener.Addr().(*net.TCPAddr).Port
	targets, err := target.Parse("127.0.0.1:" + strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	probe := PostgresProbe{CheckGSSENC: true}
	observations, err := probe.Check(context.Background(), targets[0], postgresScopeWithMethods(port, "PG_SSL_REQUEST", "PG_GSSENC_REQUEST"))
	if err != nil || len(observations) != 1 {
		t.Fatalf("Check() observations/error = %#v/%v", observations, err)
	}
	firstRequest := <-requestTimes
	followupRequest := <-requestTimes
	if gap := followupRequest.Sub(firstRequest); gap < 800*time.Millisecond {
		t.Fatalf("follow-up request gap = %s, want shared default pacing near %s", gap, postgresPacing)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestPostgresProbeDoesNotDialWhenScopeDenies(t *testing.T) {
	probe := PostgresProbe{Dialer: dialerFunc(func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("DialContext called for out-of-scope target")
		return nil, nil
	})}
	targets, err := target.Parse("127.0.0.1:5432")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.Check(context.Background(), targets[0], postgresScope(5433)); err == nil {
		t.Fatal("Check() accepted a port outside scope")
	}
}

func TestPostgresProbeRejectsCIDR(t *testing.T) {
	targets, err := target.Parse("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (PostgresProbe{}).Check(context.Background(), targets[0], postgresScope(5432)); err == nil {
		t.Fatal("Check() accepted CIDR target expansion")
	}
}

func TestPostgresResolutionFiltersOutOfScopeAddresses(t *testing.T) {
	port := 5432
	authorized := postgresScope(port)
	authorized.Targets.Domains = []string{"db.example.org"}
	authorized.Targets.IPs = []string{"192.0.2.10"}
	authorized.Policy.Passive = true
	authorized.Policy.AllowedCategories = []string{"dns", "postgresql"}
	endpoint := target.Target{Kind: target.KindDomain, Host: "db.example.org"}
	probe := PostgresProbe{Resolver: postgresIPResolver{
		{IP: net.ParseIP("198.51.100.20")},
		{IP: net.ParseIP("192.0.2.10")},
	}}
	addresses, err := probe.resolve(context.Background(), endpoint, port, authorized)
	if err != nil {
		t.Fatal(err)
	}
	if len(addresses) != 1 || addresses[0] != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("resolved addresses = %v, want only the explicitly scoped IP", addresses)
	}
}

func TestPostgresResolutionHonorsScopeMaxHostBudget(t *testing.T) {
	port := 5432
	authorized := postgresScope(port)
	authorized.Targets.Domains = []string{"db.example.org"}
	authorized.Targets.IPs = []string{"192.0.2.10", "192.0.2.11"}
	authorized.Policy.Passive = true
	authorized.Policy.MaxHosts = 1
	authorized.Policy.AllowedCategories = []string{"dns", "postgresql"}
	endpoint := target.Target{Kind: target.KindDomain, Host: "db.example.org"}
	probe := PostgresProbe{Resolver: postgresIPResolver{
		{IP: net.ParseIP("192.0.2.10")},
		{IP: net.ParseIP("192.0.2.11")},
	}}
	addresses, err := probe.resolve(context.Background(), endpoint, port, authorized)
	if err != nil {
		t.Fatal(err)
	}
	if len(addresses) != 1 || addresses[0] != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("resolved addresses = %v; want the first address within max_hosts=1", addresses)
	}
}

func TestPostgresProbeReportsResolvedAddressesOmittedByScopeHostBudget(t *testing.T) {
	port := 5432
	authorized := postgresScope(port)
	authorized.Targets.Domains = []string{"db.example.org"}
	authorized.Targets.IPs = []string{"192.0.2.10", "192.0.2.11"}
	authorized.Policy.Passive = true
	authorized.Policy.MaxHosts = 1
	authorized.Policy.AllowedCategories = []string{"dns", "postgresql"}
	probe := PostgresProbe{
		Resolver: postgresIPResolver{{IP: net.ParseIP("192.0.2.10")}, {IP: net.ParseIP("192.0.2.11")}},
		Dialer: dialerFunc(func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("fixture dial stopped")
		}),
		Pacer: immediatePacer{},
	}
	observations, err := probe.Check(context.Background(), target.Target{Kind: target.KindDomain, Host: "db.example.org"}, authorized)
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 1 || len(observations[0].Limitations) == 0 || !strings.Contains(observations[0].Limitations[0], "max_hosts") {
		t.Fatalf("observations = %#v; want one probe and an explicit max_hosts limitation", observations)
	}
}

func TestPostgresResolutionStopsWhenNoAddressIsScoped(t *testing.T) {
	authorized := postgresScope(5432)
	authorized.Targets.Domains = []string{"db.example.org"}
	authorized.Targets.IPs = []string{"192.0.2.10"}
	authorized.Policy.Passive = true
	authorized.Policy.AllowedCategories = []string{"dns", "postgresql"}
	endpoint := target.Target{Kind: target.KindDomain, Host: "db.example.org"}
	probe := PostgresProbe{Resolver: postgresIPResolver{{IP: net.ParseIP("198.51.100.20")}}}
	if _, err := probe.resolve(context.Background(), endpoint, 5432, authorized); err == nil || !strings.Contains(err.Error(), "explicitly scoped") {
		t.Fatalf("resolve() error = %v, want out-of-scope IP denial", err)
	}
}

func TestPostgresGSSENCRequestIsASeparateSinglePacketProbe(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer connection.Close()
		request := make([]byte, 8)
		if _, readErr := io.ReadFull(connection, request); readErr != nil {
			serverErr <- readErr
			return
		}
		want := []byte{0, 0, 0, 8, 4, 210, 22, 48}
		if !bytes.Equal(request, want) {
			serverErr <- fmt.Errorf("GSSENCRequest = %v, want %v", request, want)
			return
		}
		_, writeErr := connection.Write([]byte{'N'})
		serverErr <- writeErr
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	status, capability, reason := (PostgresProbe{Pacer: immediatePacer{}}).probeGSSENC(context.Background(), postgresScopeWithMethods(port, "PG_GSSENC_REQUEST"), "127.0.0.1", netip.MustParseAddr("127.0.0.1"), port)
	if status != "complete" || capability != "unsupported" || reason != "" {
		t.Fatalf("GSS status/capability/reason = %q/%q/%q", status, capability, reason)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestPostgresTLSMetadataCapturesNegotiatedVersionAndCertificate(t *testing.T) {
	certificateSource := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certificate := certificateSource.TLS.Certificates[0]
	certificateSource.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer connection.Close()
		request := make([]byte, 8)
		if _, readErr := io.ReadFull(connection, request); readErr != nil {
			serverErr <- readErr
			return
		}
		if _, writeErr := connection.Write([]byte{'S'}); writeErr != nil {
			serverErr <- writeErr
			return
		}
		server := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
		serverErr <- server.Handshake()
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	targets, err := target.Parse("127.0.0.1:" + strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	probe := PostgresProbe{TLSMetadata: true, Pacer: immediatePacer{}}
	observations, err := probe.Check(context.Background(), targets[0], postgresScope(port))
	if err != nil || len(observations) != 1 {
		t.Fatalf("Check() observations/error = %#v/%v", observations, err)
	}
	if observations[0].TLS == nil || observations[0].TLS.Status != "complete" || observations[0].TLS.Version == "" || observations[0].TLS.CipherSuite == "" || observations[0].TLS.Subject == "" || observations[0].TLS.CertificateValid {
		t.Fatalf("TLS metadata did not record the negotiated session and self-signed certificate: %#v", observations[0].TLS)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestPostgresTLSVersionChecksStayInsideAuthorizedScope(t *testing.T) {
	certificateSource := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certificate := certificateSource.TLS.Certificates[0]
	certificateSource.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		for range 4 {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				serverErr <- acceptErr
				return
			}
			request := make([]byte, 8)
			if _, readErr := io.ReadFull(connection, request); readErr != nil {
				connection.Close()
				serverErr <- readErr
				return
			}
			if !bytes.Equal(request, []byte{0, 0, 0, 8, 4, 210, 22, 47}) {
				connection.Close()
				serverErr <- fmt.Errorf("unexpected TLS version SSLRequest: %v", request)
				return
			}
			if _, writeErr := connection.Write([]byte{'S'}); writeErr != nil {
				connection.Close()
				serverErr <- writeErr
				return
			}
			server := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS13})
			_ = server.Handshake()
			_ = connection.Close()
		}
		serverErr <- nil
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	checks := (PostgresProbe{Pacer: immediatePacer{}}).probeTLSVersions(context.Background(), postgresScopeWithMethods(port, "PG_TLS_NEGOTIATION"), "127.0.0.1", netip.MustParseAddr("127.0.0.1"), port)
	if len(checks) != 4 {
		t.Fatalf("TLS version checks = %#v, want four protocol versions", checks)
	}
	byVersion := make(map[string]string, len(checks))
	for _, check := range checks {
		byVersion[check.Version] = check.Status
	}
	if byVersion["TLS 1.2"] != "supported" || byVersion["TLS 1.3"] != "supported" {
		t.Fatalf("TLS 1.2/1.3 checks = %#v", checks)
	}
	if byVersion["TLS 1.0"] != "unsupported" || byVersion["TLS 1.1"] != "unsupported" {
		t.Fatalf("legacy TLS checks = %#v", checks)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestPostgresTLSCipherProbeFindsConfiguredWeakCBCSuite(t *testing.T) {
	certificateSource := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certificate := certificateSource.TLS.Certificates[0]
	certificateSource.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		for index := range 5 {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				serverErr <- acceptErr
				return
			}
			request := make([]byte, 8)
			if _, readErr := io.ReadFull(connection, request); readErr != nil {
				connection.Close()
				serverErr <- readErr
				return
			}
			if _, writeErr := connection.Write([]byte{'S'}); writeErr != nil {
				connection.Close()
				serverErr <- writeErr
				return
			}
			server := tls.Server(connection, &tls.Config{
				Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
				CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA},
			})
			handshakeErr := server.Handshake()
			if index == 3 && handshakeErr != nil {
				_ = connection.Close()
				serverErr <- fmt.Errorf("server did not accept the configured weak cipher: %w", handshakeErr)
				return
			}
			_ = connection.Close()
		}
		serverErr <- nil
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	checks := (PostgresProbe{Pacer: immediatePacer{}}).probeTLSWeakCiphers(context.Background(), postgresScopeWithMethods(port, "PG_TLS_NEGOTIATION"), "127.0.0.1", netip.MustParseAddr("127.0.0.1"), port)
	wantCipher := tls.CipherSuiteName(tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA)
	found := false
	for _, check := range checks {
		if check.CipherSuite == wantCipher && check.Status == "supported" {
			found = true
		}
	}
	if !found {
		t.Fatalf("weak CBC cipher was not detected: %#v; server=%v", checks, <-serverErr)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStartupProbeSendsNoPasswordAndStopsAtSASL(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer connection.Close()
		sslRequest := make([]byte, 8)
		if _, readErr := io.ReadFull(connection, sslRequest); readErr != nil {
			serverErr <- readErr
			return
		}
		if !bytes.Equal(sslRequest, []byte{0, 0, 0, 8, 4, 210, 22, 47}) {
			serverErr <- fmt.Errorf("expected SSLRequest, got %v", sslRequest)
			return
		}
		if _, writeErr := connection.Write([]byte{'N'}); writeErr != nil {
			serverErr <- writeErr
			return
		}
		var header [4]byte
		if _, readErr := io.ReadFull(connection, header[:]); readErr != nil {
			serverErr <- readErr
			return
		}
		length := binary.BigEndian.Uint32(header[:])
		startup := make([]byte, length-4)
		if _, readErr := io.ReadFull(connection, startup); readErr != nil {
			serverErr <- readErr
			return
		}
		if bytes.Contains(bytes.ToLower(startup), []byte("password")) || bytes.Contains(startup, []byte("hunter2")) {
			serverErr <- fmt.Errorf("startup request contained a credential: %q", startup)
			return
		}
		if _, writeErr := connection.Write(append(pgFrame('S', []byte("server_version\x0016.2\x00")), pgFrame('R', append(pgInt32(10), []byte("SCRAM-SHA-256\x00\x00")...))...)); writeErr != nil {
			serverErr <- writeErr
			return
		}
		var extra [1]byte
		if n, readErr := connection.Read(extra[:]); n != 0 || readErr == nil {
			serverErr <- fmt.Errorf("client sent follow-up auth data: n=%d err=%v", n, readErr)
			return
		}
		serverErr <- nil
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	probe := PostgresProbe{Pacer: immediatePacer{}}
	startup, status, reason := probe.probeStartup(context.Background(), postgresScopeWithMethods(port, "PG_STARTUP_PROBE"), "127.0.0.1", netip.MustParseAddr("127.0.0.1"), port, "audit_reader", "inventory")
	if status != "" || reason != "" || startup == nil || startup.AuthenticationMethod != "SASL (SCRAM-SHA-256)" || startup.ServerVersion != "16.2" {
		t.Fatalf("startup/status/reason = %#v/%q/%q", startup, status, reason)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func postgresScope(port int) scope.Scope {
	return scope.Scope{
		Engagement: scope.Engagement{Name: "loopback test", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{port}, AllowedMethods: []string{"PG_SSL_REQUEST"}, AllowedCategories: []string{"postgresql"},
		},
	}
}

func postgresScopeWithMethods(port int, methods ...string) scope.Scope {
	result := postgresScope(port)
	result.Policy.AllowedMethods = methods
	return result
}

type immediatePacer struct{}

func (immediatePacer) Wait(context.Context) error { return nil }

type postgresIPResolver []net.IPAddr

func (resolver postgresIPResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return resolver, nil
}

type dialerFunc func(context.Context, string, string) (net.Conn, error)

func (fn dialerFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return fn(ctx, network, address)
}
