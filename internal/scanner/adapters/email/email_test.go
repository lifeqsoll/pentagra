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
}

func (resolver *fakeDNSResolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	resolver.queries = append(resolver.queries, "MX:"+name)
	return resolver.mx, resolver.err
}

func (resolver *fakeDNSResolver) LookupTXT(_ context.Context, name string) ([]string, error) {
	resolver.queries = append(resolver.queries, "TXT:"+name)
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

func TestDNSAdapterRejectsInvalidDomainBeforeResolverCalls(t *testing.T) {
	resolver := &fakeDNSResolver{}
	task := mailDNSTask()
	task.Target.Host = "example.test/path"
	result := (DNSAdapter{Resolver: resolver}).Run(context.Background(), task)
	if result.Status != report.ExecutionFailedStart || len(resolver.queries) != 0 {
		t.Fatalf("invalid domain was not rejected before DNS query: result=%#v queries=%v", result, resolver.queries)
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
	result := (MailTLSAdapter{Resolver: fakeAddressResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}, PortProtocols: map[int]string{port: "smtp"}}).Run(context.Background(), task)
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

func mailTask(port int) scanner.Task {
	return scanner.Task{
		ModuleID: "mail-starttls-audit", Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}, Port: port,
		Action: scope.ActionActive, Category: "email", Method: "MAIL_STARTTLS_METADATA",
		Rate: 1, Concurrency: 1, HostsRequested: 1, Timeout: 3 * time.Second, AuthorizedScope: mailScope(port),
	}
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
