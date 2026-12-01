package postgres

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"penta/internal/audit"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestCapabilityAdapterRejectsOutOfScopeTargetAndPortBeforeProbe(t *testing.T) {
	for _, test := range []struct {
		name string
		task scanner.Task
	}{
		{name: "host", task: postgresTask(t, "postgres-capability", "outside.example.test", 5432)},
		{name: "port", task: postgresTask(t, "postgres-capability", "db.example.test", 5433)},
	} {
		t.Run(test.name, func(t *testing.T) {
			probe := &recordingProbe{}
			test.task.AuthorizedScope = postgresScope()
			result := (CapabilityAdapter{Probe: probe}).Run(context.Background(), test.task)
			if result.Status != report.ExecutionDeniedScope || probe.calls != 0 {
				t.Fatalf("result/calls = %#v/%d; want denied scope before probe", result, probe.calls)
			}
		})
	}
}

func TestCapabilityAdapterBuildsGraphAndUsesPasswordlessIdentity(t *testing.T) {
	task := postgresTask(t, "postgres-capability", "db.example.test", 5432)
	task.AuthorizedScope = postgresScope()
	task.MaxResolvedAddresses = 2
	probe := &recordingProbe{observations: []audit.PostgresObservation{{
		Target: "db.example.test", Address: "192.0.2.10", Port: 5432, Capability: "supported", Status: "complete",
		TLS:              &audit.PostgresTLSMetadata{Status: "complete", Version: "TLS 1.2", CipherSuite: "TLS_AES_128_GCM_SHA256", ServerName: "db.example.test", CertificateValid: true, DNSNames: []string{"db.example.test"}},
		TLSVersionChecks: []audit.PostgresTLSVersionCheck{{Version: "TLS 1.0", Status: "supported"}},
	}}}
	var startupObservation audit.PostgresObservation
	if err := json.Unmarshal([]byte(`{"target":"db.example.test","address":"192.0.2.10","port":5432,"startup_probe":{"status":"complete","authentication_method":"MD5"}}`), &startupObservation); err != nil {
		t.Fatal(err)
	}
	probe.observations[0].Startup = startupObservation.Startup
	result := (CapabilityAdapter{Probe: probe, StartupUser: "audit_reader", StartupDatabase: "inventory", Now: fixedPostgresTime}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || probe.calls != 1 {
		t.Fatalf("Run() = %#v; probe calls=%d", result, probe.calls)
	}
	if probe.startupUser != "audit_reader" || probe.startupDatabase != "inventory" {
		t.Fatalf("probe startup identity = %q/%q", probe.startupUser, probe.startupDatabase)
	}
	if probe.maxResolvedAddresses != 2 {
		t.Fatalf("probe max resolved addresses = %d, want 2", probe.maxResolvedAddresses)
	}
	if len(result.Evidence) != 1 || len(result.Findings) == 0 || len(result.Assets) < 2 {
		t.Fatalf("result omitted protocol evidence, findings, or graph assets: %#v", result)
	}
	if !containsRelation(result.Relations, report.RelationExposes) || !containsRelation(result.Relations, report.RelationResolvesTo) || !containsRelation(result.Relations, report.RelationTerminatesTLS) {
		t.Fatalf("result relations = %#v", result.Relations)
	}
	for _, finding := range result.Findings {
		if finding.EvidenceID != result.Evidence[0].ID || finding.SourceTool == "" || finding.Rationale == "" {
			t.Errorf("finding lacks evidence or provenance: %#v", finding)
		}
	}
	assertPostgresResultReport(t, task, result)
}

func TestCapabilityAdapterSurfacesProbeTargetLimitationsAsPartial(t *testing.T) {
	task := postgresTask(t, "postgres-capability", "db.example.test", 5432)
	task.AuthorizedScope = postgresScope()
	probe := &recordingProbe{observations: []audit.PostgresObservation{{
		Target: "db.example.test", Address: "192.0.2.10", Port: 5432, Status: "complete",
		Limitations: []string{"scope max_hosts limited PostgreSQL checks to one of two addresses"},
	}}}
	result := (CapabilityAdapter{Probe: probe}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "max_hosts") {
		t.Fatalf("capability status/reason = %s/%q; want explicit partial scope-budget reason", result.Status, result.Reason)
	}
}

func TestCapabilityAdapterMarksOmittedOutOfScopeObservationPartial(t *testing.T) {
	task := postgresTask(t, "postgres-capability", "db.example.test", 5432)
	task.AuthorizedScope = postgresScope()
	probe := &recordingProbe{observations: []audit.PostgresObservation{
		{Target: "db.example.test", Address: "192.0.2.10", Port: 5432, Status: "complete", Capability: "unsupported"},
		{Target: "db.example.test", Address: "198.51.100.20", Port: 5432, Status: "complete", Capability: "supported"},
	}}
	result := (CapabilityAdapter{Probe: probe}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "scope validation") || len(result.Evidence) != 1 {
		t.Fatalf("capability result = %#v; want only scoped evidence and explicit partial reason", result)
	}
}

func TestInventoryAdapterSkipsWithoutCredentialsBeforeResolution(t *testing.T) {
	resolver := &recordingResolver{answers: []net.IPAddr{{IP: net.ParseIP("192.0.2.10")}}}
	auditor := &recordingAuditor{}
	task := postgresTask(t, "postgres-inventory", "db.example.test", 5432)
	task.AuthorizedScope = postgresScope()
	result := (InventoryAdapter{Resolver: resolver, Auditor: auditor}).Run(context.Background(), task)
	if result.Status != report.ExecutionSkippedConfiguration || resolver.calls != 0 || auditor.calls != 0 || result.Reason == "" {
		t.Fatalf("result/resolver/auditor = %#v/%d/%d", result, resolver.calls, auditor.calls)
	}
}

func TestInventoryAdapterRejectsOutOfScopeHostAndPortBeforeAudit(t *testing.T) {
	for _, test := range []struct {
		name string
		task scanner.Task
	}{
		{name: "host", task: postgresTask(t, "postgres-inventory", "outside.example.test", 5432)},
		{name: "port", task: postgresTask(t, "postgres-inventory", "db.example.test", 5433)},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver := &recordingResolver{answers: []net.IPAddr{{IP: net.ParseIP("192.0.2.10")}}}
			auditor := &recordingAuditor{}
			test.task.AuthorizedScope = postgresScope()
			result := (InventoryAdapter{Resolver: resolver, Auditor: auditor, Credentials: postgresCredentials()}).Run(context.Background(), test.task)
			if result.Status != report.ExecutionDeniedScope || auditor.calls != 0 {
				t.Fatalf("result/auditor calls = %#v/%d; want denied before audit", result, auditor.calls)
			}
		})
	}
}

