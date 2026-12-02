package audit

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"penta/internal/report"
	"penta/internal/requestgate"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	defaultCatalogTimeout = 5 * time.Second
	maxCatalogResultBytes = 1 << 20
	catalogCleanupTimeout = time.Second
)

type PostgresCredentials struct {
	User     string
	Database string
	Password string
}

type PostgresCatalogQuery struct {
	ID  string
	SQL string
}

type PostgresCatalogQueryStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type PostgresCatalogResult struct {
	Target               string                        `json:"target"`
	Address              string                        `json:"address"`
	Port                 int                           `json:"port"`
	Version              string                        `json:"server_version,omitempty"`
	Sections             map[string]json.RawMessage    `json:"sections,omitempty"`
	Queries              []PostgresCatalogQueryStatus  `json:"query_statuses,omitempty"`
	RoleMembershipChains []PostgresRoleMembershipChain `json:"role_membership_chains,omitempty"`
}

type PostgresRoleMembershipChain struct {
	Member string   `json:"member"`
	Roles  []string `json:"roles"`
}

type PostgresCatalogReader interface {
	CollectReadOnly(context.Context, string, string, int, PostgresCredentials, []PostgresCatalogQuery, time.Duration) (map[string]json.RawMessage, []PostgresCatalogQueryStatus, error)
}

type PostgresCatalogAuditor struct {
	Reader  PostgresCatalogReader
	Timeout time.Duration
}

func (auditor PostgresCatalogAuditor) Audit(ctx context.Context, endpoint target.Target, address netip.Addr, port int, authorized scope.Scope, credentials PostgresCredentials) (PostgresCatalogResult, error) {
	if !endpoint.Networkable() || !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
		return PostgresCatalogResult{}, fmt.Errorf("PostgreSQL catalog audit requires one usable, resolved address")
	}
	if err := validatePostgresCredentials(credentials); err != nil {
		return PostgresCatalogResult{}, err
	}
	if port < 1 || port > 65535 {
		return PostgresCatalogResult{}, fmt.Errorf("PostgreSQL catalog audit port is invalid")
	}
	for _, host := range []string{endpoint.Host, address.Unmap().String()} {
		if err := authorized.Authorize(scope.Request{
			Host: host, Port: port, Action: scope.ActionAuthenticated, Category: "postgresql",
			Method: "PG_AUTH_READONLY", Rate: 1, Concurrency: 1, HostsRequested: 1,
		}); err != nil {
			return PostgresCatalogResult{}, fmt.Errorf("authorize PostgreSQL authenticated read-only audit: %w", err)
		}
	}
	reader := auditor.Reader
	if reader == nil {
		reader = PGXPostgresCatalogReader{}
	}
	timeout := auditor.Timeout
	if timeout <= 0 || timeout > 30*time.Second {
		timeout = defaultCatalogTimeout
	}
	queryCtx, cancel := context.WithTimeout(ctx, timeout*10)
	defer cancel()
	sections, statuses, err := reader.CollectReadOnly(queryCtx, endpoint.Host, address.Unmap().String(), port, credentials, postgresCatalogQueries(), timeout)
	if err != nil {
		return PostgresCatalogResult{}, err
	}
	result := PostgresCatalogResult{
		Target: endpoint.Host, Address: address.Unmap().String(), Port: port,
		Sections: sections, Queries: statuses,
	}
	result.RoleMembershipChains = postgresRoleMembershipChains(sections)
	if raw, ok := sections["version"]; ok {
		_ = json.Unmarshal(raw, &result.Version)
	}
	return result, nil
}

func validatePostgresCredentials(credentials PostgresCredentials) error {
	if !validPostgresStartupValue(credentials.User) || !validPostgresStartupValue(credentials.Database) || credentials.Password == "" || len(credentials.Password) > 4096 || strings.ContainsRune(credentials.Password, 0) {
		return fmt.Errorf("PostgreSQL authenticated audit requires valid explicit PGUSER, PGDATABASE, and a non-empty password")
	}
	return nil
}

