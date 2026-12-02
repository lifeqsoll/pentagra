package mongodb

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestAdapterReportsOnlyAnonymousDatabaseNameCount(t *testing.T) {
	secretName := "secret-customer-database"
	port, serverDone := startPlainMongoServer(t, func(connection net.Conn) error {
		return serveMongoCommands(connection, bson.D{
			{Key: "ok", Value: float64(1)},
			{Key: "minWireVersion", Value: int32(0)},
			{Key: "maxWireVersion", Value: int32(25)},
			{Key: "isWritablePrimary", Value: true},
			{Key: "setName", Value: "secret-replica-name"},
			{Key: "hosts", Value: bson.A{"secret-node.internal:27017"}},
		}, bson.D{
			{Key: "ok", Value: float64(1)},
			{Key: "databases", Value: bson.A{
				bson.D{{Key: "name", Value: secretName}},
				bson.D{{Key: "name", Value: "secret-billing-database"}},
			}},
		})
	})
	task := mongoTask("127.0.0.1", port)
	result := (Adapter{Pacer: immediateMongoPacer{}}).Run(context.Background(), task)
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB test server: %v", err)
	}
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 || len(result.Evidence) != 1 {
		t.Fatalf("anonymous MongoDB list result = %#v", result)
	}
	encoded, err := json.Marshal(struct {
		Evidence []report.Evidence `json:"evidence"`
		Findings []report.Finding  `json:"findings"`
	}{Evidence: result.Evidence, Findings: result.Findings})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{secretName, "secret-billing-database", "secret-replica-name", "secret-node.internal"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("MongoDB response data leaked into normalized output: %s", encoded)
		}
	}
	if !strings.Contains(result.Evidence[0].Content, `"database_count":2`) || !strings.Contains(result.Evidence[0].Content, `"anonymous_listing_status":"anonymous_listing_accepted"`) {
		t.Fatalf("count-only MongoDB evidence is incomplete: %#v", result.Evidence[0])
	}
	if !containsMongoRelation(result.Relations, report.RelationExposes) || len(result.Assets) != 1 || len(result.Assets[0].Services) != 1 {
		t.Fatalf("MongoDB host/service graph is incomplete: %#v", result)
	}
	if finding := result.Findings[0]; !strings.Contains(finding.Description, "2 database name(s)") || !strings.Contains(finding.Description, "did not read") || finding.EvidenceID == "" {
		t.Fatalf("MongoDB finding overstates or lacks evidence: %#v", finding)
	}
	if err := report.WriteJSON(io.Discard, report.Report{
		GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"127.0.0.1"}},
		Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations,
	}); err != nil {
		t.Fatalf("MongoDB result failed report validation: %v", err)
	}
}

func TestAdapterCategorizesAuthorizationDenialWithoutServerText(t *testing.T) {
	secret := "private server error details"
	port, serverDone := startPlainMongoServer(t, func(connection net.Conn) error {
		return serveMongoCommands(connection,
			bson.D{{Key: "ok", Value: float64(1)}, {Key: "minWireVersion", Value: int32(0)}, {Key: "maxWireVersion", Value: int32(25)}},
			bson.D{{Key: "ok", Value: float64(0)}, {Key: "code", Value: int32(13)}, {Key: "codeName", Value: "Unauthorized"}, {Key: "errmsg", Value: secret}},
		)
	})
	result := (Adapter{Pacer: immediateMongoPacer{}}).Run(context.Background(), mongoTask("127.0.0.1", port))
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB test server: %v", err)
	}
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 0 || len(result.Evidence) != 1 {
		t.Fatalf("MongoDB authorization-denied result = %#v", result)
	}
	if strings.Contains(result.Reason, secret) || strings.Contains(result.Evidence[0].Content, secret) || strings.Contains(result.Evidence[0].Content, "Unauthorized") {
		t.Fatalf("raw MongoDB server error leaked: %#v", result)
	}
	if !strings.Contains(result.Evidence[0].Content, string(listingAuthorizationDenied)) {
		t.Fatalf("categorical authorization denial missing: %#v", result.Evidence[0])
	}
}

