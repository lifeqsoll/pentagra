package mongodb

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

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	moduleID       = "mongodb-capability"
	category       = "mongodb"
	method         = "MONGODB_CAPABILITY"
	probeSource    = "PENTAGRA MongoDB protocol audit"
	maxProbeTime   = 30 * time.Second
	tlsProbeTime   = 3 * time.Second
	defaultAddress = 1
	maxAddresses   = 4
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
	Address        string        `json:"address"`
	Port           int           `json:"port"`
	MinWireVersion int32         `json:"min_wire_version,omitempty"`
	MaxWireVersion int32         `json:"max_wire_version,omitempty"`
	Role           string        `json:"role,omitempty"`
	HelloStatus    helloStatus   `json:"hello_status"`
	TLSStatus      string        `json:"tls_status"`
	TLSVersion     string        `json:"tls_version,omitempty"`
	TLSCipher      string        `json:"tls_cipher,omitempty"`
	ListingStatus  listingStatus `json:"anonymous_listing_status"`
	DatabaseCount  int           `json:"database_count"`
}

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, effectiveTimeout(task.Timeout))
	defer cancel()
	if errors.Is(ctx.Err(), context.Canceled) {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "MongoDB protocol checks were cancelled before execution"}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "MongoDB task deadline expired before execution"}
	}
	if task.ModuleID != moduleID || task.Action != scope.ActionActive || task.Category != category || task.Method != method {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "MongoDB capability checks require an explicitly authorized MongoDB protocol action"}
	}
	port := task.Port
	if port == 0 {
		port = task.Target.Port
	}
	if (task.Port != 0 && task.Target.Port != 0 && task.Port != task.Target.Port) || port < 1 || port > 65535 || (task.Target.Kind != target.KindAddress && task.Target.Kind != target.KindDomain) {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "MongoDB audit requires an explicitly selected IP or domain and TCP port"}
	}
	requestedHosts := task.HostsRequested
	if requestedHosts < 1 {
		requestedHosts = 1
	}
	if err := authorize(task, task.Target.Host, port, requestedHosts); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "MongoDB target or port is outside the authorized scope"}
	}
	addresses, omitted, status, reason := adapter.authorizedAddresses(ctx, task, port)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	if len(addresses) == 0 {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "no resolved MongoDB address is explicitly authorized"}
	}
	requestedHosts += len(addresses) - 1
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	var failedStatus report.ExecutionStatus
	var failedReason string
	for index, address := range addresses {
		if errors.Is(ctx.Err(), context.Canceled) {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "MongoDB audit was cancelled between authorized addresses"}
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "MongoDB task deadline expired between authorized addresses"}
		}
		if index > 0 {
			if err := adapter.wait(ctx, task.Rate); err != nil {
				if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
					return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "MongoDB address pacing was cancelled"}
				}
				return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "MongoDB address pacing exceeded the task deadline"}
			}
		}
		if err := authorize(task, task.Target.Host, port, requestedHosts); err != nil || authorize(task, address.String(), port, requestedHosts) != nil {
			omitted++
			continue
		}
		observed, failureStatus, failureReason := adapter.probe(ctx, task, address, port, requestedHosts)
		if observed.Address != "" {
			addObservation(&result, task, observed)
		}
		if failureStatus != "" {
			if failureStatus == report.ExecutionCancelled {
				return scanner.ModuleResult{Status: failureStatus, Reason: failureReason}
			}
			if failedStatus == "" {
				failedStatus, failedReason = failureStatus, failureReason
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
		markPartial(&result, fmt.Sprintf("omitted %d resolved MongoDB address(es) outside scope or beyond the address budget", omitted))
	}
	if len(result.Evidence) == 0 && result.Status == report.ExecutionCompleted {
		return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "MongoDB protocol probe produced no normalized observations"}
	}
	return result
}

