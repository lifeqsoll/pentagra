package postgres

import (
	"context"
	"crypto/sha256"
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
	"unicode/utf8"

	"penta/internal/audit"
	"penta/internal/autodetect"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	postgresCategory    = "postgresql"
	capabilityMethod    = "PG_SSL_REQUEST"
	catalogMethod       = "PG_AUTH_READONLY"
	dnsResolutionMethod = "DNS_QUERY"
	defaultPostgresPort = 5432
	maxCatalogTargets   = 4
)

// CapabilityProber exposes only a passwordless PostgreSQL startup identity.
// Passwords are intentionally absent from this interface.
type CapabilityProber interface {
	Check(context.Context, target.Target, scope.Scope, string, string, int) ([]audit.PostgresObservation, error)
}

// ProtocolProbe adapts the existing low-rate PostgreSQL protocol probe and
// supplies only the optional StartupMessage user/database identity.
type ProtocolProbe struct {
	Probe audit.PostgresProbe
}

func (probe ProtocolProbe) Check(ctx context.Context, endpoint target.Target, authorized scope.Scope, user, database string, maxResolvedAddresses int) ([]audit.PostgresObservation, error) {
	configured := probe.Probe
	configured.MaxTargets = maxResolvedAddresses
	if user != "" || database != "" {
		configured.StartupUser = user
		configured.StartupDatabase = database
	}
	return configured.Check(ctx, endpoint, authorized)
}

type CapabilityAdapter struct {
	Probe           CapabilityProber
	StartupUser     string
	StartupDatabase string
	Now             func() time.Time
}

func (adapter CapabilityAdapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "PostgreSQL capability checks were cancelled before execution"}
	}
	endpoint, port, status, reason := validateTask(task, "postgres-capability", scope.ActionActive, capabilityMethod)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	if err := authorize(task, task.Target.Host, port, scope.ActionActive, capabilityMethod); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "PostgreSQL capability target or port is outside the authorized scope"}
	}
	probe := adapter.Probe
	if probe == nil {
		probe = ProtocolProbe{Probe: audit.PostgresProbe{
			TLSMetadata: true, CheckTLSVersions: true, CheckCipherSuites: true, CheckGSSENC: true,
		}}
	}
	observations, err := probe.Check(ctx, endpoint, task.AuthorizedScope, adapter.StartupUser, adapter.StartupDatabase, task.MaxResolvedAddresses)
	if err != nil {
		return classifyError(ctx, err, "PostgreSQL passwordless protocol checks")
	}
	if len(observations) == 0 {
		return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "PostgreSQL protocol probe returned no observations"}
	}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	var omitted int
	var failed int
	var limitations int
	now := adapter.now()
	for _, observation := range observations {
		address, parseErr := netip.ParseAddr(observation.Address)
		if parseErr != nil || !address.IsValid() || observation.Target != task.Target.Host || observation.Port != port || authorize(task, task.Target.Host, port, scope.ActionActive, capabilityMethod) != nil || authorize(task, address.Unmap().String(), port, scope.ActionActive, capabilityMethod) != nil {
			omitted++
			continue
		}
		observation.Address = address.Unmap().String()
		content, marshalErr := redactedJSON(observation)
		if marshalErr != nil {
			return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "PostgreSQL protocol evidence could not be encoded safely"}
		}
		evidenceID := stableID("postgres-protocol", task.ID, observation.Target, observation.Address, strconv.Itoa(observation.Port))
		result.Evidence = append(result.Evidence, report.Evidence{
			ID: evidenceID, Kind: "postgres_protocol", SourceTool: "PENTAGRA PostgreSQL protocol audit",
			Summary: fmt.Sprintf("Passwordless PostgreSQL SSL, TLS, GSSENC, and optional StartupMessage observations for %s:%d", observation.Target, observation.Port),
			Content: content, CollectedAt: now, SHA256: digest(content),
		})
		addProtocolGraph(&result, task, observation, evidenceID)
		result.Findings = append(result.Findings, audit.PostgresExternalFindings(observation, evidenceID, postgresServiceID(observation.Address, observation.Port))...)
		for _, limitation := range observation.Limitations {
			limitations++
			result.Reason = joinReason(result.Reason, security.Redact(limitation))
		}
		if observation.Status != "complete" {
			failed++
		}
	}
	if len(result.Evidence) == 0 {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "PostgreSQL probe returned no address permitted by the authorized scope"}
	}
	if omitted > 0 {
		result.Reason = fmt.Sprintf("omitted %d PostgreSQL observation(s) that failed address, port, or scope validation", omitted)
	}
	if omitted > 0 || failed > 0 || limitations > 0 {
		result.Status = report.ExecutionPartial
		if failed > 0 {
			result.Reason = joinReason(result.Reason, fmt.Sprintf("%d of %d PostgreSQL protocol observation(s) did not complete", failed, len(observations)))
		}
	}
	return result
}

