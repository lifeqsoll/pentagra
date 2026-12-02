package mysql

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/netutil"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	moduleID       = "mysql-capability"
	category       = "mysql"
	method         = "MYSQL_CAPABILITY"
	maxProbeTime   = 5 * time.Second
	probeSource    = "PENTAGRA MySQL/MariaDB protocol audit"
	defaultAddress = 1
)

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Pacer interface {
	Wait(context.Context) error
}

type Adapter struct {
	Resolver Resolver
	Pacer    Pacer
}

type observation struct {
	Address       string      `json:"address"`
	Port          int         `json:"port"`
	Version       string      `json:"server_version,omitempty"`
	AuthPlugin    string      `json:"default_auth_plugin,omitempty"`
	TLSAdvertised bool        `json:"tls_advertised"`
	TLSNegotiated bool        `json:"tls_negotiated"`
	TLSVersion    string      `json:"tls_version,omitempty"`
	TLSCipher     string      `json:"tls_cipher,omitempty"`
	LoginStatus   loginStatus `json:"anonymous_login_status"`
}

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		status := probeContextFailureStatus(ctx, ctx, err)
		if status == report.ExecutionFailedTimeout {
			return scanner.ModuleResult{Status: status, Reason: "MySQL protocol checks exceeded the task deadline before execution"}
		}
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "MySQL protocol checks were cancelled before execution"}
	}
	if task.ModuleID != moduleID || task.Action != scope.ActionActive || task.Category != category || task.Method != method {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "MySQL capability checks require an explicitly authorized MySQL protocol action"}
	}
	port := task.Port
	if port == 0 {
		port = task.Target.EffectivePort()
	}
	if port < 1 || port > 65535 || (task.Target.Kind != target.KindAddress && task.Target.Kind != target.KindDomain) {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "MySQL audit requires an explicitly selected IP or domain and TCP port"}
	}
	if err := authorize(task, task.Target.Host, port, 1); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "MySQL target or port is outside the authorized scope"}
	}
	addresses, omitted, status, reason := adapter.authorizedAddresses(ctx, task, port)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	if len(addresses) == 0 {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "no resolved MySQL address is explicitly authorized"}
	}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	var failedStatus report.ExecutionStatus
	var failedReason string
	for index, address := range addresses {
		if err := ctx.Err(); err != nil {
			if probeContextFailureStatus(ctx, ctx, err) == report.ExecutionFailedTimeout {
				return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "MySQL audit exceeded the task deadline between authorized addresses"}
			}
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "MySQL audit was cancelled between authorized addresses"}
		}
		if index > 0 {
			if err := adapter.wait(ctx, task.Rate); err != nil {
				failureStatus := probeContextFailureStatus(ctx, ctx, err)
				if failureStatus == report.ExecutionCancelled {
					return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "MySQL address pacing was cancelled"}
				}
				return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "MySQL address pacing exceeded the task deadline"}
			}
		}
		if err := authorize(task, task.Target.Host, port, len(addresses)); err != nil || authorize(task, address.String(), port, len(addresses)) != nil {
			omitted++
			continue
		}
		observed, failureStatus, failureReason := adapter.probe(ctx, task, address, port)
		if observed.Address != "" {
			addObservation(&result, task, observed)
		}
		if failureStatus != "" {
			if failureStatus == report.ExecutionCancelled {
				return scanner.ModuleResult{Status: failureStatus, Reason: failureReason}
			}
			if failedStatus == "" {
				failedStatus = failureStatus
				failedReason = failureReason
			}
		}
	}
	if failedStatus != "" {
		if len(result.Evidence) == 0 {
			return scanner.ModuleResult{Status: failedStatus, Reason: failedReason}
		}
		markPartial(&result, failedReason)
	}
	if omitted > 0 {
		markPartial(&result, fmt.Sprintf("omitted %d resolved MySQL address(es) outside scope or beyond the address budget", omitted))
	}
	if len(result.Evidence) == 0 && result.Status == report.ExecutionCompleted {
		return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "MySQL protocol probe produced no normalized observations"}
	}
	return result
}