func (adapter Adapter) probe(ctx context.Context, task scanner.Task, address netip.Addr, port, hostsRequested int) (observation, report.ExecutionStatus, string) {
	observed := observation{Address: address.String(), Port: port, TLSStatus: "unknown", ListingStatus: listingIndeterminate}
	probeCtx, cancel := context.WithTimeout(ctx, effectiveTimeout(task.Timeout))
	defer cancel()
	attempts := 0
	dial := func() (net.Conn, error) {
		if attempts > 0 {
			if err := adapter.wait(probeCtx, task.Rate); err != nil {
				return nil, err
			}
		}
		attempts++
		if err := authorize(task, task.Target.Host, port, hostsRequested); err != nil {
			return nil, errScopeDenied
		}
		if err := authorize(task, address.String(), port, hostsRequested); err != nil {
			return nil, errScopeDenied
		}
		connection, err := (&net.Dialer{}).DialContext(probeCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
		if err != nil {
			return nil, err
		}
		if deadline, ok := probeCtx.Deadline(); ok {
			_ = connection.SetDeadline(deadline)
		}
		stopClose := context.AfterFunc(probeCtx, func() { _ = connection.Close() })
		return &closeOnCancelConn{Conn: connection, stop: stopClose}, nil
	}

	secureConnection, err := dial()
	if err != nil {
		status, reason := classifyProbeError(ctx, probeCtx, err, "MongoDB TLS connection")
		return observation{}, status, reason
	}
	serverName := task.Target.Host
	if _, parseErr := netip.ParseAddr(serverName); parseErr == nil {
		serverName = ""
	}
	tlsConnection := tls.Client(secureConnection, &tls.Config{
		ServerName: serverName, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS13,
		InsecureSkipVerify: true, //nolint:gosec -- no credentials are sent; certificate verification is handled by tls-audit
	})
	tlsCtx, cancelTLS := context.WithTimeout(probeCtx, tlsProbeTime)
	handshakeErr := tlsConnection.HandshakeContext(tlsCtx)
	cancelTLS()
	if handshakeErr == nil {
		state := tlsConnection.ConnectionState()
		observed.TLSStatus = "negotiated"
		observed.TLSVersion = mongoTLSVersion(state.Version)
		observed.TLSCipher = tls.CipherSuiteName(state.CipherSuite)
		return exchange(ctx, probeCtx, tlsConnection, observed)
	}
	_ = secureConnection.Close()
	if probeCtx.Err() != nil {
		status, reason := classifyProbeError(ctx, probeCtx, probeCtx.Err(), "MongoDB TLS negotiation")
		return observation{}, status, reason
	}
	observed.TLSStatus = "not_negotiated"
	plainConnection, err := dial()
	if err != nil {
		status, reason := classifyProbeError(ctx, probeCtx, err, "MongoDB plaintext protocol connection")
		return observation{}, status, reason
	}
	return exchange(ctx, probeCtx, plainConnection, observed)
}

func exchange(parent, probe context.Context, connection net.Conn, observed observation) (observation, report.ExecutionStatus, string) {
	defer connection.Close()
	helloRequest, err := buildHelloMessage(1)
	if err == nil {
		err = writeMongoMessage(connection, helloRequest)
	}
	if err != nil {
		status, reason := classifyProbeError(parent, probe, err, "MongoDB hello request")
		if status == report.ExecutionFailedStart {
			return observation{}, status, "could not send the fixed MongoDB hello request"
		}
		return observation{}, status, reason
	}
	_, helloDocument, err := readOPMSGFrame(connection, 1)
	if err != nil {
		status, reason := classifyProbeError(parent, probe, err, "MongoDB hello response")
		if status == report.ExecutionFailedStart {
			return observation{}, report.ExecutionFailedParse, "MongoDB hello response was missing or malformed"
		}
		return observation{}, status, reason
	}
	metadata, err := parseHelloResponse(helloDocument)
	if err != nil {
		return observation{}, report.ExecutionFailedParse, "MongoDB hello response could not be parsed safely"
	}
	observed.HelloStatus = metadata.Status
	if metadata.Status != helloAccepted {
		observed.ListingStatus = listingNotAttempted
		return observed, report.ExecutionPartial, "MongoDB hello was denied or rejected; the database-list request was not sent"
	}
	observed.MinWireVersion = metadata.MinWireVersion
	observed.MaxWireVersion = metadata.MaxWireVersion
	observed.Role = metadata.Role
	if metadata.MaxWireVersion < minimumOPMSGWireVersion {
		observed.ListingStatus = listingUnsupportedProtocol
		return observed, report.ExecutionPartial, "MongoDB hello completed but the server wire-version range does not support the fixed OP_MSG audit"
	}
	listRequest, err := buildListDatabasesMessage(2)
	if err == nil {
		err = writeMongoMessage(connection, listRequest)
	}
	if err != nil {
		observed.ListingStatus = listingIndeterminate
		status, reason := classifyProbeError(parent, probe, err, "MongoDB listDatabases request")
		if status == report.ExecutionFailedStart {
			return observed, report.ExecutionPartial, "could not send the fixed MongoDB listDatabases request"
		}
		return observed, status, reason
	}
	_, listDocument, err := readOPMSGFrame(connection, 2)
	if err != nil {
		observed.ListingStatus = listingIndeterminate
		status, reason := classifyProbeError(parent, probe, err, "MongoDB database-list response")
		if status == report.ExecutionFailedStart {
			return observed, report.ExecutionPartial, "MongoDB database-list response was missing or malformed"
		}
		return observed, status, reason
	}
	listing, err := parseListDatabasesResponse(listDocument)
	if err != nil {
		observed.ListingStatus = listingIndeterminate
		return observed, report.ExecutionPartial, "MongoDB database-list response could not be parsed safely"
	}
	observed.ListingStatus = listing.Status
	observed.DatabaseCount = listing.Count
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
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, 0, report.ExecutionCancelled, "MongoDB DNS resolution was cancelled"
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, 0, report.ExecutionFailedTimeout, "MongoDB DNS resolution timed out"
			}
			return nil, 0, report.ExecutionFailedStart, "could not resolve the scoped MongoDB domain"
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
	if budget > maxAddresses {
		budget = maxAddresses
	}
	if maxHosts := task.AuthorizedScope.Policy.MaxHosts; maxHosts > 0 && budget > maxHosts {
		budget = maxHosts
	}
	if len(allowed) > budget {
		omitted += len(allowed) - budget
		allowed = allowed[:budget]
	}
	if len(allowed) == 0 {
		return nil, omitted, report.ExecutionDeniedScope, "MongoDB DNS answers do not contain an explicitly scoped IP address"
	}
	requested := task.HostsRequested
	if requested < 1 {
		requested = 1
	}
	requested += len(allowed) - 1
	if requested > task.AuthorizedScope.Policy.MaxHosts {
		return nil, omitted, report.ExecutionDeniedScope, "resolved MongoDB address count exceeds the authorized host budget"
	}
	for _, address := range allowed {
		if err := authorize(task, address.String(), port, requested); err != nil {
			return nil, omitted, report.ExecutionDeniedScope, "resolved MongoDB address set exceeds the authorized scope"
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
	if paced, err := scanner.WaitForAdditionalRequest(ctx); paced {
		return err
	}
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
	encoded, err := json.Marshal(observed)
	if err != nil {
		markPartial(result, "MongoDB protocol metadata could not be encoded")
		return
	}
	content := security.Redact(string(encoded))
	evidenceID := mongoStableID("mongodb-evidence", observed.Address, strconv.Itoa(observed.Port), content)
	hostID := mongoStableID("mongodb-host", observed.Address)
	serviceID := mongoServiceID(observed.Address, observed.Port)
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "mongodb_protocol", SourceTool: probeSource,
		Summary: fmt.Sprintf("MongoDB protocol and anonymous database-list metadata for %s:%d", observed.Address, observed.Port),
		Content: content, CollectedAt: time.Now().UTC(), SHA256: mongoDigest(content),
	})
	if !mongoHasAsset(result, hostID) {
		result.Assets = append(result.Assets, report.Asset{ID: hostID, Type: "host", Name: task.Target.Host, Address: observed.Address, Source: probeSource, Confidence: 0.98, EvidenceIDs: []string{evidenceID}})
	}
	for index := range result.Assets {
		if result.Assets[index].ID == hostID {
			result.Assets[index].EvidenceIDs = mongoAppendUnique(result.Assets[index].EvidenceIDs, evidenceID)
			break
		}
	}
	service := report.Service{ID: serviceID, Port: observed.Port, Protocol: "tcp", State: "open", Name: "mongodb", Source: probeSource, Confidence: 0.98, EvidenceIDs: []string{evidenceID}}
	for index := range result.Assets {
		if result.Assets[index].ID != hostID {
			continue
		}
		found := false
		for serviceIndex := range result.Assets[index].Services {
			if result.Assets[index].Services[serviceIndex].ID == serviceID {
				result.Assets[index].Services[serviceIndex].EvidenceIDs = mongoAppendUnique(result.Assets[index].Services[serviceIndex].EvidenceIDs, evidenceID)
				found = true
				break
			}
		}
		if !found {
			result.Assets[index].Services = append(result.Assets[index].Services, service)
		}
	}
	mongoAppendRelation(result, hostID, serviceID, report.RelationExposes, evidenceID)
	mongoAppendRelation(result, hostID, serviceID, report.RelationRuns, evidenceID)
	if task.Target.Kind == target.KindDomain {
		domainID := mongoStableID("mongodb-domain", task.Target.Host)
		domainIndex := -1
		for index := range result.Assets {
			if result.Assets[index].ID == domainID {
				domainIndex = index
				break
			}
		}
		if domainIndex < 0 {
			result.Assets = append(result.Assets, report.Asset{ID: domainID, Type: "domain", Name: task.Target.Host, Address: task.Target.Host, Source: probeSource, Confidence: 0.98, EvidenceIDs: []string{evidenceID}})
		} else {
			result.Assets[domainIndex].EvidenceIDs = mongoAppendUnique(result.Assets[domainIndex].EvidenceIDs, evidenceID)
		}
		mongoAppendRelation(result, domainID, hostID, report.RelationResolvesTo, evidenceID)
	}
	if observed.ListingStatus == listingAccepted && observed.DatabaseCount > 0 {
		findingID := mongoStableID("mongodb-finding", observed.Address, strconv.Itoa(observed.Port), "anonymous-database-name-listing")
		result.Findings = append(result.Findings, report.Finding{
			ID: findingID, Title: "MongoDB exposes database names without authentication",
			Description: fmt.Sprintf("An unauthenticated listDatabases request returned %d database name(s). The names were deliberately discarded; this check did not read collection names, collections, or documents.", observed.DatabaseCount),
			Rationale:   "An unauthenticated client can enumerate database names, which may reveal application and tenant structure.",
			Category:    "database_authentication", Severity: "low", Asset: hostID, Service: serviceID,
			EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: probeSource, Confidence: 0.98,
			Impact:      "Unauthenticated database-name enumeration is confirmed; collection and document access was not tested.",
			Remediation: "Enable MongoDB access control and restrict database-list privileges to authorized users.",
		})
		mongoAppendRelation(result, serviceID, findingID, report.RelationExposes, evidenceID)
	}
}

