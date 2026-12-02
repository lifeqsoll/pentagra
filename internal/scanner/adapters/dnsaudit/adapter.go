package dnsaudit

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

	dnswire "github.com/miekg/dns"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

var (
	dnssecTypes = []uint16{
		dnswire.TypeA, dnswire.TypeAAAA, dnswire.TypeCNAME, dnswire.TypeNS,
		dnswire.TypeMX, dnswire.TypeTXT, dnswire.TypeCAA, dnswire.TypeSOA,
	}
	ErrTransferLimit = errors.New("AXFR response exceeded configured limits")
)

const (
	maxAXFRRecords           = 512
	maxAXFRBytes             = 1 << 20
	maxAXFRResolvedAddresses = 16
)

type Pacer interface{ Wait(context.Context) error }

type DNSSECExchange interface {
	ExchangeContext(context.Context, *dnswire.Msg, string) (*dnswire.Msg, time.Duration, error)
}

type AddressResolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type TransferLimits struct {
	MaxRecords int
	MaxBytes   int
}

type TransferSummary struct {
	Accepted bool
	Complete bool
	Records  int
	Bytes    int
	Types    map[string]int
}

type AXFRTransfer interface {
	Transfer(context.Context, string, string, TransferLimits) (TransferSummary, error)
}

type DNSSECAdapter struct {
	ResolverAddress string
	Exchange        DNSSECExchange
	TCPExchange     DNSSECExchange
	Pacer           Pacer
}

type AXFRAdapter struct {
	Resolver AddressResolver
	Transfer AXFRTransfer
	Pacer    Pacer
}

func (adapter DNSSECAdapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "DNSSEC audit was cancelled before execution"}
	}
	if task.Action != scope.ActionPassive || task.Category != "dns" || task.Method != "DNSSEC_CHECK" || task.Target.Kind != target.KindDomain {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "DNSSEC audit requires a scoped passive domain query"}
	}
	host := normalizeDomain(task.Target.Host)
	if host == "" || !validDomain(host) {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "DNSSEC target is not a valid domain name"}
	}
	if err := authorize(task, host, 0, scope.ActionPassive); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "DNSSEC target is outside the authorized scope"}
	}
	resolverAddress := strings.TrimSpace(adapter.ResolverAddress)
	if resolverAddress == "" {
		var err error
		resolverAddress, err = configuredResolverAddress()
		if err != nil {
			return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "configured DNS resolver is unavailable"}
		}
	}
	if !validResolverAddress(resolverAddress) {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "configured DNS resolver address is invalid"}
	}
	exchange := adapter.Exchange
	if exchange == nil {
		exchange = &dnswire.Client{Net: "udp", Timeout: 5 * time.Second}
	}
	tcpExchange := adapter.TCPExchange
	if tcpExchange == nil {
		tcpExchange = &dnswire.Client{Net: "tcp", Timeout: 5 * time.Second}
	}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	domainID := stableID("domain", host)
	result.Assets = append(result.Assets, report.Asset{ID: domainID, Type: "domain", Name: host, Address: host, Source: "penta-dnssec", Confidence: 1})
	var successes, failures int
	var failedTypes []string
	for _, rrType := range dnssecTypes {
		if err := waitProbe(ctx, adapter.Pacer, task.Rate); err != nil {
			return classifyContextFailure(ctx, "DNSSEC collection", err)
		}
		query := new(dnswire.Msg)
		query.SetQuestion(dnswire.Fqdn(host), rrType)
		query.RecursionDesired = true
		query.SetEdns0(1232, true)
		response, _, err := exchange.ExchangeContext(ctx, query, resolverAddress)
		if err != nil {
			if ctx.Err() != nil {
				return classifyContextFailure(ctx, "DNSSEC resolver query", err)
			}
			failures++
			failedTypes = append(failedTypes, dnswire.TypeToString[rrType])
			continue
		}
		if response != nil && response.Truncated {
			if err := waitProbe(ctx, adapter.Pacer, task.Rate); err != nil {
				return classifyContextFailure(ctx, "DNSSEC TCP retry", err)
			}
			response, _, err = tcpExchange.ExchangeContext(ctx, query, resolverAddress)
			if err != nil {
				if ctx.Err() != nil {
					return classifyContextFailure(ctx, "DNSSEC TCP retry", err)
				}
				failures++
				failedTypes = append(failedTypes, dnswire.TypeToString[rrType])
				continue
			}
		}
		if !validDNSSECReply(query, response) {
			failures++
			failedTypes = append(failedTypes, dnswire.TypeToString[rrType])
			continue
		}
		if response.Truncated || (response.Rcode != dnswire.RcodeSuccess && response.Rcode != dnswire.RcodeNameError) {
			failures++
			failedTypes = append(failedTypes, dnswire.TypeToString[rrType])
			continue
		}
		signatures := relevantSignatures(response.Answer, query.Question[0])
		status := dnssecReplyStatus(response, signatures)
		content, _ := json.Marshal(map[string]any{
			"query_type": dnswire.TypeToString[rrType], "status": status,
			"resolver_ad_assertion": response.AuthenticatedData, "signatures_observed": signatures,
			"answer_count": len(response.Answer),
		})
		evidenceID := stableID("evidence", host+"|dnssec|"+dnswire.TypeToString[rrType]+"|"+string(content))
		result.Evidence = append(result.Evidence, report.Evidence{
			ID: evidenceID, Kind: "dnssec_status", SourceTool: "penta-dnssec",
			Summary: "DNSSEC status reported by the configured recursive resolver; response values are omitted",
			Content: security.Redact(string(content)), CollectedAt: time.Now().UTC(),
		})
		result.Assets[0].EvidenceIDs = append(result.Assets[0].EvidenceIDs, evidenceID)
		successes++
	}
	if failures > 0 {
		result.Status = report.ExecutionPartial
		result.Reason = fmt.Sprintf("DNSSEC resolver returned usable responses for %d of %d record types; query or response failures: %s", successes, len(dnssecTypes), strings.Join(failedTypes, ", "))
	}
	if successes == 0 {
		result.Status = report.ExecutionFailedStart
		result.Reason = "DNSSEC resolver returned no usable responses for the fixed record-type set"
		result.Assets = nil
	}
	return result
}

