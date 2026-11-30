package tls

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestAdapterCollectsVerifiedTLSMetadataAndGraphRelationsOnLoopback(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	port := server.Listener.Addr().(*net.TCPAddr).Port
	task := tlsTask(port)
	result := (Adapter{RootCAs: roots}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Evidence) == 0 || len(result.Assets) < 3 {
		t.Fatalf("TLS audit result = %#v", result)
	}
	var terminates bool
	for _, relation := range result.Relations {
		terminates = terminates || relation.Type == report.RelationTerminatesTLS
	}
	if !terminates {
		t.Fatalf("TERMINATES_TLS relation missing: %#v", result.Relations)
	}
	serialized := report.Report{GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"localhost"}}, Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations}
	if err := report.WriteJSON(&strings.Builder{}, serialized); err != nil {
		t.Fatalf("TLS output violates report schema: %v", err)
	}
}

func TestAdapterRejectsOutOfScopeDNSAddresses(t *testing.T) {
	task := tlsTask(443)
	task.Target = target.Target{Kind: target.KindAddress, Host: "127.0.0.1", Scheme: "https", Port: 443}
	task.AuthorizedScope.Targets.Domains = nil
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.1"}
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope {
		t.Fatalf("out-of-scope TLS address status=%s reason=%q", result.Status, result.Reason)
	}
}

func tlsTask(port int) scanner.Task {
	return scanner.Task{
		ModuleID: "tls-audit", Target: target.Target{Kind: target.KindAddress, Host: "127.0.0.1", Scheme: "https", Port: port},
		Port: port, Action: scope.ActionActive, Method: "TLS_HANDSHAKE", Category: "tls", Rate: 1, Concurrency: 1, HostsRequested: 1, Timeout: 3 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "TLS loopback", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{port}, AllowedMethods: []string{"TLS_HANDSHAKE"}, AllowedCategories: []string{"tls"}},
		},
	}
}
