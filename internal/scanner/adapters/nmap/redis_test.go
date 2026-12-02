package nmap

import (
	"context"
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

const expectedRedisPING = "*1\r\n$4\r\nPING\r\n"

func TestNmapAdapterConfirmsOnlyUnauthenticatedRedisPING(t *testing.T) {
	for _, test := range []struct {
		name                string
		response            string
		tunnel              string
		wantStatus          string
		wantFinding         bool
		wantRequest         bool
		wantExecutionStatus report.ExecutionStatus
	}{
		{name: "accepted", response: "+PONG\r\n", wantStatus: "accepted", wantFinding: true, wantRequest: true, wantExecutionStatus: report.ExecutionCompleted},
		{name: "authentication required", response: "-NOAUTH Authentication required.\r\n", wantStatus: "authentication_required", wantRequest: true, wantExecutionStatus: report.ExecutionCompleted},
		{name: "ACL denied", response: "-NOPERM this user has no permissions to run the 'ping' command\r\n", wantStatus: "command_denied", wantRequest: true, wantExecutionStatus: report.ExecutionCompleted},
		{name: "oversized response", response: "-ERR " + strings.Repeat("x", maxRedisResponseBytes+50) + "\r\n", wantStatus: "indeterminate", wantRequest: true, wantExecutionStatus: report.ExecutionPartial},
		{name: "TLS wrapped service skips plaintext PING", tunnel: "ssl", wantStatus: "skipped_tls", wantExecutionStatus: report.ExecutionPartial},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			port := listener.Addr().(*net.TCPAddr).Port
			request := make(chan string, 1)
			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				connection, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				defer connection.Close()
				_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
				buffer := make([]byte, len(expectedRedisPING))
				if _, readErr := io.ReadFull(connection, buffer); readErr != nil {
					return
				}
				request <- string(buffer)
				_, _ = io.WriteString(connection, test.response)
			}()

			workspace := t.TempDir()
			nmapPath := filepath.Join(workspace, "nmap-fixture")
			nmapXML := fmt.Sprintf("<nmaprun><host><status state=\"up\"/><address addr=\"127.0.0.1\" addrtype=\"ipv4\"/><ports><port protocol=\"tcp\" portid=\"%d\"><state state=\"open\"/><service name=\"redis\" tunnel=\"%s\"/></port></ports></host></nmaprun>", port, test.tunnel)
			script := "#!/bin/sh\ncat <<'PENTA_NMAP_XML'\n" + nmapXML + "\nPENTA_NMAP_XML\n"
			if err := os.WriteFile(nmapPath, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			processRunner := &scanner.ProcessRunner{
				Tools:     statusResolverStub{status: toolmanager.ToolStatus{ToolID: "nmap", Status: toolmanager.StatusInstalled, Version: "fixture-1", Path: nmapPath}},
				Workspace: workspace,
			}
			task := scanner.Task{
				ID: "redis-ping", ModuleID: "network-service-audit",
				Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}, Port: port,
				Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
				Rate: 2, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: 3 * time.Second,
				AuthorizedScope: scope.Scope{
					Engagement: scope.Engagement{Name: "local Redis protocol test", Authorized: true},
					Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
					Policy: scope.Policy{
						ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1,
						AllowedPorts: []int{port}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"},
						AllowedCategories: []string{"network"},
					},
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result := (Adapter{Runner: processRunner}).Run(ctx, task)
			select {
			case got := <-request:
				if !test.wantRequest {
					t.Fatalf("adapter sent plaintext Redis payload over TLS-wrapped service: %q", got)
				}
				if got != expectedRedisPING {
					t.Fatalf("sent Redis payload %q; want one PING only", got)
				}
			default:
				if test.wantRequest {
					_ = listener.Close()
					<-serverDone
					t.Fatal("Redis service was detected, but the adapter did not send the bounded PING")
				}
			}
			if result.Status != test.wantExecutionStatus {
				t.Fatalf("result status=%s reason=%q", result.Status, result.Reason)
			}
			if test.response != "" && strings.Contains(result.Reason, test.response) {
				t.Fatalf("raw Redis response was retained in result reason: %q", result.Reason)
			}
			foundEvidence := false
			foundFinding := false
			for _, evidence := range result.Evidence {
				if strings.Contains(evidence.Content, "redis_ping="+test.wantStatus) {
					foundEvidence = true
				}
				if test.response != "" && strings.Contains(evidence.Content, test.response) {
					t.Fatalf("raw Redis reply was retained in evidence: %#v", evidence)
				}
			}
			for _, finding := range result.Findings {
				if strings.Contains(finding.Title, "unauthenticated PING") {
					foundFinding = true
					if finding.Asset == "" || finding.EvidenceID == "" || finding.Confidence != 0 || finding.ConfidenceClass != report.ConfidenceVerified || finding.VerificationStatus != report.VerificationVerified || finding.ConfidenceRationale == "" {
						t.Fatalf("Redis finding lacks asset/evidence/qualitative verification: %#v", finding)
					}
					for _, evidence := range result.Evidence {
						if evidence.ID == finding.EvidenceID && (evidence.CollectorID != "penta-redis-probe" || evidence.SourceType != "verification" || evidence.ConfidenceClass != report.ConfidenceVerified || evidence.VerificationStatus != report.VerificationVerified) {
							t.Fatalf("Redis PING evidence lacks verified provenance: %#v", evidence)
						}
					}
				}
			}
			if !foundEvidence || foundFinding != test.wantFinding {
				t.Fatalf("evidence=%t finding=%t want evidence and finding=%t; result=%#v", foundEvidence, foundFinding, test.wantFinding, result)
			}
			if test.wantFinding {
				reportValue := report.Report{
					GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"127.0.0.1"}},
					Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations,
				}
				if err := report.WriteJSON(&strings.Builder{}, reportValue); err != nil {
					t.Fatalf("Redis finding does not satisfy report validation: %v", err)
				}
			}
		})
	}
}