func postgresCatalogQueries() []PostgresCatalogQuery {
	return []PostgresCatalogQuery{
		{ID: "version", SQL: `SELECT pg_catalog.to_json(pg_catalog.current_setting('server_version'))`},
		{ID: "roles", SQL: `SELECT COALESCE(pg_catalog.json_agg(pg_catalog.json_build_object('name', rolname, 'superuser', rolsuper, 'inherit', rolinherit, 'create_role', rolcreaterole, 'create_db', rolcreatedb, 'replication', rolreplication, 'bypass_rls', rolbypassrls, 'valid_until', rolvaliduntil, 'is_current', rolname = current_user) ORDER BY rolname), '[]'::json) FROM pg_catalog.pg_roles`},
		{ID: "memberships", SQL: `SELECT COALESCE(pg_catalog.json_agg(pg_catalog.json_build_object('member', pg_catalog.pg_get_userbyid(m.member), 'role', pg_catalog.pg_get_userbyid(m.roleid), 'admin_option', m.admin_option, 'auto_inherit', COALESCE((pg_catalog.to_jsonb(m)->>'inherit_option')::boolean, r.rolinherit)) ORDER BY m.roleid, m.member), '[]'::json) FROM pg_catalog.pg_auth_members m JOIN pg_catalog.pg_roles r ON r.rolname = pg_catalog.pg_get_userbyid(m.member)`},
		{ID: "settings", SQL: `SELECT COALESCE(pg_catalog.json_agg(pg_catalog.json_build_object('name', name, 'setting', setting) ORDER BY name), '[]'::json) FROM pg_catalog.pg_settings WHERE name IN ('listen_addresses', 'port', 'ssl', 'ssl_min_protocol_version', 'ssl_ciphers', 'password_encryption', 'log_connections', 'log_disconnections', 'log_statement')`},
		{ID: "hba_rules", SQL: `SELECT COALESCE(pg_catalog.json_agg(pg_catalog.json_build_object('rule_number', line_number, 'type', type, 'database', database, 'user', user_name, 'address', address, 'netmask', netmask, 'auth_method', auth_method, 'error', error) ORDER BY line_number), '[]'::json) FROM pg_catalog.pg_hba_file_rules`},
		{ID: "schema_privileges", SQL: `SELECT pg_catalog.json_build_object('public_create', EXISTS (SELECT 1 FROM pg_catalog.pg_namespace n CROSS JOIN LATERAL pg_catalog.aclexplode(COALESCE(n.nspacl, pg_catalog.acldefault('n', n.nspowner))) acl WHERE n.nspname = 'public' AND acl.grantee = 0 AND acl.privilege_type = 'CREATE'), 'public_default_grants', COALESCE((SELECT pg_catalog.json_agg(pg_catalog.json_build_object('object_type', d.defaclobjtype, 'schema', CASE WHEN d.defaclnamespace = 0 THEN 'global' ELSE ns.nspname END, 'privilege', acl.privilege_type) ORDER BY d.defaclobjtype, d.defaclnamespace, acl.privilege_type) FROM pg_catalog.pg_default_acl d LEFT JOIN pg_catalog.pg_namespace ns ON ns.oid = d.defaclnamespace CROSS JOIN LATERAL pg_catalog.aclexplode(d.defaclacl) acl WHERE acl.grantee = 0 AND (d.defaclnamespace = 0 OR ns.nspname = 'public')), '[]'::json))`},
		{ID: "database_privileges", SQL: `SELECT COALESCE(pg_catalog.json_agg(pg_catalog.json_build_object('database', d.datname, 'public_connect', EXISTS (SELECT 1 FROM pg_catalog.aclexplode(COALESCE(d.datacl, pg_catalog.acldefault('d', d.datdba))) acl WHERE acl.grantee = 0 AND acl.privilege_type = 'CONNECT')) ORDER BY d.datname), '[]'::json) FROM pg_catalog.pg_database d`},
		{ID: "extensions", SQL: `SELECT COALESCE(pg_catalog.json_agg(pg_catalog.json_build_object('name', e.extname, 'version', e.extversion, 'schema', n.nspname) ORDER BY e.extname), '[]'::json) FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace`},
		{ID: "sensitive_functions", SQL: `SELECT COALESCE(pg_catalog.json_agg(pg_catalog.json_build_object('name', p.proname, 'schema', n.nspname, 'language', l.lanname, 'security_definer', p.prosecdef, 'current_user_can_execute', pg_catalog.has_function_privilege(current_user, p.oid, 'EXECUTE')) ORDER BY n.nspname, p.proname), '[]'::json) FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace JOIN pg_catalog.pg_language l ON l.oid = p.prolang WHERE p.proname IN ('dblink_connect', 'dblink_exec', 'lo_import', 'lo_export', 'pg_read_file', 'pg_read_binary_file', 'pg_ls_dir', 'pg_stat_file') OR l.lanname IN ('plpython3u', 'plperlu', 'pltclu')`},
	}
}

