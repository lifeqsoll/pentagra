package mysql

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestAdapterReportsOnlyConfirmedAnonymousConnection(t *testing.T) {
	serverResult := make(chan []byte, 1)
	commandAfterLogin := make(chan bool, 1)
	port, serverDone := startMySQLServer(t, testClientProtocol41|testClientSecureConnection|testClientPluginAuth, func(connection net.Conn) {
		payload, sequence, err := readPacket(connection)
		if err != nil {
			serverResult <- nil
			return
		}
		serverResult <- payload
		if sequence != 1 {
			return
		}
		if err := writePacket(connection, []byte{0x00, 0, 0, 2, 0, 0, 0}, 2); err != nil {
			return
		}
		_ = connection.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		var extra [1]byte
		n, _ := connection.Read(extra[:])
		commandAfterLogin <- n > 0
	})
	task := mysqlTask("127.0.0.1", port)
	result := (Adapter{}).Run(context.Background(), task)
	response := <-serverResult
	<-serverDone
	if <-commandAfterLogin {
		t.Fatal("adapter sent a database command after the anonymous connection check")
	}
	if len(response) < 35 || response[32] != 0 || response[33] != 0 {
		t.Fatalf("adapter did not send one empty-user/empty-auth response: %x", response)
	}
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 {
		t.Fatalf("anonymous MySQL connection result = %#v", result)
	}
	finding := result.Findings[0]
	if !strings.Contains(finding.Title, "empty-user") || !strings.Contains(finding.Description, "No SQL") || finding.EvidenceID == "" || finding.Asset == "" || finding.Service == "" {
		t.Fatalf("finding overstates or lacks confirmed evidence: %#v", finding)
	}
	if !containsMySQLRelation(result.Relations, report.RelationExposes) || len(result.Assets) != 1 || len(result.Assets[0].Services) != 1 {
		t.Fatalf("result is missing host/service graph entities: %#v", result)
	}
	if err := report.WriteJSON(io.Discard, report.Report{GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"127.0.0.1"}}, Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations}); err != nil {
		t.Fatalf("normalized MySQL result failed report validation: %v", err)
	}
}

func TestAdapterClassifiesAuthenticationRequiredWithoutRetainingServerText(t *testing.T) {
	secret := "mysql server internal detail"
	port, serverDone := startMySQLServer(t, testClientProtocol41|testClientSecureConnection|testClientPluginAuth, func(connection net.Conn) {
		if _, sequence, err := readPacket(connection); err == nil && sequence == 1 {
			packet := append([]byte{0xff, 0x15, 0x04, '#', '2', '8', '0', '0', '0'}, []byte(secret)...)
			_ = writePacket(connection, packet, 2)
		}
	})
	result := (Adapter{}).Run(context.Background(), mysqlTask("127.0.0.1", port))
	<-serverDone
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 0 || len(result.Evidence) != 1 {
		t.Fatalf("authentication-required result = %#v", result)
	}
	if strings.Contains(result.Reason, secret) || strings.Contains(result.Evidence[0].Content, secret) {
		t.Fatalf("raw server error leaked into result: %#v", result)
	}
	if !strings.Contains(result.Evidence[0].Content, "authentication_required") {
		t.Fatalf("authentication state missing from evidence: %#v", result.Evidence[0])
	}
}

func TestAdapterNegotiatesAdvertisedTLSBeforeAnonymousLogin(t *testing.T) {
	certificateServer := httptest.NewTLSServer(http.NotFoundHandler())
	certificate := certificateServer.TLS.Certificates[0]
	certificateServer.Close()
	port, serverDone := startMySQLTLSServer(t, func(connection net.Conn) {
		sslRequest, sequence, err := readPacket(connection)
		if err != nil || sequence != 1 || len(sslRequest) != 32 || binary.LittleEndian.Uint32(sslRequest[:4])&testClientSSL == 0 {
			return
		}
		secureConnection := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
		if err := secureConnection.Handshake(); err != nil {
			return
		}
		response, sequence, err := readPacket(secureConnection)
		if err != nil || sequence != 2 || len(response) < 34 || response[32] != 0 || response[33] != 0 {
			return
		}
		_ = writePacket(secureConnection, []byte{0x00, 0, 0, 2, 0, 0, 0}, 3)
	})
	result := (Adapter{}).Run(context.Background(), mysqlTask("127.0.0.1", port))
	<-serverDone
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 || !strings.Contains(result.Evidence[0].Content, `"tls_negotiated":true`) {
		t.Fatalf("TLS MySQL result = %#v", result)
	}
}

func TestAdapterDeniesOutOfScopeAddressBeforeDial(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	accepted := make(chan struct{}, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr == nil {
			accepted <- struct{}{}
			_ = connection.Close()
		}
	}()
	task := mysqlTask("192.0.2.10", port)
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.11"}
	result := (Adapter{}).Run(context.Background(), task)
	_ = listener.Close()
	<-serverDone
	select {
	case <-accepted:
		t.Fatal("adapter dialed an address outside the authorized scope")
	default:
	}
	if result.Status != report.ExecutionDeniedScope {
		t.Fatalf("out-of-scope task status = %s; want denied_scope", result.Status)
	}
}