func TestNmapAdapterDoesNotKeepOrProbeRedisOutputOutsideRequestedTargets(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	accepted := make(chan struct{}, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		accepted <- struct{}{}
	}()

	workspace := t.TempDir()
	nmapPath := filepath.Join(workspace, "nmap-fixture")
	nmapXML := fmt.Sprintf("<nmaprun><host><status state=\"up\"/><address addr=\"127.0.0.1\" addrtype=\"ipv4\"/><ports><port protocol=\"tcp\" portid=\"%d\"><state state=\"open\"/><service name=\"redis\"/></port></ports></host></nmaprun>", port)
	if err := os.WriteFile(nmapPath, []byte("#!/bin/sh\ncat <<'PENTA_NMAP_XML'\n"+nmapXML+"\nPENTA_NMAP_XML\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &scanner.ProcessRunner{
		Tools:     statusResolverStub{status: toolmanager.ToolStatus{ToolID: "nmap", Status: toolmanager.StatusInstalled, Version: "fixture-1", Path: nmapPath}},
		Workspace: workspace,
	}
	task := scanner.Task{
		ID: "redis-out-of-scope", ModuleID: "network-service-audit",
		Target: target.Target{Kind: target.KindAddress, Host: "192.0.2.10"}, Port: port,
		Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 2, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: 2 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "output target filter", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"192.0.2.10"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{port}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"}, AllowedCategories: []string{"network"}},
		},
	}
	result := (Adapter{Runner: runner}).Run(context.Background(), task)
	if len(result.Assets) != 0 || len(result.Evidence) != 0 || len(result.Findings) != 0 {
		t.Fatalf("Nmap output for an unrequested host was retained: %#v", result)
	}
	select {
	case <-accepted:
		t.Fatal("adapter connected to a Redis host absent from its authorized target list")
	default:
	}
	_ = listener.Close()
	<-serverDone
}

func TestNmapAdapterDropsServiceRecordsOutsideSelectedTCPPort(t *testing.T) {
	workspace := t.TempDir()
	nmapPath := filepath.Join(workspace, "nmap-fixture")
	selectedPort, extraPort := 23456, 23457
	nmapXML := fmt.Sprintf("<nmaprun><host><status state=\"up\"/><address addr=\"192.0.2.10\" addrtype=\"ipv4\"/><ports><port protocol=\"tcp\" portid=\"%d\"><state state=\"open\"/><service name=\"http\"/></port><port protocol=\"tcp\" portid=\"%d\"><state state=\"open\"/><service name=\"redis\"/></port></ports></host></nmaprun>", selectedPort, extraPort)
	if err := os.WriteFile(nmapPath, []byte("#!/bin/sh\ncat <<'PENTA_NMAP_XML'\n"+nmapXML+"\nPENTA_NMAP_XML\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &scanner.ProcessRunner{
		Tools:     statusResolverStub{status: toolmanager.ToolStatus{ToolID: "nmap", Status: toolmanager.StatusInstalled, Version: "fixture-1", Path: nmapPath}},
		Workspace: workspace,
	}
	task := scanner.Task{
		ID: "selected-port-only", ModuleID: "network-service-audit",
		Target: target.Target{Kind: target.KindAddress, Host: "192.0.2.10"}, Port: selectedPort,
		Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 2, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: 2 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "selected port only", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"192.0.2.10"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{selectedPort}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"}, AllowedCategories: []string{"network"}},
		},
	}
	result := (Adapter{Runner: runner}).Run(context.Background(), task)
	if len(result.Assets) != 1 || len(result.Assets[0].Services) != 1 || result.Assets[0].Services[0].Port != selectedPort {
		t.Fatalf("Nmap result retained a service outside the selected port: %#v", result)
	}
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "discarded 1 Nmap service record(s) outside the selected TCP port") {
		t.Fatalf("discarded service record was not surfaced: %#v", result)
	}
}