// PostgresCatalogQueryIDs returns a copy of the fixed read-only catalog query
// identifiers accepted by the PostgreSQL catalog reader.
func PostgresCatalogQueryIDs() []string {
	queries := postgresCatalogQueries()
	ids := make([]string, 0, len(queries))
	for _, query := range queries {
		ids = append(ids, query.ID)
	}
	sort.Strings(ids)
	return ids
}

func validatePostgresCatalogQueries(queries []PostgresCatalogQuery) error {
	allowed := make(map[string]string)
	for _, query := range postgresCatalogQueries() {
		allowed[query.ID] = query.SQL
	}
	if len(queries) == 0 || len(queries) > len(allowed) {
		return fmt.Errorf("PostgreSQL catalog query set is not allowlisted")
	}
	seen := make(map[string]struct{}, len(queries))
	for _, query := range queries {
		expected, ok := allowed[query.ID]
		if !ok || query.SQL != expected {
			return fmt.Errorf("PostgreSQL catalog query set is not allowlisted")
		}
		if _, exists := seen[query.ID]; exists {
			return fmt.Errorf("PostgreSQL catalog query set is not allowlisted")
		}
		seen[query.ID] = struct{}{}
	}
	return nil
}

type PGXPostgresCatalogReader struct{}

func (PGXPostgresCatalogReader) CollectReadOnly(ctx context.Context, serverName, address string, port int, credentials PostgresCredentials, queries []PostgresCatalogQuery, timeout time.Duration) (map[string]json.RawMessage, []PostgresCatalogQueryStatus, error) {
	if err := validatePostgresCatalogQueries(queries); err != nil {
		return nil, nil, err
	}
	if _, err := requestgate.Wait(ctx); err != nil {
		return nil, nil, err
	}
	config, err := postgresPGXConfig(serverName, address, port, credentials, timeout)
	if err != nil {
		return nil, nil, err
	}
	connection, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, nil, sanitizedCatalogConnectionError(ctx, err)
	}
	defer func() { _ = closePostgresCatalogConnection(connection.Close) }()
	sections := make(map[string]json.RawMessage, len(queries))
	statuses := make([]PostgresCatalogQueryStatus, 0, len(queries))
	for _, query := range queries {
		if err := ctx.Err(); err != nil {
			return sections, statuses, err
		}
		if _, err := requestgate.Wait(ctx); err != nil {
			return sections, statuses, err
		}
		status := PostgresCatalogQueryStatus{ID: query.ID, Status: "failed"}
		transaction, beginErr := connection.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if beginErr != nil {
			status.Reason = "read-only catalog transaction could not be started"
			statuses = append(statuses, status)
			continue
		}
		queryCtx, cancel := context.WithTimeout(ctx, timeout)
		_, setErr := transaction.Exec(queryCtx, `SET LOCAL statement_timeout = '5000ms'`)
		var raw []byte
		var queryErr error
		if setErr == nil {
			queryErr = transaction.QueryRow(queryCtx, query.SQL).Scan(&raw)
		} else {
			queryErr = setErr
		}
		cancel()
		if queryErr != nil || len(raw) == 0 || len(raw) > maxCatalogResultBytes || !json.Valid(raw) {
			_ = rollbackPostgresCatalogTransaction(ctx, timeout, transaction.Rollback)
			status.Reason = catalogQueryFailureReason(queryErr, raw)
			statuses = append(statuses, status)
			continue
		}
		commitCtx, commitCancel := context.WithTimeout(ctx, timeout)
		commitErr := transaction.Commit(commitCtx)
		commitCancel()
		if commitErr != nil {
			status.Reason = "read-only catalog transaction did not commit cleanly"
			statuses = append(statuses, status)
			continue
		}
		sections[query.ID] = json.RawMessage(security.Redact(string(raw)))
		status.Status = "completed"
		statuses = append(statuses, status)
	}
	return sections, statuses, nil
}