func TestAdapterReportsServerResponseTimeoutAsPartial(t *testing.T) {
	port, serverDone := startMySQLServer(t, testClientProtocol41|testClientSecureConnection|testClientPluginAuth, func(connection net.Conn) {
		_, _, _ = readPacket(connection)
		_, _ = io.Copy(io.Discard, connection)
	})
	task := mysqlTask("127.0.0.1", port)
	task.Timeout = 100 * time.Millisecond
	result := (Adapter{}).Run(context.Background(), task)
	<-serverDone
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "timed out") {
		t.Fatalf("MySQL timeout was not explicit: %#v", result)
	}
}

func TestAdapterReportsParentDeadlineAsPartialTimeout(t *testing.T) {
	port, serverDone := startMySQLServer(t, testClientProtocol41|testClientSecureConnection|testClientPluginAuth, func(connection net.Conn) {
		_, _, _ = readPacket(connection)
		_, _ = io.Copy(io.Discard, connection)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	task := mysqlTask("127.0.0.1", port)
	task.Timeout = 2 * time.Second
	result := (Adapter{}).Run(ctx, task)
	<-serverDone
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "timed out") {
		t.Fatalf("parent deadline did not preserve a partial timeout result: %#v", result)
	}
}

func TestProbeContextDeadlineRemainsTimeoutWhenSocketCloseHidesIt(t *testing.T) {
	parent := context.Background()
	operation, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
	defer cancel()

	if status := probeContextFailureStatus(parent, operation, net.ErrClosed); status != report.ExecutionFailedTimeout {
		t.Fatalf("deadline hidden by socket close classified as %q, want timeout", status)
	}
}

func TestProbeContextParentDeadlineIsTimeoutAndCancellationWins(t *testing.T) {
	deadline, stopDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stopDeadline()
	if status := probeContextFailureStatus(deadline, deadline, net.ErrClosed); status != report.ExecutionFailedTimeout {
		t.Fatalf("parent deadline classified as %q, want timeout", status)
	}

	cancelled, stopCancellation := context.WithCancel(context.Background())
	stopCancellation()
	if status := probeContextFailureStatus(cancelled, cancelled, net.ErrClosed); status != report.ExecutionCancelled {
		t.Fatalf("parent cancellation classified as %q, want cancelled", status)
	}
}

func TestAdapterContinuesAfterOneResolvedAddressFails(t *testing.T) {
	failedAddress := netip.MustParseAddr("127.0.0.1")
	workingAddress := netip.MustParseAddr("127.0.0.2")
	reservation, err := net.Listen("tcp4", net.JoinHostPort(failedAddress.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	port := reservation.Addr().(*net.TCPAddr).Port
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	serverDone := startMySQLServerOn(t, workingAddress.String(), port, testClientProtocol41|testClientSecureConnection|testClientPluginAuth, func(connection net.Conn) {
		if _, sequence, err := readPacket(connection); err == nil && sequence == 1 {
			_ = writePacket(connection, []byte{0xff, 0x15, 0x04, '#', '2', '8', '0', '0', '0'}, 2)
		}
	})
	task := mysqlTask("db.example.test", port)
	task.Target.Kind = target.KindDomain
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"db.example.test"}, IPs: []string{failedAddress.String(), workingAddress.String()}}
	task.AuthorizedScope.Policy.MaxHosts = 2
	task.MaxResolvedAddresses = 2
	adapter := Adapter{
		Resolver: fixedMySQLResolver{addresses: []netip.Addr{workingAddress, failedAddress}},
		Pacer:    immediateMySQLPacer{},
	}
	result := adapter.Run(context.Background(), task)
	<-serverDone
	if result.Status != report.ExecutionPartial || len(result.Evidence) != 1 {
		t.Fatalf("multi-address MySQL result = %#v; want one collected address and a partial status", result)
	}
	if !strings.Contains(result.Evidence[0].Content, workingAddress.String()) {
		t.Fatalf("MySQL adapter failed to continue to the authorized working address: %#v", result.Evidence)
	}
}

func TestAdapterCancellationDuringAddressPacingStopsNextConnection(t *testing.T) {
	firstAddress := netip.MustParseAddr("127.0.0.1")
	secondAddress := netip.MustParseAddr("127.0.0.2")
	firstListener, err := net.Listen("tcp4", net.JoinHostPort(firstAddress.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	port := firstListener.Addr().(*net.TCPAddr).Port
	secondListener, err := net.Listen("tcp4", net.JoinHostPort(secondAddress.String(), strconv.Itoa(port)))
	if err != nil {
		_ = firstListener.Close()
		t.Skipf("cannot bind same loopback port on second address: %v", err)
	}
	secondAccepted := make(chan struct{}, 1)
	secondServerDone := make(chan struct{})
	go func() {
		defer close(secondServerDone)
		connection, acceptErr := secondListener.Accept()
		if acceptErr == nil {
			secondAccepted <- struct{}{}
			_ = connection.Close()
		}
	}()
	firstServerDone := make(chan struct{})
	go func() {
		defer close(firstServerDone)
		defer firstListener.Close()
		connection, acceptErr := firstListener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
		if writePacket(connection, mysqlGreetingFixture("8.0.36", "caching_sha2_password", testClientProtocol41|testClientSecureConnection|testClientPluginAuth, "test-challenge"), 0) == nil {
			if _, sequence, err := readPacket(connection); err == nil && sequence == 1 {
				_ = writePacket(connection, []byte{0xff, 0x15, 0x04, '#', '2', '8', '0', '0', '0'}, 2)
			}
		}
	}()
	task := mysqlTask("db.example.test", port)
	task.Target.Kind = target.KindDomain
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"db.example.test"}, IPs: []string{firstAddress.String(), secondAddress.String()}}
	task.AuthorizedScope.Policy.MaxHosts = 2
	task.MaxResolvedAddresses = 2
	ctx, cancel := context.WithCancel(context.Background())
	pacer := &cancelMySQLPacer{started: make(chan struct{})}
	resultCh := make(chan scanner.ModuleResult, 1)
	go func() {
		resultCh <- (Adapter{Resolver: fixedMySQLResolver{addresses: []netip.Addr{firstAddress, secondAddress}}, Pacer: pacer}).Run(ctx, task)
	}()
	select {
	case <-pacer.started:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("adapter did not begin pacing between resolved addresses")
	}
	cancel()
	result := <-resultCh
	<-firstServerDone
	_ = secondListener.Close()
	<-secondServerDone
	select {
	case <-secondAccepted:
		t.Fatal("adapter opened the second connection after cancellation")
	default:
	}
	if result.Status != report.ExecutionCancelled {
		t.Fatalf("canceled MySQL address iteration status = %q, want cancelled; result=%#v", result.Status, result)
	}
}

func TestAdapterCancellationClosesBlockedProtocolConnection(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	accepted := make(chan struct{})
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		close(accepted)
		var request [1]byte
		_, _ = connection.Read(request[:])
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resultCh := make(chan scanner.ModuleResult, 1)
	started := time.Now()
	go func() { resultCh <- (Adapter{}).Run(ctx, mysqlTask("127.0.0.1", port)) }()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("adapter did not connect to the local fixture")
	}
	cancel()
	result := <-resultCh
	<-serverDone
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("adapter returned after %s; cancellation did not interrupt the blocked greeting read", elapsed)
	}
	if result.Status != report.ExecutionCancelled {
		t.Fatalf("cancelled MySQL result status = %q, want cancelled", result.Status)
	}
}

