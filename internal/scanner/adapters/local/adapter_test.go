package local

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/audit"
	"penta/internal/proxyvpn"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
	"penta/internal/tools"
)

func TestAdapterNormalizesModuleEvidenceAndGraphRelations(t *testing.T) {
	collector := &snapshotCollector{snapshot: audit.LocalSnapshot{
		OS: map[string]string{"ID": "example"}, Kernel: "6.1-test",
		Routes:     []audit.LocalRoute{{Family: "ipv4", Destination: "0.0.0.0/0", Gateway: "192.0.2.1", Interface: "eth0", Metric: 100}},
		Processes:  []audit.LocalProcess{{PID: 42, Name: "xray", Binary: "/usr/bin/xray", Arguments: []string{"xray", "--token=top-secret", "123e4567-e89b-12d3-a456-426614174000"}}},
		Services:   []audit.LocalService{{Name: "xray.service", Active: "active", State: "running"}},
		Containers: []audit.LocalContainer{{Runtime: "docker", ID: "container-1", Name: "api", State: "running", Mounts: []audit.LocalContainerMount{{Sensitive: true, ReadWrite: true}}}},
		Configs:    []audit.LocalConfig{{Path: "etc/ssh/sshd_config", Mode: "0600", Issues: []audit.LocalConfigIssue{{ID: "root-login", Title: "SSH permits root login", Description: "PermitRootLogin yes", Severity: "medium", Remediation: "Disable direct root login"}}}},
		Sources:    []audit.LocalSourceStatus{{Source: "processes", Status: "completed"}, {Source: "systemd", Status: "completed"}},
	}}
	adapter := Adapter{Collector: collector, Now: func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }}
	result := adapter.Run(context.Background(), localTask("linux-inventory"))
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Run() status = %s: %s", result.Status, result.Reason)
	}
	if len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Content, "processes") {
		t.Fatalf("module evidence = %#v", result.Evidence)
	}
	encoded := result.Evidence[0].Content
	for _, secret := range []string{"top-secret", "123e4567-e89b-12d3-a456-426614174000"} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("evidence leaked %q: %s", secret, encoded)
		}
	}
	assetsJSON, err := json.Marshal(result.Assets)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(assetsJSON), "mount-secret") {
		t.Fatalf("container asset metadata leaked mount secret: %s", assetsJSON)
	}
	if len(result.Findings) != 1 || result.Findings[0].EvidenceID != result.Evidence[0].ID || result.Findings[0].CVSS != nil || result.Findings[0].CVE != "" {
		t.Fatalf("findings = %#v", result.Findings)
	}
	processID := "local-process-"
	var gotProcessID string
	for _, asset := range result.Assets {
		if strings.HasPrefix(asset.ID, processID) {
			gotProcessID = asset.ID
			if len(asset.EvidenceIDs) != 1 || asset.Source == "" || asset.Confidence != 0 {
				t.Errorf("process asset provenance = %#v", asset)
			}
		}
	}
	if gotProcessID == "" {
		t.Fatalf("process asset missing from %#v", result.Assets)
	}
	var routeID string
	for _, asset := range result.Assets {
		if asset.Type == "network_route" {
			routeID = asset.ID
			if asset.Source == "" || asset.Confidence != 0 || asset.Metadata["destination"] != "0.0.0.0/0" {
				t.Errorf("route asset provenance/metadata = %#v", asset)
			}
		}
	}
	if routeID == "" {
		t.Fatalf("route asset missing from %#v", result.Assets)
	}
	foundRunRelation := false
	foundRouteRelation := false
	for _, relation := range result.Relations {
		if relation.ToID == gotProcessID && relation.Type == report.RelationRuns {
			foundRunRelation = true
			if len(relation.EvidenceIDs) != 1 || relation.Source == "" || relation.Confidence != 0 {
				t.Errorf("RUNS relation provenance = %#v", relation)
			}
		}
		if relation.ToID == routeID && relation.Type == report.RelationRoutesTo {
			foundRouteRelation = true
			if len(relation.EvidenceIDs) != 1 || relation.Source == "" || relation.Confidence != 0 {
				t.Errorf("ROUTES_TO relation provenance = %#v", relation)
			}
		}
	}
	if !foundRunRelation {
		t.Fatalf("host-to-process RUNS relation missing: %#v", result.Relations)
	}
	if !foundRouteRelation {
		t.Fatalf("host-to-route ROUTES_TO relation missing: %#v", result.Relations)
	}
	serialized := report.Report{
		GeneratedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), Scope: report.AuditScope{Targets: []string{"local"}},
		Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations,
	}
	if err := report.WriteJSON(new(strings.Builder), serialized); err != nil {
		t.Fatalf("local route graph failed report validation: %v", err)
	}
	if collector.moduleID != "linux-inventory" {
		t.Fatalf("collector module = %q", collector.moduleID)
	}
}