func rollbackPostgresCatalogTransaction(parent context.Context, timeout time.Duration, rollback func(context.Context) error) error {
	if parent == nil {
		parent = context.Background()
	}
	if timeout <= 0 {
		timeout = defaultCatalogTimeout
	}
	if timeout > catalogCleanupTimeout {
		timeout = catalogCleanupTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return rollback(ctx)
}

func closePostgresCatalogConnection(closeConnection func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), catalogCleanupTimeout)
	defer cancel()
	return closeConnection(ctx)
}

func postgresPGXConfig(serverName, address string, port int, credentials PostgresCredentials, timeout time.Duration) (*pgx.ConnConfig, error) {
	parsedAddress, addressErr := netip.ParseAddr(address)
	if addressErr != nil || !parsedAddress.IsValid() || serverName == "" || port < 1 || port > 65535 {
		return nil, fmt.Errorf("initialize PostgreSQL client configuration")
	}
	if err := validatePostgresCredentials(credentials); err != nil {
		return nil, err
	}
	config, err := pgx.ParseConfig("")
	if err != nil {
		return nil, fmt.Errorf("initialize PostgreSQL client configuration")
	}
	config.Host = address
	config.Port = uint16(port)
	config.Database = credentials.Database
	config.User = credentials.User
	config.Password = credentials.Password
	config.TLSConfig = &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
	config.ConnectTimeout = timeout
	config.MaxProtocolMessageBodyLen = maxCatalogResultBytes
	config.RuntimeParams = map[string]string{
		"application_name":              "penta-read-only-audit",
		"default_transaction_read_only": "on",
		"search_path":                   "pg_catalog, information_schema",
	}
	config.Fallbacks = nil
	config.SSLCertMode = "disable"
	config.SSLNegotiation = "postgres"
	config.ChannelBinding = "prefer"
	config.MinProtocolVersion = "3.0"
	config.MaxProtocolVersion = "3.0"
	config.RequireAuth = "password,md5,scram-sha-256,oauth,none"
	return config, nil
}

func sanitizedCatalogConnectionError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("PostgreSQL authenticated catalog audit was cancelled")
	}
	var timeoutError interface{ Timeout() bool }
	if errors.As(err, &timeoutError) && timeoutError.Timeout() {
		return fmt.Errorf("PostgreSQL authenticated catalog connection timed out")
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "certificate") || strings.Contains(lower, "tls") || strings.Contains(lower, "x509") {
		return fmt.Errorf("PostgreSQL authenticated catalog TLS validation failed")
	}
	if strings.Contains(lower, "authentication") || strings.Contains(lower, "password") || strings.Contains(lower, "no pg_hba") {
		return fmt.Errorf("PostgreSQL authenticated catalog authentication was rejected")
	}
	return fmt.Errorf("PostgreSQL authenticated catalog connection failed")
}

func catalogQueryFailureReason(err error, raw []byte) string {
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "permission denied") || strings.Contains(lower, "must be superuser") {
			return "role lacks permission to read this PostgreSQL catalog view"
		}
		if strings.Contains(lower, "canceling statement") || strings.Contains(lower, "timeout") {
			return "catalog query exceeded the statement timeout"
		}
		return "catalog query failed; server details were redacted"
	}
	if len(raw) == 0 {
		return "catalog query returned no JSON result"
	}
	return "catalog query returned an invalid or oversized JSON result"
}

func postgresCatalogFindingID(address, section, slug string) string {
	return "postgres-" + section + "-" + strings.NewReplacer(" ", "-", "/", "-", ":", "-").Replace(strings.ToLower(slug)) + "-" + postgresIDSuffix(address)
}

func postgresIDSuffix(values ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return hex.EncodeToString(hash[:6])
}

func postgresAddressPrefixIsGlobal(address, netmask string) bool {
	if address == "0.0.0.0" && netmask == "0.0.0.0" {
		return true
	}
	if address == "::" && (netmask == "::" || netmask == "0:0:0:0:0:0:0:0") {
		return true
	}
	return false
}

