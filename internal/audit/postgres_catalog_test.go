package audit

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestPostgresCatalogQueriesAreSelectOnlyAndCatalogScoped(t *testing.T) {
	queries := postgresCatalogQueries()
	if len(queries) < 8 {
		t.Fatalf("catalog queries = %d, want roles, memberships, settings, HBA, ACLs, extensions, functions, and version", len(queries))
	}
	seen := make(map[string]bool)
	for _, query := range queries {
		if query.ID == "" || seen[query.ID] {
			t.Fatalf("catalog query ID is empty or duplicated: %#v", query)
		}
		seen[query.ID] = true
		normalized := strings.ToLower(strings.TrimSpace(query.SQL))
		if !strings.HasPrefix(normalized, "select ") || strings.Contains(normalized, ";") {
			t.Errorf("query %q is not a single SELECT: %s", query.ID, query.SQL)
		}
		for _, forbidden := range []string{" insert ", " update ", " delete ", " truncate ", " create ", " drop ", " alter ", " copy ", " call ", " do "} {
			if strings.Contains(" "+normalized+" ", forbidden) {
				t.Errorf("query %q contains a write or command keyword %q", query.ID, forbidden)
			}
		}
		if query.ID != "version" && !strings.Contains(normalized, "pg_catalog.") {
			t.Errorf("query %q does not explicitly use pg_catalog: %s", query.ID, query.SQL)
		}
		for _, forbidden := range []string{"public.", "information_schema.tables", "pg_stat_activity", "pg_class", "pg_attribute"} {
			if strings.Contains(normalized, forbidden) {
				t.Errorf("query %q includes a non-allowlisted relation %q", query.ID, forbidden)
			}
		}
	}
	queryByID := make(map[string]string, len(queries))
	for _, query := range queries {
		queryByID[query.ID] = strings.ToLower(query.SQL)
	}
	if !strings.Contains(queryByID["memberships"], "to_jsonb(m)->>'inherit_option'") || !strings.Contains(queryByID["memberships"], "r.rolinherit") {
		t.Errorf("membership query must support per-membership inheritance and older PostgreSQL versions: %s", queryByID["memberships"])
	}
	if !strings.Contains(queryByID["hba_rules"], "line_number") {
		t.Errorf("HBA query must use the cross-version line_number field: %s", queryByID["hba_rules"])
	}
	if strings.Contains(queryByID["schema_privileges"], "public_default_create") || !strings.Contains(queryByID["schema_privileges"], "public_default_grants") {
		t.Errorf("schema query must report schema CREATE and default object ACLs separately: %s", queryByID["schema_privileges"])
	}
}