func TestAdapterDoesNotRequestDatabaseListWhenHelloIsDenied(t *testing.T) {
	secret := "private hello error details"
	port, serverDone := startPlainMongoServer(t, func(connection net.Conn) error {
		requestID, command, err := readMongoRequest(connection)
		if err != nil {
			return err
		}
		if value := command.Lookup("hello"); value.Type != bson.TypeInt32 || value.Int32() != 1 {
			return errorsNew("first MongoDB request was not hello")
		}
		if err := writeMongoResponse(connection, 9001, requestID, bson.D{
			{Key: "ok", Value: float64(0)}, {Key: "code", Value: int32(18)},
			{Key: "errmsg", Value: secret},
		}); err != nil {
			return err
		}
		_ = connection.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		var extra [1]byte
		count, _ := connection.Read(extra[:])
		if count != 0 {
			return errorsNew("adapter sent listDatabases after hello was denied")
		}
		return nil
	})
	result := (Adapter{Pacer: immediateMongoPacer{}}).Run(context.Background(), mongoTask("127.0.0.1", port))
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB test server: %v", err)
	}
	if result.Status != report.ExecutionPartial || len(result.Findings) != 0 || len(result.Evidence) != 1 {
		t.Fatalf("denied MongoDB hello result = %#v", result)
	}
	if !strings.Contains(result.Evidence[0].Content, `"hello_status":"authentication_required"`) || !strings.Contains(result.Evidence[0].Content, `"anonymous_listing_status":"not_attempted"`) {
		t.Fatalf("MongoDB hello denial categories missing: %#v", result.Evidence[0])
	}
	if strings.Contains(result.Evidence[0].Content, secret) || strings.Contains(result.Reason, secret) {
		t.Fatalf("MongoDB hello error leaked: %#v", result)
	}
}

func TestAdapterNegotiatesTLSBeforeSendingMongoDBCommands(t *testing.T) {
	certificateServer := httptest.NewTLSServer(http.NotFoundHandler())
	certificate := certificateServer.TLS.Certificates[0]
	certificateServer.Close()
	port, serverDone := startTLSMongoServer(t, certificate, func(connection net.Conn) error {
		return serveMongoCommands(connection,
			bson.D{{Key: "ok", Value: float64(1)}, {Key: "minWireVersion", Value: int32(0)}, {Key: "maxWireVersion", Value: int32(25)}},
			bson.D{{Key: "ok", Value: float64(1)}, {Key: "databases", Value: bson.A{}}},
		)
	})
	result := (Adapter{Pacer: immediateMongoPacer{}}).Run(context.Background(), mongoTask("127.0.0.1", port))
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB TLS test server: %v", err)
	}
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 0 || !strings.Contains(result.Evidence[0].Content, `"tls_status":"negotiated"`) || !strings.Contains(result.Evidence[0].Content, `"tls_version":"TLS 1.2"`) && !strings.Contains(result.Evidence[0].Content, `"tls_version":"TLS 1.3"`) {
		t.Fatalf("MongoDB TLS negotiation result = %#v", result)
	}
}

func TestAdapterFallsBackAfterBoundedTLSHandshakeTimeout(t *testing.T) {
	port, serverDone := startMongoSlowTLSPlainServer(t)
	task := mongoTask("127.0.0.1", port)
	task.Timeout = 5 * time.Second
	result := (Adapter{Pacer: immediateMongoPacer{}}).Run(context.Background(), task)
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB fallback test server: %v", err)
	}
	if result.Status != report.ExecutionCompleted || len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Content, `"tls_status":"not_negotiated"`) {
		t.Fatalf("MongoDB TLS-timeout plaintext fallback result = %#v", result)
	}
}