type CatalogAuditor interface {
	Audit(context.Context, target.Target, netip.Addr, int, scope.Scope, audit.PostgresCredentials) (audit.PostgresCatalogResult, error)
}

type InventoryAdapter struct {
	Auditor     CatalogAuditor
	Resolver    audit.IPResolver
	Credentials *audit.PostgresCredentials
	Pacer       autodetect.Pacer
	Now         func() time.Time
}

func (adapter InventoryAdapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "PostgreSQL catalog audit was cancelled before execution"}
	}
	endpoint, port, status, reason := validateTask(task, "postgres-inventory", scope.ActionAuthenticated, catalogMethod)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	if err := authorize(task, endpoint.Host, port, scope.ActionAuthenticated, catalogMethod); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "PostgreSQL catalog target or port is outside the authenticated audit scope"}
	}
	if !validCredentials(adapter.Credentials) {
		return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "authenticated PostgreSQL inventory requires explicit --pg-user, --pg-database, and a non-empty password from --pg-password-env"}
	}
	addresses, omitted, budgetOmitted, status, reason := adapter.authorizedAddresses(ctx, task, endpoint, port)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	auditor := adapter.Auditor
	if auditor == nil {
		auditor = audit.PostgresCatalogAuditor{}
	}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted, Reason: reason}
	var successfulAudits, failedAudits, failedQueries int
	var failedQueryIDs []string
	now := adapter.now()
	for index, address := range addresses {
		if err := ctx.Err(); err != nil {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "PostgreSQL catalog audit was cancelled between authorized addresses"}
		}
		if index > 0 {
			if err := waitForNext(ctx, adapter.Pacer, task.Rate); err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() != nil {
					return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "PostgreSQL catalog pacing was cancelled"}
				}
				return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "PostgreSQL catalog pacing exceeded the task deadline"}
			}
		}
		if err := authorize(task, endpoint.Host, port, scope.ActionAuthenticated, catalogMethod); err != nil || authorize(task, address.String(), port, scope.ActionAuthenticated, catalogMethod) != nil {
			omitted++
			continue
		}
		catalog, auditErr := auditor.Audit(ctx, endpoint, address, port, task.AuthorizedScope, *adapter.Credentials)
		if auditErr != nil {
			failedAudits++
			if ctx.Err() != nil {
				return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "PostgreSQL catalog connection was cancelled"}
			}
			if errors.Is(auditErr, context.DeadlineExceeded) {
				result.Reason = joinReason(result.Reason, "an authorized PostgreSQL catalog connection timed out")
			} else if isScopeDenied(auditErr) {
				omitted++
			} else {
				result.Reason = joinReason(result.Reason, "an authorized PostgreSQL catalog connection could not be completed")
			}
			continue
		}
		if catalog.Address != address.String() || catalog.Port != port || catalog.Target != endpoint.Host {
			failedAudits++
			result.Reason = joinReason(result.Reason, "PostgreSQL catalog reader returned mismatched endpoint metadata")
			continue
		}
		successfulAudits++
		sectionEvidence := make(map[string]string, len(catalog.Sections))
		serviceID := postgresServiceID(address.String(), port)
		serviceEvidence := make([]string, 0, len(catalog.Sections)+1)
		allowedSections := make(map[string]struct{}, len(audit.PostgresCatalogQueryIDs()))
		for _, section := range audit.PostgresCatalogQueryIDs() {
			allowedSections[section] = struct{}{}
		}
		for _, section := range sortedSectionNames(catalog.Sections) {
			if _, allowed := allowedSections[section]; !allowed {
				failedQueries++
				failedQueryIDs = append(failedQueryIDs, section+" (unknown section)")
				continue
			}
			raw := catalog.Sections[section]
			if !json.Valid(raw) {
				failedQueries++
				failedQueryIDs = append(failedQueryIDs, section+" (malformed JSON)")
				result.Reason = joinReason(result.Reason, "PostgreSQL catalog contained malformed JSON section data")
				continue
			}
			content, redactErr := redactedJSONRaw(raw)
			if redactErr != nil {
				failedQueries++
				failedQueryIDs = append(failedQueryIDs, section+" (redaction failed)")
				continue
			}
			evidenceID := stableID("postgres-catalog", task.ID, address.String(), strconv.Itoa(port), section)
			sectionEvidence[section] = evidenceID
			serviceEvidence = append(serviceEvidence, evidenceID)
			result.Evidence = append(result.Evidence, report.Evidence{
				ID: evidenceID, Kind: "postgres_catalog_" + section, SourceTool: "PENTAGRA PostgreSQL catalog audit",
				Summary: "Read-only PostgreSQL system catalog section: " + section,
				Content: content, CollectedAt: now, SHA256: digest(content),
			})
		}
		queryStatuses := append([]audit.PostgresCatalogQueryStatus(nil), catalog.Queries...)
		queryStatusByID := make(map[string]audit.PostgresCatalogQueryStatus, len(queryStatuses))
		for _, query := range queryStatuses {
			if _, allowed := allowedSections[query.ID]; !allowed {
				failedQueries++
				failedQueryIDs = append(failedQueryIDs, query.ID+" (unknown query status)")
				continue
			}
			queryStatusByID[query.ID] = query
		}
		for _, queryID := range audit.PostgresCatalogQueryIDs() {
			query, ok := queryStatusByID[queryID]
			if !ok {
				queryStatuses = append(queryStatuses, audit.PostgresCatalogQueryStatus{ID: queryID, Status: "missing", Reason: "query status was not returned"})
				failedQueries++
				failedQueryIDs = append(failedQueryIDs, queryID)
				continue
			}
			if query.Status != "completed" {
				failedQueries++
				failedQueryIDs = append(failedQueryIDs, queryID)
			} else if _, sectionAvailable := catalog.Sections[queryID]; !sectionAvailable {
				failedQueries++
				failedQueryIDs = append(failedQueryIDs, queryID+" (section missing)")
			}
		}
		statusContent, statusErr := redactedJSON(queryStatuses)
		if statusErr != nil {
			return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "PostgreSQL catalog query statuses could not be encoded safely"}
		}
		statusEvidenceID := stableID("postgres-catalog-status", task.ID, address.String(), strconv.Itoa(port))
		result.Evidence = append(result.Evidence, report.Evidence{
			ID: statusEvidenceID, Kind: "postgres_catalog_status", SourceTool: "PENTAGRA PostgreSQL catalog audit",
			Summary: "Per-query completion status for the fixed, read-only PostgreSQL catalog audit.",
			Content: statusContent, CollectedAt: now, SHA256: digest(statusContent),
		})
		serviceEvidence = append(serviceEvidence, statusEvidenceID)
		addCatalogGraph(&result, endpoint, catalog, address, serviceID, serviceEvidence, statusEvidenceID)
		result.Findings = append(result.Findings, audit.PostgresCatalogFindings(catalog, sectionEvidence, serviceID)...)
	}
	if successfulAudits == 0 {
		if omitted > 0 && failedAudits == 0 {
			return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "PostgreSQL DNS answers did not include an address permitted for authenticated audit"}
		}
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: joinReason(result.Reason, "no authorized PostgreSQL catalog connection completed")}
	}
	if omitted > 0 && result.Reason == "" {
		result.Reason = fmt.Sprintf("omitted %d DNS address(es) that were outside the authorized PostgreSQL scope", omitted)
	}
	if failedAudits > 0 || failedQueries > 0 || budgetOmitted > 0 {
		result.Status = report.ExecutionPartial
		failedQueryIDs = uniqueStrings(failedQueryIDs)
		queryReason := ""
		if len(failedQueryIDs) > 0 {
			queryReason = "; incomplete query sections: " + strings.Join(failedQueryIDs, ", ")
		}
		result.Reason = joinReason(result.Reason, fmt.Sprintf("partial PostgreSQL inventory: %d authorized address audit(s) failed, %d catalog query(ies) were incomplete, and %d address(es) were omitted by the address budget%s", failedAudits, failedQueries, budgetOmitted, queryReason))
	}
	return result
}