func classifyProbeError(parent, probe context.Context, err error, operation string) (report.ExecutionStatus, string) {
	if errors.Is(parent.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return report.ExecutionCancelled, operation + " was cancelled"
	}
	if errors.Is(parent.Err(), context.DeadlineExceeded) || probe.Err() != nil || errors.Is(err, context.DeadlineExceeded) || mongoIsTimeout(err) {
		return report.ExecutionFailedTimeout, operation + " timed out"
	}
	if errors.Is(err, errScopeDenied) {
		return report.ExecutionDeniedScope, operation + " was blocked by scope authorization"
	}
	return report.ExecutionFailedStart, operation + " could not be completed"
}

func writeMongoMessage(connection net.Conn, message []byte) error {
	for len(message) > 0 {
		written, err := connection.Write(message)
		if err != nil {
			return err
		}
		if written == 0 {
			return errors.New("short MongoDB message write")
		}
		message = message[written:]
	}
	return nil
}

type closeOnCancelConn struct {
	net.Conn
	stop func() bool
}

func (connection *closeOnCancelConn) Close() error {
	connection.stop()
	return connection.Conn.Close()
}

var errScopeDenied = errors.New("scope denied")

func effectiveTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 || timeout > maxProbeTime {
		return maxProbeTime
	}
	return timeout
}