func TestAdapterConnectionRetriesRespectModuleAndSchedulerRateGates(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	connectionTimes := make(chan time.Time, 4)
	serverDone := make(chan error, 1)
	go func() {
		defer listener.Close()
		var handlers sync.WaitGroup
		errorsFound := make(chan error, 4)
		for index := 0; index < 4; index++ {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				serverDone <- acceptErr
				return
			}
			connectionTimes <- time.Now()
			handlers.Add(1)
			go func(connection net.Conn) {
				defer handlers.Done()
				defer connection.Close()
				var first [1]byte
				if _, readErr := io.ReadFull(connection, first[:]); readErr != nil {
					errorsFound <- readErr
					return
				}
				if first[0] == 0x16 { // TLS record: close to force the adapter's bounded fallback path.
					return
				}
				plain := &mongoFirstByteConn{Conn: connection, first: first[0], pending: true}
				err := serveMongoCommands(plain,
					bson.D{{Key: "ok", Value: float64(1)}, {Key: "minWireVersion", Value: int32(0)}, {Key: "maxWireVersion", Value: int32(25)}},
					bson.D{{Key: "ok", Value: float64(1)}, {Key: "databases", Value: bson.A{}}},
				)
				if err != nil {
					errorsFound <- err
				}
			}(connection)
		}
		handlers.Wait()
		close(errorsFound)
		for serverErr := range errorsFound {
			if serverErr != nil {
				serverDone <- serverErr
				return
			}
		}
		serverDone <- nil
	}()

	first := schedulerMongoTask("first.db.example.test", port)
	second := schedulerMongoTask("second.db.example.test", port)
	result := (scanner.Scheduler{}).Run(context.Background(), scanner.Plan{
		MaxConcurrency: 2,
		MaxRate:        10,
		Tasks:          []scanner.Task{first, second},
	}, map[string]scanner.Adapter{"mongodb-capability": Adapter{
		Resolver: fixedMongoResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
	}}, scanner.SchedulerLimits{Concurrency: 2, Rate: 10}, nil)
	if len(result.Tasks) != 2 || result.Tasks[0].Status != report.ExecutionCompleted || result.Tasks[1].Status != report.ExecutionCompleted {
		t.Fatalf("scheduled MongoDB tasks = %#v, want both checks completed", result.Tasks)
	}
	if serverErr := <-serverDone; serverErr != nil {
		t.Fatalf("MongoDB test server: %v", serverErr)
	}
	var times []time.Time
	for index := 0; index < 4; index++ {
		times = append(times, <-connectionTimes)
	}
	for index := 1; index < len(times); index++ {
		if gap := times[index].Sub(times[index-1]); gap < 850*time.Millisecond {
			t.Fatalf("MongoDB connections were only %s apart; scheduler rate=1 should pace every connection attempt", gap)
		}
	}
}

func TestAdapterUsesOPMSGWhenServerMinimumWireVersionIsNewerThanSix(t *testing.T) {
	port, serverDone := startPlainMongoServer(t, func(connection net.Conn) error {
		return serveMongoCommands(connection,
			bson.D{{Key: "ok", Value: float64(1)}, {Key: "minWireVersion", Value: int32(8)}, {Key: "maxWireVersion", Value: int32(25)}},
			bson.D{{Key: "ok", Value: float64(1)}, {Key: "databases", Value: bson.A{}}},
		)
	})
	result := (Adapter{Pacer: immediateMongoPacer{}}).Run(context.Background(), mongoTask("127.0.0.1", port))
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB test server: %v", err)
	}
	if result.Status != report.ExecutionCompleted || len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Content, `"max_wire_version":25`) {
		t.Fatalf("MongoDB newer wire-version result = %#v", result)
	}
}

func TestAdapterSkipsDatabaseListWhenHelloReportsPreOPMSGWireVersion(t *testing.T) {
	port, serverDone := startPlainMongoServer(t, func(connection net.Conn) error {
		requestID, command, err := readMongoRequest(connection)
		if err != nil {
			return err
		}
		if value := command.Lookup("hello"); value.Type != bson.TypeInt32 || value.Int32() != 1 {
			return errorsNew("first MongoDB request was not hello")
		}
		if err := writeMongoResponse(connection, 9001, requestID, bson.D{
			{Key: "ok", Value: float64(1)}, {Key: "minWireVersion", Value: int32(0)}, {Key: "maxWireVersion", Value: int32(5)},
		}); err != nil {
			return err
		}
		_ = connection.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		var extra [1]byte
		count, _ := connection.Read(extra[:])
		if count != 0 {
			return errorsNew("adapter sent listDatabases to a server without OP_MSG support")
		}
		return nil
	})
	result := (Adapter{Pacer: immediateMongoPacer{}}).Run(context.Background(), mongoTask("127.0.0.1", port))
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB test server: %v", err)
	}
	if result.Status != report.ExecutionPartial || len(result.Findings) != 0 || len(result.Evidence) != 1 {
		t.Fatalf("pre-OP_MSG MongoDB result = %#v", result)
	}
	if !strings.Contains(result.Evidence[0].Content, `"anonymous_listing_status":"unsupported_protocol"`) {
		t.Fatalf("MongoDB unsupported protocol category missing: %#v", result.Evidence[0])
	}
}

