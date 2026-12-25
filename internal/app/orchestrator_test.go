package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"penta/internal/audit"
	"penta/internal/modules"
	"penta/internal/report"
	"penta/internal/scanner"
	dnsauditadapter "penta/internal/scanner/adapters/dnsaudit"
	localadapter "penta/internal/scanner/adapters/local"
	mongodbadapter "penta/internal/scanner/adapters/mongodb"
	mysqladapter "penta/internal/scanner/adapters/mysql"
	"penta/internal/scanner/adapters/nuclei"
	postgresadapter "penta/internal/scanner/adapters/postgres"
	proxyvpnadapter "penta/internal/scanner/adapters/proxyvpn"
	serviceapiadapter "penta/internal/scanner/adapters/serviceapi"
	webdiscoveryadapter "penta/internal/scanner/adapters/webdiscovery"
	"penta/internal/scope"
	"penta/internal/storage"
	"penta/internal/target"
	builtinmodules "penta/modules"
)

func TestScanStatusReflectsPartialModuleOutcomes(t *testing.T) {
	got := scanStatus(context.Background(), map[string]scanner.TaskResult{
		"postgres-inventory": {ModuleID: "postgres-inventory", Status: report.ExecutionPartial, Reason: "catalog queries were incomplete"},
	})
	if got != "partial" {
		t.Fatalf("scanStatus() = %q, want partial", got)
	}
}

func TestBuildScanReportPreservesTypedTaskFailure(t *testing.T) {
	failure := report.NewExecutionFailure(report.ErrorDeadlineExceeded, "http-analysis", "task timed out", true, context.DeadlineExceeded)
	result := buildScanReport("typed-error-scan", "web", scanner.Plan{
		Tasks: []scanner.Task{{ID: "http-task", ModuleID: "http-analysis"}},
	}, map[string]scanner.TaskResult{
		"http-task": {
			TaskID: "http-task", ModuleID: "http-analysis", Status: report.ExecutionFailedTimeout,
			Reason: "task timed out", Failure: failure,
		},
	})
	if len(result.ModuleExecutions) != 1 || result.ModuleExecutions[0].Failure == nil || result.ModuleExecutions[0].Failure.Code != report.ErrorDeadlineExceeded || !result.ModuleExecutions[0].Failure.Retryable {
		t.Fatalf("scan report lost typed task failure: %#v", result.ModuleExecutions)
	}
}

func TestBuildScanReportIncludesAuthorizedScopeRestrictions(t *testing.T) {
	restrictions := &report.ScopeRestrictions{
		Passive: true, ActiveScanning: true, AuthenticatedAudit: false,
		Exploitation: false, DoS: false, CredentialAttacks: false,
		MaxRate: 4, MaxConcurrency: 2, MaxHosts: 8,
		AllowedPorts: []int{80, 443}, AllowedMethods: []string{"GET", "HEAD"},
		AllowedCategories: []string{"http", "tls"},
		TimeWindows:       []report.ScopeTimeWindow{{Start: "09:00", End: "17:00"}},
	}
	result := buildScanReport("scope-policy-scan", "web", scanner.Plan{
		EngagementName: "local fixture", ScopeRestrictions: restrictions,
	}, map[string]scanner.TaskResult{})
	if result.Scope.Restrictions == nil {
		t.Fatal("scan report omitted the authorized scope restrictions")
	}
	got := result.Scope.Restrictions
	if !got.Passive || !got.ActiveScanning || got.AuthenticatedAudit || got.Exploitation || got.DoS || got.CredentialAttacks ||
		got.MaxRate != 4 || got.MaxConcurrency != 2 || got.MaxHosts != 8 ||
		len(got.AllowedPorts) != 2 || got.AllowedPorts[0] != 80 || got.AllowedPorts[1] != 443 ||
		len(got.AllowedMethods) != 2 || got.AllowedMethods[0] != "GET" || got.AllowedMethods[1] != "HEAD" ||
		len(got.AllowedCategories) != 2 || got.AllowedCategories[0] != "http" || got.AllowedCategories[1] != "tls" ||
		len(got.TimeWindows) != 1 || got.TimeWindows[0] != (report.ScopeTimeWindow{Start: "09:00", End: "17:00"}) {
		t.Fatalf("scan report scope restrictions = %#v", got)
	}
}

