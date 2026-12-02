package dnsaudit

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	dnswire "github.com/miekg/dns"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestDNSSECAdapterRequestsFixedTypesWithDNSSECEnabledAndStoresNoRecordValues(t *testing.T) {
	exchange := &recordingDNSExchange{}
	task := dnsAuditTask("dnssec-audit", scope.ActionPassive, "DNSSEC_CHECK", "example.test", 0)
	result := (DNSSECAdapter{ResolverAddress: "192.0.2.53:53", Exchange: exchange, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(exchange.queries) != len(dnssecTypes) {
		t.Fatalf("DNSSEC audit result=%#v queries=%d", result, len(exchange.queries))
	}
	for index, query := range exchange.queries {
		if query.Question[0].Qtype != dnssecTypes[index] || query.Question[0].Name != "example.test." || query.IsEdns0() == nil || !query.IsEdns0().Do() {
			t.Fatalf("query %d did not request the expected scoped DNSSEC metadata: %#v", index, query)
		}
	}
	for _, evidence := range result.Evidence {
		if strings.Contains(evidence.Content, "must-not-store") {
			t.Fatalf("DNSSEC response data leaked into evidence: %#v", evidence)
		}
	}
	if len(result.Assets) != 1 || result.Assets[0].Name != "example.test" || len(result.Assets[0].EvidenceIDs) == 0 {
		t.Fatalf("DNSSEC result lacks graph-ready domain evidence: %#v", result)
	}
}

func TestDNSSECAdapterReportsPartialAndRedactedResolverErrors(t *testing.T) {
	exchange := &recordingDNSExchange{failType: dnswire.TypeTXT, err: errors.New("resolver rejected query with token=do-not-report")}
	task := dnsAuditTask("dnssec-audit", scope.ActionPassive, "DNSSEC_CHECK", "example.test", 0)
	result := (DNSSECAdapter{ResolverAddress: "192.0.2.53:53", Exchange: exchange, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "TXT") || strings.Contains(result.Reason, "do-not-report") {
		t.Fatalf("DNSSEC partial status/error redaction = %#v", result)
	}
}

func TestDNSSECAdapterDeniesOutOfScopeDomainBeforeQuery(t *testing.T) {
	exchange := &recordingDNSExchange{}
	task := dnsAuditTask("dnssec-audit", scope.ActionPassive, "DNSSEC_CHECK", "outside.test", 0)
	result := (DNSSECAdapter{ResolverAddress: "192.0.2.53:53", Exchange: exchange, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || len(exchange.queries) != 0 {
		t.Fatalf("out-of-scope DNSSEC query was not denied before exchange: result=%#v queries=%d", result, len(exchange.queries))
	}
}

func TestDNSSECAdapterTreatsUnobservedSignaturesAsMetadataNotAFinding(t *testing.T) {
	exchange := &recordingDNSExchange{omitAnswer: true, notAuthenticated: true}
	task := dnsAuditTask("dnssec-audit", scope.ActionPassive, "DNSSEC_CHECK", "example.test", 0)
	result := (DNSSECAdapter{ResolverAddress: "192.0.2.53:53", Exchange: exchange, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 0 || len(result.Evidence) != len(dnssecTypes) {
		t.Fatalf("absence of DNSSEC metadata should remain a status, not a vulnerability: %#v", result)
	}
	for _, evidence := range result.Evidence {
		if strings.Contains(evidence.Content, "no_answer_validation_not_asserted") == false || strings.Contains(evidence.Content, "value") {
			t.Fatalf("DNSSEC evidence should contain status only: %#v", evidence)
		}
	}
}

func TestDNSSECAdapterRejectsMalformedReplyEnvelope(t *testing.T) {
	exchange := &recordingDNSExchange{malformed: true}
	task := dnsAuditTask("dnssec-audit", scope.ActionPassive, "DNSSEC_CHECK", "example.test", 0)
	result := (DNSSECAdapter{ResolverAddress: "192.0.2.53:53", Exchange: exchange, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionFailedStart || len(result.Evidence) != 0 {
		t.Fatalf("malformed DNS response should fail explicitly without evidence: %#v", result)
	}
}

func TestDNSSECAdapterRetriesTruncatedUDPAnswerOverTCP(t *testing.T) {
	udp := &recordingDNSExchange{truncatedType: dnswire.TypeA}
	tcp := &recordingDNSExchange{}
	task := dnsAuditTask("dnssec-audit", scope.ActionPassive, "DNSSEC_CHECK", "example.test", 0)
	result := (DNSSECAdapter{ResolverAddress: "192.0.2.53:53", Exchange: udp, TCPExchange: tcp, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(udp.queries) != len(dnssecTypes) || len(tcp.queries) != 1 || tcp.queries[0].Question[0].Qtype != dnswire.TypeA || tcp.queries[0].IsEdns0() == nil || !tcp.queries[0].IsEdns0().Do() {
		t.Fatalf("truncated DNSSEC response was not retried over TCP: result=%#v udp=%d tcp=%#v", result, len(udp.queries), tcp.queries)
	}
}

func TestAXFRAdapterMakesOneBoundedRequestAndStoresOnlyAggregateEvidence(t *testing.T) {
	transfer := &recordingAXFR{summary: TransferSummary{Accepted: true, Complete: true, Records: 7, Bytes: 912, Types: map[string]int{"A": 2, "MX": 1, "SOA": 2, "TXT": 2}}}
	var resolvedNames []string
	task := dnsAuditTask("dns-zone-transfer", scope.ActionActive, "DNS_AXFR", "ns.example.test", 53)
	task.AXFRZone = "example.test"
	result := (AXFRAdapter{Resolver: fixedAddressResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.53")}, names: &resolvedNames}, Transfer: transfer, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(transfer.calls) != 1 || len(result.Findings) != 1 {
		t.Fatalf("authorized AXFR result=%#v calls=%d", result, len(transfer.calls))
	}
	if transfer.calls[0].address != "192.0.2.53:53" || transfer.calls[0].zone != "example.test." || transfer.calls[0].limits.MaxRecords == 0 || transfer.calls[0].limits.MaxBytes == 0 {
		t.Fatalf("AXFR request was not exact and bounded: %#v", transfer.calls[0])
	}
	if len(resolvedNames) != 1 || resolvedNames[0] != "ns.example.test." {
		t.Fatalf("nameserver lookup was not absolute and exact: %v", resolvedNames)
	}
	for _, evidence := range result.Evidence {
		if strings.Contains(evidence.Content, "private-owner.example.test") || strings.Contains(evidence.Content, "secret-zone-value") {
			t.Fatalf("raw zone data leaked into evidence: %#v", evidence)
		}
	}
	if len(result.Relations) < 2 {
		t.Fatalf("AXFR result lacks graph relations: %#v", result.Relations)
	}
	if err := report.WriteJSON(&bytes.Buffer{}, report.Report{ID: "axfr-fixture", GeneratedAt: time.Now().UTC(), Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations}); err != nil {
		t.Fatalf("AXFR graph entities do not validate for reports: %v", err)
	}
}

func TestAXFRAdapterRequiresExplicitScopeForResolvedNameserverIP(t *testing.T) {
	transfer := &recordingAXFR{summary: TransferSummary{Complete: true, Records: 2, Bytes: 100}}
	task := dnsAuditTask("dns-zone-transfer", scope.ActionActive, "DNS_AXFR", "ns.example.test", 53)
	task.AXFRZone = "example.test"
	task.AuthorizedScope.Targets.IPs = nil
	result := (AXFRAdapter{Resolver: fixedAddressResolver{addresses: []netip.Addr{netip.MustParseAddr("198.51.100.7")}}, Transfer: transfer, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || len(transfer.calls) != 0 {
		t.Fatalf("AXFR connected to an unauthorized resolved IP: result=%#v calls=%d", result, len(transfer.calls))
	}
}

func TestAXFRAdapterChecksZoneScopeBeforeResolutionOrTransfer(t *testing.T) {
	transfer := &recordingAXFR{summary: TransferSummary{Complete: true, Records: 2, Bytes: 100}}
	task := dnsAuditTask("dns-zone-transfer", scope.ActionActive, "DNS_AXFR", "ns.example.test", 53)
	task.AXFRZone = "outside.test"
	result := (AXFRAdapter{Resolver: fixedAddressResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.53")}}, Transfer: transfer, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || len(transfer.calls) != 0 {
		t.Fatalf("out-of-scope zone transfer was not denied: result=%#v calls=%d", result, len(transfer.calls))
	}
}

func TestAXFRAdapterReportsAcceptedButCappedTransferAndDoesNotReportRejectedTransfer(t *testing.T) {
	transfer := &recordingAXFR{summary: TransferSummary{Accepted: true, Records: 2, Bytes: 300, Types: map[string]int{"SOA": 1, "A": 1}}, err: ErrTransferLimit}
	task := dnsAuditTask("dns-zone-transfer", scope.ActionActive, "DNS_AXFR", "ns.example.test", 53)
	task.AXFRZone = "example.test"
	result := (AXFRAdapter{Resolver: fixedAddressResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.53")}}, Transfer: transfer, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || len(result.Findings) != 1 || !strings.Contains(result.Findings[0].Title, "before collection reached its limit") {
		t.Fatalf("accepted but capped AXFR was not reported as partial exposure: %#v", result)
	}
	if len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Summary, "partial") || strings.Contains(result.Evidence[0].Summary, "complete") {
		t.Fatalf("partial AXFR evidence overstates transfer completeness: %#v", result.Evidence)
	}
	transfer = &recordingAXFR{err: ErrTransferLimit}
	result = (AXFRAdapter{Resolver: fixedAddressResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.53")}}, Transfer: transfer, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if result.Status != report.ExecutionFailedOutputLimit || len(result.Findings) != 0 || len(result.Assets) != 0 {
		t.Fatalf("AXFR limit before acceptance should not create a finding: %#v", result)
	}
}

func TestAXFRAdapterRequiresZoneAndHonorsCancellation(t *testing.T) {
	transfer := &recordingAXFR{summary: TransferSummary{Complete: true, Records: 2, Bytes: 100}}
	task := dnsAuditTask("dns-zone-transfer", scope.ActionActive, "DNS_AXFR", "ns.example.test", 53)
	missingZone := (AXFRAdapter{Resolver: fixedAddressResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.53")}}, Transfer: transfer, Pacer: immediatePacer{}}).Run(context.Background(), task)
	if missingZone.Status != report.ExecutionFailedStart || len(transfer.calls) != 0 {
		t.Fatalf("missing explicit AXFR zone was not rejected: %#v", missingZone)
	}
	task.AXFRZone = "example.test"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelled := (AXFRAdapter{Resolver: fixedAddressResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.53")}}, Transfer: transfer, Pacer: immediatePacer{}}).Run(ctx, task)
	if cancelled.Status != report.ExecutionCancelled || len(transfer.calls) != 0 {
		t.Fatalf("cancelled AXFR started a transfer: %#v", cancelled)
	}
}

func TestWireAXFRTransferRequiresMatchingSOABoundariesAndEnforcesRecordLimit(t *testing.T) {
	soa := fixtureSOA()
	address := serveAXFR(t, []dnswire.RR{soa, &dnswire.A{Hdr: dnswire.RR_Header{Name: "www.example.test.", Rrtype: dnswire.TypeA, Class: dnswire.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 10)}, soa}, nil, nil)
	summary, err := (wireAXFRTransfer{}).Transfer(context.Background(), address, "example.test.", TransferLimits{MaxRecords: 4, MaxBytes: 1 << 20})
	if err != nil || !summary.Complete || summary.Records != 3 || summary.Types["SOA"] != 2 || summary.Types["A"] != 1 {
		t.Fatalf("valid AXFR summary=%#v err=%v", summary, err)
	}

	address = serveAXFR(t, []dnswire.RR{soa, &dnswire.A{Hdr: dnswire.RR_Header{Name: "www.example.test.", Rrtype: dnswire.TypeA, Class: dnswire.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 10)}, soa}, nil, nil)
	limited, err := (wireAXFRTransfer{}).Transfer(context.Background(), address, "example.test.", TransferLimits{MaxRecords: 2, MaxBytes: 1 << 20})
	if !errors.Is(err, ErrTransferLimit) || !limited.Accepted || limited.Complete || limited.Records != 2 {
		t.Fatalf("oversized AXFR record count error=%v, want ErrTransferLimit", err)
	}
	largeAnswers := []dnswire.RR{soa}
	for index := 0; index < 12; index++ {
		largeAnswers = append(largeAnswers, &dnswire.TXT{Hdr: dnswire.RR_Header{Name: "data.example.test.", Rrtype: dnswire.TypeTXT, Class: dnswire.ClassINET, Ttl: 60}, Txt: []string{strings.Repeat("x", 80)}})
	}
	largeAnswers = append(largeAnswers, soa)
	address = serveAXFR(t, largeAnswers, nil, nil)
	limited, err = (wireAXFRTransfer{}).Transfer(context.Background(), address, "example.test.", TransferLimits{MaxRecords: 32, MaxBytes: 512})
	if !errors.Is(err, ErrTransferLimit) || !limited.Accepted || limited.Complete || limited.Bytes != 512 || limited.Records != 1 {
		t.Fatalf("oversized AXFR byte stream summary=%#v err=%v", limited, err)
	}
}

func TestWireAXFRTransferRejectsOutOfZoneOwnersAndStopsOnCancellation(t *testing.T) {
	soa := fixtureSOA()
	address := serveAXFR(t, []dnswire.RR{soa, &dnswire.A{Hdr: dnswire.RR_Header{Name: "outside.test.", Rrtype: dnswire.TypeA, Class: dnswire.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 10)}, soa}, nil, nil)
	if _, err := (wireAXFRTransfer{}).Transfer(context.Background(), address, "example.test.", TransferLimits{MaxRecords: 8, MaxBytes: 1 << 20}); err == nil {
		t.Fatal("AXFR answer with an out-of-zone owner was accepted")
	}

	ready := make(chan struct{})
	release := make(chan struct{})
	address = serveAXFR(t, nil, ready, release)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, transferErr := (wireAXFRTransfer{}).Transfer(ctx, address, "example.test.", TransferLimits{MaxRecords: 8, MaxBytes: 1 << 20})
		result <- transferErr
	}()
	select {
	case <-ready:
		cancel()
	case <-time.After(time.Second):
		cancel()
		t.Fatal("AXFR fixture did not receive the one transfer request")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled wire transfer error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("AXFR transfer did not stop after cancellation")
	}
	close(release)
}

func fixtureSOA() *dnswire.SOA {
	return &dnswire.SOA{Hdr: dnswire.RR_Header{Name: "example.test.", Rrtype: dnswire.TypeSOA, Class: dnswire.ClassINET, Ttl: 60}, Ns: "ns.example.test.", Mbox: "hostmaster.example.test.", Serial: 4, Refresh: 3600, Retry: 600, Expire: 86400, Minttl: 300}
}

func serveAXFR(t *testing.T, answers []dnswire.RR, ready, release chan struct{}) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		stream := &dnswire.Conn{Conn: connection}
		query, readErr := stream.ReadMsg()
		if readErr != nil {
			return
		}
		if ready != nil {
			close(ready)
			<-release
			return
		}
		response := new(dnswire.Msg)
		response.SetReply(query)
		response.Authoritative = true
		response.Answer = answers
		_ = stream.WriteMsg(response)
	}()
	return listener.Addr().String()
}

type recordingDNSExchange struct {
	queries          []*dnswire.Msg
	failType         uint16
	truncatedType    uint16
	err              error
	malformed        bool
	omitAnswer       bool
	notAuthenticated bool
}

func (exchange *recordingDNSExchange) ExchangeContext(_ context.Context, query *dnswire.Msg, _ string) (*dnswire.Msg, time.Duration, error) {
	copyQuery := query.Copy()
	exchange.queries = append(exchange.queries, copyQuery)
	if query.Question[0].Qtype == exchange.failType && exchange.err != nil {
		return nil, 0, exchange.err
	}
	response := new(dnswire.Msg)
	response.SetReply(query)
	response.AuthenticatedData = !exchange.notAuthenticated
	if exchange.malformed {
		response.Question[0].Name = "other.test."
	}
	if !exchange.omitAnswer && query.Question[0].Qtype == dnswire.TypeA {
		response.Answer = append(response.Answer, &dnswire.A{Hdr: dnswire.RR_Header{Name: "example.test.", Rrtype: dnswire.TypeA, Class: dnswire.ClassINET, Ttl: 60}, A: netip.MustParseAddr("192.0.2.10").AsSlice()})
	}
	if query.Question[0].Qtype == exchange.truncatedType && exchange.truncatedType != 0 {
		response.Truncated = true
	}
	return response, time.Millisecond, nil
}

type recordedAXFRCall struct {
	address string
	zone    string
	limits  TransferLimits
}

type recordingAXFR struct {
	calls   []recordedAXFRCall
	summary TransferSummary
	err     error
}

func (transfer *recordingAXFR) Transfer(_ context.Context, address, zone string, limits TransferLimits) (TransferSummary, error) {
	transfer.calls = append(transfer.calls, recordedAXFRCall{address: address, zone: zone, limits: limits})
	return transfer.summary, transfer.err
}

type fixedAddressResolver struct {
	addresses []netip.Addr
	names     *[]string
}

func (resolver fixedAddressResolver) LookupNetIP(_ context.Context, _, name string) ([]netip.Addr, error) {
	if resolver.names != nil {
		*resolver.names = append(*resolver.names, name)
	}
	return append([]netip.Addr(nil), resolver.addresses...), nil
}

type immediatePacer struct{}

func (immediatePacer) Wait(context.Context) error { return nil }

func dnsAuditTask(module string, action scope.Action, method, host string, port int) scanner.Task {
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"example.test", "ns.example.test"}, IPs: []string{"192.0.2.53"}},
		Policy: scope.Policy{Passive: true, ActiveScanning: true, MaxRate: 5, MaxConcurrency: 1, MaxHosts: 4,
			AllowedPorts: []int{53}, AllowedMethods: []string{"DNS_AXFR"}, AllowedCategories: []string{"dns"}},
	}
	return scanner.Task{ModuleID: module, Target: target.Target{Kind: target.KindDomain, Host: host}, Port: port,
		Action: action, Method: method, Category: "dns", Rate: 5, Concurrency: 1, HostsRequested: 1,
		Timeout: 2 * time.Second, AuthorizedScope: authorized}
}