func TestAdapterDeniesOutOfScopeTargetBeforeConnecting(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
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
	task := mongoTask("127.0.0.1", port)
	task.AuthorizedScope.Targets.IPs = []string{"127.0.0.2"}
	result := (Adapter{}).Run(context.Background(), task)
	_ = listener.Close()
	<-serverDone
	select {
	case <-accepted:
		t.Fatal("MongoDB adapter connected to an out-of-scope endpoint")
	default:
	}
	if result.Status != report.ExecutionDeniedScope {
		t.Fatalf("out-of-scope MongoDB result = %#v, want denied_scope", result)
	}
}

func TestAdapterDoesNotConnectToOutOfScopeDNSAnswer(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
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
	task := mongoTask("db.example.test", port)
	task.Target = target.Target{Kind: target.KindDomain, Host: "db.example.test", Port: port}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"db.example.test"}, IPs: []string{"127.0.0.2"}}
	result := (Adapter{Resolver: fixedMongoResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}).Run(context.Background(), task)
	_ = listener.Close()
	<-serverDone
	select {
	case <-accepted:
		t.Fatal("MongoDB adapter connected to an out-of-scope DNS answer")
	default:
	}
	if result.Status != report.ExecutionDeniedScope {
		t.Fatalf("out-of-scope DNS answer result = %#v, want denied_scope", result)
	}
}

func TestAdapterRequiresExplicitPort(t *testing.T) {
	task := mongoTask("127.0.0.1", 27017)
	task.Port = 0
	task.Target.Port = 0
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || !strings.Contains(result.Reason, "explicitly selected") {
		t.Fatalf("MongoDB adapter inferred a default port: %#v", result)
	}
}

func TestAdapterAppliesTaskTimeoutToDNSResolution(t *testing.T) {
	task := mongoTask("db.example.test", 27017)
	task.Target = target.Target{Kind: target.KindDomain, Host: "db.example.test", Port: 27017}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"db.example.test"}, IPs: []string{"127.0.0.1"}}
	task.Timeout = 50 * time.Millisecond
	parent, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	started := time.Now()
	result := (Adapter{Resolver: blockingMongoResolver{}}).Run(parent, task)
	if result.Status != report.ExecutionFailedTimeout {
		t.Fatalf("MongoDB DNS timeout status = %q, want failed_timeout: %#v", result.Status, result)
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("MongoDB DNS lookup exceeded the task timeout: %s", elapsed)
	}
}