func postgresRoleMembershipChains(sections map[string]json.RawMessage) []PostgresRoleMembershipChain {
	var memberships []struct {
		Member      string `json:"member"`
		Role        string `json:"role"`
		AutoInherit bool   `json:"auto_inherit"`
	}
	if json.Unmarshal(sections["memberships"], &memberships) != nil {
		return nil
	}
	grantedRoles := make(map[string][]string)
	for _, membership := range memberships {
		if membership.Member == "" || membership.Role == "" || !membership.AutoInherit {
			continue
		}
		grantedRoles[membership.Member] = append(grantedRoles[membership.Member], membership.Role)
	}
	for member := range grantedRoles {
		sort.Strings(grantedRoles[member])
	}
	chains := make([]PostgresRoleMembershipChain, 0)
	seen := make(map[string]struct{})
	var walk func(member, current string, path []string, visited map[string]struct{})
	walk = func(member, current string, path []string, visited map[string]struct{}) {
		if len(chains) >= 2048 {
			return
		}
		for _, granted := range grantedRoles[current] {
			if _, cycle := visited[granted]; cycle {
				continue
			}
			next := append(append([]string(nil), path...), granted)
			key := member + "\x00" + strings.Join(next, "\x00")
			if _, duplicate := seen[key]; !duplicate {
				seen[key] = struct{}{}
				chains = append(chains, PostgresRoleMembershipChain{Member: member, Roles: next})
			}
			if len(next) < 32 {
				visitedNext := make(map[string]struct{}, len(visited)+1)
				for role := range visited {
					visitedNext[role] = struct{}{}
				}
				visitedNext[granted] = struct{}{}
				walk(member, granted, next, visitedNext)
			}
		}
	}
	for member := range grantedRoles {
		walk(member, member, []string{member}, map[string]struct{}{member: {}})
	}
	sort.Slice(chains, func(i, j int) bool {
		if chains[i].Member != chains[j].Member {
			return chains[i].Member < chains[j].Member
		}
		return strings.Join(chains[i].Roles, "\x00") < strings.Join(chains[j].Roles, "\x00")
	})
	return chains
}