func (adapter InventoryAdapter) authorizedAddresses(ctx context.Context, task scanner.Task, endpoint target.Target, port int) ([]netip.Addr, int, int, report.ExecutionStatus, string) {
	if endpoint.Kind == target.KindAddress {
		address, err := netip.ParseAddr(endpoint.Host)
		if err != nil || !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
			return nil, 0, 0, report.ExecutionFailedStart, "PostgreSQL inventory target is not a usable IP address"
		}
		return []netip.Addr{address.Unmap()}, 0, 0, "", ""
	}
	if err := task.AuthorizedScope.Authorize(scope.Request{
		Host: endpoint.Host, Action: scope.ActionPassive, Category: "dns", Method: dnsResolutionMethod,
		Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: 1,
	}); err != nil {
		return nil, 0, 0, report.ExecutionDeniedScope, "PostgreSQL target DNS lookup is not permitted by the authorized scope"
	}
	resolver := adapter.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	resolveCtx := ctx
	if task.Timeout > 0 {
		var cancel context.CancelFunc
		resolveCtx, cancel = context.WithTimeout(ctx, min(task.Timeout, 5*time.Second))
		defer cancel()
	}
	answers, err := resolver.LookupIPAddr(resolveCtx, endpoint.Host)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, 0, report.ExecutionCancelled, "PostgreSQL DNS lookup was cancelled"
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, 0, report.ExecutionFailedTimeout, "PostgreSQL DNS lookup timed out"
		}
		return nil, 0, 0, report.ExecutionFailedStart, "could not resolve the authorized PostgreSQL domain"
	}
	addresses := make([]netip.Addr, 0, len(answers))
	for _, answer := range answers {
		address, ok := netip.AddrFromSlice(answer.IP)
		if !ok || !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
			continue
		}
		addresses = append(addresses, address.Unmap())
	}
	addresses = uniqueAddresses(addresses)
	addressLimit := maxCatalogTargets
	if task.MaxResolvedAddresses > 0 && task.MaxResolvedAddresses < addressLimit {
		addressLimit = task.MaxResolvedAddresses
	}
	allowed := make([]netip.Addr, 0, min(len(addresses), addressLimit))
	omitted := 0
	budgetOmitted := 0
	var scopeSkipped, budgetSkipped []string
	baseCount := task.HostsRequested
	if baseCount < 1 {
		baseCount = 1
	}
	for _, address := range addresses {
		requestedHosts := baseCount - 1 + len(allowed) + 1
		if requestedHosts > task.AuthorizedScope.Policy.MaxHosts || len(allowed) >= addressLimit {
			budgetOmitted++
			budgetSkipped = append(budgetSkipped, address.String())
			continue
		}
		if err := authorizeWithHosts(task, endpoint.Host, port, scope.ActionAuthenticated, catalogMethod, requestedHosts); err != nil || authorizeWithHosts(task, address.String(), port, scope.ActionAuthenticated, catalogMethod, requestedHosts) != nil {
			omitted++
			scopeSkipped = append(scopeSkipped, address.String())
			continue
		}
		allowed = append(allowed, address)
	}
	if len(allowed) == 0 {
		return nil, omitted, budgetOmitted, report.ExecutionDeniedScope, "PostgreSQL DNS answers did not include an address explicitly permitted for authenticated audit"
	}
	var reasons []string
	if omitted > 0 {
		reasons = append(reasons, fmt.Sprintf("omitted %d out-of-scope PostgreSQL DNS address(es): %s", omitted, strings.Join(scopeSkipped, ", ")))
	}
	if budgetOmitted > 0 {
		reasons = append(reasons, fmt.Sprintf("omitted %d PostgreSQL DNS address(es) due to max_hosts or max_resolved_addresses: %s", budgetOmitted, strings.Join(budgetSkipped, ", ")))
	}
	return allowed, omitted, budgetOmitted, "", strings.Join(reasons, "; ")
}