func (adapter AXFRAdapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "AXFR audit was cancelled before execution"}
	}
	if task.Action != scope.ActionActive || task.Category != "dns" || task.Method != "DNS_AXFR" || task.Port != 53 || (task.Target.Kind != target.KindDomain && task.Target.Kind != target.KindAddress) {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "AXFR requires an explicitly scoped DNS nameserver on TCP port 53"}
	}
	zone, zoneErr := ValidateAXFRZone(task.AXFRZone)
	if zoneErr != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "AXFR requires one explicit valid --axfr-zone value"}
	}
	if err := authorize(task, task.Target.Host, 53, scope.ActionActive); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "AXFR nameserver is outside the authorized scope"}
	}
	if err := authorize(task, zone, 53, scope.ActionActive); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "AXFR zone is outside the authorized scope"}
	}
	resolver := adapter.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addresses, err := resolveNameserver(ctx, resolver, task.Target.Host)
	if err != nil {
		if ctx.Err() != nil {
			return classifyContextFailure(ctx, "resolve AXFR nameserver", err)
		}
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "AXFR nameserver could not be resolved"}
	}
	var address string
	for _, candidate := range addresses {
		if authorize(task, candidate.String(), 53, scope.ActionActive) == nil {
			address = net.JoinHostPort(candidate.String(), "53")
			break
		}
	}
	if address == "" {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "no resolved AXFR nameserver address is explicitly authorized"}
	}
	if err := waitProbe(ctx, adapter.Pacer, task.Rate); err != nil {
		return classifyContextFailure(ctx, "AXFR connection", err)
	}
	transfer := adapter.Transfer
	if transfer == nil {
		transfer = wireAXFRTransfer{}
	}
	summary, err := transfer.Transfer(ctx, address, dnswire.Fqdn(zone), TransferLimits{MaxRecords: maxAXFRRecords, MaxBytes: maxAXFRBytes})
	if err != nil {
		if errors.Is(err, ErrTransferLimit) {
			if summary.Accepted && !summary.Complete && validTransferSummary(summary, false) {
				return partialAXFRResult(task, zone, address, summary, "AXFR was accepted, but collection stopped at the configured record or byte limit before completion")
			}
			return scanner.ModuleResult{Status: report.ExecutionFailedOutputLimit, Reason: "AXFR response exceeded the 512-record or 1 MiB limit; no transfer finding was recorded"}
		}
		if ctx.Err() != nil {
			return classifyContextFailure(ctx, "AXFR transfer", err)
		}
		if summary.Accepted && !summary.Complete && validTransferSummary(summary, false) {
			return partialAXFRResult(task, zone, address, summary, "AXFR was accepted, but the response ended before a complete bounded transfer could be validated")
		}
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "AXFR transfer failed before a complete bounded response was validated"}
	}
	if summary.Complete {
		if !summary.Accepted || !validTransferSummary(summary, true) {
			return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "AXFR response summary was malformed"}
		}
		serverIP, _, _ := net.SplitHostPort(address)
		return normalizeAXFR(task, zone, serverIP, summary)
	}
	if summary.Accepted && validTransferSummary(summary, false) {
		return partialAXFRResult(task, zone, address, summary, "AXFR response was accepted but ended before a complete bounded transfer could be validated")
	}
	return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "AXFR response did not contain one complete bounded zone transfer"}
}