func postgresCatalogFindings(result PostgresCatalogResult, evidenceBySection map[string]string, serviceID string) []report.Finding {
	findings := make([]report.Finding, 0)
	seenIDs := make(map[string]struct{})
	add := func(section, id, title, description, severity, remediation string) {
		evidenceID := evidenceBySection[section]
		if evidenceID == "" {
			return
		}
		findingID := postgresCatalogFindingID(result.Address, section, id)
		if _, exists := seenIDs[findingID]; exists {
			return
		}
		seenIDs[findingID] = struct{}{}
		findings = append(findings, report.Finding{
			ID: findingID, Title: title, Description: description,
			Rationale: description, Category: "postgresql_configuration", Severity: severity,
			Asset: serviceID, Service: serviceID, EvidenceID: evidenceID, SourceTool: "PENTA PostgreSQL catalog audit", Confidence: 0.95,
			Remediation: remediation,
		})
	}
	if raw, ok := result.Sections["settings"]; ok {
		var settings []struct {
			Name    string `json:"name"`
			Setting string `json:"setting"`
		}
		if json.Unmarshal(raw, &settings) == nil {
			for _, setting := range settings {
				switch setting.Name {
				case "listen_addresses":
					if setting.Setting == "*" || strings.Contains(setting.Setting, "0.0.0.0") || strings.Contains(setting.Setting, "::") {
						add("settings", "listen-all-interfaces", "PostgreSQL listens on all interfaces", "The configured listen_addresses value includes a wildcard or unspecified address. Network exposure also depends on firewall and routing controls.", "informational", "Bind PostgreSQL only to required interfaces and restrict network access with firewall policy.")
					}
				case "ssl":
					if strings.EqualFold(setting.Setting, "off") || setting.Setting == "0" {
						add("settings", "ssl-disabled", "PostgreSQL TLS is disabled", "The server setting reports ssl=off, so PostgreSQL transport encryption is not available for this instance.", "medium", "Enable TLS with a valid server certificate and require encrypted client connections where appropriate.")
					}
				case "ssl_min_protocol_version":
					if setting.Setting == "TLSv1" || setting.Setting == "TLSv1.1" || setting.Setting == "1.0" || setting.Setting == "1.1" {
						add("settings", "legacy-tls-minimum", "PostgreSQL permits a legacy TLS minimum", "The configured minimum TLS version is older than TLS 1.2.", "medium", "Set ssl_min_protocol_version to TLSv1.2 or newer after validating client compatibility.")
					}
				case "ssl_ciphers":
					if postgresCipherSettingHasWeakSuites(setting.Setting) {
						add("settings", "weak-cipher-config", "PostgreSQL configuration includes legacy TLS cipher classes", "The ssl_ciphers setting includes a legacy or weak cipher class.", "medium", "Configure ssl_ciphers to allow modern AEAD suites only, then validate client compatibility.")
					}
				case "password_encryption":
					if strings.EqualFold(setting.Setting, "md5") {
						add("settings", "md5-password-encryption", "PostgreSQL uses MD5 password verifiers for new passwords", "password_encryption=md5 stores weaker MD5-based verifiers for passwords changed under this setting.", "medium", "Use scram-sha-256 and rotate credentials according to the database change process.")
					}
				case "log_connections", "log_disconnections":
					if strings.EqualFold(setting.Setting, "off") || setting.Setting == "0" {
						add("settings", setting.Name+"-disabled", "PostgreSQL connection "+strings.TrimPrefix(setting.Name, "log_")+" logging is disabled", "The setting "+setting.Name+" is disabled, reducing the available connection audit trail.", "low", "Enable the connection audit setting when operational logging policy requires it.")
					}
				case "log_statement":
					if strings.EqualFold(setting.Setting, "all") {
						add("settings", "statement-logging-all", "PostgreSQL logs every statement", "log_statement=all can place sensitive query values in database logs and increases log volume.", "low", "Use a narrower statement logging policy and protect database logs as sensitive data.")
					}
				}
			}
		}
	}
	if raw, ok := result.Sections["hba_rules"]; ok {
		var rules []struct {
			RuleNumber int    `json:"rule_number"`
			Type       string `json:"type"`
			Address    string `json:"address"`
			Netmask    string `json:"netmask"`
			AuthMethod string `json:"auth_method"`
			Error      string `json:"error"`
		}
		if json.Unmarshal(raw, &rules) == nil {
			for _, rule := range rules {
				if rule.Error != "" {
					add("hba_rules", fmt.Sprintf("parse-error-%d", rule.RuleNumber), "PostgreSQL client authentication rule has a parse error", "pg_hba_file_rules reports an error for rule "+strconv.Itoa(rule.RuleNumber)+". The rule could not be evaluated by this audit.", "medium", "Correct the reported pg_hba.conf rule and reload PostgreSQL after the reviewed configuration change.")
				}
				if postgresAddressPrefixIsGlobal(rule.Address, rule.Netmask) {
					switch strings.ToLower(rule.AuthMethod) {
					case "trust":
						add("hba_rules", fmt.Sprintf("wide-trust-%d", rule.RuleNumber), "PostgreSQL trusts connections from every IPv4 or IPv6 address", "A pg_hba rule matches a global address range and uses trust authentication, which can allow connections without a password when other rule fields match.", "high", "Replace the global trust rule with narrowly scoped client networks and a password or certificate authentication method.")
					case "password", "cleartextpassword":
						add("hba_rules", fmt.Sprintf("wide-cleartext-%d", rule.RuleNumber), "PostgreSQL permits cleartext password authentication from a global range", "A pg_hba rule matches every address and uses password authentication; clients must use verified TLS to protect the password in transit.", "high", "Limit the client network and prefer SCRAM-SHA-256 over password authentication.")
					case "md5":
						add("hba_rules", fmt.Sprintf("wide-md5-%d", rule.RuleNumber), "PostgreSQL permits MD5 authentication from a global range", "A pg_hba rule matches every address and uses legacy MD5 challenge-response authentication.", "medium", "Limit the client network and migrate roles to SCRAM-SHA-256.")
					}
				}
			}
		}
	}
	if raw, ok := result.Sections["schema_privileges"]; ok {
		var privileges struct {
			PublicCreate        bool `json:"public_create"`
			PublicDefaultGrants []struct {
				ObjectType string `json:"object_type"`
				Schema     string `json:"schema"`
				Privilege  string `json:"privilege"`
			} `json:"public_default_grants"`
		}
		if json.Unmarshal(raw, &privileges) == nil {
			if privileges.PublicCreate {
				add("schema_privileges", "public-create", "PUBLIC can create objects in the public schema", "Current schema privileges grant CREATE on public to every database role, increasing the risk of object shadowing and unsafe name resolution.", "medium", "Revoke unnecessary CREATE privileges from PUBLIC and review schema ownership and search_path usage.")
			}
			if len(privileges.PublicDefaultGrants) > 0 {
				add("schema_privileges", "public-default-grants", "PUBLIC receives explicit default privileges on future objects", "PostgreSQL has explicit default ACL entries that grant one or more privileges to PUBLIC globally or in the public schema. Their impact depends on the object type and granted privilege; review each entry.", "low", "Remove default grants to PUBLIC that are not required and grant only the specific privileges to intended roles.")
			}
		}
	}
	if raw, ok := result.Sections["roles"]; ok {
		var roles []struct {
			Name        string `json:"name"`
			Superuser   bool   `json:"superuser"`
			CreateRole  bool   `json:"create_role"`
			CreateDB    bool   `json:"create_db"`
			Replication bool   `json:"replication"`
			BypassRLS   bool   `json:"bypass_rls"`
			IsCurrent   bool   `json:"is_current"`
		}
		if json.Unmarshal(raw, &roles) == nil {
			for _, role := range roles {
				if role.IsCurrent && (role.Superuser || role.CreateRole || role.CreateDB || role.Replication || role.BypassRLS) {
					add("roles", "audit-role-privileges", "PostgreSQL audit role has elevated privileges", "The authenticated audit role has one or more elevated role attributes; catalog review can be performed with a least-privileged role instead.", "medium", "Use a dedicated read-only audit role with only the catalog visibility required by this assessment.")
					break
				}
			}
		}
	}
	if raw, ok := result.Sections["extensions"]; ok {
		var extensions []struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &extensions) == nil {
			for _, extension := range extensions {
				if extension.Name == "dblink" || extension.Name == "postgres_fdw" || extension.Name == "file_fdw" {
					add("extensions", "sensitive-"+extension.Name, "PostgreSQL has a cross-database or file access extension installed", "The "+extension.Name+" extension is installed. Its presence is inventory evidence and may expand the database server's data-access surface.", "informational", "Keep only required extensions installed and restrict their execution privileges.")
				}
			}
		}
	}
	if raw, ok := result.Sections["sensitive_functions"]; ok {
		var functions []struct {
			Name                  string `json:"name"`
			Language              string `json:"language"`
			CurrentUserCanExecute bool   `json:"current_user_can_execute"`
		}
		if json.Unmarshal(raw, &functions) == nil {
			for _, function := range functions {
				if !function.CurrentUserCanExecute {
					continue
				}
				switch function.Language {
				case "plpython3u", "plperlu", "pltclu":
					add("sensitive_functions", "untrusted-language-"+function.Language, "Audit role can execute a function in an untrusted procedural language", "The current role has EXECUTE on at least one function implemented in the untrusted "+function.Language+" language, which can access server resources under the PostgreSQL process account.", "high", "Remove unnecessary EXECUTE grants and restrict untrusted procedural languages to trusted administrators.")
				default:
					add("sensitive_functions", "execute-"+function.Name, "Audit role can execute a sensitive server-side function", "The current role can execute the server-side function "+function.Name+", which can access files, large objects, or external database connections depending on function behavior.", "medium", "Review EXECUTE grants and revoke access to server-side functions that are not required by the role.")
				}
			}
		}
	}
	return findings
}