func (adapter Adapter) probe(ctx context.Context, task scanner.Task, address netip.Addr, port int) (observation, report.ExecutionStatus, string) {
	observed := observation{Address: address.String(), Port: port, LoginStatus: loginIndeterminate}
	probeCtx, cancel := context.WithTimeout(ctx, effectiveTimeout(task.Timeout))
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(probeCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
	if err != nil {
		failureStatus := probeContextFailureStatus(ctx, probeCtx, err)
		if failureStatus == report.ExecutionCancelled {
			return observation{}, report.ExecutionCancelled, "MySQL protocol connection was cancelled"
		}
		if failureStatus == report.ExecutionFailedTimeout {
			return observation{}, report.ExecutionFailedTimeout, "MySQL protocol connection timed out"
		}
		return observation{}, report.ExecutionFailedStart, "could not connect to the authorized MySQL endpoint"
	}
	stopClose := netutil.CloseOnContextDone(probeCtx, connection)
	defer stopClose()
	defer connection.Close()
	if deadline, ok := probeCtx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	}
	packet, sequence, err := readPacket(connection)
	if err != nil {
		failureStatus := probeContextFailureStatus(ctx, probeCtx, err)
		if failureStatus == report.ExecutionCancelled {
			return observation{}, report.ExecutionCancelled, "MySQL greeting read was cancelled"
		}
		if failureStatus == report.ExecutionFailedTimeout {
			return observation{}, report.ExecutionFailedTimeout, "MySQL server greeting timed out"
		}
		return observation{}, report.ExecutionFailedParse, "MySQL server returned a malformed or oversized greeting"
	}
	if sequence != 0 {
		return observation{}, report.ExecutionFailedParse, "MySQL greeting used an unexpected packet sequence"
	}
	server, err := parseGreeting(packet)
	if err != nil {
		return observation{}, report.ExecutionFailedParse, "MySQL server greeting could not be parsed safely"
	}
	observed.Version = server.Version
	observed.AuthPlugin = safeAuthPlugin(server.AuthPlugin)
	observed.TLSAdvertised = server.TLSAdvertised
	client := net.Conn(connection)
	responseSequence := byte(1)
	if server.TLSAdvertised {
		sslRequest, buildErr := buildSSLRequest(server.capabilities)
		if buildErr != nil {
			observed.LoginStatus = "tls_negotiation_failed"
			return observed, report.ExecutionPartial, "MySQL advertised TLS but the TLS request could not be built"
		}
		if err := writePacket(client, sslRequest, 1); err != nil {
			observed.LoginStatus = "tls_negotiation_failed"
			return observed, report.ExecutionPartial, "MySQL advertised TLS but the TLS request failed"
		}
		serverName := task.Target.Host
		if _, parseErr := netip.ParseAddr(serverName); parseErr == nil {
			serverName = ""
		}
		// Verification is intentionally delegated to the standalone TLS audit;
		// this handshake measures negotiated transport without sending secrets.
		tlsConnection := tls.Client(connection, &tls.Config{
			ServerName: serverName, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS13,
			InsecureSkipVerify: true, //nolint:gosec -- audit handshake only; no credentials are sent
		})
		if err := tlsConnection.HandshakeContext(probeCtx); err != nil {
			failureStatus := probeContextFailureStatus(ctx, probeCtx, err)
			if failureStatus == report.ExecutionCancelled {
				return observation{}, report.ExecutionCancelled, "MySQL TLS negotiation was cancelled"
			}
			observed.LoginStatus = "tls_negotiation_failed"
			if failureStatus == report.ExecutionFailedTimeout {
				return observed, report.ExecutionPartial, "MySQL TLS negotiation timed out; no plaintext fallback was attempted"
			}
			return observed, report.ExecutionPartial, "MySQL advertised TLS but negotiation failed; no plaintext fallback was attempted"
		}
		state := tlsConnection.ConnectionState()
		observed.TLSNegotiated = true
		observed.TLSVersion = tlsVersion(state.Version)
		observed.TLSCipher = tls.CipherSuiteName(state.CipherSuite)
		client = tlsConnection
		responseSequence = 2
	}
	response, err := buildHandshakeResponse(server.capabilities, observed.TLSNegotiated, server.AuthPlugin)
	if err != nil {
		observed.LoginStatus = loginIndeterminate
		return observed, report.ExecutionPartial, "MySQL empty-user handshake could not be built from the server capabilities"
	}
	if err := writePacket(client, response, responseSequence); err != nil {
		failureStatus := probeContextFailureStatus(ctx, probeCtx, err)
		if failureStatus == report.ExecutionCancelled {
			return observation{}, report.ExecutionCancelled, "MySQL empty-user handshake was cancelled"
		}
		if failureStatus == report.ExecutionFailedTimeout {
			observed.LoginStatus = "timed_out"
			return observed, report.ExecutionPartial, "MySQL empty-user handshake timed out"
		}
		observed.LoginStatus = loginIndeterminate
		return observed, report.ExecutionPartial, "MySQL empty-user handshake could not be sent"
	}
	packet, sequence, err = readPacket(client)
	if err != nil {
		failureStatus := probeContextFailureStatus(ctx, probeCtx, err)
		if failureStatus == report.ExecutionCancelled {
			return observation{}, report.ExecutionCancelled, "MySQL authentication response was cancelled"
		}
		if failureStatus == report.ExecutionFailedTimeout {
			observed.LoginStatus = "timed_out"
			return observed, report.ExecutionPartial, "MySQL authentication response timed out"
		}
		observed.LoginStatus = loginIndeterminate
		return observed, report.ExecutionPartial, "MySQL authentication response was missing or malformed"
	}
	if sequence != responseSequence+1 {
		observed.LoginStatus = loginIndeterminate
		return observed, report.ExecutionPartial, "MySQL authentication response used an unexpected packet sequence"
	}
	observed.LoginStatus = classifyLoginReply(packet)
	return observed, "", ""
}

