package email

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

type fakeDNSResolver struct {
	mx      []*net.MX
	txt     map[string][]string
	queries []string
	err     error
	errors  map[string]error
}

func (resolver *fakeDNSResolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	resolver.queries = append(resolver.queries, "MX:"+name)
	return resolver.mx, resolver.err
}

func (resolver *fakeDNSResolver) LookupTXT(_ context.Context, name string) ([]string, error) {
	resolver.queries = append(resolver.queries, "TXT:"+name)
	if err := resolver.errors[name]; err != nil {
		return nil, err
	}
	return resolver.txt[name], resolver.err
}

type fakeAddressResolver struct {
	addresses []netip.Addr
	err       error
}

func (resolver fakeAddressResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return resolver.addresses, resolver.err
}

func TestDNSAdapterCollectsScopedMailRecordsAndNormalizesRelations(t *testing.T) {
	resolver := &fakeDNSResolver{
		mx:  []*net.MX{{Host: "mx1.example.test.", Pref: 10}},
		txt: map[string][]string{"example.test": {"v=spf1 include:senders.example.test -all"}, "_dmarc.example.test": {"v=DMARC1; p=reject"}},
	}
	result := (DNSAdapter{Resolver: resolver}).Run(context.Background(), mailDNSTask())
	if result.Status != report.ExecutionCompleted || len(result.Assets) != 2 || len(result.Relations) != 1 {
		t.Fatalf("email DNS result = %#v", result)
	}
	if strings.Join(resolver.queries, ",") != "MX:example.test,TXT:example.test,TXT:_dmarc.example.test" {
		t.Fatalf("DNS query sequence = %v", resolver.queries)
	}
	if len(result.Findings) != 0 {
		t.Fatalf("enforcing SPF/DMARC policy should not produce findings: %#v", result.Findings)
	}
}

func TestDNSAdapterQueriesOnlyExplicitDKIMSelectorsAndRedactsKeyMaterial(t *testing.T) {
	publicKey := "AQIDBA=="
	resolver := &fakeDNSResolver{
		mx: []*net.MX{{Host: "mx1.example.test.", Pref: 10}},
		txt: map[string][]string{
			"example.test":                       {"v=spf1 -all"},
			"_dmarc.example.test":                {"v=DMARC1; p=reject"},
			"selector-a._domainkey.example.test": {"v=DKIM1; k=rsa; p=" + publicKey},
		},
	}
	task := mailDNSTask()
	task.DKIMSelectors = []string{"selector-a"}
	result := (DNSAdapter{Resolver: resolver}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("DKIM lookup result = %#v", result)
	}
	want := "MX:example.test,TXT:example.test,TXT:_dmarc.example.test,TXT:selector-a._domainkey.example.test"
	if strings.Join(resolver.queries, ",") != want {
		t.Fatalf("DKIM lookup escaped explicit selector list: %v", resolver.queries)
	}
	for _, evidence := range result.Evidence {
		if strings.Contains(evidence.Content, publicKey) {
			t.Fatalf("DKIM key material leaked into evidence: %#v", evidence)
		}
	}
	if len(result.Evidence) < 4 {
		t.Fatalf("DKIM selector provenance/evidence is missing: %#v", result.Evidence)
	}
	var selectorEvidence bool
	for _, evidence := range result.Evidence {
		if strings.Contains(evidence.Content, "selector=explicit:selector-a") && strings.Contains(evidence.Content, "status=published") && strings.Contains(evidence.Content, "key_bytes=4") {
			selectorEvidence = true
		}
	}
	if !selectorEvidence {
		t.Fatalf("DKIM output did not retain selector provenance and sanitized key metadata: %#v", result.Evidence)
	}
}

func TestDNSAdapterRejectsInvalidDKIMSelectorBeforeAnyLookup(t *testing.T) {
	resolver := &fakeDNSResolver{}
	task := mailDNSTask()
	task.DKIMSelectors = []string{"../guess"}
	result := (DNSAdapter{Resolver: resolver}).Run(context.Background(), task)
	if result.Status != report.ExecutionFailedStart || len(resolver.queries) != 0 {
		t.Fatalf("invalid DKIM selector was not rejected before DNS lookup: result=%#v queries=%v", result, resolver.queries)
	}
}