func TestAdapterCancellationDuringHelloReadStopsConnection(t *testing.T) {
	requestSeen := make(chan struct{})
	port, serverDone := startPlainMongoServer(t, func(connection net.Conn) error {
		if _, _, err := readMongoRequest(connection); err != nil {
			return err
		}
		close(requestSeen)
		var one [1]byte
		_, err := connection.Read(one[:])
		if err != nil && !errorsIsClosed(err) {
			return err
		}
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	resultChannel := make(chan scanner.ModuleResult, 1)
	go func() {
		resultChannel <- (Adapter{Pacer: immediateMongoPacer{}}).Run(ctx, mongoTask("127.0.0.1", port))
	}()
	select {
	case <-requestSeen:
		cancel()
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("MongoDB adapter did not send hello before cancellation")
	}
	result := <-resultChannel
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB cancellation test server: %v", err)
	}
	if result.Status != report.ExecutionCancelled {
		t.Fatalf("cancelled MongoDB task result = %#v, want cancelled", result)
	}
}

func TestAdapterContinuesToAnotherAuthorizedAddressAfterConnectionFailure(t *testing.T) {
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
	serverDone := startPlainMongoServerOn(t, workingAddress.String(), port, func(connection net.Conn) error {
		return serveMongoCommands(connection,
			bson.D{{Key: "ok", Value: float64(1)}, {Key: "minWireVersion", Value: int32(0)}, {Key: "maxWireVersion", Value: int32(25)}},
			bson.D{{Key: "ok", Value: float64(1)}, {Key: "databases", Value: bson.A{}}},
		)
	})
	task := mongoTask("db.example.test", port)
	task.Target = target.Target{Kind: target.KindDomain, Host: "db.example.test", Port: port}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"db.example.test"}, IPs: []string{failedAddress.String(), workingAddress.String()}}
	task.AuthorizedScope.Policy.MaxHosts = 2
	task.MaxResolvedAddresses = 2
	adapter := Adapter{
		Resolver: fixedMongoResolver{addresses: []netip.Addr{workingAddress, failedAddress}},
		Pacer:    immediateMongoPacer{},
	}
	result := adapter.Run(context.Background(), task)
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB test server: %v", err)
	}
	if result.Status != report.ExecutionPartial || len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Content, workingAddress.String()) {
		t.Fatalf("MongoDB multi-address result = %#v, want partial result with the second authorized address collected", result)
	}
}

func TestAdapterReportsServerReadTimeout(t *testing.T) {
	port, serverDone := startPlainMongoServer(t, func(connection net.Conn) error {
		if _, _, err := readMongoRequest(connection); err != nil {
			return err
		}
		var one [1]byte
		_, err := connection.Read(one[:])
		if errorsIsClosed(err) {
			return nil
		}
		return err
	})
	task := mongoTask("127.0.0.1", port)
	task.Timeout = 100 * time.Millisecond
	result := (Adapter{Pacer: immediateMongoPacer{}}).Run(context.Background(), task)
	if err := <-serverDone; err != nil {
		t.Fatalf("MongoDB timeout test server: %v", err)
	}
	if result.Status != report.ExecutionFailedTimeout || !strings.Contains(result.Reason, "timed out") {
		t.Fatalf("MongoDB response timeout was not reported: %#v", result)
	}
}

func TestAddObservationBuildsDomainResolutionGraph(t *testing.T) {
	task := mongoTask("db.example.test", 27017)
	task.Target = target.Target{Kind: target.KindDomain, Host: "db.example.test", Port: 27017}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	addObservation(&result, task, observation{
		Address: "192.0.2.10", Port: 27017, TLSStatus: "not_negotiated",
		ListingStatus: listingAuthorizationDenied,
	})
	addObservation(&result, task, observation{
		Address: "192.0.2.10", Port: 27017, TLSStatus: "negotiated", TLSVersion: "TLS 1.3",
		ListingStatus: listingAccepted,
	})
	if !containsMongoRelation(result.Relations, report.RelationResolvesTo) {
		t.Fatalf("domain-to-IP relation missing: %#v", result.Relations)
	}
	var domainAsset *report.Asset
	for index := range result.Assets {
		if result.Assets[index].Type == "domain" {
			domainAsset = &result.Assets[index]
		}
	}
	if domainAsset == nil || len(domainAsset.EvidenceIDs) != 2 {
		t.Fatalf("repeated domain evidence was not merged: %#v", result.Assets)
	}
	var resolution *report.Relation
	for index := range result.Relations {
		if result.Relations[index].Type == report.RelationResolvesTo {
			resolution = &result.Relations[index]
		}
	}
	if resolution == nil || len(resolution.EvidenceIDs) != 2 {
		t.Fatalf("repeated resolution evidence was not merged: %#v", result.Relations)
	}
	if err := report.WriteJSON(io.Discard, report.Report{
		GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"db.example.test"}},
		Assets: result.Assets, Evidence: result.Evidence, Relations: result.Relations,
	}); err != nil {
		t.Fatalf("domain resolution graph failed report validation: %v", err)
	}
}