func TestBuildScanReportRecordsCurrentPOSTConsent(t *testing.T) {
	restrictions := &report.ScopeRestrictions{AllowPost: true}
	result := buildScanReport("scan-post-consent", "web-application", scanner.Plan{
		PostConsentGranted: true,
		ScopeRestrictions:  restrictions,
	}, map[string]scanner.TaskResult{})
	if result.Scope.Restrictions == nil || !result.Scope.Restrictions.AllowPost || !result.Scope.Restrictions.PostConsent {
		t.Fatalf("report did not distinguish scope POST grant from current-run consent: %#v", result.Scope.Restrictions)
	}
}

func TestBuildScanReportMergesSemanticDuplicateFindingsAndRelations(t *testing.T) {
	plan := scanner.Plan{Tasks: []scanner.Task{
		{ID: "task-a", ModuleID: "http-analysis"},
		{ID: "task-b", ModuleID: "web-template-audit"},
	}}
	results := map[string]scanner.TaskResult{
		"task-a": {
			TaskID: "task-a", ModuleID: "http-analysis", Status: report.ExecutionCompleted,
			Evidence:  []report.Evidence{{ID: "evidence-a", Kind: "http", Summary: "fixture response A"}},
			Assets:    []report.Asset{{ID: "asset-web", Type: "service", Name: "fixture.local"}},
			Findings:  []report.Finding{{ID: "finding-a", Title: "Weak TLS Policy", Category: "web", Severity: "medium", Asset: "asset-web", EvidenceID: "evidence-a", FirstSeen: "2026-01-01T00:00:00Z"}},
			Relations: []report.Relation{{ID: "relation-a", FromID: "asset-web", ToID: "finding-a", Type: report.RelationFoundBy, Source: "http-analysis", EvidenceIDs: []string{"evidence-a"}}},
		},
		"task-b": {
			TaskID: "task-b", ModuleID: "web-template-audit", Status: report.ExecutionCompleted,
			Evidence:  []report.Evidence{{ID: "evidence-b", Kind: "http", Summary: "fixture response B"}},
			Assets:    []report.Asset{{ID: "asset-web", Type: "service", Name: "fixture.local"}},
			Findings:  []report.Finding{{ID: "finding-b", Title: " weak TLS   policy ", Category: "WEB", Severity: "high", Asset: "asset-web", EvidenceID: "evidence-b", LastSeen: "2026-01-02T00:00:00Z"}},
			Relations: []report.Relation{{ID: "relation-b", FromID: "asset-web", ToID: "finding-b", Type: report.RelationFoundBy, Source: "web-template-audit", EvidenceIDs: []string{"evidence-b"}}},
		},
	}

	got := buildScanReport("scan-semantic-finding", "web", plan, results)
	if len(got.Findings) != 1 {
		t.Fatalf("semantically duplicate findings were not merged: %#v", got.Findings)
	}
	if got.Findings[0].ID != "finding-a" || got.Findings[0].FirstSeen != "2026-01-01T00:00:00Z" || got.Findings[0].LastSeen != "2026-01-02T00:00:00Z" || len(got.Findings[0].EvidenceIDs) != 2 {
		t.Fatalf("merged finding lost stable identity, timestamps, or evidence: %#v", got.Findings[0])
	}
	if len(got.Relations) != 1 || got.Relations[0].ToID != "finding-a" || len(got.Relations[0].EvidenceIDs) != 2 {
		t.Fatalf("relations did not point to the canonical finding and merge evidence: %#v", got.Relations)
	}
}

func TestScanExecutionOutcomeSeparatesProgressCancellationAndCompletion(t *testing.T) {
	completed := scanner.TaskResult{Status: report.ExecutionCompleted}
	if got := scanExecutionOutcome(2, []scanner.TaskResult{completed}); got != report.ExecutionRunning {
		t.Fatalf("one of two results produced execution status %q, want running", got)
	}
	cancelled := scanner.TaskResult{Status: report.ExecutionCancelled}
	if got := scanExecutionOutcome(1, []scanner.TaskResult{cancelled}); got != report.ExecutionCancelled {
		t.Fatalf("cancelled result produced execution status %q", got)
	}
	if got := scanExecutionOutcome(1, []scanner.TaskResult{completed}); got != report.ExecutionCompleted {
		t.Fatalf("completed result produced execution status %q", got)
	}
}