func TestDNSAdapterReportsDKIMLookupFailureAsPartialWithoutRawError(t *testing.T) {
	resolver := &fakeDNSResolver{
		txt:    map[string][]string{"example.test": {"v=spf1 -all"}, "_dmarc.example.test": {"v=DMARC1; p=reject"}},
		errors: map[string]error{"s1._domainkey.example.test": fmt.Errorf("resolver token=do-not-report")},
	}
	task := mailDNSTask()
	task.DKIMSelectors = []string{"s1"}
	result := (DNSAdapter{Resolver: resolver}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || strings.Contains(result.Reason, "do-not-report") {
		t.Fatalf("DKIM DNS error status/redaction = %#v", result)
	}
}

func TestValidateDKIMSelectorsDeduplicatesAndDKIMRecordParserHandlesMissingOrMalformedKeys(t *testing.T) {
	selectors, err := ValidateDKIMSelectors([]string{"s1", "S1", "s2"})
	if err != nil || len(selectors) != 2 || selectors[0] != "s1" || selectors[1] != "s2" {
		t.Fatalf("ValidateDKIMSelectors() = %v, %v", selectors, err)
	}
	if got := inspectDKIMRecords(nil); got.Status != "not_found" {
		t.Fatalf("missing DKIM record status=%#v", got)
	}
	if got := inspectDKIMRecords([]string{"v=DKIM1; k=rsa; p=%%"}); got.Status != "malformed" {
		t.Fatalf("malformed DKIM public-key field status=%#v", got)
	}
	if _, err := ValidateDKIMSelectors([]string{strings.Repeat("s", 64)}); err == nil {
		t.Fatal("oversized DKIM selector was accepted")
	}
}

func TestDNSAdapterRejectsInvalidDomainBeforeResolverCalls(t *testing.T) {
	resolver := &fakeDNSResolver{}
	task := mailDNSTask()
	task.Target.Host = "example.test/path"
	result := (DNSAdapter{Resolver: resolver}).Run(context.Background(), task)
	if result.Status != report.ExecutionFailedStart || len(resolver.queries) != 0 {
		t.Fatalf("invalid domain was not rejected before DNS query: result=%#v queries=%v", result, resolver.queries)
	}
}

func TestDNSAdapterDeniesOutOfScopeDomainBeforeResolverCalls(t *testing.T) {
	resolver := &fakeDNSResolver{}
	task := mailDNSTask()
	task.Target.Host = "outside.example.test"
	result := (DNSAdapter{Resolver: resolver}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || len(resolver.queries) != 0 {
		t.Fatalf("out-of-scope email DNS target reached resolver: status=%s queries=%v reason=%q", result.Status, resolver.queries, result.Reason)
	}
}

func TestDNSAdapterPreservesResolverTimeoutStatus(t *testing.T) {
	resolver := &fakeDNSResolver{err: context.DeadlineExceeded}
	result := (DNSAdapter{Resolver: resolver}).Run(context.Background(), mailDNSTask())
	if result.Status != report.ExecutionFailedTimeout {
		t.Fatalf("DNS resolver timeout status = %s, want failed_timeout", result.Status)
	}
}

func TestReadBoundedMailLineStopsBeforeUnboundedInput(t *testing.T) {
	input := strings.Repeat("X", 1<<20)
	source := strings.NewReader(input)
	reader := bufio.NewReader(source)
	if _, err := readBoundedLine(reader); err == nil || !strings.Contains(err.Error(), "exceeded 8 KiB") {
		t.Fatalf("oversized mail line error = %v, want the 8 KiB limit", err)
	}
	consumed := len(input) - source.Len()
	if consumed > 16<<10 {
		t.Fatalf("bounded reader consumed %d bytes before rejecting input", consumed)
	}
}

func TestNormalizeEmailDNSFindsWeakSPFAndDMARCPolicy(t *testing.T) {
	task := scanner.Task{ModuleID: "email-dns-audit", Target: target.Target{Kind: target.KindDomain, Host: "example.test"}}
	result := NormalizeDNS(task, []string{"mx1.example.test"}, []string{"v=spf1 +all"}, []string{"v=DMARC1; p=none; rua=mailto:dmarc@example.test"})
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 2 || len(result.Evidence) < 3 || len(result.Assets) == 0 {
		t.Fatalf("email DNS analysis = %#v", result)
	}
	var spf, dmarc bool
	for _, finding := range result.Findings {
		spf = spf || strings.Contains(strings.ToLower(finding.Title), "spf")
		dmarc = dmarc || strings.Contains(strings.ToLower(finding.Title), "dmarc")
		if finding.Rationale == "" || finding.SourceTool != "penta-email-dns" || len(finding.EvidenceIDs) == 0 {
			t.Errorf("finding is missing explanation or evidence: %#v", finding)
		}
	}
	if !spf || !dmarc {
		t.Fatalf("expected evidence-backed SPF and DMARC findings, got %#v", result.Findings)
	}
	var evidenceText strings.Builder
	for _, evidence := range result.Evidence {
		evidenceText.WriteString(evidence.Content)
	}
	if strings.Contains(evidenceText.String(), "mailto:dmarc@example.test") {
		t.Fatal("email DNS evidence must redact mailbox addresses")
	}
}

func TestNormalizeEmailDNSDoesNotReportMailControlsForDomainWithoutMX(t *testing.T) {
	task := scanner.Task{ModuleID: "email-dns-audit", Target: target.Target{Kind: target.KindDomain, Host: "static.example.test"}}
	result := NormalizeDNS(task, nil, nil, nil)
	if len(result.Findings) != 0 {
		t.Fatalf("domain without mail routing should not get missing-SPF/DMARC findings: %#v", result.Findings)
	}
}

func TestMailTLSAdapterNegotiatesSMTPStartTLSWithoutCredentials(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	certificateServer := newTLSCertificateServer(t)
	defer certificateServer.Close()
	commands := make(chan string, 4)
	serverErr := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer connection.Close()
		_ = connection.SetDeadline(time.Now().Add(3 * time.Second))
		reader := bufio.NewReader(connection)
		if _, writeErr := fmt.Fprint(connection, "220 mail.example.test ESMTP\r\n"); writeErr != nil {
			serverErr <- writeErr
			return
		}
		ehlo, readErr := reader.ReadString('\n')
		commands <- strings.TrimSpace(ehlo)
		if readErr != nil {
			serverErr <- readErr
			return
		}
		if _, writeErr := fmt.Fprint(connection, "250-mail.example.test\r\n250-STARTTLS\r\n250 OK\r\n"); writeErr != nil {
			serverErr <- writeErr
			return
		}
		startTLS, readErr := reader.ReadString('\n')
		commands <- strings.TrimSpace(startTLS)
		if readErr != nil {
			serverErr <- readErr
			return
		}
		if _, writeErr := fmt.Fprint(connection, "220 Ready to start TLS\r\n"); writeErr != nil {
			serverErr <- writeErr
			return
		}
		secure := tls.Server(connection, &tls.Config{Certificates: certificateServer.TLS.Certificates, MinVersion: tls.VersionTLS12})
		serverErr <- secure.Handshake()
		_ = secure.Close()
	}()
	task := mailTask(port)
	task.Target = target.Target{Kind: target.KindDomain, Host: "mail.example.test"}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"mail.example.test"}, IPs: []string{"127.0.0.1"}}
	result := (MailTLSAdapter{
		Resolver:      fakeAddressResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		MXResolver:    &staticMXResolver{records: []*net.MX{{Host: "mail.example.test."}}},
		PortProtocols: map[int]string{port: "smtp"},
	}).Run(context.Background(), task)
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("SMTP fixture: %v; adapter result=%#v", err, result)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("SMTP fixture was never accepted; adapter result=%#v", result)
	}
	if result.Status != report.ExecutionCompleted || len(result.Evidence) == 0 || !strings.Contains(result.Evidence[0].Content, "tls_version=TLSv1.") {
		t.Fatalf("SMTP STARTTLS result = %#v", result)
	}
	if !strings.Contains(result.Evidence[0].Content, "certificate_hostname_valid=false") || !strings.Contains(result.Evidence[0].Content, "certificate_chain_trusted_by_audit_host=false") {
		t.Fatalf("mail TLS certificate validation metadata is missing: %#v", result.Evidence[0])
	}
	var hostnameFinding, chainFinding bool
	for _, finding := range result.Findings {
		hostnameFinding = hostnameFinding || finding.Title == "Mail TLS certificate hostname mismatch"
		chainFinding = chainFinding || finding.Title == "Mail TLS certificate chain is not trusted by the audit host"
	}
	if !hostnameFinding || !chainFinding {
		t.Fatalf("mail TLS certificate findings missing: %#v", result.Findings)
	}
	if got := <-commands; got != "EHLO penta.invalid" {
		t.Fatalf("SMTP greeting command = %q", got)
	}
	if got := <-commands; got != "STARTTLS" {
		t.Fatalf("SMTP upgrade command = %q", got)
	}
	for len(commands) > 0 {
		if command := <-commands; strings.Contains(strings.ToUpper(command), "AUTH") {
			t.Fatalf("adapter attempted credential exchange: %q", command)
		}
	}
	if len(result.Relations) == 0 {
		t.Fatalf("mail TLS result should expose graph links: %#v", result)
	}
	var terminatesTLS bool
	for _, relation := range result.Relations {
		terminatesTLS = terminatesTLS || relation.Type == report.RelationTerminatesTLS
	}
	if !terminatesTLS {
		t.Fatalf("mail TLS relation is missing: %#v", result.Relations)
	}
}