func validateTask(task scanner.Task, moduleID string, action scope.Action, method string) (target.Target, int, report.ExecutionStatus, string) {
	if task.ModuleID != moduleID || task.Action != action || task.Category != postgresCategory || task.Method != method || !task.Target.Networkable() || task.Target.Scheme != "" {
		return target.Target{}, 0, report.ExecutionDeniedScope, "PostgreSQL adapter requires its planned scoped network action"
	}
	port := task.Port
	if port == 0 {
		port = task.Target.EffectivePort()
	}
	if port == 0 {
		port = defaultPostgresPort
	}
	if port < 1 || port > 65535 || task.Rate < 1 || task.Concurrency < 1 || task.HostsRequested < 1 {
		return target.Target{}, 0, report.ExecutionFailedStart, "PostgreSQL task limits or port are invalid"
	}
	endpoint := task.Target
	endpoint.Port = port
	return endpoint, port, "", ""
}

func authorize(task scanner.Task, host string, port int, action scope.Action, method string) error {
	return authorizeWithHosts(task, host, port, action, method, task.HostsRequested)
}

func authorizeWithHosts(task scanner.Task, host string, port int, action scope.Action, method string, hostsRequested int) error {
	return task.AuthorizedScope.Authorize(scope.Request{
		Host: host, Port: port, Action: action, Category: postgresCategory, Method: method,
		Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: hostsRequested,
	})
}

