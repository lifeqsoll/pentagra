package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/spf13/cobra"
	"penta/internal/audit"
	"penta/internal/modules"
	"penta/internal/report"
	"penta/internal/scanner"
	localadapter "penta/internal/scanner/adapters/local"
	"penta/internal/scanner/adapters/nuclei"
	postgresadapter "penta/internal/scanner/adapters/postgres"
	proxyvpnadapter "penta/internal/scanner/adapters/proxyvpn"
	"penta/internal/storage"
	"penta/internal/target"
	builtinmodules "penta/modules"
)

func TestPostgreSQLProfileUsesOrchestratorByDefault(t *testing.T) {
	if !shouldUseOrchestrator(&cobra.Command{}, "postgresql", []string{"db.example.test"}, "", nil, nil, nil, false, false) {
		t.Fatal("postgresql profile should use the resumable module orchestrator by default")
	}
}

func TestScanStatusReflectsPartialModuleOutcomes(t *testing.T) {
	got := scanStatus(context.Background(), map[string]scanner.TaskResult{
		"postgres-inventory": {ModuleID: "postgres-inventory", Status: report.ExecutionPartial, Reason: "catalog queries were incomplete"},
	})
	if got != "partial" {
		t.Fatalf("scanStatus() = %q, want partial", got)
	}
}

func TestPostgreSQLCLIUsesAdaptersAndDoesNotPersistRuntimePassword(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	const secret = "fixture-postgres-secret"
	const scanID = "scan-20261201-0123456789abcdef01234567"
	t.Setenv("PG_TEST_SECRET", secret)
	scopePath := writeOrchestratedPostgresScope(t)
	var calls int
	adapter := scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
		calls++
		return scanner.ModuleResult{Status: report.ExecutionCompleted}
	})
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{
				"dns-inventory": adapter, "postgres-capability": adapter, "postgres-inventory": adapter,
			}, nil
		},
		OpenStore: storage.Open,
		NewScanID: func() (string, error) { return scanID, nil },
	}
	command := newScanCommandWithDependencies(audit.Runner{}, dependencies)
	var output strings.Builder
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{
		"--profile", "postgresql", "--target", "db.example.test", "--scope", scopePath, "--ack-authorized", "--json",
		"--pg-user", "audit_reader", "--pg-database", "inventory", "--pg-password-env", "PG_TEST_SECRET",
	})
	if err := command.Execute(); err != nil {
		t.Fatalf("PostgreSQL orchestrated scan: %v; output=%s", err, output.String())
	}
	if calls != 3 {
		t.Fatalf("PostgreSQL profile dispatched %d adapter(s), want dns, capability, and catalog modules", calls)
	}
	if strings.Contains(output.String(), secret) {
		t.Fatalf("command output leaked runtime password: %s", output.String())
	}
	storePath := filepath.Join(root, ".local", "share", "penta", "penta.db")
	store, err := storage.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	scan, err := store.GetScan(context.Background(), scanID)
	if err != nil {
		t.Fatal(err)
	}
	storedTasks, err := store.GetScanTasks(context.Background(), scan.ID)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(struct {
		Plan  json.RawMessage `json:"plan"`
		Tasks any             `json:"tasks"`
	}{Plan: scan.PlanJSON, Tasks: storedTasks})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), secret) || strings.Contains(string(encoded), "password") {
		t.Fatalf("saved scan plan or task data contains runtime credentials: %s", encoded)
	}
}

func writeOrchestratedPostgresScope(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "postgres-scope.yaml")
	contents := "engagement:\n" +
		"  name: orchestrated PostgreSQL fixture\n" +
		"  authorized: true\n" +
		"targets:\n" +
		"  domains: [db.example.test]\n" +
		"policy:\n" +
		"  passive: true\n" +
		"  active_scanning: true\n" +
		"  authenticated_audit: true\n" +
		"  max_rate: 1\n" +
		"  max_concurrency: 1\n" +
		"  max_hosts: 4\n" +
		"  allowed_ports: [5432]\n" +
		"  allowed_methods: [DNS_QUERY, PG_SSL_REQUEST, PG_GSSENC_REQUEST, PG_TLS_NEGOTIATION, PG_STARTUP_PROBE, PG_AUTH_READONLY]\n" +
		"  allowed_categories: [dns, postgresql]\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBuildScanAdaptersUseWorkspaceAbsoluteNucleiTemplatePath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	workspace := t.TempDir()

	adapters, err := buildScanAdapters(scanDependencies{}, workspace)
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	adapter, ok := adapters["web-template-audit"].(nuclei.Adapter)
	if !ok {
		t.Fatalf("web-template-audit adapter has type %T", adapters["web-template-audit"])
	}
	want := filepath.Join(workspace, "templates", "nuclei-safe")
	if adapter.TemplateRoot != want {
		t.Fatalf("Nuclei template root = %q, want %q", adapter.TemplateRoot, want)
	}
}