func TestNmapAdapterDoesNotSendRedisPINGToNonRedisService(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	accepted := make(chan struct{}, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		accepted <- struct{}{}
	}()

	workspace := t.TempDir()
	nmapPath := filepath.Join(workspace, "nmap-fixture")
	nmapXML := fmt.Sprintf("<nmaprun><host><status state=\"up\"/><address addr=\"127.0.0.1\" addrtype=\"ipv4\"/><ports><port protocol=\"tcp\" portid=\"%d\"><state state=\"open\"/><service name=\"http\" product=\"nginx\"/></port></ports></host></nmaprun>", port)
	if err := os.WriteFile(nmapPath, []byte("#!/bin/sh\ncat <<'PENTA_NMAP_XML'\n"+nmapXML+"\nPENTA_NMAP_XML\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &scanner.ProcessRunner{
		Tools:     statusResolverStub{status: toolmanager.ToolStatus{ToolID: "nmap", Status: toolmanager.StatusInstalled, Version: "fixture-1", Path: nmapPath}},
		Workspace: workspace,
	}
	task := scanner.Task{
		ID: "non-redis-service", ModuleID: "network-service-audit",
		Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}, Port: port,
		Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 2, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: 2 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "non-Redis protocol guard", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{port}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"}, AllowedCategories: []string{"network"}},
		},
	}
	result := (Adapter{Runner: runner}).Run(context.Background(), task)
	for _, evidence := range result.Evidence {
		if evidence.Kind == "redis_protocol_probe" {
			t.Fatalf("non-Redis service produced Redis probe evidence: %#v", evidence)
		}
	}
	if len(result.Findings) != 0 {
		t.Fatalf("non-Redis service produced Redis findings: %#v", result.Findings)
	}
	_ = listener.Close()
	select {
	case <-accepted:
		t.Fatal("adapter connected to non-Redis service with Redis PING")
	default:
	}
	<-serverDone
}

func TestNmapAdapterReportsRedisProbeTimeout(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	request := make(chan string, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		buffer := make([]byte, len(expectedRedisPING))
		if _, readErr := io.ReadFull(connection, buffer); readErr != nil {
			return
		}
		request <- string(buffer)
		_, _ = io.Copy(io.Discard, connection)
	}()

	workspace := t.TempDir()
	nmapPath := filepath.Join(workspace, "nmap-fixture")
	nmapXML := fmt.Sprintf("<nmaprun><host><status state=\"up\"/><address addr=\"127.0.0.1\" addrtype=\"ipv4\"/><ports><port protocol=\"tcp\" portid=\"%d\"><state state=\"open\"/><service name=\"redis\"/></port></ports></host></nmaprun>", port)
	if err := os.WriteFile(nmapPath, []byte("#!/bin/sh\ncat <<'PENTA_NMAP_XML'\n"+nmapXML+"\nPENTA_NMAP_XML\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &scanner.ProcessRunner{
		Tools:     statusResolverStub{status: toolmanager.ToolStatus{ToolID: "nmap", Status: toolmanager.StatusInstalled, Version: "fixture-1", Path: nmapPath}},
		Workspace: workspace,
	}
	task := scanner.Task{
		ID: "redis-timeout", ModuleID: "network-service-audit",
		Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1"}, Port: port,
		Action: scope.ActionActive, Method: "NETWORK_SERVICE_AUDIT", Category: "network",
		Rate: 2, Concurrency: 1, HostsRequested: 1, Preset: "standard", Timeout: 100 * time.Millisecond,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "Redis timeout classification", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{port}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"}, AllowedCategories: []string{"network"}},
		},
	}
	started := time.Now()
	result := (Adapter{Runner: runner}).Run(context.Background(), task)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("Redis probe exceeded its bounded deadline: %s", elapsed)
	}
	select {
	case got := <-request:
		if got != expectedRedisPING {
			t.Fatalf("sent Redis payload %q; want one PING only", got)
		}
	default:
		t.Fatal("Redis was identified but the bounded PING was not sent")
	}
	<-serverDone
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "timed out") {
		t.Fatalf("Redis timeout was not reported explicitly: %#v", result)
	}
	foundTimeout := false
	for _, evidence := range result.Evidence {
		if strings.Contains(evidence.Content, "redis_ping=timed_out") {
			foundTimeout = true
		}
	}
	if !foundTimeout || len(result.Findings) != 0 {
		t.Fatalf("timeout should be categorical evidence without an exposure finding: %#v", result)
	}
}