func mysqlTask(host string, port int) scanner.Task {
	return scanner.Task{
		ID: "mysql-capability", ModuleID: "mysql-capability",
		Target: target.Target{Kind: target.KindAddress, Host: host}, Port: port,
		Action: scope.ActionActive, Method: "MYSQL_CAPABILITY", Category: "mysql",
		Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: 2 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "mysql loopback protocol test", Authorized: true},
			Targets:    scope.Targets{IPs: []string{host}},
			Policy: scope.Policy{
				ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1,
				AllowedPorts: []int{port}, AllowedMethods: []string{"MYSQL_CAPABILITY"}, AllowedCategories: []string{"mysql"},
			},
		},
	}
}

func startMySQLServer(t *testing.T, capabilities uint32, handler func(net.Conn)) (int, <-chan struct{}) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	return port, makeMySQLServerDone(listener, capabilities, handler)
}

func startMySQLServerOn(t *testing.T, address string, port int, capabilities uint32, handler func(net.Conn)) <-chan struct{} {
	t.Helper()
	listener, err := net.Listen("tcp4", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	return makeMySQLServerDone(listener, capabilities, handler)
}

func makeMySQLServerDone(listener net.Listener, capabilities uint32, handler func(net.Conn)) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer listener.Close()
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
		if writePacket(connection, mysqlGreetingFixture("8.0.36", "caching_sha2_password", capabilities, "test-challenge"), 0) == nil {
			handler(connection)
		}
	}()
	return done
}

type fixedMySQLResolver struct{ addresses []netip.Addr }

func (resolver fixedMySQLResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return append([]netip.Addr(nil), resolver.addresses...), nil
}

type immediateMySQLPacer struct{}

func (immediateMySQLPacer) Wait(context.Context) error { return nil }

type cancelMySQLPacer struct{ started chan struct{} }

func (pacer *cancelMySQLPacer) Wait(ctx context.Context) error {
	close(pacer.started)
	<-ctx.Done()
	return ctx.Err()
}

func startMySQLTLSServer(t *testing.T, handler func(net.Conn)) (int, <-chan struct{}) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer listener.Close()
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
		capabilities := testClientProtocol41 | testClientSSL | testClientSecureConnection | testClientPluginAuth
		if writePacket(connection, mysqlGreetingFixture("8.0.36", "caching_sha2_password", capabilities, "test-challenge"), 0) == nil {
			handler(connection)
		}
	}()
	return port, done
}

func containsMySQLRelation(relations []report.Relation, relationType report.RelationType) bool {
	for _, relation := range relations {
		if relation.Type == relationType {
			return true
		}
	}
	return false
}