func TestMailTLSAdapterReportsMissingSTARTTLSWithEvidence(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	serverErr := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer connection.Close()
		reader := bufio.NewReader(connection)
		if _, writeErr := fmt.Fprint(connection, "220 mail.example.test ESMTP\r\n"); writeErr != nil {
			serverErr <- writeErr
			return
		}
		if _, readErr := reader.ReadString('\n'); readErr != nil {
			serverErr <- readErr
			return
		}
		_, writeErr := fmt.Fprint(connection, "250-mail.example.test\r\n250 OK\r\n")
		serverErr <- writeErr
	}()
	task := mailTask(port)
	result := (MailTLSAdapter{PortProtocols: map[int]string{port: "smtp"}}).Run(context.Background(), task)
	if err := <-serverErr; err != nil {
		t.Fatalf("SMTP fixture: %v", err)
	}
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 || len(result.Evidence) != 1 {
		t.Fatalf("missing STARTTLS result = %#v", result)
	}
	if result.Findings[0].Severity != "informational" || len(result.Findings[0].EvidenceIDs) != 1 || result.Findings[0].Rationale == "" {
		t.Fatalf("missing STARTTLS finding lacks evidence or explanation: %#v", result.Findings[0])
	}
}

func TestMailTLSAdapterRejectsOutOfScopePortBeforeDial(t *testing.T) {
	task := mailTask(2525)
	task.AuthorizedScope = mailScope(587)
	result := (MailTLSAdapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope {
		t.Fatalf("out-of-scope mail port status = %s, want denied_scope", result.Status)
	}
}

func TestMailTLSAdapterRoutesSMTPThroughAuthorizedMXHosts(t *testing.T) {
	port, serverErrors := startSMTPNoTLSFixture(t, 2)
	task := mxMailTask(port, 3, "mail.example.test", "mx1.mail.example.test", "mx2.mail.example.test")
	addresses := &recordingAddressResolver{byHost: map[string][]netip.Addr{
		"mx1.mail.example.test": {netip.MustParseAddr("127.0.0.1")},
		"mx2.mail.example.test": {netip.MustParseAddr("127.0.0.1")},
	}}
	mx := &staticMXResolver{records: []*net.MX{{Host: "mx2.mail.example.test.", Pref: 20}, {Host: "mx1.mail.example.test.", Pref: 10}}}
	pacer := &recordingMailPacer{}
	adapter := MailTLSAdapter{Resolver: addresses, MXResolver: mx, Pacer: pacer, PortProtocols: map[int]string{port: "smtp"}}
	result := adapter.Run(context.Background(), task)
	for index := 0; index < 2; index++ {
		if err := <-serverErrors; err != nil {
			t.Fatalf("SMTP MX fixture: %v; result=%#v", err, result)
		}
	}
	if result.Status != report.ExecutionCompleted || len(result.Evidence) != 2 {
		t.Fatalf("SMTP MX route result = %#v, want both authorized MX services audited", result)
	}
	if strings.Join(addresses.queries, ",") != "mx1.mail.example.test,mx2.mail.example.test" {
		t.Fatalf("resolved hosts = %v, want MX preference order", addresses.queries)
	}
	if pacer.calls != 2 {
		t.Fatalf("pacer called %d times, want once before each MX service probe", pacer.calls)
	}
	var domainAsset bool
	connections := 0
	for _, asset := range result.Assets {
		if asset.Type == "domain" && asset.Name == "mail.example.test" && len(asset.EvidenceIDs) > 0 {
			domainAsset = true
		}
	}
	for _, relation := range result.Relations {
		if relation.Type == report.RelationConnectsTo && relation.FromID != "" && relation.ToID != "" && len(relation.EvidenceIDs) > 0 {
			connections++
		}
	}
	if !domainAsset || connections != 2 {
		t.Fatalf("MX graph links missing: domain asset=%t connects_to=%d; result=%#v", domainAsset, connections, result)
	}
}

func TestMailTLSAdapterSkipsOutOfScopeMXBeforeAddressResolution(t *testing.T) {
	port, _ := startSMTPNoTLSFixture(t, 1)
	addresses := &recordingAddressResolver{byHost: map[string][]netip.Addr{"mx.outside.test": {netip.MustParseAddr("127.0.0.1")}}}
	adapter := MailTLSAdapter{
		Resolver: addresses, MXResolver: &staticMXResolver{records: []*net.MX{{Host: "mx.outside.test."}}},
		Pacer: immediateMailPacer{}, PortProtocols: map[int]string{port: "smtp"},
	}
	task := mxMailTask(port, 4, "mail.example.test")
	result := adapter.Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || !strings.Contains(result.Reason, "mx.outside.test") {
		t.Fatalf("out-of-scope MX result = %s / %q, want explicit scope skip", result.Status, result.Reason)
	}
	if len(addresses.queries) != 0 {
		t.Fatalf("address lookup ran for out-of-scope MX host: %v", addresses.queries)
	}
}

func TestMailTLSAdapterFiltersOutOfScopeIPBeforeAddressBudget(t *testing.T) {
	port, serverErrors := startSMTPNoTLSFixture(t, 1)
	task := mxMailTask(port, 2, "mail.example.test", "mx1.mail.example.test")
	task.AuthorizedScope.Targets.IPs = []string{"127.0.0.1"}
	addresses := &recordingAddressResolver{byHost: map[string][]netip.Addr{
		"mx1.mail.example.test": {netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("127.0.0.1")},
	}}
	adapter := MailTLSAdapter{
		Resolver: addresses, MXResolver: &staticMXResolver{records: []*net.MX{{Host: "mx1.mail.example.test."}}},
		Pacer: immediateMailPacer{}, PortProtocols: map[int]string{port: "smtp"},
	}
	result := adapter.Run(context.Background(), task)
	if err := <-serverErrors; err != nil {
		t.Fatalf("in-scope SMTP address was not probed: %v; result=%#v", err, result)
	}
	if result.Status != report.ExecutionPartial || strings.Contains(fmt.Sprint(result.Evidence), "10.0.0.1") {
		t.Fatalf("out-of-scope address outcome = %#v, want partial without retaining the excluded IP", result)
	}
}

func TestMailTLSAdapterCountsAdditionalAuthorizedIPsAgainstHostBudget(t *testing.T) {
	port, serverErrors := startSMTPNoTLSFixture(t, 1)
	task := mxMailTask(port, 2, "mail.example.test", "mx1.mail.example.test")
	task.AuthorizedScope.Targets.IPs = nil
	task.AuthorizedScope.Targets.CIDRs = []string{"127.0.0.0/8"}
	addresses := &recordingAddressResolver{byHost: map[string][]netip.Addr{
		"mx1.mail.example.test": {netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")},
	}}
	adapter := MailTLSAdapter{
		Resolver: addresses, MXResolver: &staticMXResolver{records: []*net.MX{{Host: "mx1.mail.example.test."}}}, Pacer: immediateMailPacer{},
		PortProtocols: map[int]string{port: "smtp"},
	}
	result := adapter.Run(context.Background(), task)
	if err := <-serverErrors; err != nil {
		t.Fatalf("first in-scope SMTP address was not probed: %v; result=%#v", err, result)
	}
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "max_hosts") || !strings.Contains(result.Reason, "1 authorized mail address") {
		t.Fatalf("additional address outcome = %s / %q, want max_hosts partial status", result.Status, result.Reason)
	}
}

func TestMailTLSAdapterUsesImplicitMXFallbackWhenNoMXExists(t *testing.T) {
	port, serverErrors := startSMTPNoTLSFixture(t, 1)
	task := mxMailTask(port, 1, "mail.example.test")
	addresses := &recordingAddressResolver{byHost: map[string][]netip.Addr{"mail.example.test": {netip.MustParseAddr("127.0.0.1")}}}
	mx := &staticMXResolver{}
	adapter := MailTLSAdapter{Resolver: addresses, MXResolver: mx, Pacer: immediateMailPacer{}, PortProtocols: map[int]string{port: "smtp"}}
	result := adapter.Run(context.Background(), task)
	if err := <-serverErrors; err != nil {
		t.Fatalf("implicit-MX SMTP fixture: %v; result=%#v", err, result)
	}
	if result.Status != report.ExecutionCompleted || strings.Join(addresses.queries, ",") != "mail.example.test" || len(mx.queries) != 1 {
		t.Fatalf("implicit-MX fallback result = %#v; address queries=%v MX queries=%v", result, addresses.queries, mx.queries)
	}
}

func TestMailTLSAdapterReportsMXHostBudgetExhaustion(t *testing.T) {
	port, _ := startSMTPNoTLSFixture(t, 1)
	addresses := &recordingAddressResolver{}
	adapter := MailTLSAdapter{
		Resolver: addresses, MXResolver: &staticMXResolver{records: []*net.MX{{Host: "mx1.mail.example.test."}}},
		Pacer: immediateMailPacer{}, PortProtocols: map[int]string{port: "smtp"},
	}
	task := mxMailTask(port, 1, "mail.example.test", "mx1.mail.example.test")
	result := adapter.Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "max_hosts") || !strings.Contains(result.Reason, "mx1.mail.example.test") {
		t.Fatalf("MX host budget result = %s / %q, want explicit partial skip", result.Status, result.Reason)
	}
	if len(addresses.queries) != 0 {
		t.Fatalf("address lookup ran after MX host budget exhaustion: %v", addresses.queries)
	}
}