func TestCoreAdapterRecordsSanitizedToolStatusAndPartialFailure(t *testing.T) {
	status := &toolStatuses{err: errors.New("private executable path /opt/private/xray and raw output secret")}
	adapter := Adapter{Collector: &snapshotCollector{snapshot: audit.LocalSnapshot{Listeners: []audit.LocalListener{{Protocol: "tcp", Port: 443}}}}, ToolStatus: status}
	result := adapter.Run(context.Background(), localTask("core-inventory"))
	if result.Status != report.ExecutionCompleted || result.Reason == "" {
		t.Fatalf("Run() status/reason = %s / %q; want completed with source degradation", result.Status, result.Reason)
	}
	if len(status.ids) != len(proxyvpn.CoreToolIDs()) {
		t.Fatalf("tool status IDs = %#v", status.ids)
	}
	if len(result.Evidence) < 2 {
		t.Fatalf("evidence = %#v, want local and tool source statuses", result.Evidence)
	}
	if len(result.ToolSnapshots) != len(proxyvpn.CoreToolIDs()) {
		t.Fatalf("tool snapshots = %#v, want one unknown/unused record per catalog ID", result.ToolSnapshots)
	}
	for _, snapshot := range result.ToolSnapshots {
		if snapshot.DetectedVersion != "unknown" || snapshot.VersionDetectionStatus != report.VersionDetectionUnknown || snapshot.UsageStatus != report.ToolUsageNotUsed {
			t.Errorf("tool status lookup failure was not represented as unknown and unused: %#v", snapshot)
		}
	}
	encoded := result.Evidence[len(result.Evidence)-1].Content + result.Reason
	for _, secret := range []string{"/opt/private/xray", "raw output secret"} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("tool failure leaked %q: %s", secret, encoded)
		}
	}
	if !strings.Contains(encoded, "unknown") {
		t.Fatalf("tool status evidence lacks explicit unknown status: %s", encoded)
	}
}

func TestAdapterRejectsRemoteAndOutOfScopeTasksBeforeCollection(t *testing.T) {
	collector := &snapshotCollector{}
	adapter := Adapter{Collector: collector}
	task := localTask("linux-inventory")
	task.Target = target.Target{Kind: target.KindDomain, Host: "example.org"}
	if result := adapter.Run(context.Background(), task); result.Status != report.ExecutionDeniedScope {
		t.Fatalf("remote target status = %s, want denied_scope", result.Status)
	}
	if collector.calls != 0 {
		t.Fatalf("collector called %d times for remote target", collector.calls)
	}
	task = localTask("linux-inventory")
	task.AuthorizedScope.Targets.IPs = nil
	if result := adapter.Run(context.Background(), task); result.Status != report.ExecutionDeniedScope {
		t.Fatalf("out-of-scope local task status = %s, want denied_scope", result.Status)
	}
	if collector.calls != 0 {
		t.Fatalf("collector called %d times for denied task", collector.calls)
	}
}

func TestAdapterReportsNonLinuxCollectorFailure(t *testing.T) {
	adapter := Adapter{Collector: &snapshotCollector{err: errors.New("local Linux inventory is supported only on Linux")}}
	result := adapter.Run(context.Background(), localTask("linux-inventory"))
	if result.Status != report.ExecutionFailedStart || !strings.Contains(result.Reason, "only on Linux") {
		t.Fatalf("Run() = %#v, want clear unsupported-platform failure", result)
	}
}

func TestManagedCommandRunnerResolvesCatalogIDBeforeExecution(t *testing.T) {
	resolver := &commandToolResolver{statuses: []tools.ToolStatus{{ToolID: "systemctl", Status: tools.StatusInstalled}}}
	processRunner := &scanner.ProcessRunner{Tools: resolver, Workspace: t.TempDir()}
	_, err := (ManagedCommandRunner{Runner: processRunner}).Run(context.Background(), "systemctl", []string{"--version"})
	if err == nil {
		t.Fatal("unverified catalog entry unexpectedly executed")
	}
	outcome, ok := err.(interface{ LocalCommandOutcome() (string, string) })
	if !ok {
		t.Fatalf("error %T does not expose source status", err)
	}
	status, _ := outcome.LocalCommandOutcome()
	if status != "skipped" {
		t.Fatalf("local command status = %q, want skipped for unverified binary", status)
	}
	if len(resolver.ids) != 1 || resolver.ids[0] != "systemctl" {
		t.Fatalf("Tool Manager IDs = %#v, want systemctl", resolver.ids)
	}
}