func (adapter Adapter) authorizedAddresses(ctx context.Context, task scanner.Task, port int) ([]netip.Addr, int, report.ExecutionStatus, string) {
	var addresses []netip.Addr
	if address, err := netip.ParseAddr(task.Target.Host); err == nil {
		addresses = []netip.Addr{address.Unmap()}
	} else {
		resolver := adapter.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		resolved, lookupErr := resolver.LookupNetIP(ctx, "ip", task.Target.Host)
		if lookupErr != nil {
			failureStatus := probeContextFailureStatus(ctx, ctx, lookupErr)
			if failureStatus == report.ExecutionCancelled {
				return nil, 0, report.ExecutionCancelled, "MySQL DNS resolution was cancelled"
			}
			if failureStatus == report.ExecutionFailedTimeout {
				return nil, 0, report.ExecutionFailedTimeout, "MySQL DNS resolution exceeded the task deadline"
			}
			return nil, 0, report.ExecutionFailedStart, "could not resolve the scoped MySQL domain"
		}
		addresses = append(addresses, resolved...)
	}
	unique := make(map[netip.Addr]struct{}, len(addresses))
	allowed := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		if !address.IsValid() {
			continue
		}
		address = address.Unmap()
		if _, exists := unique[address]; exists {
			continue
		}
		unique[address] = struct{}{}
		if authorize(task, task.Target.Host, port, 1) == nil && authorize(task, address.String(), port, 1) == nil {
			allowed = append(allowed, address)
		}
	}
	sort.Slice(allowed, func(i, j int) bool { return allowed[i].Less(allowed[j]) })
	omitted := len(unique) - len(allowed)
	budget := task.MaxResolvedAddresses
	if budget < 1 {
		budget = defaultAddress
	}
	if maxHosts := task.AuthorizedScope.Policy.MaxHosts; maxHosts > 0 && budget > maxHosts {
		budget = maxHosts
	}
	if len(allowed) > budget {
		omitted += len(allowed) - budget
		allowed = allowed[:budget]
	}
	if len(allowed) == 0 {
		return nil, omitted, report.ExecutionDeniedScope, "MySQL DNS answers do not contain an explicitly scoped IP address"
	}
	requested := task.HostsRequested
	if requested < 1 {
		requested = 1
	}
	requested += len(allowed) - 1
	if requested > task.AuthorizedScope.Policy.MaxHosts {
		return nil, omitted, report.ExecutionDeniedScope, "resolved MySQL address count exceeds the authorized host budget"
	}
	for _, address := range allowed {
		if err := authorize(task, address.String(), port, requested); err != nil {
			return nil, omitted, report.ExecutionDeniedScope, "resolved MySQL address set exceeds the authorized scope"
		}
	}
	return allowed, omitted, "", ""
}