func mongoTask(host string, port int) scanner.Task {
	return scanner.Task{
		ID: "mongodb-capability", ModuleID: "mongodb-capability", Target: target.Target{Kind: target.KindAddress, Host: host}, Port: port,
		Action: scope.ActionActive, Method: "MONGODB_CAPABILITY", Category: "mongodb", Rate: 1000, Concurrency: 1,
		HostsRequested: 1, Timeout: 2 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "MongoDB loopback protocol test", Authorized: true},
			Targets:    scope.Targets{IPs: []string{host}},
			Policy: scope.Policy{
				ActiveScanning: true, MaxRate: 1000, MaxConcurrency: 1, MaxHosts: 1,
				AllowedPorts: []int{port}, AllowedMethods: []string{"MONGODB_CAPABILITY"}, AllowedCategories: []string{"mongodb"},
			},
		},
	}
}

func schedulerMongoTask(host string, port int) scanner.Task {
	task := mongoTask(host, port)
	task.ID = host
	task.Target = target.Target{Kind: target.KindDomain, Host: host, Port: port}
	task.Rate = 1
	task.Concurrency = 2
	task.Timeout = 7 * time.Second
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{host}, IPs: []string{"127.0.0.1"}}
	task.AuthorizedScope.Policy.MaxRate = 10
	task.AuthorizedScope.Policy.MaxConcurrency = 2
	task.AuthorizedScope.Policy.MaxHosts = 2
	return task
}

func startPlainMongoServer(t *testing.T, handler func(net.Conn) error) (int, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener.Addr().(*net.TCPAddr).Port, servePlainMongoListener(listener, handler)
}

func startPlainMongoServerOn(t *testing.T, address string, port int, handler func(net.Conn) error) <-chan error {
	t.Helper()
	listener, err := net.Listen("tcp4", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	return servePlainMongoListener(listener, handler)
}

func servePlainMongoListener(listener net.Listener, handler func(net.Conn) error) <-chan error {
	done := make(chan error, 1)
	go func() {
		defer listener.Close()
		first, acceptErr := listener.Accept()
		if acceptErr != nil {
			done <- acceptErr
			return
		}
		_ = first.Close() // Reject the adapter's one TLS ClientHello on this plaintext test endpoint.
		second, acceptErr := listener.Accept()
		if acceptErr != nil {
			done <- acceptErr
			return
		}
		defer second.Close()
		_ = second.SetDeadline(time.Now().Add(3 * time.Second))
		done <- handler(second)
	}()
	return done
}

func startTLSMongoServer(t *testing.T, certificate tls.Certificate, handler func(net.Conn) error) (int, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	done := make(chan error, 1)
	go func() {
		defer listener.Close()
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			done <- acceptErr
			return
		}
		defer connection.Close()
		secure := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
		if handshakeErr := secure.Handshake(); handshakeErr != nil {
			done <- handshakeErr
			return
		}
		_ = secure.SetDeadline(time.Now().Add(3 * time.Second))
		done <- handler(secure)
	}()
	return port, done
}

func startMongoSlowTLSPlainServer(t *testing.T) (int, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(7 * time.Second))
	done := make(chan error, 1)
	go func() {
		defer listener.Close()
		tlsAttempt, acceptErr := listener.Accept()
		if acceptErr != nil {
			done <- acceptErr
			return
		}
		_ = tlsAttempt.SetDeadline(time.Now().Add(6 * time.Second))
		buffer := make([]byte, 1024)
		for {
			if _, readErr := tlsAttempt.Read(buffer); readErr != nil {
				break
			}
		}
		_ = tlsAttempt.Close()
		plain, acceptErr := listener.Accept()
		if acceptErr != nil {
			done <- acceptErr
			return
		}
		defer plain.Close()
		_ = plain.SetDeadline(time.Now().Add(3 * time.Second))
		done <- serveMongoCommands(plain,
			bson.D{{Key: "ok", Value: float64(1)}, {Key: "minWireVersion", Value: int32(0)}, {Key: "maxWireVersion", Value: int32(25)}},
			bson.D{{Key: "ok", Value: float64(1)}, {Key: "databases", Value: bson.A{}}},
		)
	}()
	return port, done
}

