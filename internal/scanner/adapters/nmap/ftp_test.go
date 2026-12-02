package nmap

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
	toolmanager "penta/internal/tools"
)

func TestProbeFTPAuthTLSUsesOnlyUnauthenticatedCommand(t *testing.T) {
	for _, test := range []struct {
		name        string
		response    string
		wantStatus  ftpTLSStatus
		wantFinding bool
	}{
		{name: "explicit TLS accepted", response: "234 AUTH TLS accepted\r\n", wantStatus: ftpTLSAvailable},
		{name: "explicit TLS unavailable", response: "502 AUTH TLS unsupported\r\n", wantStatus: ftpTLSUnavailable, wantFinding: true},
		{name: "authentication required", response: "530 Please login first\r\n", wantStatus: ftpTLSAuthRequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			port := listener.Addr().(*net.TCPAddr).Port
			command := make(chan string, 1)
			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				connection, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				defer connection.Close()
				_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
				_, _ = io.WriteString(connection, "220 fixture ready\r\n")
				line, _ := bufio.NewReader(connection).ReadString('\n')
				command <- line
				_, _ = io.WriteString(connection, test.response)
			}()

			got, err := probeFTPAuthTLS(context.Background(), "127.0.0.1", port, time.Second)
			if err != nil {
				t.Fatalf("probeFTPAuthTLS(): %v", err)
			}
			if got != test.wantStatus {
				t.Fatalf("FTP TLS status = %q, want %q", got, test.wantStatus)
			}
			if gotCommand := <-command; gotCommand != "AUTH TLS\r\n" {
				t.Fatalf("FTP command = %q, want only AUTH TLS", gotCommand)
			}
			<-serverDone

			result := scanner.ModuleResult{Status: report.ExecutionCompleted}
			addFTPProbeObservation(&result, "127.0.0.1", port, got)
			if (len(result.Findings) == 1) != test.wantFinding {
				t.Fatalf("finding count = %d, want finding=%t", len(result.Findings), test.wantFinding)
			}
			for _, evidence := range result.Evidence {
				if strings.Contains(evidence.Content, test.response) || strings.Contains(evidence.Content, "fixture ready") {
					t.Fatalf("raw FTP response was retained in evidence: %#v", evidence)
				}
				if got == ftpTLSUnavailable && (evidence.CollectorID != "penta-ftp-probe" || evidence.SourceType != "verification" || evidence.ConfidenceClass != report.ConfidenceVerified || evidence.VerificationStatus != report.VerificationVerified) {
					t.Errorf("explicit AUTH TLS refusal lacks verified provenance: %#v", evidence)
				}
			}
			for _, finding := range result.Findings {
				if finding.Confidence != 0 || finding.ConfidenceClass != report.ConfidenceVerified || finding.VerificationStatus != report.VerificationVerified {
					t.Errorf("FTP finding has an uncalibrated score or missing verification state: %#v", finding)
				}
			}
		})
	}
}

func TestReadFTPReplyAcceptsMultilineAndCodeOnlyReplies(t *testing.T) {
	for _, fixture := range []struct {
		name string
		data string
	}{
		{name: "multiline", data: "220-fixture banner\r\nx\r\n220 ready\r\n"},
		{name: "code only", data: "220\r\n"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			got, err := readFTPReply(bufio.NewReader(strings.NewReader(fixture.data)))
			if err != nil || got != 220 {
				t.Fatalf("readFTPReply() = %d, %v; want 220, nil", got, err)
			}
		})
	}
}

func TestReadFTPReplyRejectsOversizedLine(t *testing.T) {
	data := "220 " + strings.Repeat("x", maxFTPReplyLineBytes) + "\r\n"
	if _, err := readFTPReply(bufio.NewReaderSize(strings.NewReader(data), maxFTPReplyLineBytes)); err == nil {
		t.Fatal("readFTPReply() accepted an oversized FTP response line")
	}
}

func TestProbeFTPAuthTLSTimeoutIsBounded(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		_ = connection.SetDeadline(time.Now().Add(time.Second))
		_, _ = io.Copy(io.Discard, connection)
	}()

	status, err := probeFTPAuthTLS(context.Background(), "127.0.0.1", port, 50*time.Millisecond)
	if err == nil || status != ftpTLSIndeterminate {
		t.Fatalf("FTP timeout result = %q, %v; want indeterminate with a timeout error", status, err)
	}
	var networkError net.Error
	if !errors.As(err, &networkError) || !networkError.Timeout() {
		t.Fatalf("FTP timeout error = %v, want net.Error timeout", err)
	}
	<-serverDone
}

func TestIsFTPServiceExcludesSFTPAndFTPDataPorts(t *testing.T) {
	for _, test := range []struct {
		name string
		port Port
		want bool
	}{
		{name: "FTP control service", port: Port{Service: "ftp"}, want: true},
		{name: "known FTP daemon", port: Port{Product: "ProFTPD"}, want: true},
		{name: "SFTP is a different protocol", port: Port{Service: "ssh", Product: "OpenSSH sftp"}},
		{name: "FTP data port is not a command channel", port: Port{Service: "ftp-data"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := isFTPService(test.port); got != test.want {
				t.Fatalf("isFTPService(%#v) = %t, want %t", test.port, got, test.want)
			}
		})
	}
}