func authorize(task scanner.Task, host string, port, hostsRequested int) error {
	if hostsRequested < 1 {
		hostsRequested = 1
	}
	return task.AuthorizedScope.Authorize(scope.Request{
		Host: host, Port: port, Action: scope.ActionActive, Category: category, Method: method,
		Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: hostsRequested, At: time.Now(),
	})
}

func (adapter Adapter) wait(ctx context.Context, rate int) error {
	if adapter.Pacer != nil {
		return adapter.Pacer.Wait(ctx)
	}
	if rate < 1 {
		rate = 1
	}
	timer := time.NewTimer(time.Second / time.Duration(rate))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func addObservation(result *scanner.ModuleResult, task scanner.Task, observed observation) {
	contentBytes, err := json.Marshal(observed)
	if err != nil {
		markPartial(result, "MySQL protocol metadata could not be encoded")
		return
	}
	content := security.Redact(string(contentBytes))
	evidenceID := stableID("mysql-evidence", observed.Address, strconv.Itoa(observed.Port), content)
	hostID := stableID("mysql-host", observed.Address)
	serviceID := mysqlServiceID(observed.Address, observed.Port)
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "mysql_protocol", SourceTool: probeSource,
		Summary: fmt.Sprintf("MySQL/MariaDB protocol capability metadata for %s:%d", observed.Address, observed.Port),
		Content: content, CollectedAt: time.Now().UTC(), SHA256: digest(content),
	})
	serviceName := "mysql"
	if strings.Contains(strings.ToLower(observed.Version), "mariadb") {
		serviceName = "mariadb"
	}
	assetIndex := -1
	for index := range result.Assets {
		if result.Assets[index].ID == hostID {
			assetIndex = index
			break
		}
	}
	if assetIndex < 0 {
		result.Assets = append(result.Assets, report.Asset{ID: hostID, Type: "host", Name: task.Target.Host, Address: observed.Address, Source: probeSource, EvidenceIDs: []string{evidenceID}})
		assetIndex = len(result.Assets) - 1
	}
	asset := &result.Assets[assetIndex]
	asset.EvidenceIDs = appendUnique(asset.EvidenceIDs, evidenceID)
	serviceIndex := -1
	for index := range asset.Services {
		if asset.Services[index].ID == serviceID {
			serviceIndex = index
			break
		}
	}
	service := report.Service{ID: serviceID, Port: observed.Port, Protocol: "tcp", State: "open", Name: serviceName, Version: observed.Version, Source: probeSource, EvidenceIDs: []string{evidenceID}}
	if serviceIndex < 0 {
		asset.Services = append(asset.Services, service)
	} else {
		asset.Services[serviceIndex].EvidenceIDs = appendUnique(asset.Services[serviceIndex].EvidenceIDs, evidenceID)
	}
	appendRelation(result, hostID, serviceID, report.RelationExposes, probeSource, evidenceID)
	appendRelation(result, hostID, serviceID, report.RelationRuns, probeSource, evidenceID)
	if task.Target.Kind == target.KindDomain {
		domainID := stableID("mysql-domain", task.Target.Host)
		if !hasAsset(result, domainID) {
			result.Assets = append(result.Assets, report.Asset{ID: domainID, Type: "domain", Name: task.Target.Host, Address: task.Target.Host, Source: probeSource, EvidenceIDs: []string{evidenceID}})
		}
		appendRelation(result, domainID, hostID, report.RelationResolvesTo, probeSource, evidenceID)
	}
	if observed.LoginStatus == loginAnonymousAccepted {
		findingID := stableID("mysql-finding", observed.Address, strconv.Itoa(observed.Port), "anonymous-empty-user")
		result.Findings = append(result.Findings, report.Finding{
			ID: findingID, Title: "MySQL/MariaDB accepts an empty-user connection",
			Description: "The server returned an OK packet after a single handshake with an empty username and a zero-length authentication response. No SQL or later database command was sent, so this does not establish access to databases, tables, or rows.",
			Rationale:   "A client without a username or password can establish a database session on this scoped endpoint.",
			Category:    "database_authentication", Severity: "low", Asset: hostID, Service: serviceID,
			EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: probeSource,
			Impact:      "Anonymous connection acceptance is confirmed; SQL privileges and data access were not tested.",
			Remediation: "Disable anonymous database accounts and require explicit authentication for every remote client.",
		})
		appendRelation(result, serviceID, findingID, report.RelationExposes, probeSource, evidenceID)
	}
}