// PostgresCatalogFindings converts read-only catalog observations into
// evidence-backed findings for module adapters.
func PostgresCatalogFindings(result PostgresCatalogResult, evidenceBySection map[string]string, serviceID string) []report.Finding {
	return postgresCatalogFindings(result, evidenceBySection, serviceID)
}

func postgresCipherSettingHasWeakSuites(value string) bool {
	active := make(map[string]bool)
	permanentlyExcluded := make(map[string]bool)
	weakClasses := []string{"3DES", "RC4", "EXPORT", "LOW", "MEDIUM", "MD5", "NULL", "DES"}
	for _, token := range strings.Split(strings.ToUpper(value), ":") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		exclusion := byte(0)
		if token[0] == '!' || token[0] == '-' || token[0] == '+' {
			exclusion = token[0]
			token = token[1:]
		}
		for _, weak := range weakClasses {
			if !strings.Contains(token, weak) {
				continue
			}
			if exclusion == '!' {
				delete(active, weak)
				permanentlyExcluded[weak] = true
			} else if exclusion == '-' {
				delete(active, weak)
			} else if !permanentlyExcluded[weak] {
				active[weak] = true
			}
		}
	}
	return len(active) > 0
}

func postgresTargetPort(endpoint target.Target, port int) string {
	if endpoint.Port > 0 {
		return strconv.Itoa(endpoint.Port)
	}
	return strconv.Itoa(port)
}

var _ = netip.Addr{}