func TestPostgresPGXConfigPinsAddressAndIgnoresAmbientConnectionSettings(t *testing.T) {
	for key, value := range map[string]string{
		"PGHOST": "198.51.100.20", "PGHOSTADDR": "198.51.100.21", "PGPORT": "6432",
		"PGDATABASE": "ambient_database", "PGUSER": "ambient_user", "PGPASSWORD": "ambient_password",
		"PGSSLMODE": "disable", "PGSSLCERT": "/outside/client.crt", "PGSSLKEY": "/outside/client.key",
	} {
		t.Setenv(key, value)
	}
	config, err := postgresPGXConfig("db.example.org", "192.0.2.10", 5432, PostgresCredentials{User: "audit", Database: "inventory", Password: "explicit-secret"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if config.Host != "192.0.2.10" || config.Port != 5432 || config.Database != "inventory" || config.User != "audit" || config.Password != "explicit-secret" || config.TLSConfig == nil || config.TLSConfig.ServerName != "db.example.org" || config.TLSConfig.MinVersion != tls.VersionTLS12 || len(config.Fallbacks) != 0 || config.SSLCertMode != "disable" || config.SSLNegotiation != "postgres" {
		t.Fatalf("PostgreSQL client config contains ambient or unscoped settings: %#v", config)
	}
	if os.Getenv("PGPASSWORD") != "ambient_password" {
		t.Fatal("test environment unexpectedly changed")
	}
}

func TestPGXPostgresCatalogReaderRejectsUnallowlistedSQLBeforeConnecting(t *testing.T) {
	_, _, err := (PGXPostgresCatalogReader{}).CollectReadOnly(
		context.Background(), "db.example.org", "192.0.2.10", 5432,
		PostgresCredentials{User: "audit", Database: "inventory", Password: "secret"},
		[]PostgresCatalogQuery{{ID: "roles", SQL: "SELECT * FROM public.customer_data"}}, time.Second,
	)
	if err == nil || !strings.Contains(err.Error(), "not allowlisted") {
		t.Fatalf("reader error = %v, want unallowlisted query rejection before connection", err)
	}
}

func TestPostgresCatalogAuditRequiresAuthenticatedScopeBeforeBackend(t *testing.T) {
	reader := &catalogReaderStub{}
	endpoint := target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}
	_, err := (PostgresCatalogAuditor{Reader: reader}).Audit(context.Background(), endpoint, netip.MustParseAddr("127.0.0.1"), 5432, postgresScope(5432), PostgresCredentials{User: "audit", Database: "inventory", Password: "secret"})
	if err == nil || reader.calls != 0 {
		t.Fatalf("Audit() error/calls = %v/%d, want scope denial before backend", err, reader.calls)
	}
}

func TestPostgresCatalogAuditNormalizesEvidenceBackedFindings(t *testing.T) {
	sections := map[string]json.RawMessage{
		"version":             []byte(`"16.2"`),
		"roles":               []byte(`[{"name":"audit","superuser":true,"is_current":true}]`),
		"memberships":         []byte(`[{"member":"audit","role":"readers","admin_option":false}]`),
		"settings":            []byte(`[{"name":"listen_addresses","setting":"*"},{"name":"ssl","setting":"off"},{"name":"password_encryption","setting":"md5"},{"name":"log_connections","setting":"off"},{"name":"ssl_ciphers","setting":"HIGH:MEDIUM:+3DES:!aNULL"}]`),
		"hba_rules":           []byte(`[{"rule_number":1,"type":"host","address":"0.0.0.0","netmask":"0.0.0.0","auth_method":"trust"}]`),
		"schema_privileges":   []byte(`{"public_create":true,"public_default_grants":[]}`),
		"database_privileges": []byte(`[{"database":"inventory","public_connect":true}]`),
		"extensions":          []byte(`[{"name":"dblink","version":"1.2","schema":"public"}]`),
		"sensitive_functions": []byte(`[{"name":"pg_read_file","schema":"pg_catalog","language":"internal","current_user_can_execute":true}]`),
	}
	reader := &catalogReaderStub{sections: sections}
	endpoint := target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}
	result, err := (PostgresCatalogAuditor{Reader: reader}).Audit(context.Background(), endpoint, netip.MustParseAddr("127.0.0.1"), 5432, postgresAuthScope(5432), PostgresCredentials{User: "audit", Database: "inventory", Password: "password=hunter2"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Version != "16.2" || len(reader.queries) != len(postgresCatalogQueries()) || len(result.Queries) != len(postgresCatalogQueries()) {
		t.Fatalf("catalog result/queries = %#v/%d", result, len(reader.queries))
	}
	evidence := map[string]string{}
	for _, query := range result.Queries {
		evidence[query.ID] = "evidence-" + query.ID
	}
	findings := postgresCatalogFindings(result, evidence, "postgres-service-fixture")
	if len(findings) < 4 {
		t.Fatalf("expected evidence-backed configuration findings, got %#v", findings)
	}
	for _, finding := range findings {
		if finding.EvidenceID == "" || finding.CVSS != nil || finding.CVE != "" || finding.Severity == "" {
			t.Errorf("finding lacks evidence or invents a score: %#v", finding)
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "hunter2") {
		t.Fatalf("catalog result contains password: %s", encoded)
	}
	for _, status := range result.Queries {
		if status.Status != "completed" {
			t.Errorf("catalog query status = %#v, want completed", status)
		}
	}
	evidenceRows := make([]report.Evidence, 0, len(result.Sections))
	for section := range result.Sections {
		evidenceRows = append(evidenceRows, report.Evidence{ID: evidence[section], Kind: "postgres_catalog_" + section})
	}
	var serializedReport strings.Builder
	if err := report.WriteJSON(&serializedReport, report.Report{
		Title: "PostgreSQL catalog fixture", Summary: "Read-only catalog results", GeneratedAt: time.Now().UTC(),
		Scope: report.AuditScope{Targets: []string{"127.0.0.1"}}, Evidence: evidenceRows, Findings: findings,
	}); err != nil {
		t.Fatalf("catalog findings do not satisfy the report schema: %v", err)
	}
}

func TestPostgresCatalogFindingIDsAreStableAndAddressScoped(t *testing.T) {
	result := PostgresCatalogResult{Address: "192.0.2.10", Sections: map[string]json.RawMessage{
		"settings": []byte(`[{"name":"ssl","setting":"off"}]`),
	}}
	first := postgresCatalogFindings(result, map[string]string{"settings": "settings-evidence"}, "postgres-service-fixture")
	second := postgresCatalogFindings(result, map[string]string{"settings": "settings-evidence"}, "postgres-service-fixture")
	if len(first) != 1 || len(second) != 1 || first[0].ID != second[0].ID {
		t.Fatalf("finding IDs are not stable: %#v / %#v", first, second)
	}
	result.Address = "192.0.2.11"
	third := postgresCatalogFindings(result, map[string]string{"settings": "settings-evidence"}, "postgres-service-other")
	if len(third) != 1 || third[0].ID == first[0].ID {
		t.Fatalf("different endpoints collided: %q == %q", first[0].ID, third[0].ID)
	}
}

func TestPostgresRunnerSerializesCatalogEvidenceAndRelations(t *testing.T) {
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
		_, writeErr := connection.Write([]byte{'N'})
		serverErr <- writeErr
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	reader := &catalogReaderStub{sections: map[string]json.RawMessage{
		"version":   []byte(`"16.2"`),
		"settings":  []byte(`[{"name":"ssl","setting":"off"}]`),
		"hba_rules": []byte(`[]`),
	}}
	runner := Runner{
		Postgres:            PostgresProbe{Pacer: immediatePacer{}},
		PostgresCredentials: &PostgresCredentials{User: "audit", Database: "inventory", Password: "test-secret"},
		PostgresCatalog:     PostgresCatalogAuditor{Reader: reader, Timeout: time.Second},
		Now:                 func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) },
	}
	endpoint := target.Target{Kind: target.KindAddress, Host: "127.0.0.1", Port: port}
	authorized := postgresScopeWithMethods(port, "PG_SSL_REQUEST", "PG_AUTH_READONLY")
	authorized.Policy.AuthenticatedAudit = true
	auditReport, err := runner.Run(context.Background(), "postgresql", endpoint, authorized, false)
	if err != nil {
		t.Fatalf("Runner.Run(): %v", err)
	}
	var output strings.Builder
	if err := report.WriteJSON(&output, auditReport); err != nil {
		t.Fatalf("report does not validate: %v", err)
	}
	if len(auditReport.Relations) == 0 || len(auditReport.Findings) == 0 || !strings.Contains(output.String(), `"type": "EXPOSES"`) || !strings.Contains(output.String(), "postgres_catalog_settings") {
		t.Fatalf("report omitted graph relation or catalog finding evidence: %s", output.String())
	}
	if strings.Contains(output.String(), "test-secret") {
		t.Fatalf("report contains the authenticated password: %s", output.String())
	}
	if err := <-serverErr; err != nil {
		t.Fatal(fmt.Errorf("loopback PostgreSQL server: %w", err))
	}
}

func TestPostgresGlobalHBARequiresAddressAndNetmaskPair(t *testing.T) {
	for _, test := range []struct {
		address string
		netmask string
		want    bool
	}{{"0.0.0.0", "0.0.0.0", true}, {"::", "::", true}, {"192.0.2.1", "255.255.255.0", false}, {"0.0.0.0", "255.255.255.0", false}} {
		if got := postgresAddressPrefixIsGlobal(test.address, test.netmask); got != test.want {
			t.Errorf("postgresAddressPrefixIsGlobal(%q, %q) = %v, want %v", test.address, test.netmask, got, test.want)
		}
	}
}

func TestPostgresCipherSettingIgnoresExplicitExclusions(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
	}{{"HIGH:MEDIUM:+3DES:!aNULL", true}, {"HIGH:!3DES:!RC4:!MD5:!NULL", false}, {"HIGH:RC4:!RC4", false}} {
		if got := postgresCipherSettingHasWeakSuites(test.value); got != test.want {
			t.Errorf("postgresCipherSettingHasWeakSuites(%q) = %v, want %v", test.value, got, test.want)
		}
	}
}