func validCredentials(credentials *audit.PostgresCredentials) bool {
	return credentials != nil && validIdentity(credentials.User) && validIdentity(credentials.Database) && credentials.Password != "" &&
		len(credentials.Password) <= 4096 && !strings.ContainsRune(credentials.User, 0) && !strings.ContainsRune(credentials.Database, 0) && !strings.ContainsRune(credentials.Password, 0)
}

func validIdentity(value string) bool {
	return value != "" && len(value) <= 63 && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func (adapter CapabilityAdapter) now() time.Time {
	if adapter.Now != nil {
		return adapter.Now().UTC()
	}
	return time.Now().UTC()
}

func (adapter InventoryAdapter) now() time.Time {
	if adapter.Now != nil {
		return adapter.Now().UTC()
	}
	return time.Now().UTC()
}

func classifyError(ctx context.Context, err error, operation string) scanner.ModuleResult {
	if ctx.Err() == context.Canceled || errors.Is(err, context.Canceled) {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: operation + " were cancelled"}
	}
	if ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
		return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: operation + " exceeded the configured timeout"}
	}
	if isScopeDenied(err) {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: operation + " were denied by the authorization scope"}
	}
	return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: operation + " could not start or resolve an authorized endpoint"}
}

func isScopeDenied(err error) bool {
	var denied *scope.DeniedError
	return errors.As(err, &denied)
}