func partialAXFRResult(task scanner.Task, zone, address string, summary TransferSummary, reason string) scanner.ModuleResult {
	serverIP, _, _ := net.SplitHostPort(address)
	result := normalizeAXFR(task, zone, serverIP, summary)
	result.Status = report.ExecutionPartial
	result.Reason = reason
	return result
}

func validTransferSummary(summary TransferSummary, complete bool) bool {
	if summary.Records < 1 || summary.Records > maxAXFRRecords || summary.Bytes < 0 || summary.Bytes > maxAXFRBytes {
		return false
	}
	if complete && (summary.Records < 2 || !summary.Complete) {
		return false
	}
	total := 0
	for recordType, count := range summary.Types {
		if !validRRTypeLabel(recordType) || count < 0 || count > summary.Records {
			return false
		}
		total += count
	}
	return total == summary.Records
}

func ValidateAXFRZone(value string) (string, error) {
	zone := normalizeDomain(value)
	if !validDomain(zone) {
		return "", fmt.Errorf("AXFR zone must be one valid DNS domain")
	}
	return zone, nil
}

func normalizeAXFR(task scanner.Task, zone, serverIP string, summary TransferSummary) scanner.ModuleResult {
	zoneID := stableID("domain", zone)
	serverID := stableID("host", serverIP)
	serviceID := stableID("service", serverIP+"|tcp|53|dns")
	evidenceID := stableID("evidence", zone+"|axfr|"+serverIP+"|"+fmt.Sprint(summary.Records)+"|"+fmt.Sprint(summary.Bytes))
	types := make(map[string]int, len(summary.Types))
	for name, count := range summary.Types {
		types[name] = count
	}
	content, _ := json.Marshal(map[string]any{
		"zone": zone, "nameserver": security.Redact(task.Target.Host), "server_ip": serverIP,
		"transfer_accepted": summary.Accepted, "transfer_complete": summary.Complete,
		"record_count": summary.Records, "record_count_is_lower_bound": !summary.Complete,
		"encoded_bytes_counted": summary.Bytes, "record_type_counts": types,
		"record_owners_and_values": "omitted",
	})
	rationale := "The explicitly selected nameserver completed an AXFR for the authorized zone, disclosing its DNS records to an unauthenticated requester."
	title := "DNS zone transfer is available to the audit client"
	severity := "high"
	impact := "An unauthorized requester can retrieve the authorized DNS zone contents, which may disclose hostnames and service structure."
	if !summary.Complete {
		title = "DNS zone transfer was accepted before collection reached its limit"
		rationale = "The explicitly selected nameserver returned the opening SOA and part of an AXFR response, but the audit stopped before validating the closing SOA. This confirms that the transfer request was accepted without proving the entire zone was returned."
		severity = "medium"
		impact = "The nameserver disclosed at least the bounded metadata counted in the evidence; complete zone exposure was not confirmed."
	}
	evidenceSummary := "A complete bounded AXFR was received; individual record owners and values are omitted"
	if !summary.Complete {
		evidenceSummary = "AXFR was accepted but collection is partial; individual record owners and values are omitted"
	}
	findingID := stableID("finding", "dns-axfr|"+zone+"|"+serverIP)
	result := scanner.ModuleResult{
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{
			{ID: zoneID, Type: "domain", Name: zone, Address: zone, Source: "penta-dns-axfr", Confidence: 1, EvidenceIDs: []string{evidenceID}},
			{ID: serverID, Type: "host", Name: security.Redact(task.Target.Host), Address: serverIP, Source: "penta-dns-axfr", Confidence: 1, EvidenceIDs: []string{evidenceID}, Services: []report.Service{{ID: serviceID, Port: 53, Protocol: "tcp", State: "open", Name: "dns", Source: "penta-dns-axfr", Confidence: 1, EvidenceIDs: []string{evidenceID}}}},
		},
		Evidence: []report.Evidence{{ID: evidenceID, Kind: "dns_axfr_summary", SourceTool: "penta-dns-axfr", Summary: evidenceSummary, Content: security.Redact(string(content)), CollectedAt: time.Now().UTC()}},
		Findings: []report.Finding{{ID: findingID, Title: title, Description: rationale, Rationale: rationale, Category: "dns-exposure", Severity: severity, Asset: serverID, Service: serviceID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "penta-dns-axfr", Confidence: 1, Impact: impact, Remediation: "Restrict AXFR to designated secondary nameservers using the DNS server's transfer ACL and authenticate transfers with TSIG where supported."}},
		Relations: []report.Relation{
			{ID: stableID("relation", zoneID+"|"+serverID+"|CONNECTS_TO"), FromID: zoneID, ToID: serverID, Type: report.RelationConnectsTo, Source: "penta-dns-axfr", Confidence: 1, EvidenceIDs: []string{evidenceID}},
			{ID: stableID("relation", serverID+"|"+findingID+"|EXPOSES"), FromID: serverID, ToID: findingID, Type: report.RelationExposes, Source: "penta-dns-axfr", Confidence: 1, EvidenceIDs: []string{evidenceID}},
		},
	}
	return result
}