func TestPostgresRoleMembershipChainsFollowInheritanceAndStopCycles(t *testing.T) {
	sections := map[string]json.RawMessage{
		"roles":       []byte(`[{"name":"alice","inherit":true},{"name":"app_readers","inherit":true},{"name":"shared_readers","inherit":true},{"name":"no_inherit","inherit":false}]`),
		"memberships": []byte(`[{"member":"alice","role":"app_readers","auto_inherit":true},{"member":"app_readers","role":"shared_readers","auto_inherit":true},{"member":"shared_readers","role":"alice","auto_inherit":true},{"member":"no_inherit","role":"shared_readers","auto_inherit":false},{"member":"alice","role":"no_inherit","auto_inherit":false}]`),
	}
	chains := postgresRoleMembershipChains(sections)
	contains := func(member string, expected ...string) bool {
		for _, chain := range chains {
			if chain.Member == member && strings.Join(chain.Roles, ",") == strings.Join(expected, ",") {
				return true
			}
		}
		return false
	}
	if !contains("alice", "alice", "app_readers") || !contains("alice", "alice", "app_readers", "shared_readers") {
		t.Fatalf("transitive role inheritance chain missing: %#v", chains)
	}
	if contains("no_inherit", "no_inherit", "shared_readers") {
		t.Fatalf("non-inheriting role was given an effective membership chain: %#v", chains)
	}
	if contains("alice", "alice", "no_inherit") {
		t.Fatalf("membership with auto_inherit=false was treated as inherited: %#v", chains)
	}
	if len(chains) > 10 {
		t.Fatalf("cycle generated unbounded role chains: %#v", chains)
	}
}