func TestMailTLSAdapterDoesNotUseImplicitMXForNullMX(t *testing.T) {
	port := freeLoopbackPort(t)
	addresses := &recordingAddressResolver{byHost: map[string][]netip.Addr{"mail.example.test": {netip.MustParseAddr("127.0.0.1")}}}
	adapter := MailTLSAdapter{
		Resolver: addresses, MXResolver: &staticMXResolver{records: []*net.MX{{Host: "."}}},
		Pacer: immediateMailPacer{}, PortProtocols: map[int]string{port: "smtp"},
	}
	result := adapter.Run(context.Background(), mxMailTask(port, 1, "mail.example.test"))
	if result.Status != report.ExecutionCompleted || !strings.Contains(result.Reason, "Null MX") || len(addresses.queries) != 0 {
		t.Fatalf("Null MX was incorrectly treated as implicit MX: result=%#v address queries=%v", result, addresses.queries)
	}
}

func TestMailTLSAdapterKeepsIMAPOnExplicitHostWithoutMXLookup(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	serverErr := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer connection.Close()
		reader := bufio.NewReader(connection)
		if _, writeErr := fmt.Fprint(connection, "* OK IMAP ready\r\n"); writeErr != nil {
			serverErr <- writeErr
			return
		}
		if _, readErr := reader.ReadString('\n'); readErr != nil {
			serverErr <- readErr
			return
		}
		_, writeErr := fmt.Fprint(connection, "* CAPABILITY IMAP4rev1\r\nA01 OK CAPABILITY complete\r\n")
		serverErr <- writeErr
	}()
	mx := &staticMXResolver{}
	task := mailTask(port)
	task.AuthorizedScope = mailScope(port)
	result := (MailTLSAdapter{MXResolver: mx, PortProtocols: map[int]string{port: "imap"}, Pacer: immediateMailPacer{}}).Run(context.Background(), task)
	if err := <-serverErr; err != nil {
		t.Fatalf("IMAP fixture: %v; result=%#v", err, result)
	}
	if result.Status != report.ExecutionCompleted || len(mx.queries) != 0 || len(result.Evidence) != 1 {
		t.Fatalf("IMAP explicit-host audit = %#v, MX lookups=%v", result, mx.queries)
	}
}

