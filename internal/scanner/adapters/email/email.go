package email

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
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

type DNSResolver interface {
	LookupMX(context.Context, string) ([]*net.MX, error)
	LookupTXT(context.Context, string) ([]string, error)
}

type AddressResolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type MXResolver interface {
	LookupMX(context.Context, string) ([]*net.MX, error)
}

type MailProbePacer interface {
	Wait(context.Context) error
}

type DNSAdapter struct{ Resolver DNSResolver }

type MailTLSAdapter struct {
	MXResolver    MXResolver
	Resolver      AddressResolver
	Pacer         MailProbePacer
	PortProtocols map[int]string
}

const (
	maxMailMXHosts   = 4
	maxMailAddresses = 4
)

var (
	emailAddressPattern = regexp.MustCompile(`(?i)[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}`)
	mailProtocols       = map[int]string{25: "smtp", 465: "smtp", 587: "smtp", 110: "pop3", 995: "pop3", 143: "imap", 993: "imap"}
	dkimSelectorPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,63}$`)
)

func (adapter DNSAdapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if task.Action != scope.ActionPassive || task.Category != "email" || task.Method != "EMAIL_DNS" || task.Target.Kind != target.KindDomain {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "email DNS audit requires a scoped passive domain query"}
	}
	if !validDomain(task.Target.Host) {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "email DNS target is not a valid domain name"}
	}
	if err := authorize(task, task.Target.Host, 0, scope.ActionPassive); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "email DNS target is outside the authorized scope"}
	}
	selectors, err := ValidateDKIMSelectors(task.DKIMSelectors)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: err.Error()}
	}
	resolver := adapter.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	mxRecords, err := resolver.LookupMX(ctx, task.Target.Host)
	if err != nil && !isDNSNotFound(err) {
		return classifyNetworkError(ctx, "MX lookup for the authorized domain", err)
	}
	if err := waitForDNSRate(ctx, task.Rate); err != nil {
		return classifyNetworkError(ctx, "email DNS collection", err)
	}
	rootTXT, err := resolver.LookupTXT(ctx, task.Target.Host)
	if err != nil && !isDNSNotFound(err) {
		return classifyNetworkError(ctx, "TXT lookup for the authorized domain", err)
	}
	if err := waitForDNSRate(ctx, task.Rate); err != nil {
		return classifyNetworkError(ctx, "email DNS collection", err)
	}
	dmarcTXT, err := resolver.LookupTXT(ctx, "_dmarc."+task.Target.Host)
	if err != nil && !isDNSNotFound(err) {
		return classifyNetworkError(ctx, "DMARC lookup for the authorized domain", err)
	}
	mx := make([]string, 0, len(mxRecords))
	for _, record := range mxRecords {
		if record != nil {
			mx = append(mx, strings.TrimSuffix(strings.ToLower(record.Host), "."))
		}
	}
	result := NormalizeDNS(task, mx, rootTXT, dmarcTXT)
	if len(selectors) == 0 {
		return result
	}
	var failedSelectors []string
	for _, selector := range selectors {
		if err := waitForDNSRate(ctx, task.Rate); err != nil {
			return classifyNetworkError(ctx, "DKIM selector collection", err)
		}
		owner := selector + "._domainkey." + task.Target.Host
		records, lookupErr := resolver.LookupTXT(ctx, owner)
		if lookupErr != nil && !isDNSNotFound(lookupErr) {
			if ctx.Err() != nil {
				return classifyNetworkError(ctx, "DKIM selector lookup", lookupErr)
			}
			result.Status = report.ExecutionPartial
			failedSelectors = append(failedSelectors, selector)
			result.Reason = "DKIM lookup failures for explicit selectors: " + strings.Join(failedSelectors, ", ")
			continue
		}
		observation := inspectDKIMRecords(records)
		content := fmt.Sprintf("selector=explicit:%s; status=%s; key_type=%s; key_bytes=%d", selector, observation.Status, observation.KeyType, observation.KeyBytes)
		evidenceID := stableID("evidence", "dkim|"+task.Target.Host+"|"+selector+"|"+content)
		result.Evidence = append(result.Evidence, report.Evidence{
			ID: evidenceID, Kind: "dkim_selector_check", SourceTool: "penta-email-dns",
			Summary: "DKIM metadata for an operator-supplied selector; key material is omitted",
			Content: content, CollectedAt: time.Now().UTC(),
		})
		for index := range result.Assets {
			if result.Assets[index].ID == stableID("domain", strings.TrimSuffix(strings.ToLower(task.Target.Host), ".")) {
				result.Assets[index].EvidenceIDs = append(result.Assets[index].EvidenceIDs, evidenceID)
				if result.Assets[index].Metadata == nil {
					result.Assets[index].Metadata = make(map[string]any)
				}
				selectorsSeen, _ := result.Assets[index].Metadata["dkim_selectors"].([]string)
				result.Assets[index].Metadata["dkim_selectors"] = append(selectorsSeen, selector)
			}
		}
	}
	return result
}

type dkimObservation struct {
	Status   string
	KeyType  string
	KeyBytes int
}

func ValidateDKIMSelectors(selectors []string) ([]string, error) {
	if len(selectors) > 16 {
		return nil, fmt.Errorf("at most 16 explicit DKIM selectors may be checked")
	}
	clean := make([]string, 0, len(selectors))
	seen := make(map[string]struct{}, len(selectors))
	for _, selector := range selectors {
		selector = strings.TrimSpace(selector)
		if !dkimSelectorPattern.MatchString(selector) {
			return nil, fmt.Errorf("DKIM selectors must be explicit single DNS labels of 1 to 63 letters, digits, underscores, or hyphens")
		}
		key := strings.ToLower(selector)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		clean = append(clean, selector)
	}
	return clean, nil
}

func inspectDKIMRecords(records []string) dkimObservation {
	if len(records) == 0 {
		return dkimObservation{Status: "not_found"}
	}
	if len(records) > 4 {
		return dkimObservation{Status: "malformed_or_multiple"}
	}
	var found *dkimObservation
	var matchingRecords int
	for _, record := range records {
		if len(record) > 16<<10 {
			return dkimObservation{Status: "malformed"}
		}
		tags := make(map[string]string)
		for _, field := range strings.Split(record, ";") {
			key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
			if !ok {
				if strings.TrimSpace(field) != "" {
					return dkimObservation{Status: "malformed"}
				}
				continue
			}
			key = strings.ToLower(strings.TrimSpace(key))
			if _, duplicate := tags[key]; duplicate {
				return dkimObservation{Status: "malformed"}
			}
			tags[key] = strings.TrimSpace(value)
		}
		if !strings.EqualFold(tags["v"], "DKIM1") {
			continue
		}
		matchingRecords++
		if matchingRecords > 1 {
			return dkimObservation{Status: "malformed_or_multiple"}
		}
		keyType := strings.ToLower(tags["k"])
		if keyType == "" {
			keyType = "rsa"
		}
		if keyType != "rsa" && keyType != "ed25519" {
			keyType = "other"
		}
		keyData := tags["p"]
		if keyData == "" {
			found = &dkimObservation{Status: "revoked", KeyType: keyType}
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(keyData)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(keyData)
		}
		if err != nil || len(decoded) == 0 {
			return dkimObservation{Status: "malformed", KeyType: keyType}
		}
		found = &dkimObservation{Status: "published", KeyType: keyType, KeyBytes: len(decoded)}
	}
	if found != nil {
		return *found
	}
	return dkimObservation{Status: "not_a_dkim_record"}
}

func NormalizeDNS(task scanner.Task, mx, rootTXT, dmarcTXT []string) scanner.ModuleResult {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(task.Target.Host)), ".")
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	if host == "" {
		return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "mail DNS target is empty"}
	}
	domainID := stableID("domain", host)
	domainAsset := report.Asset{ID: domainID, Type: "domain", Name: host, Address: host, Source: "penta-email-dns", Confidence: 1}
	result.Assets = append(result.Assets, domainAsset)
	addEvidence := func(key, kind, raw string) string {
		content := redactMailAddresses(security.Redact(strings.TrimSpace(raw)))
		id := stableID("evidence", host+"|"+key+"|"+content)
		result.Evidence = append(result.Evidence, report.Evidence{ID: id, Kind: kind, SourceTool: "penta-email-dns", Summary: "DNS metadata for the authorized mail domain", Content: content, CollectedAt: time.Now().UTC()})
		result.Assets[0].EvidenceIDs = append(result.Assets[0].EvidenceIDs, id)
		return id
	}
	cleanMX := make([]string, 0, len(mx))
	for _, server := range uniqueSorted(mx) {
		if validDomain(server) {
			cleanMX = append(cleanMX, server)
		}
	}
	for _, server := range cleanMX {
		evidenceID := addEvidence("mx|"+server, "mx_record", "MX="+server)
		serverID := stableID("mail-server", server)
		result.Assets = append(result.Assets, report.Asset{ID: serverID, Type: "host", Name: server, Address: server, Source: "penta-email-dns", Confidence: 0.98, EvidenceIDs: []string{evidenceID}})
		result.Relations = append(result.Relations, report.Relation{ID: stableID("relation", domainID+"|"+serverID+"|CONNECTS_TO"), FromID: domainID, ToID: serverID, Type: report.RelationConnectsTo, Source: "penta-email-dns", Confidence: 0.95, EvidenceIDs: []string{evidenceID}})
	}
	spfRecords := prefixedTXT(rootTXT, "v=spf1")
	dmarcRecords := prefixedTXT(dmarcTXT, "v=dmarc1")
	for index, record := range uniqueSorted(rootTXT) {
		addEvidence("txt|"+strconv.Itoa(index), "txt_record", "TXT="+record)
	}
	for index, record := range uniqueSorted(dmarcTXT) {
		addEvidence("dmarc-txt|"+strconv.Itoa(index), "dmarc_record", "_dmarc.TXT="+record)
	}
	mailRouted := len(cleanMX) > 0
	if mailRouted {
		if len(spfRecords) == 0 {
			id := addEvidence("spf|absent", "spf_check", "No v=spf1 TXT policy was returned for the mail domain.")
			result.Findings = append(result.Findings, mailFinding(host, domainID, id, "SPF policy not found", "low", "MX records route mail for this domain, but no SPF policy was returned.", "If this domain sends mail, publish one SPF record that lists approved senders and ends with an intentional policy.", 0.9))
		} else if len(spfRecords) > 1 {
			id := addEvidence("spf|multiple", "spf_check", fmt.Sprintf("%d v=spf1 TXT policies were returned; multiple SPF policies are not valid for one DNS owner.", len(spfRecords)))
			result.Findings = append(result.Findings, mailFinding(host, domainID, id, "Multiple SPF policies are published", "medium", "More than one SPF record was returned for the same domain; receivers can treat the SPF result as permerror.", "Merge the authorized sender mechanisms into one SPF record and remove duplicate policies.", 0.98))
		} else if qualifier := spfAllQualifier(spfRecords[0]); qualifier != "-" {
			id := addEvidence("spf|policy", "spf_check", "Observed SPF policy: "+spfRecords[0])
			title, severity, rationale := "SPF policy is permissive", "low", "The SPF policy does not use a hard-fail all mechanism; unauthorized senders may receive a soft-fail or neutral result."
			if qualifier == "+" {
				title, severity, rationale = "SPF policy allows every sender", "high", "The SPF policy ends in +all, which explicitly authorizes every sending host."
			} else if qualifier == "?" {
				title, severity, rationale = "SPF policy is neutral for unmatched senders", "medium", "The SPF policy ends in ?all and does not ask receivers to reject or soft-fail unmatched senders."
			} else if qualifier == "" {
				title, severity, rationale = "SPF policy has no all mechanism", "low", "The SPF record has no all mechanism, so unmatched senders receive the SPF default result rather than an explicit policy."
			}
			result.Findings = append(result.Findings, mailFinding(host, domainID, id, title, severity, rationale, "Review legitimate senders and publish one SPF policy ending in the strictest behavior compatible with mail operations.", 0.96))
		}
		if len(dmarcRecords) == 0 {
			id := addEvidence("dmarc|absent", "dmarc_check", "No v=DMARC1 TXT policy was returned at _dmarc."+host+".")
			result.Findings = append(result.Findings, mailFinding(host, domainID, id, "DMARC policy not found", "low", "MX records route mail for this domain, but no DMARC policy was returned at the standard _dmarc owner.", "Publish a DMARC record, begin with aggregate reporting if needed, and move to quarantine or reject after validating legitimate senders.", 0.9))
		} else if len(dmarcRecords) > 1 {
			id := addEvidence("dmarc|multiple", "dmarc_check", fmt.Sprintf("%d v=DMARC1 TXT policies were returned at _dmarc.", len(dmarcRecords)))
			result.Findings = append(result.Findings, mailFinding(host, domainID, id, "Multiple DMARC policies are published", "medium", "More than one DMARC policy was returned for the same _dmarc owner, making receiver behavior ambiguous.", "Keep one DMARC record and combine reporting options into it.", 0.98))
		} else if policy := dmarcPolicy(dmarcRecords[0]); policy != "quarantine" && policy != "reject" {
			id := addEvidence("dmarc|policy", "dmarc_check", "Observed DMARC policy: "+dmarcRecords[0])
			title := "DMARC policy does not enforce quarantine or rejection"
			rationale := "DMARC p=none requests monitoring only and does not ask receivers to quarantine or reject failing mail."
			severity := "low"
			if policy == "" {
				title = "DMARC record has no recognized policy"
				rationale = "The DMARC record did not include a recognized p=none, p=quarantine, or p=reject policy value."
				severity = "medium"
			}
			result.Findings = append(result.Findings, mailFinding(host, domainID, id, title, severity, rationale, "Validate SPF and DKIM alignment, then publish one recognized DMARC policy compatible with mail operations.", 0.93))
		}
	}
	if len(result.Evidence) == 0 {
		addEvidence("mx|absent", "mx_check", "No MX records were returned for this domain.")
	}
	result.Assets[0].EvidenceIDs = uniqueSorted(result.Assets[0].EvidenceIDs)
	return result
}

func (adapter MailTLSAdapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "mail TLS audit was cancelled before execution"}
	}
	if task.Action != scope.ActionActive || task.Category != "email" || task.Method != "MAIL_STARTTLS_METADATA" || (task.Target.Kind != target.KindDomain && task.Target.Kind != target.KindAddress) {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "mail TLS audit requires a scoped email transport metadata action"}
	}
	protocol, supported := adapter.protocolFor(task.Port)
	if !supported {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "mail TLS audit supports only standard SMTP, IMAP, and POP3 service ports"}
	}
	if err := authorize(task, task.Target.Host, task.Port, scope.ActionActive); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "mail service is outside the authorized scope"}
	}
	resolver := adapter.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	mailHosts, scopeSkippedHosts, budgetSkippedHosts, invalidMXRecords, nullMX, err := adapter.resolveMailHosts(ctx, task, protocol)
	if err != nil {
		return classifyNetworkError(ctx, "resolve authorized mail routing metadata", err)
	}
	if nullMX {
		content := marshalMailJSON(map[string]any{"target": task.Target.Host, "null_mx": true, "smtp_probe": "not_applicable"})
		evidenceID := stableID("evidence", "null-mx|"+task.Target.Host)
		return scanner.ModuleResult{
			Status: report.ExecutionCompleted, Reason: "the authorized domain publishes Null MX and has no SMTP destination",
			Assets:   []report.Asset{{ID: stableID("domain", task.Target.Host), Type: "domain", Name: task.Target.Host, Address: task.Target.Host, Source: "penta-mail", Confidence: 1, EvidenceIDs: []string{evidenceID}}},
			Evidence: []report.Evidence{{ID: evidenceID, Kind: "mail_mx_route", SourceTool: "penta-mail", Summary: "The domain publishes Null MX; no SMTP host was probed.", Content: content, CollectedAt: time.Now().UTC(), SHA256: digestMail(content)}},
		}
	}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	successes, failures, scopeSkippedAddresses, budgetSkippedAddresses := 0, 0, 0, 0
	var failureStatus report.ExecutionStatus
	var failureReasons []string
	var skippedHostNames, budgetHostNames, malformedRecords []string
	for _, host := range scopeSkippedHosts {
		skippedHostNames = append(skippedHostNames, host)
	}
	for _, host := range budgetSkippedHosts {
		budgetHostNames = append(budgetHostNames, host)
	}
	for _, record := range invalidMXRecords {
		malformedRecords = append(malformedRecords, record)
	}
	remainingAddressBudget := min(maxMailAddresses, max(1, task.AuthorizedScope.Policy.MaxHosts-task.HostsRequested+1))
	additionalAddressHosts := 0
	for _, mailHost := range mailHosts {
		if err := ctx.Err(); err != nil {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "mail TLS audit was cancelled between authorized mail hosts"}
		}
		probeTask := task
		probeTask.Target.Host = mailHost.Host
		probeTask.HostsRequested = mailHost.HostsRequested
		if remainingAddressBudget == 0 {
			budgetSkippedAddresses++
			continue
		}
		addresses, deniedAddresses, budgetAddresses, resolveErr := resolveAuthorizedHost(ctx, resolver, probeTask, task.Port, remainingAddressBudget, additionalAddressHosts)
		scopeSkippedAddresses += deniedAddresses
		budgetSkippedAddresses += budgetAddresses
		if resolveErr != nil {
			if ctx.Err() != nil {
				return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "mail TLS audit was cancelled during authorized host resolution"}
			}
			failures++
			if failureStatus == "" {
				failureStatus = report.ExecutionFailedStart
			}
			failureReasons = append(failureReasons, "an authorized mail host could not be resolved")
			continue
		}
		if len(addresses) == 0 {
			if deniedAddresses == 0 {
				failures++
				if failureStatus == "" {
					failureStatus = report.ExecutionFailedStart
				}
				failureReasons = append(failureReasons, "an authorized mail host returned no usable IP addresses")
			}
			continue
		}
		remainingAddressBudget -= len(addresses)
		additionalAddressHosts += max(0, len(addresses)-1)
		for _, address := range addresses {
			if err := waitForMailProbe(ctx, adapter.Pacer, task.Rate); err != nil {
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "mail TLS audit was cancelled while pacing authorized probes"}
				}
				failures++
				if failureStatus == "" {
					failureStatus = report.ExecutionFailedTimeout
				}
				failureReasons = append(failureReasons, "mail probe pacing exceeded the task deadline")
				continue
			}
			observed, failure := probeMailAddress(ctx, probeTask, protocol, address)
			if failure != nil {
				if ctx.Err() != nil || failure.Status == report.ExecutionCancelled {
					return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "mail TLS audit was cancelled during a scoped service probe"}
				}
				failures++
				if failureStatus == "" {
					failureStatus = failure.Status
				}
				failureReasons = append(failureReasons, failure.Reason)
				continue
			}
			successes++
			result.Assets = append(result.Assets, observed.Assets...)
			result.Findings = append(result.Findings, observed.Findings...)
			result.Evidence = append(result.Evidence, observed.Evidence...)
			result.Relations = append(result.Relations, observed.Relations...)
			if task.Target.Kind == target.KindDomain && protocol == "smtp" {
				appendMailMXRelation(&result, task.Target.Host, mailHost.Host, observed)
			}
		}
	}
	if len(skippedHostNames) > 0 {
		failureReasons = append(failureReasons, "out-of-scope MX hosts were not resolved or probed: "+strings.Join(uniqueSorted(skippedHostNames), ", "))
	}
	if len(budgetHostNames) > 0 {
		failureReasons = append(failureReasons, "MX hosts omitted by max_hosts or the per-task MX host limit: "+strings.Join(uniqueSorted(budgetHostNames), ", "))
	}
	if len(malformedRecords) > 0 {
		failureReasons = append(failureReasons, fmt.Sprintf("%d malformed MX record(s) were omitted", len(uniqueSorted(malformedRecords))))
	}
	if scopeSkippedAddresses > 0 {
		failureReasons = append(failureReasons, fmt.Sprintf("%d out-of-scope resolved mail address(es) were not probed", scopeSkippedAddresses))
	}
	if budgetSkippedAddresses > 0 {
		failureReasons = append(failureReasons, fmt.Sprintf("%d authorized mail address(es) were omitted by max_hosts or the per-task address budget", budgetSkippedAddresses))
	}
	if successes == 0 {
		switch {
		case len(skippedHostNames) > 0 || scopeSkippedAddresses > 0:
			result.Status = report.ExecutionDeniedScope
		case len(budgetHostNames) > 0 || budgetSkippedAddresses > 0:
			result.Status = report.ExecutionPartial
		case failures > 0:
			result.Status = failureStatus
		case len(mailHosts) == 0 && len(malformedRecords) > 0:
			result.Status = report.ExecutionFailedParse
		default:
			result.Status = report.ExecutionFailedStart
			failureReasons = append(failureReasons, "no authorized mail service address completed the metadata probe")
		}
	} else if failures > 0 || scopeSkippedAddresses > 0 || budgetSkippedAddresses > 0 || len(skippedHostNames) > 0 || len(budgetHostNames) > 0 || len(malformedRecords) > 0 {
		result.Status = report.ExecutionPartial
	}
	if len(failureReasons) > 0 {
		result.Reason = strings.Join(uniqueSorted(failureReasons), "; ")
	}
	return result
}

func probeMailAddress(ctx context.Context, task scanner.Task, protocol string, address netip.Addr) (scanner.ModuleResult, *scanner.ModuleResult) {
	if err := authorize(task, task.Target.Host, task.Port, scope.ActionActive); err != nil {
		return scanner.ModuleResult{}, &scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "mail hostname is outside the authorized scope"}
	}
	if err := authorize(task, address.String(), task.Port, scope.ActionActive); err != nil {
		return scanner.ModuleResult{}, &scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "resolved mail address is outside the authorized scope"}
	}
	timeout := task.Timeout
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	dialer := &net.Dialer{Timeout: timeout}
	connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(task.Port)))
	if err != nil {
		failure := classifyNetworkError(ctx, "connect to the authorized mail service", err)
		return scanner.ModuleResult{}, &failure
	}
	stopClose := netutil.CloseOnContextDone(ctx, connection)
	defer stopClose()
	defer connection.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	} else {
		_ = connection.SetDeadline(time.Now().Add(timeout))
	}
	serverName := task.Target.Host
	if parsed, parseErr := netip.ParseAddr(serverName); parseErr == nil {
		serverName = parsed.String()
	}
	implicitTLS := task.Port == 465 || task.Port == 993 || task.Port == 995
	reader := bufio.NewReader(connection)
	greeting := ""
	startTLS := implicitTLS
	if !implicitTLS {
		var capability bool
		greeting, capability, err = readMailUpgrade(reader, connection, protocol)
		if err != nil {
			failure := classifyNetworkError(ctx, "read mail service metadata", err)
			return scanner.ModuleResult{}, &failure
		}
		startTLS = capability
		if !capability {
			return mailResult(task, address, protocol, greeting, false, nil), nil
		}
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS13, ServerName: serverName, InsecureSkipVerify: true} // metadata collection; certificate validation is reported separately by the TLS module
	secure := tls.Client(connection, tlsConfig)
	if err := secure.HandshakeContext(ctx); err != nil {
		failure := classifyNetworkError(ctx, "complete the mail TLS handshake", err)
		return scanner.ModuleResult{}, &failure
	}
	state := secure.ConnectionState()
	metadata := fmt.Sprintf("host=%s; address=%s; port=%d; protocol=%s; starttls=%t; tls_version=%s; cipher=%s", task.Target.Host, address, task.Port, protocol, startTLS, tlsVersionName(state.Version), tls.CipherSuiteName(state.CipherSuite))
	if len(state.PeerCertificates) > 0 {
		peer := state.PeerCertificates[0]
		metadata += "; certificate_subject=" + redactMailAddresses(security.Redact(peer.Subject.String()))
		metadata += "; certificate_not_after=" + peer.NotAfter.UTC().Format(time.RFC3339)
	}
	return mailResult(task, address, protocol, greeting+"; "+metadata, true, &state), nil
}

func readMailUpgrade(reader *bufio.Reader, connection net.Conn, protocol string) (string, bool, error) {
	var greeting string
	var err error
	switch protocol {
	case "smtp":
		greeting, err = readSMTPReply(reader)
		if err != nil {
			return "", false, err
		}
		if _, err = io.WriteString(connection, "EHLO penta.invalid\r\n"); err != nil {
			return "", false, err
		}
		capabilities, readErr := readSMTPReply(reader)
		if readErr != nil {
			return "", false, readErr
		}
		greeting += "; " + capabilities
		if !hasCapability(capabilities, "STARTTLS") {
			return greeting, false, nil
		}
		if _, err := io.WriteString(connection, "STARTTLS\r\n"); err != nil {
			return "", false, err
		}
		response, readErr := readSMTPReply(reader)
		if readErr != nil || !strings.HasPrefix(response, "220") {
			if readErr == nil {
				readErr = errors.New("SMTP STARTTLS was not accepted")
			}
			return "", false, readErr
		}
		return greeting + "; STARTTLS accepted", true, nil
	case "pop3":
		greeting, err = readBoundedLine(reader)
		if err != nil || !strings.HasPrefix(strings.ToUpper(greeting), "+OK") {
			if err == nil {
				err = errors.New("POP3 greeting was not positive")
			}
			return "", false, err
		}
		if _, err = io.WriteString(connection, "CAPA\r\n"); err != nil {
			return "", false, err
		}
		capabilities, readErr := readPOP3Capabilities(reader)
		if readErr != nil {
			return "", false, readErr
		}
		greeting += "; " + capabilities
		if !hasCapability(capabilities, "STLS") {
			return greeting, false, nil
		}
		if _, err := io.WriteString(connection, "STLS\r\n"); err != nil {
			return "", false, err
		}
		response, readErr := readBoundedLine(reader)
		if readErr != nil || !strings.HasPrefix(strings.ToUpper(response), "+OK") {
			if readErr == nil {
				readErr = errors.New("POP3 STLS was not accepted")
			}
			return "", false, readErr
		}
		return greeting + "; STLS accepted", true, nil
	case "imap":
		greeting, err = readBoundedLine(reader)
		if err != nil || !strings.HasPrefix(strings.ToUpper(greeting), "* OK") {
			if err == nil {
				err = errors.New("IMAP greeting was not positive")
			}
			return "", false, err
		}
		if _, err = io.WriteString(connection, "a01 CAPABILITY\r\n"); err != nil {
			return "", false, err
		}
		capabilities, readErr := readIMAPCapabilities(reader)
		if readErr != nil {
			return "", false, readErr
		}
		greeting += "; " + capabilities
		if !hasCapability(capabilities, "STARTTLS") {
			return greeting, false, nil
		}
		if _, err := io.WriteString(connection, "a02 STARTTLS\r\n"); err != nil {
			return "", false, err
		}
		response, readErr := readBoundedLine(reader)
		if readErr != nil || !strings.HasPrefix(strings.ToUpper(response), "A02 OK") {
			if readErr == nil {
				readErr = errors.New("IMAP STARTTLS was not accepted")
			}
			return "", false, readErr
		}
		return greeting + "; STARTTLS accepted", true, nil
	default:
		return "", false, errors.New("unsupported mail protocol")
	}
}

func readSMTPReply(reader *bufio.Reader) (string, error) {
	var lines []string
	code := ""
	for count := 0; count < 100; count++ {
		line, err := readBoundedLine(reader)
		if err != nil {
			return "", err
		}
		if len(line) < 3 {
			return "", errors.New("short SMTP response")
		}
		if code == "" {
			code = line[:3]
		} else if line[:3] != code {
			return "", errors.New("inconsistent SMTP multiline response")
		}
		lines = append(lines, redactMailAddresses(security.Redact(line)))
		if len(line) < 4 || line[3] != '-' {
			return strings.Join(lines, " | "), nil
		}
	}
	return "", errors.New("SMTP response exceeded line limit")
}

func readPOP3Capabilities(reader *bufio.Reader) (string, error) {
	var lines []string
	for count := 0; count < 100; count++ {
		line, err := readBoundedLine(reader)
		if err != nil {
			return "", err
		}
		if line == "." {
			return strings.Join(lines, ","), nil
		}
		lines = append(lines, strings.ToUpper(security.Redact(line)))
	}
	return "", errors.New("POP3 capability response exceeded line limit")
}

func readIMAPCapabilities(reader *bufio.Reader) (string, error) {
	var lines []string
	for count := 0; count < 100; count++ {
		line, err := readBoundedLine(reader)
		if err != nil {
			return "", err
		}
		lines = append(lines, strings.ToUpper(security.Redact(line)))
		if strings.HasPrefix(strings.ToUpper(line), "A01 ") {
			return strings.Join(lines, " | "), nil
		}
	}
	return "", errors.New("IMAP capability response exceeded line limit")
}

func readBoundedLine(reader *bufio.Reader) (string, error) {
	const maxMailLine = 8192
	line := make([]byte, 0, maxMailLine)
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line)+len(fragment) > maxMailLine {
			return "", errors.New("mail response line exceeded 8 KiB")
		}
		line = append(line, fragment...)
		if err == nil {
			return strings.TrimSpace(string(line)), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return "", err
	}
}

func mailResult(task scanner.Task, address netip.Addr, protocol, metadata string, tlsObserved bool, state *tls.ConnectionState) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	certificateNameValid, certificateTrusted, certificateTimeValid := false, false, false
	if tlsObserved && state != nil && len(state.PeerCertificates) > 0 {
		leaf := state.PeerCertificates[0]
		certificateNameValid = leaf.VerifyHostname(task.Target.Host) == nil
		now := time.Now()
		certificateTimeValid = !now.Before(leaf.NotBefore) && !now.After(leaf.NotAfter)
		roots, rootsErr := x509.SystemCertPool()
		if rootsErr != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		intermediates := x509.NewCertPool()
		for _, intermediate := range state.PeerCertificates[1:] {
			intermediates.AddCert(intermediate)
		}
		_, verifyErr := leaf.Verify(x509.VerifyOptions{
			DNSName: task.Target.Host, Roots: roots, Intermediates: intermediates,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, CurrentTime: now,
		})
		certificateTrusted = verifyErr == nil
		metadata += fmt.Sprintf("; certificate_hostname_valid=%t; certificate_chain_trusted_by_audit_host=%t; certificate_valid_at_collection=%t", certificateNameValid, certificateTrusted, certificateTimeValid)
	}
	hostID := stableID("host", task.Target.Host+"|"+address.String())
	serviceID := stableID("service", fmt.Sprintf("%s|%s|%d|%s", task.Target.Host, address, task.Port, protocol))
	evidenceID := stableID("evidence", fmt.Sprintf("mail|%s|%d|%s|%s", address, task.Port, protocol, metadata))
	result.Evidence = append(result.Evidence, report.Evidence{ID: evidenceID, Kind: "mail_tls_metadata", SourceTool: "penta-mail", Summary: "Mail transport greeting and TLS negotiation metadata", Content: redactMailAddresses(security.Redact(metadata)), CollectedAt: time.Now().UTC()})
	service := report.Service{ID: serviceID, Port: task.Port, Protocol: "tcp", State: "open", Name: protocol, Source: "penta-mail", Confidence: 0.98, EvidenceIDs: []string{evidenceID}}
	result.Assets = append(result.Assets, report.Asset{ID: hostID, Type: "host", Name: task.Target.Host, Address: address.String(), Source: "penta-mail", Confidence: 0.98, EvidenceIDs: []string{evidenceID}, Services: []report.Service{service}})
	result.Relations = append(result.Relations, report.Relation{ID: stableID("relation", hostID+"|"+serviceID+"|EXPOSES"), FromID: hostID, ToID: serviceID, Type: report.RelationExposes, Source: "penta-mail", Confidence: 0.98, EvidenceIDs: []string{evidenceID}})
	if !tlsObserved {
		findingID := stableID("finding", "missing-starttls|"+address.String()+"|"+strconv.Itoa(task.Port))
		rationale := "The authorized mail endpoint did not advertise or accept a STARTTLS upgrade, so this probe could not confirm encrypted transport. This observation does not establish how other delivery paths behave."
		result.Findings = append(result.Findings, report.Finding{ID: findingID, Title: "Mail endpoint did not offer STARTTLS", Description: rationale, Rationale: rationale, Category: "email-transport", Severity: "informational", Asset: hostID, Service: serviceID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "penta-mail", Confidence: 0.95, Impact: "Mail clients or peer servers may fall back to plaintext transport on this endpoint.", Remediation: "Confirm the service role and enable STARTTLS where encrypted transport is required."})
		return result
	}
	certID := stableID("certificate", serviceID+"|"+metadata)
	if state != nil && len(state.PeerCertificates) > 0 {
		certificate := state.PeerCertificates[0]
		keyDigest := sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
		certID = "certificate-" + hex.EncodeToString(keyDigest[:10])
		result.Assets = append(result.Assets, report.Asset{ID: certID, Type: "certificate", Name: redactMailAddresses(security.Redact(certificate.Subject.String())), Source: "penta-mail", Confidence: 0.99, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"not_after": certificate.NotAfter.UTC().Format(time.RFC3339), "dns_names": certificate.DNSNames}})
		result.Relations = append(result.Relations, report.Relation{ID: stableID("relation", serviceID+"|"+certID+"|TERMINATES_TLS"), FromID: serviceID, ToID: certID, Type: report.RelationTerminatesTLS, Source: "penta-mail", Confidence: 0.99, EvidenceIDs: []string{evidenceID}})
		if !certificateNameValid {
			rationale := "The presented certificate does not match the authorized mail-service hostname."
			result.Findings = append(result.Findings, report.Finding{ID: stableID("finding", "mail-certificate-name|"+serviceID), Title: "Mail TLS certificate hostname mismatch", Description: rationale, Rationale: rationale, Category: "email-transport", Severity: "medium", Asset: hostID, Service: serviceID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "penta-mail", Confidence: 0.99, Impact: "Mail clients may reject the connection or fail to authenticate the service identity.", Remediation: "Install a certificate whose SAN covers the authorized mail-service hostname."})
		}
		if !certificateTimeValid {
			rationale := "The presented certificate is outside its validity period at collection time."
			result.Findings = append(result.Findings, report.Finding{ID: stableID("finding", "mail-certificate-time|"+serviceID), Title: "Mail TLS certificate is not currently valid", Description: rationale, Rationale: rationale, Category: "email-transport", Severity: "medium", Asset: hostID, Service: serviceID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "penta-mail", Confidence: 0.99, Impact: "Mail clients can reject an expired or not-yet-valid certificate.", Remediation: "Renew or replace the certificate and verify the service clock and deployment."})
		}
		if !certificateTrusted {
			rationale := "The certificate chain was not trusted by the audit host trust store; private organizational trust stores may produce a different result."
			result.Findings = append(result.Findings, report.Finding{ID: stableID("finding", "mail-certificate-chain|"+serviceID), Title: "Mail TLS certificate chain is not trusted by the audit host", Description: rationale, Rationale: rationale, Category: "email-transport", Severity: "low", Asset: hostID, Service: serviceID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "penta-mail", Confidence: 0.9, Impact: "Clients without the required trust anchor may reject the mail service certificate.", Remediation: "Deploy a publicly trusted certificate or distribute the approved organizational trust anchor to clients."})
		}
	}
	if state != nil && state.Version < tls.VersionTLS12 {
		rationale := "The mail endpoint negotiated a TLS version older than TLS 1.2, which lacks modern protocol-level protections."
		result.Findings = append(result.Findings, report.Finding{ID: stableID("finding", "weak-mail-tls|"+serviceID), Title: "Mail service negotiated an outdated TLS version", Description: rationale, Rationale: rationale, Category: "email-transport", Severity: "medium", Asset: hostID, Service: serviceID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "penta-mail", Confidence: 0.99, Impact: "Older TLS versions can expose mail transport to deprecated cryptographic protections.", Remediation: "Disable TLS versions below 1.2 and validate compatibility with mail clients and peer servers."})
	}
	return result
}

func authorize(task scanner.Task, host string, port int, action scope.Action) error {
	return task.AuthorizedScope.Authorize(scope.Request{Host: host, Port: port, Action: action, Category: task.Category, Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()})
}

func waitForDNSRate(ctx context.Context, rate int) error {
	if paced, err := scanner.WaitForAdditionalRequest(ctx); paced || err != nil {
		return err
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

func (adapter MailTLSAdapter) protocolFor(port int) (string, bool) {
	if protocol, ok := mailProtocols[port]; ok {
		return protocol, true
	}
	protocol := strings.ToLower(strings.TrimSpace(adapter.PortProtocols[port]))
	switch protocol {
	case "smtp", "imap", "pop3":
		return protocol, true
	default:
		return "", false
	}
}

type mailHost struct {
	Host           string
	HostsRequested int
}

func (adapter MailTLSAdapter) resolveMailHosts(ctx context.Context, task scanner.Task, protocol string) ([]mailHost, []string, []string, []string, bool, error) {
	if protocol != "smtp" || task.Target.Kind != target.KindDomain {
		return []mailHost{{Host: task.Target.Host, HostsRequested: task.HostsRequested}}, nil, nil, nil, false, nil
	}
	resolver := adapter.MXResolver
	if resolver == nil {
		if compatible, ok := adapter.Resolver.(MXResolver); ok {
			resolver = compatible
		} else {
			resolver = net.DefaultResolver
		}
	}
	records, err := resolver.LookupMX(ctx, task.Target.Host)
	if err != nil && !isDNSNotFound(err) {
		return nil, nil, nil, nil, false, err
	}
	if isDNSNotFound(err) || len(records) == 0 {
		return []mailHost{{Host: task.Target.Host, HostsRequested: task.HostsRequested}}, nil, nil, nil, false, nil
	}
	type normalizedMX struct {
		host string
		pref uint16
	}
	normalized := make([]normalizedMX, 0, len(records))
	invalid := make([]string, 0)
	nullRecord := false
	for _, record := range records {
		if record == nil {
			invalid = append(invalid, "empty MX record")
			continue
		}
		rawHost := strings.TrimSpace(record.Host)
		if rawHost == "." {
			nullRecord = true
			continue
		}
		host := strings.TrimSuffix(strings.ToLower(rawHost), ".")
		if !validDomain(host) {
			invalid = append(invalid, rawHost)
			continue
		}
		normalized = append(normalized, normalizedMX{host: host, pref: record.Pref})
	}
	if len(normalized) == 0 {
		if nullRecord && len(invalid) == 0 {
			return nil, nil, nil, nil, true, nil
		}
		return nil, nil, nil, invalid, false, nil
	}
	sort.Slice(normalized, func(i, j int) bool {
		if normalized[i].pref == normalized[j].pref {
			return normalized[i].host < normalized[j].host
		}
		return normalized[i].pref < normalized[j].pref
	})
	var targets []mailHost
	var scopeSkipped, budgetSkipped []string
	seen := make(map[string]struct{}, len(normalized))
	extraHosts := 0
	for _, record := range normalized {
		if _, exists := seen[record.host]; exists {
			continue
		}
		seen[record.host] = struct{}{}
		sameAsTarget := strings.EqualFold(record.host, task.Target.Host)
		hostsRequested := task.HostsRequested
		if !sameAsTarget {
			hostsRequested += extraHosts + 1
		}
		if len(targets) >= maxMailMXHosts || (!sameAsTarget && hostsRequested > task.AuthorizedScope.Policy.MaxHosts) {
			budgetSkipped = append(budgetSkipped, record.host)
			continue
		}
		probeTask := task
		probeTask.Target.Host = record.host
		probeTask.HostsRequested = hostsRequested
		if authorize(probeTask, record.host, task.Port, scope.ActionActive) != nil {
			scopeSkipped = append(scopeSkipped, record.host)
			continue
		}
		if !sameAsTarget {
			extraHosts++
		}
		targets = append(targets, mailHost{Host: record.host, HostsRequested: hostsRequested})
	}
	return targets, scopeSkipped, budgetSkipped, invalid, false, nil
}

func resolveAuthorizedHost(ctx context.Context, resolver AddressResolver, task scanner.Task, port, maxAddresses, additionalAddressHosts int) ([]netip.Addr, int, int, error) {
	if maxAddresses > maxMailAddresses {
		maxAddresses = maxMailAddresses
	}
	var addresses []netip.Addr
	if address, err := netip.ParseAddr(task.Target.Host); err == nil {
		addresses = []netip.Addr{address.Unmap()}
	} else {
		resolved, err := resolver.LookupNetIP(ctx, "ip", task.Target.Host)
		if err != nil {
			return nil, 0, 0, err
		}
		addresses = resolved
	}
	unique := make(map[netip.Addr]struct{}, len(addresses))
	candidates := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		if !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
			continue
		}
		address = address.Unmap()
		if _, exists := unique[address]; exists {
			continue
		}
		unique[address] = struct{}{}
		candidates = append(candidates, address)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Less(candidates[j]) })
	filtered := make([]netip.Addr, 0, len(addresses))
	denied, budgetSkipped := 0, 0
	for _, address := range candidates {
		if len(filtered) >= maxAddresses {
			budgetSkipped++
			continue
		}
		hostsRequested := task.HostsRequested + additionalAddressHosts + len(filtered)
		if hostsRequested > task.AuthorizedScope.Policy.MaxHosts {
			budgetSkipped++
			continue
		}
		if authorizeMailWithHosts(task, address.String(), port, scope.ActionActive, hostsRequested) != nil {
			denied++
			continue
		}
		filtered = append(filtered, address)
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].Less(filtered[j]) })
	return filtered, denied, budgetSkipped, nil
}

func authorizeMailWithHosts(task scanner.Task, host string, port int, action scope.Action, hostsRequested int) error {
	return task.AuthorizedScope.Authorize(scope.Request{
		Host: host, Port: port, Action: action, Category: task.Category, Method: task.Method,
		Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: hostsRequested, At: time.Now(),
	})
}

func waitForMailProbe(ctx context.Context, pacer MailProbePacer, rate int) error {
	if paced, err := scanner.WaitForAdditionalRequest(ctx); paced || err != nil {
		return err
	}
	if pacer != nil {
		return pacer.Wait(ctx)
	}
	if rate < 1 {
		rate = 1
	}
	interval := time.Second / time.Duration(rate)
	if interval < time.Millisecond {
		interval = time.Millisecond
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func appendMailMXRelation(result *scanner.ModuleResult, domain, mxHost string, observed scanner.ModuleResult) {
	domainID := stableID("domain", domain)
	for _, asset := range observed.Assets {
		if asset.Type != "host" || asset.Name != mxHost {
			continue
		}
		found := false
		for index := range result.Assets {
			if result.Assets[index].ID == domainID {
				result.Assets[index].EvidenceIDs = uniqueSorted(append(result.Assets[index].EvidenceIDs, asset.EvidenceIDs...))
				found = true
				break
			}
		}
		if !found {
			result.Assets = append(result.Assets, report.Asset{ID: domainID, Type: "domain", Name: domain, Address: domain, Source: "penta-mail", Confidence: 0.99, EvidenceIDs: append([]string(nil), asset.EvidenceIDs...)})
		}
		for _, evidenceID := range asset.EvidenceIDs {
			relation := report.Relation{
				ID:     stableID("relation", domainID+"|"+asset.ID+"|MX|"+evidenceID),
				FromID: domainID, ToID: asset.ID, Type: report.RelationConnectsTo, Source: "penta-mail",
				Confidence: 0.99, EvidenceIDs: []string{evidenceID},
			}
			duplicate := false
			for _, existing := range result.Relations {
				if existing.ID == relation.ID {
					duplicate = true
					break
				}
			}
			if !duplicate {
				result.Relations = append(result.Relations, relation)
			}
		}
	}
}

func marshalMailJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	var decoded any
	if json.Unmarshal(encoded, &decoded) == nil {
		if object, ok := decoded.(map[string]any); ok {
			decoded = security.RedactMap(object)
		}
		if safe, marshalErr := json.Marshal(decoded); marshalErr == nil {
			return string(safe)
		}
	}
	return security.Redact(string(encoded))
}

func digestMail(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func classifyNetworkError(ctx context.Context, action string, err error) scanner.ModuleResult {
	if errors.Is(ctx.Err(), context.Canceled) {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: action + " was cancelled"}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: action + " exceeded its task timeout"}
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: action + " timed out"}
	}
	return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: action + " failed"}
}

func mailFinding(host, assetID, evidenceID, title, severity, rationale, remediation string, confidence float64) report.Finding {
	return report.Finding{ID: stableID("finding", host+"|"+title), Title: title, Description: rationale, Rationale: rationale, Category: "email-authentication", Severity: severity, Asset: assetID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "penta-email-dns", Confidence: confidence, Impact: rationale, Remediation: remediation}
}

func prefixedTXT(records []string, prefix string) []string {
	var result []string
	for _, record := range records {
		trimmed := strings.TrimSpace(record)
		if strings.HasPrefix(strings.ToLower(trimmed), prefix) {
			result = append(result, trimmed)
		}
	}
	return uniqueSorted(result)
}

func spfAllQualifier(record string) string {
	for _, part := range strings.Fields(strings.ToLower(record)) {
		if part == "all" {
			return "+"
		}
		if len(part) == 4 && part[1:] == "all" && strings.ContainsRune("+~-?", rune(part[0])) {
			return part[:1]
		}
	}
	return ""
}

func dmarcPolicy(record string) string {
	for _, part := range strings.Split(strings.ToLower(record), ";") {
		key, value, found := strings.Cut(strings.TrimSpace(part), "=")
		if found && strings.TrimSpace(key) == "p" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func hasCapability(value, capability string) bool {
	for _, line := range strings.Split(strings.ToUpper(value), "|") {
		for _, field := range strings.Fields(line) {
			field = strings.Trim(field, ",;[]()")
			if len(field) >= 4 && field[0] >= '0' && field[0] <= '9' && field[1] >= '0' && field[1] <= '9' && field[2] >= '0' && field[2] <= '9' {
				field = field[4:]
			}
			if field == capability {
				return true
			}
		}
	}
	return false
}

func tlsVersionName(version uint16) string {
	switch version {
	case tls.VersionTLS10:
		return "TLSv1.0"
	case tls.VersionTLS11:
		return "TLSv1.1"
	case tls.VersionTLS12:
		return "TLSv1.2"
	case tls.VersionTLS13:
		return "TLSv1.3"
	default:
		return "unknown"
	}
}

func redactMailAddresses(value string) string {
	return emailAddressPattern.ReplaceAllString(value, "[REDACTED_EMAIL]")
}

func isDNSNotFound(err error) bool {
	var dnsError *net.DNSError
	return errors.As(err, &dnsError) && dnsError.IsNotFound
}

func validDomain(value string) bool {
	if value == "" || len(value) > 253 || strings.ContainsAny(value, " /:\\") {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(value, "."), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '-') {
				return false
			}
		}
	}
	return true
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

func stableID(prefix, value string) string {
	sum := sha256.Sum256([]byte(value))
	return prefix + "-" + hex.EncodeToString(sum[:10])
}