func TestNmapAdapterProbesOnlyConfirmedScopedSelectedFTPService(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	command := make(chan string, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.WriteString(connection, "220 fixture ready\r\n")
		line, _ := bufio.NewReader(connection).ReadString('\n')
		command <- line
		_, _ = io.WriteString(connection, "502 AUTH TLS unsupported\r\n")
	}()

	workspace := t.TempDir()
	nmapPath := filepath.Join(workspace, "nmap-fixture")
	nmapXML := fmt.Sprintf("<nmaprun><host><status state=\"up\"/><address addr=\"127.0.0.1\" addrtype=\"ipv4\"/><ports><port protocol=\"tcp\" portid=\"%d\"><state state=\"open\"/><service name=\"ftp\" product=\"Fixture FTP\" version=\"1.0\"/></port></ports></host></nmaprun>", port)
	if err := os.WriteFile(nmapPath, []byte("#!/bin/sh\ncat <<'PENTA_NMAP_XML'\n"+nmapXML+"\nPENTA_NMAP_XML\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &scanner.ProcessRunner{
		Tools:     statusResolverStub{status: toolmanager.ToolStatus{ToolID: "nmap", Status: toolmanager.StatusInstalled, Version: "fixture-1", Path: nmapPath}},
		Workspace: workspace,
	}
	task := scanner.Task{
		ID: "ftp-auth-tls", ModuleID: "network-service-audit",
		Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}, Port: port,
		Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 2, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: 3 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "loopback FTP protocol test", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
			Policy: scope.Policy{
				ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1,
				AllowedPorts: []int{port}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"},
				AllowedCategories: []string{"network"},
			},
		},
	}
	result := (Adapter{Runner: runner}).Run(context.Background(), task)
	if got := <-command; got != "AUTH TLS\r\n" {
		t.Fatalf("FTP command = %q, want only AUTH TLS", got)
	}
	<-serverDone
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Nmap FTP result status=%s reason=%q", result.Status, result.Reason)
	}
	if len(result.Findings) != 1 || !strings.Contains(result.Findings[0].Title, "explicit TLS") {
		t.Fatalf("FTP TLS refusal finding = %#v", result.Findings)
	}
	if len(result.Relations) == 0 || result.Findings[0].EvidenceID == "" {
		t.Fatalf("FTP finding lacks graph relation or evidence: %#v", result)
	}
	serialized := report.Report{
		GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"127.0.0.1"}},
		Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations,
	}
	if err := report.WriteJSON(&strings.Builder{}, serialized); err != nil {
		t.Fatalf("FTP evidence and graph relation fail report validation: %v", err)
	}
}

func TestNmapAdapterDoesNotProbeFTPFromAnUnselectedPortRecord(t *testing.T) {
	ftpListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ftpListener.Close()
	ftpPort := ftpListener.Addr().(*net.TCPAddr).Port
	selectedListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer selectedListener.Close()
	selectedPort := selectedListener.Addr().(*net.TCPAddr).Port
	if ftpPort == selectedPort {
		t.Fatal("loopback listeners unexpectedly share a port")
	}

	workspace := t.TempDir()
	nmapPath := filepath.Join(workspace, "nmap-fixture")
	nmapXML := fmt.Sprintf("<nmaprun><host><status state=\"up\"/><address addr=\"127.0.0.1\" addrtype=\"ipv4\"/><ports><port protocol=\"tcp\" portid=\"%d\"><state state=\"open\"/><service name=\"http\"/></port><port protocol=\"tcp\" portid=\"%d\"><state state=\"open\"/><service name=\"ftp\"/></port></ports></host></nmaprun>", selectedPort, ftpPort)
	if err := os.WriteFile(nmapPath, []byte("#!/bin/sh\ncat <<'PENTA_NMAP_XML'\n"+nmapXML+"\nPENTA_NMAP_XML\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &scanner.ProcessRunner{
		Tools:     statusResolverStub{status: toolmanager.ToolStatus{ToolID: "nmap", Status: toolmanager.StatusInstalled, Version: "fixture-1", Path: nmapPath}},
		Workspace: workspace,
	}
	task := scanner.Task{
		ID: "ftp-unselected-port", ModuleID: "network-service-audit",
		Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}, Port: selectedPort,
		Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 2, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: 3 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "selected port filter test", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
			Policy: scope.Policy{
				ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1,
				AllowedPorts: []int{selectedPort}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"},
				AllowedCategories: []string{"network"},
			},
		},
	}
	result := (Adapter{Runner: runner}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial {
		t.Fatalf("unexpected Nmap port record status=%s reason=%q, want partial", result.Status, result.Reason)
	}
	for _, evidence := range result.Evidence {
		if evidence.Kind == "ftp_tls_probe" {
			t.Fatalf("FTP probe evidence was created for an unselected port: %#v", evidence)
		}
	}
	_ = ftpListener.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond))
	if connection, acceptErr := ftpListener.Accept(); acceptErr == nil {
		_ = connection.Close()
		t.Fatal("adapter connected to FTP on an unselected port")
	}
}

func TestCollectFTPProbeResultsReauthorizesExactAddress(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	task := scanner.Task{
		Target: target.Target{Kind: target.KindAddress, Host: "192.0.2.10"}, Port: port,
		Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 2, Concurrency: 1, HostsRequested: 1,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "FTP scope reauthorization test", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"192.0.2.10"}},
			Policy: scope.Policy{
				ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1,
				AllowedPorts: []int{port}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"},
				AllowedCategories: []string{"network"},
			},
		},
	}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	collectFTPProbeResults(context.Background(), task, []Host{{
		Address: "127.0.0.1", Ports: []Port{{Port: port, Protocol: "tcp", State: "open", Service: "ftp"}},
	}}, &result)
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "no longer authorized") {
		t.Fatalf("out-of-scope FTP result = %s / %q", result.Status, result.Reason)
	}
	if len(result.Evidence) != 0 {
		t.Fatalf("out-of-scope FTP endpoint produced evidence: %#v", result.Evidence)
	}
	_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond))
	if connection, acceptErr := listener.Accept(); acceptErr == nil {
		_ = connection.Close()
		t.Fatal("adapter connected to FTP at an out-of-scope address")
	}
}