func TestMailTLSAdapterCancellationDuringPacingStopsBeforeDial(t *testing.T) {
	port, _ := startSMTPNoTLSFixture(t, 1)
	task := mxMailTask(port, 2, "mail.example.test")
	task.AuthorizedScope.Targets.IPs = []string{"127.0.0.1"}
	addresses := &recordingAddressResolver{byHost: map[string][]netip.Addr{"mail.example.test": {netip.MustParseAddr("127.0.0.1")}}}
	ctx, cancel := context.WithCancel(context.Background())
	adapter := MailTLSAdapter{
		Resolver: addresses, MXResolver: &staticMXResolver{}, Pacer: cancelingMailPacer{cancel: cancel},
		PortProtocols: map[int]string{port: "smtp"},
	}
	result := adapter.Run(ctx, task)
	if result.Status != report.ExecutionCancelled {
		t.Fatalf("cancelled SMTP audit status = %s, want cancelled", result.Status)
	}
}

func mailTask(port int) scanner.Task {
	return scanner.Task{
		ModuleID: "mail-starttls-audit", Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}, Port: port,
		Action: scope.ActionActive, Category: "email", Method: "MAIL_STARTTLS_METADATA",
		Rate: 1, Concurrency: 1, HostsRequested: 1, Timeout: 3 * time.Second, AuthorizedScope: mailScope(port),
	}
}