func waitForNext(ctx context.Context, pacer autodetect.Pacer, rate int) error {
	if paced, err := scanner.WaitForAdditionalRequest(ctx); paced || err != nil {
		return err
	}
	if pacer != nil {
		return pacer.Wait(ctx)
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

func addProtocolGraph(result *scanner.ModuleResult, task scanner.Task, observation audit.PostgresObservation, evidenceID string) {
	const source = "PENTAGRA PostgreSQL protocol audit"
	hostID := stableID("postgres-host", observation.Address)
	serviceID := postgresServiceID(observation.Address, observation.Port)
	confidence := 0.55
	state := "unknown"
	if observation.Status == "complete" {
		confidence, state = 0.95, "open"
	}
	appendAsset(result, report.Asset{ID: hostID, Type: "host", Name: observation.Target, Address: observation.Address, Source: source, Confidence: 0.99, EvidenceIDs: []string{evidenceID}})
	service := report.Service{ID: serviceID, Port: observation.Port, Protocol: "tcp", State: state, Name: "postgresql", Source: source, Confidence: confidence, EvidenceIDs: []string{evidenceID}}
	appendService(result, hostID, service)
	if observation.Status == "complete" {
		appendRelation(result, relation(hostID, serviceID, report.RelationExposes, source, confidence, evidenceID))
		appendRelation(result, relation(hostID, serviceID, report.RelationRuns, source, confidence, evidenceID))
	}
	if task.Target.Kind == target.KindDomain {
		domainID := stableID("postgres-domain", task.Target.Host)
		appendAsset(result, report.Asset{ID: domainID, Type: "domain", Name: task.Target.Host, Address: task.Target.Host, Source: source, Confidence: 0.99, EvidenceIDs: []string{evidenceID}})
		appendRelation(result, relation(domainID, hostID, report.RelationResolvesTo, source, confidence, evidenceID))
	}
	if observation.TLS != nil && observation.TLS.Status == "complete" {
		certificateID := stableID("postgres-certificate", observation.Address, strconv.Itoa(observation.Port), observation.TLS.Subject, observation.TLS.Issuer, observation.TLS.NotAfter.UTC().Format(time.RFC3339))
		name := observation.TLS.Subject
		if name == "" && len(observation.TLS.DNSNames) > 0 {
			name = observation.TLS.DNSNames[0]
		}
		appendAsset(result, report.Asset{
			ID: certificateID, Type: "tls_certificate", Name: name, Source: source, Confidence: 0.99, EvidenceIDs: []string{evidenceID},
			Metadata: map[string]any{"version": observation.TLS.Version, "cipher_suite": observation.TLS.CipherSuite, "issuer": observation.TLS.Issuer, "dns_names": observation.TLS.DNSNames, "ip_addresses": observation.TLS.IPAddresses, "not_before": observation.TLS.NotBefore, "not_after": observation.TLS.NotAfter, "valid": observation.TLS.CertificateValid},
		})
		appendRelation(result, relation(serviceID, certificateID, report.RelationTerminatesTLS, source, 0.99, evidenceID))
	}
}

func addCatalogGraph(result *scanner.ModuleResult, endpoint target.Target, catalog audit.PostgresCatalogResult, address netip.Addr, serviceID string, evidenceIDs []string, relationEvidenceID string) {
	const source = "PENTAGRA PostgreSQL catalog audit"
	hostID := stableID("postgres-host", address.String())
	service := report.Service{ID: serviceID, Port: catalog.Port, Protocol: "tcp", State: "open", Name: "postgresql", Version: catalog.Version, Source: source, Confidence: 0.99, EvidenceIDs: uniqueStrings(evidenceIDs)}
	appendAsset(result, report.Asset{ID: hostID, Type: "host", Name: endpoint.Host, Address: address.String(), Source: source, Confidence: 0.99, EvidenceIDs: uniqueStrings(evidenceIDs)})
	appendService(result, hostID, service)
	appendRelation(result, relation(hostID, serviceID, report.RelationExposes, source, 0.99, relationEvidenceID))
	appendRelation(result, relation(hostID, serviceID, report.RelationRuns, source, 0.99, relationEvidenceID))
	if endpoint.Kind == target.KindDomain {
		domainID := stableID("postgres-domain", endpoint.Host)
		appendAsset(result, report.Asset{ID: domainID, Type: "domain", Name: endpoint.Host, Address: endpoint.Host, Source: source, Confidence: 0.99, EvidenceIDs: []string{relationEvidenceID}})
		appendRelation(result, relation(domainID, hostID, report.RelationResolvesTo, source, 0.99, relationEvidenceID))
	}
}

func postgresServiceID(address string, port int) string {
	return stableID("postgres-service", address, strconv.Itoa(port), "tcp")
}

func appendAsset(result *scanner.ModuleResult, asset report.Asset) {
	for index := range result.Assets {
		if result.Assets[index].ID == asset.ID {
			result.Assets[index].EvidenceIDs = uniqueStrings(append(result.Assets[index].EvidenceIDs, asset.EvidenceIDs...))
			return
		}
	}
	result.Assets = append(result.Assets, asset)
}

func appendService(result *scanner.ModuleResult, hostID string, service report.Service) {
	for index := range result.Assets {
		if result.Assets[index].ID == hostID {
			for _, existing := range result.Assets[index].Services {
				if existing.ID == service.ID {
					return
				}
			}
			result.Assets[index].Services = append(result.Assets[index].Services, service)
			result.Assets[index].EvidenceIDs = uniqueStrings(append(result.Assets[index].EvidenceIDs, service.EvidenceIDs...))
			return
		}
	}
}

func appendRelation(result *scanner.ModuleResult, value report.Relation) {
	for _, existing := range result.Relations {
		if existing.ID == value.ID {
			return
		}
	}
	result.Relations = append(result.Relations, value)
}

func relation(fromID, toID string, relationType report.RelationType, source string, confidence float64, evidenceID string) report.Relation {
	return report.Relation{
		ID:     stableID("postgres-relation", fromID, toID, string(relationType), evidenceID),
		FromID: fromID, ToID: toID, Type: relationType, Source: source, Confidence: confidence, EvidenceIDs: []string{evidenceID},
	}
}

func sortedSectionNames(sections map[string]json.RawMessage) []string {
	names := make([]string, 0, len(sections))
	for name := range sections {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func uniqueAddresses(addresses []netip.Addr) []netip.Addr {
	seen := make(map[netip.Addr]struct{}, len(addresses))
	result := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		if !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
			continue
		}
		address = address.Unmap()
		if _, exists := seen[address]; exists {
			continue
		}
		seen[address] = struct{}{}
		result = append(result, address)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Less(result[j]) })
	return result
}

func redactedJSON(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return redactedJSONRaw(encoded)
}

func redactedJSONRaw(encoded []byte) (string, error) {
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", err
	}
	switch typed := value.(type) {
	case map[string]any:
		value = security.RedactMap(typed)
	case []any:
		value = security.RedactMap(map[string]any{"values": typed})["values"]
	case string:
		value = security.Redact(typed)
	}
	encoded, err := json.Marshal(value)
	return string(encoded), err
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

func joinReason(existing, next string) string {
	if existing == "" {
		return next
	}
	return existing + "; " + next
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

var _ scanner.Adapter = CapabilityAdapter{}
var _ scanner.Adapter = InventoryAdapter{}