func appendRelation(result *scanner.ModuleResult, fromID, toID string, relationType report.RelationType, source, evidenceID string) {
	id := stableID("mysql-relation", fromID, toID, string(relationType))
	for _, relation := range result.Relations {
		if relation.ID == id {
			return
		}
	}
	result.Relations = append(result.Relations, report.Relation{ID: id, FromID: fromID, ToID: toID, Type: relationType, Source: source, EvidenceIDs: []string{evidenceID}})
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func hasAsset(result *scanner.ModuleResult, id string) bool {
	for _, asset := range result.Assets {
		if asset.ID == id {
			return true
		}
	}
	return false
}

func mysqlServiceID(address string, port int) string {
	return stableID("mysql-service", address, strconv.Itoa(port), "tcp")
}

func stableID(prefix string, parts ...string) string {
	joined := prefix + "\x00" + strings.Join(parts, "\x00")
	digest := sha256.Sum256([]byte(joined))
	return prefix + "-" + hex.EncodeToString(digest[:8])
}

func digest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func markPartial(result *scanner.ModuleResult, reason string) {
	result.Status = report.ExecutionPartial
	reason = security.Redact(strings.TrimSpace(reason))
	if result.Reason == "" {
		result.Reason = reason
		return
	}
	result.Reason += "; " + reason
}

func effectiveTimeout(taskTimeout time.Duration) time.Duration {
	if taskTimeout <= 0 || taskTimeout > maxProbeTime {
		return maxProbeTime
	}
	return taskTimeout
}

func isTimeout(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}

func probeContextFailureStatus(parent, operation context.Context, err error) report.ExecutionStatus {
	if errors.Is(err, context.Canceled) || (parent != nil && errors.Is(parent.Err(), context.Canceled)) || (operation != nil && errors.Is(operation.Err(), context.Canceled)) {
		return report.ExecutionCancelled
	}
	if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) ||
		(parent != nil && errors.Is(parent.Err(), context.DeadlineExceeded)) ||
		(operation != nil && errors.Is(operation.Err(), context.DeadlineExceeded)) {
		return report.ExecutionFailedTimeout
	}
	return ""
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

var _ scanner.Adapter = Adapter{}