func TestBuildScanAdaptersRegisterEveryLocalInventoryModule(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	adapters, err := buildScanAdapters(scanDependencies{}, t.TempDir())
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	for _, id := range []string{"linux-inventory", "network-inventory", "proxy-inventory", "vpn-inventory", "core-inventory"} {
		adapter, ok := adapters[id].(localadapter.Adapter)
		if !ok {
			t.Errorf("%s adapter = %T, want local.Adapter", id, adapters[id])
			continue
		}
		if adapter.Collector == nil || adapter.ToolStatus == nil {
			t.Errorf("%s adapter dependencies were not registered: %#v", id, adapter)
		}
		if id == "linux-inventory" {
			collector, ok := adapter.Collector.(audit.LinuxCollector)
			if !ok {
				t.Fatalf("local collector has type %T, want audit.LinuxCollector", adapter.Collector)
			}
			if _, ok := collector.Commands.(localadapter.ManagedCommandRunner); !ok {
				t.Errorf("local command runner has type %T, want Tool Manager managed runner", collector.Commands)
			}
		}
	}
}

func TestBuildScanAdaptersRegisterPanelFingerprintAndExistingCoreInventory(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	adapters, err := buildScanAdapters(scanDependencies{}, t.TempDir())
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	if _, ok := adapters["panel-fingerprint"].(proxyvpnadapter.PanelAdapter); !ok {
		t.Fatalf("panel-fingerprint adapter = %T, want proxyvpn.PanelAdapter", adapters["panel-fingerprint"])
	}
	core, ok := adapters["core-inventory"].(localadapter.Adapter)
	if !ok || core.Collector == nil || core.ToolStatus == nil {
		t.Fatalf("core-inventory adapter = %T/%#v, want existing module-scoped local adapter", adapters["core-inventory"], core)
	}
}

func TestEveryImplementedBuiltInModuleHasAnOrchestratorAdapter(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	adapters, err := buildScanAdapters(scanDependencies{}, t.TempDir())
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	for _, module := range registry.List() {
		if module.Status != modules.StatusImplemented || len(module.ApplicableProfiles) == 0 {
			continue
		}
		if adapters[module.ID] == nil {
			t.Errorf("implemented module %q (profiles %v) has no planner adapter", module.ID, module.ApplicableProfiles)
		}
	}
}

func TestValidatePlanAdaptersRejectsMissingRunnableModuleAdapter(t *testing.T) {
	err := validatePlanAdapters(scanner.Plan{Tasks: []scanner.Task{{ModuleID: "dns-inventory"}}}, nil)
	if err == nil || !strings.Contains(err.Error(), "dns-inventory") {
		t.Fatalf("validatePlanAdapters() error = %v, want missing dns-inventory adapter", err)
	}
}

func TestBuildScanAdaptersRegisterPostgreSQLModulesWithRuntimeCredentials(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	secret := "fixture-postgres-secret"
	adapters, err := buildScanAdapters(scanDependencies{
		PostgresStartupUser: "audit_reader", PostgresStartupDatabase: "inventory",
		PostgresCredentials: &audit.PostgresCredentials{User: "audit_reader", Database: "inventory", Password: secret},
	}, t.TempDir())
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	capability, ok := adapters["postgres-capability"].(postgresadapter.CapabilityAdapter)
	if !ok || capability.StartupUser != "audit_reader" || capability.StartupDatabase != "inventory" {
		t.Fatalf("postgres-capability adapter/config = %T/%#v", adapters["postgres-capability"], capability)
	}
	protocolProbe, ok := capability.Probe.(postgresadapter.ProtocolProbe)
	if !ok || !protocolProbe.Probe.TLSMetadata || !protocolProbe.Probe.CheckTLSVersions || !protocolProbe.Probe.CheckCipherSuites || !protocolProbe.Probe.CheckGSSENC {
		t.Fatalf("postgres-capability probe did not enable the configured TLS/GSS checks: %#v", capability.Probe)
	}
	inventory, ok := adapters["postgres-inventory"].(postgresadapter.InventoryAdapter)
	if !ok || inventory.Credentials == nil || inventory.Credentials.Password != secret {
		t.Fatalf("postgres-inventory adapter/config = %T/%#v", adapters["postgres-inventory"], inventory)
	}
	if _, err := json.Marshal(scanner.Task{ModuleID: "postgres-inventory"}); err != nil {
		t.Fatal(err)
	}
}