func TestLocalFinalizationContextIsBoundedAfterCancellation(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	budget := newScanFinalizationBudget(parent)
	defer budget.Close()
	finalize, cancelFinalization := budget.Context()
	defer cancelFinalization()
	if err := finalize.Err(); err != nil {
		t.Fatalf("local finalization context inherited cancellation: %v", err)
	}
	deadline, ok := finalize.Deadline()
	if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > localFinalizationTimeout {
		t.Fatalf("finalization deadline=%v, present=%t, budget=%s", deadline, ok, localFinalizationTimeout)
	}
	second, cancelSecond := budget.Context()
	defer cancelSecond()
	secondDeadline, secondHasDeadline := second.Deadline()
	if !secondHasDeadline || !secondDeadline.Equal(deadline) {
		t.Fatalf("cancellation finalization did not share one deadline: first=%v second=%v", deadline, secondDeadline)
	}
}

type scanPersistenceProbe struct {
	reportErr     error
	statusErr     error
	reportCalls   int
	statusCalls   int
	writeContext  bool
	statusSummary []byte
}

func (probe *scanPersistenceProbe) UpsertTask(context.Context, string, storage.TaskRecord) error {
	return nil
}

func (probe *scanPersistenceProbe) UpsertTaskForAttempt(context.Context, string, int, storage.TaskRecord, storage.TaskRecord) error {
	return nil
}

func (probe *scanPersistenceProbe) PersistScanReport(ctx context.Context, _, _ string, _ report.Report) error {
	probe.reportCalls++
	_, hasDeadline := ctx.Deadline()
	probe.writeContext = probe.writeContext || hasDeadline && ctx.Err() == nil
	return probe.reportErr
}

func (probe *scanPersistenceProbe) UpdateScanStatus(ctx context.Context, _, _ string, _ time.Time, summary []byte) error {
	probe.statusCalls++
	probe.statusSummary = append([]byte(nil), summary...)
	_, hasDeadline := ctx.Deadline()
	probe.writeContext = probe.writeContext || hasDeadline && ctx.Err() == nil
	return probe.statusErr
}