func validDNSSECReply(query, response *dnswire.Msg) bool {
	if response == nil || response.Id != query.Id || len(response.Question) != 1 || len(query.Question) != 1 {
		return false
	}
	return strings.EqualFold(response.Question[0].Name, query.Question[0].Name) && response.Question[0].Qtype == query.Question[0].Qtype && response.Question[0].Qclass == query.Question[0].Qclass
}

func relevantSignatures(records []dnswire.RR, question dnswire.Question) bool {
	for _, record := range records {
		signature, ok := record.(*dnswire.RRSIG)
		if ok && strings.EqualFold(signature.Hdr.Name, question.Name) && signature.TypeCovered == question.Qtype {
			return true
		}
	}
	return false
}

func dnssecReplyStatus(response *dnswire.Msg, signatureObserved bool) string {
	if response.AuthenticatedData {
		return "resolver_asserted_validated"
	}
	if signatureObserved {
		return "signature_observed_not_validated_by_resolver"
	}
	if response.Rcode == dnswire.RcodeNameError {
		return "name_not_found_validation_not_asserted"
	}
	if len(response.Answer) == 0 {
		return "no_answer_validation_not_asserted"
	}
	return "no_signature_observed_validation_not_asserted"
}

func configuredResolverAddress() (string, error) {
	configuration, err := dnswire.ClientConfigFromFile("/etc/resolv.conf")
	if err != nil || len(configuration.Servers) == 0 {
		return "", fmt.Errorf("read configured resolver")
	}
	port := configuration.Port
	if port == "" {
		port = "53"
	}
	if net.ParseIP(configuration.Servers[0]) == nil {
		return "", fmt.Errorf("configured resolver must be an IP address")
	}
	return net.JoinHostPort(configuration.Servers[0], port), nil
}

func validResolverAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || net.ParseIP(host) == nil {
		return false
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return false
	}
	return true
}

func resolveNameserver(ctx context.Context, resolver AddressResolver, host string) ([]netip.Addr, error) {
	if address, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{address.Unmap()}, nil
	}
	addresses, err := resolver.LookupNetIP(ctx, "ip", dnswire.Fqdn(normalizeDomain(host)))
	if err != nil {
		return nil, err
	}
	seen := make(map[netip.Addr]struct{})
	unique := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		if !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
			continue
		}
		address = address.Unmap()
		if _, ok := seen[address]; ok {
			continue
		}
		seen[address] = struct{}{}
		unique = append(unique, address)
	}
	sort.Slice(unique, func(i, j int) bool { return unique[i].Less(unique[j]) })
	if len(unique) > maxAXFRResolvedAddresses {
		unique = unique[:maxAXFRResolvedAddresses]
	}
	if len(unique) == 0 {
		return nil, fmt.Errorf("nameserver has no usable address")
	}
	return unique, nil
}

func authorize(task scanner.Task, host string, port int, action scope.Action) error {
	return task.AuthorizedScope.Authorize(scope.Request{Host: host, Port: port, Action: action, Category: task.Category, Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()})
}

func waitProbe(ctx context.Context, pacer Pacer, rate int) error {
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

func classifyContextFailure(ctx context.Context, action string, err error) scanner.ModuleResult {
	if errors.Is(ctx.Err(), context.Canceled) {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: action + " was cancelled"}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: action + " exceeded its configured timeout"}
	}
	return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: action + " failed"}
}

func normalizeDomain(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func validDomain(host string) bool {
	if host == "" || len(host) > 253 || strings.Contains(host, "/") || strings.Contains(host, ":") {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' {
				return false
			}
		}
	}
	return true
}