func serveMongoCommands(connection net.Conn, hello, listing bson.D) error {
	helloID, helloDocument, err := readMongoRequest(connection)
	if err != nil {
		return err
	}
	if value := helloDocument.Lookup("hello"); value.Type != bson.TypeInt32 || value.Int32() != 1 {
		return errorsNew("first MongoDB command was not hello")
	}
	if value := helloDocument.Lookup("$db"); value.Type != bson.TypeString || value.StringValue() != "admin" {
		return errorsNew("MongoDB hello command was not sent to admin")
	}
	if err := writeMongoResponse(connection, 9001, helloID, hello); err != nil {
		return err
	}
	listID, listDocument, err := readMongoRequest(connection)
	if err != nil {
		return err
	}
	if value := listDocument.Lookup("listDatabases"); value.Type != bson.TypeInt32 || value.Int32() != 1 {
		return errorsNew("second MongoDB command was not listDatabases")
	}
	for _, field := range []string{"nameOnly", "authorizedDatabases"} {
		value := listDocument.Lookup(field)
		if value.Type != bson.TypeBoolean || !value.Boolean() {
			return errorsNew("MongoDB listDatabases request omitted required safe flags")
		}
	}
	if err := writeMongoResponse(connection, 9002, listID, listing); err != nil {
		return err
	}
	_ = connection.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	var extra [1]byte
	count, readErr := connection.Read(extra[:])
	if count > 0 {
		return errorsNew("adapter sent an extra MongoDB command after listDatabases")
	}
	if readErr == nil {
		return errorsNew("unexpected empty MongoDB read result")
	}
	return nil
}

func readMongoRequest(connection net.Conn) (int32, bson.Raw, error) {
	var lengthBytes [4]byte
	if _, err := io.ReadFull(connection, lengthBytes[:]); err != nil {
		return 0, nil, err
	}
	length := int32(binary.LittleEndian.Uint32(lengthBytes[:]))
	if length < 21 || length > maxMongoMessageBytes {
		return 0, nil, errorsNew("invalid MongoDB request length")
	}
	frame := make([]byte, int(length)-4)
	if _, err := io.ReadFull(connection, frame); err != nil {
		return 0, nil, err
	}
	if int32(binary.LittleEndian.Uint32(frame[8:12])) != opMsgOpcode || frame[16] != 0 {
		return 0, nil, errorsNew("invalid MongoDB request OP_MSG framing")
	}
	document := bson.Raw(frame[17:])
	if err := document.Validate(); err != nil {
		return 0, nil, err
	}
	return int32(binary.LittleEndian.Uint32(frame[:4])), document, nil
}

func writeMongoResponse(connection net.Conn, requestID, responseTo int32, document bson.D) error {
	encoded, err := bson.Marshal(document)
	if err != nil {
		return err
	}
	return writeMongoMessage(connection, responseFrame(requestID, responseTo, opMsgOpcode, encoded))
}

func containsMongoRelation(relations []report.Relation, relationType report.RelationType) bool {
	for _, relation := range relations {
		if relation.Type == relationType {
			return true
		}
	}
	return false
}

type immediateMongoPacer struct{}

func (immediateMongoPacer) Wait(context.Context) error { return nil }

type fixedMongoResolver struct{ addresses []netip.Addr }

func (resolver fixedMongoResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return append([]netip.Addr(nil), resolver.addresses...), nil
}

type blockingMongoResolver struct{}

func (blockingMongoResolver) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func errorsIsClosed(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF)
}

func errorsNew(message string) error { return errors.New(message) }

type mongoFirstByteConn struct {
	net.Conn
	first   byte
	pending bool
}

func (connection *mongoFirstByteConn) Read(buffer []byte) (int, error) {
	if connection.pending && len(buffer) > 0 {
		buffer[0] = connection.first
		connection.pending = false
		return 1, nil
	}
	return connection.Conn.Read(buffer)
}