func mongoIsTimeout(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}

func mongoTLSVersion(version uint16) string {
	switch version {
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS13:
		return "TLS 1.3"
	default:
		return "unknown"
	}
}

func mongoHasAsset(result *scanner.ModuleResult, id string) bool {
	for _, asset := range result.Assets {
		if asset.ID == id {
			return true
		}
	}
	return false
}

func mongoAppendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func mongoAppendRelation(result *scanner.ModuleResult, fromID, toID string, relationType report.RelationType, evidenceID string) {
	id := mongoStableID("mongodb-relation", fromID, toID, string(relationType))
	for index := range result.Relations {
		if result.Relations[index].ID == id {
			result.Relations[index].EvidenceIDs = mongoAppendUnique(result.Relations[index].EvidenceIDs, evidenceID)
			return
		}
	}
	result.Relations = append(result.Relations, report.Relation{
		ID: id, FromID: fromID, ToID: toID, Type: relationType,
		Source: probeSource, Confidence: 0.98, EvidenceIDs: []string{evidenceID},
	})
}

func mongoServiceID(address string, port int) string {
	return mongoStableID("mongodb-service", address, strconv.Itoa(port), "tcp")
}

func mongoStableID(prefix string, parts ...string) string {
	joined := prefix + "\x00" + strings.Join(parts, "\x00")
	digest := sha256.Sum256([]byte(joined))
	return prefix + "-" + hex.EncodeToString(digest[:8])
}

func mongoDigest(content string) string {
	digest := sha256.Sum256([]byte(content))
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

var _ scanner.Adapter = Adapter{}