func TestPostgresCatalogFindingsSeparateSchemaCreateFromDefaultACLs(t *testing.T) {
	result := PostgresCatalogResult{Address: "192.0.2.10", Sections: map[string]json.RawMessage{
		"schema_privileges": []byte(`{"public_create":false,"public_default_grants":[{"object_type":"r","schema":"public","privilege":"SELECT"},{"object_type":"f","schema":"global","privilege":"EXECUTE"}]}`),
	}}
	findings := postgresCatalogFindings(result, map[string]string{"schema_privileges": "schema-evidence"}, "postgres-service")
	if len(findings) != 1 {
		t.Fatalf("expected a separate evidence-backed default ACL finding, got %#v", findings)
	}
	if findings[0].ID == "" || findings[0].EvidenceID != "schema-evidence" || !strings.Contains(findings[0].Description, "default") {
		t.Fatalf("default ACL finding is not accurately explained/evidenced: %#v", findings[0])
	}
	if strings.Contains(findings[0].Title, "public schema") {
		t.Fatalf("default object ACL was mislabeled as CREATE on public schema: %#v", findings[0])
	}
}

func postgresAuthScope(port int) scope.Scope {
	result := postgresScope(port)
	result.Policy.AuthenticatedAudit = true
	result.Policy.AllowedMethods = []string{"PG_AUTH_READONLY"}
	return result
}

type catalogReaderStub struct {
	calls    int
	queries  []PostgresCatalogQuery
	sections map[string]json.RawMessage
}

func (reader *catalogReaderStub) CollectReadOnly(_ context.Context, _, _ string, _ int, _ PostgresCredentials, queries []PostgresCatalogQuery, timeout time.Duration) (map[string]json.RawMessage, []PostgresCatalogQueryStatus, error) {
	reader.calls++
	if timeout <= 0 {
		return nil, nil, context.DeadlineExceeded
	}
	reader.queries = append([]PostgresCatalogQuery(nil), queries...)
	sections := reader.sections
	if sections == nil {
		sections = map[string]json.RawMessage{"version": []byte(`"15.0"`)}
	}
	statuses := make([]PostgresCatalogQueryStatus, 0, len(queries))
	for _, query := range queries {
		if _, ok := sections[query.ID]; ok {
			statuses = append(statuses, PostgresCatalogQueryStatus{ID: query.ID, Status: "completed"})
		} else {
			statuses = append(statuses, PostgresCatalogQueryStatus{ID: query.ID, Status: "skipped", Reason: "fixture has no row"})
		}
	}
	return sections, statuses, nil
}

func TestPostgresCatalogRollbackAndCloseContextsAreBounded(t *testing.T) {
	rollbackStarted := time.Now()
	rollbackErr := rollbackPostgresCatalogTransaction(context.Background(), 50*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(rollbackErr, context.DeadlineExceeded) || time.Since(rollbackStarted) > 500*time.Millisecond {
		t.Fatalf("catalog rollback context was not bounded: err=%v elapsed=%s", rollbackErr, time.Since(rollbackStarted))
	}
	var closeDeadline time.Time
	closeErr := closePostgresCatalogConnection(func(ctx context.Context) error {
		deadline, exists := ctx.Deadline()
		if !exists {
			return errors.New("close context has no deadline")
		}
		closeDeadline = deadline
		return nil
	})
	if closeErr != nil || time.Until(closeDeadline) > time.Second || time.Until(closeDeadline) < 0 {
		t.Fatalf("catalog close deadline = %s err=%v, want a live deadline within one second", closeDeadline, closeErr)
	}
}