func validRRTypeLabel(value string) bool {
	if value == "" || len(value) > 10 {
		return false
	}
	for _, char := range value {
		if (char < 'A' || char > 'Z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func stableID(prefix, value string) string {
	sum := sha256.Sum256([]byte(value))
	return prefix + "-" + hex.EncodeToString(sum[:10])
}

type wireAXFRTransfer struct{}

func (wireAXFRTransfer) Transfer(ctx context.Context, address, zone string, limits TransferLimits) (TransferSummary, error) {
	if limits.MaxRecords < 2 || limits.MaxBytes < 512 || !validDomain(normalizeDomain(zone)) {
		return TransferSummary{}, fmt.Errorf("invalid AXFR transfer bounds or zone")
	}
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return TransferSummary{}, err
	}
	stopClose := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer func() {
		stopClose()
		_ = connection.Close()
	}()
	if deadline, ok := ctx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	}
	stream := &dnswire.Conn{Conn: connection}
	query := new(dnswire.Msg)
	query.SetQuestion(dnswire.Fqdn(normalizeDomain(zone)), dnswire.TypeAXFR)
	query.RecursionDesired = false
	query.Id = dnswire.Id()
	if err := stream.WriteMsg(query); err != nil {
		return TransferSummary{}, err
	}
	summary := TransferSummary{Types: make(map[string]int)}
	var firstSOA *dnswire.SOA
	for {
		if err := ctx.Err(); err != nil {
			return TransferSummary{}, err
		}
		response, err := stream.ReadMsg()
		if err != nil {
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
			return summary, err
		}
		if response.Id != query.Id || response.Rcode != dnswire.RcodeSuccess || !response.Authoritative || len(response.Answer) == 0 {
			return TransferSummary{}, fmt.Errorf("invalid AXFR response envelope")
		}
		if !summary.Accepted && len(response.Answer) > 0 {
			first, ok := response.Answer[0].(*dnswire.SOA)
			owner := normalizeDomain(strings.TrimSuffix(response.Answer[0].Header().Name, "."))
			if ok && owner == normalizeDomain(zone) && response.Answer[0].Header().Class == dnswire.ClassINET {
				summary.Accepted = true
				firstSOA = first
			}
		}
		encodedBytes := response.Len()
		if summary.Bytes+encodedBytes > limits.MaxBytes {
			if summary.Accepted {
				if summary.Records == 0 {
					summary.Records = 1
					summary.Types["SOA"] = 1
				}
				summary.Bytes = limits.MaxBytes
			}
			return summary, ErrTransferLimit
		}
		summary.Bytes += encodedBytes
		for index, record := range response.Answer {
			owner := normalizeDomain(strings.TrimSuffix(record.Header().Name, "."))
			if (owner != normalizeDomain(zone) && !strings.HasSuffix(owner, "."+normalizeDomain(zone))) || record.Header().Class != dnswire.ClassINET {
				return TransferSummary{}, fmt.Errorf("AXFR answer contains an owner outside the requested zone")
			}
			if summary.Records >= limits.MaxRecords {
				return summary, ErrTransferLimit
			}
			typeName := dnswire.TypeToString[record.Header().Rrtype]
			if typeName == "" {
				typeName = fmt.Sprintf("TYPE%d", record.Header().Rrtype)
			}
			soa, isSOA := record.(*dnswire.SOA)
			if summary.Records == 0 {
				if !isSOA || owner != normalizeDomain(zone) {
					return TransferSummary{}, fmt.Errorf("AXFR response does not start with the zone SOA")
				}
				firstSOA = soa
				summary.Accepted = true
			}
			summary.Records++
			summary.Types[typeName]++
			if summary.Records == 1 {
				continue
			}
			if isSOA && owner == normalizeDomain(zone) && firstSOA != nil && sameSOA(firstSOA, soa) {
				if index != len(response.Answer)-1 {
					return TransferSummary{}, fmt.Errorf("AXFR closing SOA is not the final record")
				}
				summary.Complete = true
				return summary, nil
			}
		}
	}
}

func sameSOA(first, last *dnswire.SOA) bool {
	if first == nil || last == nil {
		return false
	}
	return strings.EqualFold(first.Hdr.Name, last.Hdr.Name) && first.Hdr.Class == last.Hdr.Class &&
		strings.EqualFold(first.Ns, last.Ns) && strings.EqualFold(first.Mbox, last.Mbox) &&
		first.Serial == last.Serial && first.Refresh == last.Refresh && first.Retry == last.Retry &&
		first.Expire == last.Expire && first.Minttl == last.Minttl
}