func mxMailTask(port, maxHosts int, domains ...string) scanner.Task {
	task := mailTask(port)
	task.Target = target.Target{Kind: target.KindDomain, Host: "mail.example.test"}
	task.HostsRequested = 1
	task.AuthorizedScope.Targets = scope.Targets{Domains: append([]string(nil), domains...), IPs: []string{"127.0.0.1"}}
	task.AuthorizedScope.Policy.MaxHosts = maxHosts
	task.AuthorizedScope.Policy.MaxRate = 1000
	task.Rate = 1000
	return task
}

type staticMXResolver struct {
	records []*net.MX
	err     error
	queries []string
}

func (resolver *staticMXResolver) LookupMX(_ context.Context, host string) ([]*net.MX, error) {
	resolver.queries = append(resolver.queries, host)
	return resolver.records, resolver.err
}

type recordingAddressResolver struct {
	byHost  map[string][]netip.Addr
	queries []string
	err     error
}

func (resolver *recordingAddressResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	resolver.queries = append(resolver.queries, host)
	if resolver.err != nil {
		return nil, resolver.err
	}
	return resolver.byHost[host], nil
}

type immediateMailPacer struct{}

func (immediateMailPacer) Wait(ctx context.Context) error { return ctx.Err() }

type recordingMailPacer struct{ calls int }