func TestFinalizationAttemptsBothWritesAfterFailureAndCanRepeat(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	reportFailure := errors.New("report write failed")
	statusFailure := errors.New("status write failed")
	store := &scanPersistenceProbe{reportErr: reportFailure, statusErr: statusFailure}
	budget := newScanFinalizationBudget(parent)
	defer budget.Close()
	err := finalizeScanReport(budget, store, "scan-fixture", "eng-fixture", "partial", scanSummary{Status: "partial"}, 0, time.Now(), report.Report{})
	if !errors.Is(err, reportFailure) || !errors.Is(err, statusFailure) || store.reportCalls != 1 || store.statusCalls != 1 || !store.writeContext {
		t.Fatalf("finalization skipped a write or lost its bounded context: err=%v probe=%#v", err, store)
	}
	var summary scanSummary
	if err := json.Unmarshal(store.statusSummary, &summary); err != nil || summary.PersistenceDurationNS == nil || *summary.PersistenceDurationNS <= 0 || summary.FinalizationDurationNS == nil || *summary.FinalizationDurationNS <= 0 {
		t.Fatalf("finalization did not persist measured phase durations: summary=%s err=%v", store.statusSummary, err)
	}
	store.reportErr, store.statusErr = nil, nil
	if err := finalizeScanReport(budget, store, "scan-fixture", "eng-fixture", "partial", scanSummary{Status: "partial"}, 0, time.Now(), report.Report{}); err != nil {
		t.Fatalf("repeat finalization: %v", err)
	}
	if store.reportCalls != 2 || store.statusCalls != 2 {
		t.Fatalf("repeat finalization did not attempt both idempotent writes: %#v", store)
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
	command := newScanCommandWithDependencies(dependencies)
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
	for _, id := range []string{"linux-inventory", "container-inventory", "kubernetes-inventory", "network-inventory", "proxy-inventory", "vpn-inventory", "core-inventory"} {
		adapter, ok := adapters[id].(localadapter.Adapter)
		if !ok {
			t.Errorf("%s adapter = %T, want local.Adapter", id, adapters[id])
			continue
		}
		if adapter.Collector == nil || adapter.ToolStatus == nil {
			t.Errorf("%s adapter dependencies were not registered: %#v", id, adapter)
		}
		if id == "linux-inventory" || id == "container-inventory" || id == "kubernetes-inventory" {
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

func TestBuildScanAdaptersRegisterDNSSECAndOptInAXFRAdapters(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	adapters, err := buildScanAdapters(scanDependencies{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := adapters["dnssec-audit"].(dnsauditadapter.DNSSECAdapter); !ok {
		t.Fatalf("dnssec-audit adapter = %T", adapters["dnssec-audit"])
	}
	if _, ok := adapters["dns-zone-transfer"].(dnsauditadapter.AXFRAdapter); !ok {
		t.Fatalf("dns-zone-transfer adapter = %T", adapters["dns-zone-transfer"])
	}
}

func TestWebRouteDiscoveryIsRegisteredAndSelectableWithScopedGET(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatalf("load module registry: %v", err)
	}
	module, ok := registry.Get("web-route-discovery")
	if !ok || module.Status != modules.StatusImplemented || len(module.RequiredTools) != 0 {
		t.Fatalf("web-route-discovery metadata = %#v, found=%t; want implemented in-process module", module, ok)
	}
	adapters, err := buildScanAdapters(scanDependencies{}, t.TempDir())
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	if _, ok := adapters["web-route-discovery"].(webdiscoveryadapter.Adapter); !ok {
		t.Fatalf("web-route-discovery adapter = %T", adapters["web-route-discovery"])
	}
	parsedTargets, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	currentScope := scope.Scope{
		Engagement: scope.Engagement{Name: "local integration fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"GET"}, AllowedCategories: []string{"http"},
		},
	}
	plan, err := scanner.BuildPlanWithPorts("web-application", []string{"web-route-discovery"}, nil, "standard", parsedTargets, currentScope, registry, []int{443})
	if err != nil {
		t.Fatalf("BuildPlanWithPorts(): %v", err)
	}
	if len(plan.Tasks) != 1 || plan.Tasks[0].ModuleID != "web-route-discovery" || plan.Tasks[0].Method != "GET" || plan.Tasks[0].Category != "http" || plan.Tasks[0].MaxResolvedAddresses < 1 {
		t.Fatalf("route-discovery plan = %#v; want one authorized HTTP GET task", plan.Tasks)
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
	if _, ok := adapters["mysql-capability"].(mysqladapter.Adapter); !ok {
		t.Fatalf("mysql-capability adapter has type %T", adapters["mysql-capability"])
	}
	if _, ok := adapters["mongodb-capability"].(mongodbadapter.Adapter); !ok {
		t.Fatalf("mongodb-capability adapter has type %T", adapters["mongodb-capability"])
	}
	for _, id := range []string{"search-api-audit", "docker-api-audit", "kubernetes-api-audit"} {
		if _, ok := adapters[id].(serviceapiadapter.Adapter); !ok {
			t.Errorf("%s adapter has type %T, want serviceapi.Adapter", id, adapters[id])
		}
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
	var commandCallsMu sync.Mutex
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
			commandCallsMu.Lock()
			commandCalls = append(commandCalls, name)
			commandCallsMu.Unlock()
			return nil, &exec.Error{Name: name, Err: exec.ErrNotFound}
		}),
	}}
	local := localadapter.Adapter{Collector: collector}
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"linux-inventory": local, "network-inventory": local, "container-inventory": local, "kubernetes-inventory": local}, nil
		},
		OpenStore: storage.Open,
	}
	command := newScanCommandWithDependencies(dependencies)
	var output strings.Builder
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "linux-vps", "--local", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("local orchestrator integration: %v; output=%s", err, output.String())
	}
	collectedModules := collector.Modules()
	sort.Strings(collectedModules)
	if strings.Join(collectedModules, ",") != "container-inventory,kubernetes-inventory,linux-inventory,network-inventory" {
		t.Fatalf("collected modules = %#v", collectedModules)
	}
	commandCallsMu.Lock()
	collectedCommands := append([]string(nil), commandCalls...)
	commandCallsMu.Unlock()
	if len(collectedCommands) == 0 {
		t.Fatal("linux inventory did not query optional local command sources")
	}
	for _, name := range collectedCommands {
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
	mu        sync.Mutex
	modules   []string
}

func (collector *recordingAuditLocalCollector) CollectModule(ctx context.Context, moduleID string) (audit.LocalSnapshot, error) {
	collector.mu.Lock()
	collector.modules = append(collector.modules, moduleID)
	collector.mu.Unlock()
	return collector.collector.CollectModule(ctx, moduleID)
}

func (collector *recordingAuditLocalCollector) Modules() []string {
	collector.mu.Lock()
	defer collector.mu.Unlock()
	return append([]string(nil), collector.modules...)
}

type appLocalCommandFunc func(context.Context, string, []string) ([]byte, error)

func (runner appLocalCommandFunc) Run(ctx context.Context, name string, args []string) ([]byte, error) {
	return runner(ctx, name, args)
}