func TestAdapterRecordsManagedLocalCommandProcessOutcome(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("shell helper fixture is Unix-specific")
	}
	for _, test := range []struct {
		name          string
		toolStatus    tools.Status
		wantStatus    report.ExecutionStatus
		wantAvailable bool
	}{
		{name: "completed", toolStatus: tools.StatusInstalled, wantStatus: report.ExecutionCompleted, wantAvailable: true},
		{name: "missing tool", toolStatus: tools.StatusMissing, wantStatus: report.ExecutionSkippedMissingTool},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			binary := filepath.Join(workspace, "systemctl-fixture")
			if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' 'systemd fixture 252'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			status := tools.ToolStatus{ToolID: "systemctl", Status: test.toolStatus, Version: "252"}
			if test.toolStatus == tools.StatusInstalled {
				status.Path = binary
			}
			resolver := &commandToolResolver{statuses: []tools.ToolStatus{status}}
			runner := &scanner.ProcessRunner{Tools: resolver, Workspace: workspace}
			collector := managedCommandCollector{commands: ManagedCommandRunner{Runner: runner}}
			result := (Adapter{Collector: collector}).Run(context.Background(), localTask("linux-inventory"))
			if len(result.ProcessExecutions) != 1 {
				t.Fatalf("local task process outcomes = %#v, want one safe process record", result.ProcessExecutions)
			}
			process := result.ProcessExecutions[0]
			if process.ToolID != "systemctl" || process.Status != test.wantStatus || process.OutputAvailable != test.wantAvailable {
				t.Fatalf("local process outcome = %#v", process)
			}
			encoded, err := json.Marshal(process)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), binary) || strings.Contains(string(encoded), "--version") || strings.Contains(string(encoded), "systemd fixture") {
				t.Fatalf("local process record exposed executable arguments or output: %s", encoded)
			}
		})
	}
}

type snapshotCollector struct {
	snapshot audit.LocalSnapshot
	err      error
	moduleID string
	calls    int
}

type managedCommandCollector struct{ commands audit.LocalCommandRunner }

func (collector managedCommandCollector) CollectModule(ctx context.Context, moduleID string) (audit.LocalSnapshot, error) {
	_, err := collector.commands.Run(ctx, "systemctl", []string{"--version"})
	status := "completed"
	if err != nil {
		status = "skipped"
	}
	return audit.LocalSnapshot{Sources: []audit.LocalSourceStatus{{Source: "systemd", Status: status}}}, nil
}

func (collector *snapshotCollector) CollectModule(_ context.Context, moduleID string) (audit.LocalSnapshot, error) {
	collector.calls++
	collector.moduleID = moduleID
	return collector.snapshot, collector.err
}

type toolStatuses struct {
	ids []string
	err error
}

type commandToolResolver struct {
	statuses []tools.ToolStatus
	ids      []string
}

func (resolver *commandToolResolver) StatusForIDs(_ context.Context, ids []string) ([]tools.ToolStatus, error) {
	resolver.ids = append([]string(nil), ids...)
	return resolver.statuses, nil
}

func (provider *toolStatuses) StatusForIDs(_ context.Context, ids []string) ([]tools.ToolStatus, error) {
	provider.ids = append([]string(nil), ids...)
	if provider.err != nil {
		return nil, provider.err
	}
	return []tools.ToolStatus{{ToolID: "xray-core", Status: tools.StatusMissing}, {ToolID: "sing-box", Status: tools.StatusInstalled, Version: "1.2.3"}}, nil
}

func localTask(moduleID string) scanner.Task {
	return scanner.Task{
		ModuleID: moduleID, ProfileID: "linux-vps", Target: target.Target{Kind: target.KindLocal, Host: "local"},
		Action: scope.ActionConfigRead, Category: "local_inventory", Method: "LOCAL_READ", HostsRequested: 1,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "fixture", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedCategories: []string{"local_inventory"}},
		},
	}
}