func (pacer *recordingMailPacer) Wait(ctx context.Context) error {
	pacer.calls++
	return ctx.Err()
}

type cancelingMailPacer struct{ cancel context.CancelFunc }

func (pacer cancelingMailPacer) Wait(ctx context.Context) error {
	pacer.cancel()
	return ctx.Err()
}

func startSMTPNoTLSFixture(t *testing.T, expectedConnections int) (int, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	results := make(chan error, expectedConnections)
	go func() {
		for index := 0; index < expectedConnections; index++ {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				results <- acceptErr
				return
			}
			_ = connection.SetDeadline(time.Now().Add(3 * time.Second))
			reader := bufio.NewReader(connection)
			if _, writeErr := fmt.Fprint(connection, "220 mail.example.test ESMTP\r\n"); writeErr != nil {
				_ = connection.Close()
				results <- writeErr
				return
			}
			if _, readErr := reader.ReadString('\n'); readErr != nil {
				_ = connection.Close()
				results <- readErr
				return
			}
			_, writeErr := fmt.Fprint(connection, "250-mail.example.test\r\n250 OK\r\n")
			_ = connection.Close()
			results <- writeErr
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port, results
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func mailDNSTask() scanner.Task {
	return scanner.Task{
		ModuleID: "email-dns-audit", Target: target.Target{Kind: target.KindDomain, Host: "example.test"},
		Action: scope.ActionPassive, Category: "email", Method: "EMAIL_DNS",
		Rate: 1000, Concurrency: 1, HostsRequested: 1, Timeout: 3 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "mail DNS test", Authorized: true},
			Targets:    scope.Targets{Domains: []string{"example.test"}},
			Policy:     scope.Policy{Passive: true, MaxRate: 1000, MaxConcurrency: 1, MaxHosts: 1, AllowedMethods: []string{"EMAIL_DNS"}, AllowedCategories: []string{"email"}},
		},
	}
}

func mailScope(port int) scope.Scope {
	return scope.Scope{
		Engagement: scope.Engagement{Name: "mail adapter test", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{port}, AllowedMethods: []string{"MAIL_STARTTLS_METADATA"}, AllowedCategories: []string{"email"}},
	}
}

func newTLSCertificateServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	return server
}