func TestPostgreSQLRuntimeCredentialsDoNotEnterTaskJSON(t *testing.T) {
	secret := "fixture-postgres-secret"
	dependencies, err := configurePostgresRuntime(scanDependencies{}, "audit_reader", "inventory", "PG_TEST_SECRET", true, func(string) string { return secret })
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(scanner.Task{ModuleID: "postgres-inventory", Target: target.Target{Host: "db.example.test"}})
	if err != nil {
		t.Fatal(err)
	}
	if dependencies.PostgresCredentials == nil || dependencies.PostgresCredentials.Password != secret || strings.Contains(string(encoded), secret) {
		t.Fatalf("runtime credential injection or task redaction failed: deps=%#v task=%s", dependencies, encoded)
	}
	if strings.Contains(string(encoded), "password") || strings.Contains(string(encoded), "fixture-postgres-secret") {
		t.Fatalf("task JSON contains credentials: %s", encoded)
	}
}

func TestOrchestratorRunsLocalModulesAgainstFakeReadOnlySources(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writeLocalPlannerScope(t, "127.0.0.1")
	var commandCalls []string
	collector := &recordingAuditLocalCollector{collector: audit.LinuxCollector{
		FS: fstest.MapFS{
			"etc/os-release":            {Data: []byte("ID=fixture\nNAME=Fixture Linux\n")},
			"proc/sys/kernel/osrelease": {Data: []byte("6.1-fixture\n")},
			"proc/net/tcp":              {Data: []byte("sl local_address rem_address st tx_queue\n0: 00000000:1F90 00000000:0000 0A 0:0\n")},
			"proc/net/tcp6":             {Data: []byte("sl local_address rem_address st tx_queue\n")},
			"proc/net/udp":              {Data: []byte("sl local_address rem_address st tx_queue\n")},
			"proc/net/udp6":             {Data: []byte("sl local_address rem_address st tx_queue\n")},
		},
		GOOS: "linux", GOARCH: "amd64",
		Interfaces: func() ([]audit.InterfaceInfo, error) {
			return []audit.InterfaceInfo{{Name: "lo", Addresses: []string{"127.0.0.1/8"}}}, nil
		},
		Commands: appLocalCommandFunc(func(_ context.Context, name string, _ []string) ([]byte, error) {
			commandCalls = append(commandCalls, name)
			return nil, &exec.Error{Name: name, Err: exec.ErrNotFound}
		}),
	}}
	local := localadapter.Adapter{Collector: collector}
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"linux-inventory": local, "network-inventory": local}, nil
		},
		OpenStore: storage.Open,
	}
	command := newScanCommandWithDependencies(audit.Runner{}, dependencies)
	var output strings.Builder
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "linux-vps", "--local", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("local orchestrator integration: %v; output=%s", err, output.String())
	}
	if len(collector.modules) != 2 || collector.modules[0] != "linux-inventory" || collector.modules[1] != "network-inventory" {
		t.Fatalf("collected module sequence = %#v", collector.modules)
	}
	if len(commandCalls) == 0 {
		t.Fatal("linux inventory did not query optional local command sources")
	}
	for _, name := range commandCalls {
		if strings.Contains(name, "/") {
			t.Errorf("local collector passed a binary path instead of a Tool Manager ID: %q", name)
		}
	}
	if !strings.Contains(output.String(), "source_statuses") || !strings.Contains(output.String(), "network-inventory") {
		t.Fatalf("local module evidence or executions missing: %s", output.String())
	}
}

type recordingAuditLocalCollector struct {
	collector audit.LinuxCollector
	modules   []string
}

func (collector *recordingAuditLocalCollector) CollectModule(ctx context.Context, moduleID string) (audit.LocalSnapshot, error) {
	collector.modules = append(collector.modules, moduleID)
	return collector.collector.CollectModule(ctx, moduleID)
}

type appLocalCommandFunc func(context.Context, string, []string) ([]byte, error)

func (runner appLocalCommandFunc) Run(ctx context.Context, name string, args []string) ([]byte, error) {
	return runner(ctx, name, args)
}