func TestInventoryAdapterFiltersOutOfScopeResolvedAddress(t *testing.T) {
	resolver := &recordingResolver{answers: []net.IPAddr{
		{IP: net.ParseIP("192.0.2.10")},
		{IP: net.ParseIP("198.51.100.20")},
	}}
	auditor := &recordingAuditor{result: completeFixtureCatalog("db.example.test", "192.0.2.10", 5432)}
	task := postgresTask(t, "postgres-inventory", "db.example.test", 5432)
	task.AuthorizedScope = postgresScope()
	result := (InventoryAdapter{Resolver: resolver, Auditor: auditor, Credentials: postgresCredentials(), Now: fixedPostgresTime}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || auditor.calls != 1 || auditor.addresses[0] != "192.0.2.10" {
		t.Fatalf("result/auditor = %#v/%#v", result, auditor)
	}
	if !strings.Contains(result.Reason, "198.51.100.20") || !strings.Contains(result.Reason, "out-of-scope") {
		t.Fatalf("excluded address reason = %q", result.Reason)
	}
	assertPostgresResultReport(t, task, result)
}

func TestInventoryAdapterDeniesWhenAllResolvedAddressesAreOutOfScope(t *testing.T) {
	resolver := &recordingResolver{answers: []net.IPAddr{{IP: net.ParseIP("198.51.100.20")}}}
	auditor := &recordingAuditor{}
	task := postgresTask(t, "postgres-inventory", "db.example.test", 5432)
	task.AuthorizedScope = postgresScope()
	result := (InventoryAdapter{Resolver: resolver, Auditor: auditor, Credentials: postgresCredentials()}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || auditor.calls != 0 || result.Reason == "" {
		t.Fatalf("result/auditor = %#v/%d; want scope denial without an authenticated call", result, auditor.calls)
	}
}

func TestInventoryAdapterEnforcesScopeHostBudgetAfterResolution(t *testing.T) {
	resolver := &recordingResolver{answers: []net.IPAddr{
		{IP: net.ParseIP("192.0.2.10")},
		{IP: net.ParseIP("192.0.2.11")},
	}}
	auditor := &recordingAuditor{result: completeFixtureCatalog("db.example.test", "192.0.2.10", 5432)}
	task := postgresTask(t, "postgres-inventory", "db.example.test", 5432)
	task.AuthorizedScope = postgresScope()
	task.AuthorizedScope.Targets.IPs = append(task.AuthorizedScope.Targets.IPs, "192.0.2.11")
	task.AuthorizedScope.Policy.MaxHosts = 1
	result := (InventoryAdapter{Resolver: resolver, Auditor: auditor, Credentials: postgresCredentials(), Now: fixedPostgresTime}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || auditor.calls != 1 || !strings.Contains(result.Reason, "192.0.2.11") {
		t.Fatalf("result/auditor = %#v/%#v; want one authorized address within max_hosts", result, auditor)
	}
}

func TestInventoryAdapterUsesAllowlistedReaderAndRedactsPartialResults(t *testing.T) {
	reader := &recordingReader{
		sections: map[string]json.RawMessage{
			"version":  json.RawMessage(`"16.2"`),
			"settings": json.RawMessage(`[{"name":"ssl","setting":"off","password":"hunter2"}]`),
		},
		statuses: []audit.PostgresCatalogQueryStatus{
			{ID: "version", Status: "completed"},
			{ID: "settings", Status: "completed"},
			{ID: "roles", Status: "failed", Reason: "password=hunter2"},
		},
	}
	task := postgresTask(t, "postgres-inventory", "db.example.test", 5432)
	task.AuthorizedScope = postgresScope()
	adapter := InventoryAdapter{
		Resolver:    staticResolver{answers: []net.IPAddr{{IP: net.ParseIP("192.0.2.10")}}},
		Auditor:     audit.PostgresCatalogAuditor{Reader: reader, Timeout: time.Second},
		Credentials: postgresCredentials(), Now: fixedPostgresTime,
	}
	result := adapter.Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "roles") {
		t.Fatalf("partial catalog outcome = %#v", result)
	}
	if len(reader.queries) == 0 || len(reader.queries) > 10 {
		t.Fatalf("reader received %d queries", len(reader.queries))
	}
	for _, query := range reader.queries {
		if !strings.Contains(strings.ToLower(query.SQL), "pg_catalog") || strings.Contains(strings.ToUpper(query.SQL), "INSERT ") || strings.Contains(strings.ToUpper(query.SQL), "UPDATE ") || strings.Contains(strings.ToUpper(query.SQL), "DELETE ") {
			t.Errorf("query is outside the fixed read-only catalog set: %#v", query)
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "hunter2") {
		t.Fatalf("partial result leaks secret-shaped data: %s", encoded)
	}
	if !containsRelation(result.Relations, report.RelationExposes) || len(result.Evidence) < 3 {
		t.Fatalf("partial result lost graph/evidence: %#v", result)
	}
	assertPostgresResultReport(t, task, result)
}

func TestProtocolProbeDoesNotSendPasswordInStartupMessage(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		for attempt := 0; attempt < 2; attempt++ {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				serverErr <- acceptErr
				return
			}
			request := make([]byte, 8)
			if _, readErr := io.ReadFull(connection, request); readErr != nil {
				_ = connection.Close()
				serverErr <- readErr
				return
			}
			if _, writeErr := connection.Write([]byte{'N'}); writeErr != nil {
				_ = connection.Close()
				serverErr <- writeErr
				return
			}
			if attempt == 1 {
				var header [4]byte
				if _, readErr := io.ReadFull(connection, header[:]); readErr != nil {
					_ = connection.Close()
					serverErr <- readErr
					return
				}
				length := binary.BigEndian.Uint32(header[:])
				startup := make([]byte, length-4)
				if _, readErr := io.ReadFull(connection, startup); readErr != nil {
					_ = connection.Close()
					serverErr <- readErr
					return
				}
				if strings.Contains(string(startup), "fixture-secret") {
					_ = connection.Close()
					serverErr <- context.Canceled
					return
				}
				payload := append([]byte{0, 0, 0, 10}, []byte("SCRAM-SHA-256\x00\x00")...)
				frame := []byte{'R', 0, 0, 0, byte(len(payload) + 4)}
				frame = append(frame, payload...)
				if _, writeErr := connection.Write(frame); writeErr != nil {
					_ = connection.Close()
					serverErr <- writeErr
					return
				}
			}
			_ = connection.Close()
		}
		serverErr <- nil
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	task := postgresTask(t, "postgres-capability", "127.0.0.1", port)
	task.AuthorizedScope = postgresScopeWithIPPort(port)
	probe := audit.PostgresProbe{Pacer: immediatePacer{}}
	result := (CapabilityAdapter{Probe: ProtocolProbe{Probe: probe}, StartupUser: "audit_reader", StartupDatabase: "inventory"}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Run() status/reason = %s/%s", result.Status, result.Reason)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

type recordingProbe struct {
	calls                int
	startupUser          string
	startupDatabase      string
	maxResolvedAddresses int
	observations         []audit.PostgresObservation
}

func (probe *recordingProbe) Check(_ context.Context, _ target.Target, _ scope.Scope, user, database string, maxResolvedAddresses int) ([]audit.PostgresObservation, error) {
	probe.calls++
	probe.startupUser, probe.startupDatabase = user, database
	probe.maxResolvedAddresses = maxResolvedAddresses
	return probe.observations, nil
}

type recordingResolver struct {
	calls   int
	answers []net.IPAddr
}

func (resolver *recordingResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	resolver.calls++
	return resolver.answers, nil
}

type staticResolver struct{ answers []net.IPAddr }

func (resolver staticResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return resolver.answers, nil
}

type recordingAuditor struct {
	calls     int
	addresses []string
	result    audit.PostgresCatalogResult
}

func (auditor *recordingAuditor) Audit(_ context.Context, _ target.Target, address netip.Addr, _ int, _ scope.Scope, _ audit.PostgresCredentials) (audit.PostgresCatalogResult, error) {
	auditor.calls++
	auditor.addresses = append(auditor.addresses, address.String())
	return auditor.result, nil
}

type recordingReader struct {
	queries  []audit.PostgresCatalogQuery
	sections map[string]json.RawMessage
	statuses []audit.PostgresCatalogQueryStatus
}

func (reader *recordingReader) CollectReadOnly(_ context.Context, _, _ string, _ int, _ audit.PostgresCredentials, queries []audit.PostgresCatalogQuery, _ time.Duration) (map[string]json.RawMessage, []audit.PostgresCatalogQueryStatus, error) {
	reader.queries = append([]audit.PostgresCatalogQuery(nil), queries...)
	return reader.sections, reader.statuses, nil
}

type immediatePacer struct{}

func (immediatePacer) Wait(context.Context) error { return nil }

func postgresTask(t *testing.T, moduleID, rawTarget string, port int) scanner.Task {
	t.Helper()
	parsed, err := target.Parse(rawTarget)
	if err != nil || len(parsed) != 1 {
		t.Fatalf("target.Parse(%q) = %#v, %v", rawTarget, parsed, err)
	}
	action, method := scope.ActionActive, "PG_SSL_REQUEST"
	if moduleID == "postgres-inventory" {
		action, method = scope.ActionAuthenticated, "PG_AUTH_READONLY"
	}
	return scanner.Task{
		ID: "task-" + moduleID, ModuleID: moduleID, Target: parsed[0], Port: port,
		Action: action, Method: method, Category: "postgresql", Rate: 1, Concurrency: 1, HostsRequested: 1,
		Timeout: 60 * time.Second,
	}
}

func postgresScope() scope.Scope {
	return scope.Scope{
		Engagement: scope.Engagement{Name: "authorized fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"db.example.test"}, IPs: []string{"192.0.2.10"}},
		Policy: scope.Policy{
			Passive: true, ActiveScanning: true, AuthenticatedAudit: true,
			MaxRate: 1, MaxConcurrency: 1, MaxHosts: 4,
			AllowedPorts: []int{5432}, AllowedCategories: []string{"dns", "postgresql"},
			AllowedMethods: []string{"DNS_QUERY", "PG_SSL_REQUEST", "PG_GSSENC_REQUEST", "PG_TLS_NEGOTIATION", "PG_STARTUP_PROBE", "PG_AUTH_READONLY"},
		},
	}
}

func postgresScopeWithIPPort(port int) scope.Scope {
	result := postgresScope()
	result.Targets.Domains = nil
	result.Targets.IPs = []string{"127.0.0.1"}
	result.Policy.AllowedPorts = []int{port}
	return result
}

func postgresCredentials() *audit.PostgresCredentials {
	return &audit.PostgresCredentials{User: "audit_reader", Database: "inventory", Password: "fixture-secret"}
}

func completeFixtureCatalog(host, address string, port int) audit.PostgresCatalogResult {
	sections := make(map[string]json.RawMessage)
	statuses := make([]audit.PostgresCatalogQueryStatus, 0)
	for _, id := range audit.PostgresCatalogQueryIDs() {
		sections[id] = json.RawMessage(`[]`)
		if id == "version" {
			sections[id] = json.RawMessage(`"16.2"`)
		} else if id == "schema_privileges" {
			sections[id] = json.RawMessage(`{"public_create":false,"public_default_grants":[]}`)
		}
		statuses = append(statuses, audit.PostgresCatalogQueryStatus{ID: id, Status: "completed"})
	}
	return audit.PostgresCatalogResult{Target: host, Address: address, Port: port, Version: "16.2", Sections: sections, Queries: statuses}
}

func containsRelation(relations []report.Relation, relationType report.RelationType) bool {
	for _, relation := range relations {
		if relation.Type == relationType {
			return true
		}
	}
	return false
}

func fixedPostgresTime() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }

func assertPostgresResultReport(t *testing.T, task scanner.Task, result scanner.ModuleResult) {
	t.Helper()
	var output bytes.Buffer
	moduleExecution := report.ModuleExecution{ID: task.ID, ModuleID: task.ModuleID, Status: result.Status, Reason: result.Reason}
	if err := report.WriteJSON(&output, report.Report{
		ID: "postgres-fixture", Title: "PENTAGRA PostgreSQL fixture", GeneratedAt: fixedPostgresTime(),
		Scope: report.AuditScope{Targets: []string{task.Target.Host}}, Assets: result.Assets, Findings: result.Findings,
		Evidence: result.Evidence, Relations: result.Relations, ModuleExecutions: []report.ModuleExecution{moduleExecution},
	}); err != nil {
		t.Fatalf("normalized PostgreSQL module result is not valid report JSON: %v", err)
	}
}
