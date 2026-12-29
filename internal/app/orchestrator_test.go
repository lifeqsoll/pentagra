package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"penta/internal/audit"
	"penta/internal/authprofile"
	"penta/internal/modules"
	"penta/internal/report"
	"penta/internal/requestgate"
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
	webvalidationadapter "penta/internal/scanner/adapters/webvalidation"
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

func TestScanStatusDistinguishesBudgetPauseFromUserCancellation(t *testing.T) {
	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Unix(1, 0))
	defer cancelDeadline()
	if got := scanStatus(deadlineCtx, map[string]scanner.TaskResult{
		"http": {ModuleID: "http-analysis", Status: report.ExecutionCancelled},
	}); got != "paused" {
		t.Fatalf("expired run budget status = %q, want paused", got)
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := scanStatus(cancelledCtx, map[string]scanner.TaskResult{
		"http": {ModuleID: "http-analysis", Status: report.ExecutionCancelled},
	}); got != "cancelled" {
		t.Fatalf("operator cancellation status = %q, want cancelled", got)
	}
}

func TestResolveBlackboxRunBudgetDefaultsAndBounds(t *testing.T) {
	tests := []struct {
		name      string
		profile   string
		requested time.Duration
		changed   bool
		want      time.Duration
		wantErr   bool
	}{
		{name: "blackbox default", profile: "blackbox-full", requested: defaultBlackboxRunBudget, want: defaultBlackboxRunBudget},
		{name: "blackbox configured", profile: "blackbox-full", requested: 150 * time.Minute, changed: true, want: 150 * time.Minute},
		{name: "blackbox minimum", profile: "blackbox-full", requested: 90 * time.Minute, changed: true, want: 90 * time.Minute},
		{name: "blackbox maximum", profile: "blackbox-full", requested: maxBlackboxRunBudget, changed: true, want: maxBlackboxRunBudget},
		{name: "below minimum", profile: "blackbox-full", requested: 89 * time.Minute, changed: true, wantErr: true},
		{name: "above maximum", profile: "blackbox-full", requested: 181 * time.Minute, changed: true, wantErr: true},
		{name: "other profile default unchanged", profile: "web-application", requested: defaultBlackboxRunBudget},
		{name: "other profile cannot opt in", profile: "web-application", requested: defaultBlackboxRunBudget, changed: true, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveBlackboxRunBudget(test.profile, test.requested, test.changed)
			if (err != nil) != test.wantErr {
				t.Fatalf("resolveBlackboxRunBudget() error = %v, wantErr %t", err, test.wantErr)
			}
			if err == nil && got != test.want {
				t.Fatalf("resolveBlackboxRunBudget() = %s, want %s", got, test.want)
			}
		})
	}
}

func TestResumeEligibleTaskCountExcludesPolicyResolvedTasks(t *testing.T) {
	plan := scanner.Plan{Tasks: []scanner.Task{
		{ID: "completed"},
		{ID: "cancelled"},
		{ID: "not-started"},
		{ID: "denied", InitialStatus: report.ExecutionDeniedScope},
	}}
	results := map[string]scanner.TaskResult{
		"completed": {Status: report.ExecutionCompleted},
		"cancelled": {Status: report.ExecutionCancelled},
		"denied":    {Status: report.ExecutionDeniedScope},
	}
	if got := resumeEligibleTaskCount(plan, results); got != 2 {
		t.Fatalf("resumeEligibleTaskCount() = %d, want cancelled plus not started", got)
	}
}

func TestBudgetExpiredScanStatusDoesNotPauseWithoutResumableWork(t *testing.T) {
	plan := scanner.Plan{Tasks: []scanner.Task{
		{ID: "denied", InitialStatus: report.ExecutionDeniedScope},
	}}
	results := map[string]scanner.TaskResult{
		"denied": {Status: report.ExecutionDeniedScope},
	}
	if got := statusAfterRunBudgetExpiry(plan, results); got != "partial" {
		t.Fatalf("statusAfterRunBudgetExpiry() = %q, want partial for a scope-denied task", got)
	}
	if got := statusAfterRunBudgetExpiry(scanner.Plan{Tasks: []scanner.Task{{ID: "done"}}}, map[string]scanner.TaskResult{
		"done": {Status: report.ExecutionCompleted},
	}); got != "completed" {
		t.Fatalf("statusAfterRunBudgetExpiry() = %q, want completed when all tasks finished", got)
	}
}

func TestEstimateResumeWorkIncludesOnlyResumableQueueAndMarksUnknownVolume(t *testing.T) {
	plan := scanner.Plan{
		ProfileID:      "blackbox-full",
		MaxRate:        2,
		MaxConcurrency: 1,
		Tasks: []scanner.Task{
			{ID: "completed", Action: scope.ActionActive, Timeout: 5 * time.Second},
			{ID: "cancelled", Action: scope.ActionActive, Timeout: 7 * time.Second},
			{ID: "not-started", Action: scope.ActionActive, Timeout: 9 * time.Second},
			{ID: "denied", Action: scope.ActionActive, InitialStatus: report.ExecutionDeniedScope, Timeout: 11 * time.Second},
		},
	}
	results := map[string]scanner.TaskResult{
		"completed": {Status: report.ExecutionCompleted},
		"cancelled": {Status: report.ExecutionCancelled},
		"denied":    {Status: report.ExecutionDeniedScope},
	}

	got := estimateResumeWork(plan, results)
	if got.PlannedTasks != 2 || got.RunnableTasks != 2 || got.TaskTimeoutEnvelope != 16*time.Second {
		t.Fatalf("continuation estimate included completed or policy-resolved work: %#v", got)
	}
	if !got.DynamicTasksUnknown || !got.AdapterRequestVolumeUnknown || got.Confidence != scanner.EstimateConfidenceIncomplete {
		t.Fatalf("estimate overstated completeness for adaptive network work: %#v", got)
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

func TestBuildScanReportIncludesUnfinishedPlanInCoverage(t *testing.T) {
	plan := scanner.Plan{Tasks: []scanner.Task{
		{ID: "dns-done", ModuleID: "dns-inventory"},
		{ID: "tls-next", ModuleID: "tls-audit", Timeout: time.Second},
		{ID: "http-denied", ModuleID: "http-analysis", InitialStatus: report.ExecutionDeniedScope, InitialReason: "outside authorized scope"},
	}}
	results := map[string]scanner.TaskResult{"dns-done": {TaskID: "dns-done", ModuleID: "dns-inventory", Status: report.ExecutionCompleted}}
	checkpoint := buildScanReport("scan-queue-fixture", "web", plan, results)
	if checkpoint.ExecutionStatus != report.ExecutionRunning {
		t.Fatalf("checkpoint status = %q, want running", checkpoint.ExecutionStatus)
	}
	deadline, cancel := scanRunContext(context.Background(), time.Nanosecond)
	defer cancel()
	<-deadline.Done()
	recordDeadlineContinuation(&checkpoint, context.Cause(deadline), 90*time.Minute, estimateResumeWork(plan, results))
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "checkpoint.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateScan(ctx, storage.ScanRecord{
		ID: checkpoint.ID, EngagementID: "eng-queue", EngagementName: "Queue fixture", ProfileID: "web",
		Status: "paused", ScopeYAML: "fixture", StartedAt: checkpoint.GeneratedAt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.PersistScanReport(ctx, checkpoint.ID, "eng-queue", checkpoint); err != nil {
		t.Fatal(err)
	}
	archived, err := store.GetScanReport(ctx, checkpoint.ID)
	if err != nil {
		t.Fatal(err)
	}
	if records, err := store.GetScanTasks(ctx, checkpoint.ID); err != nil || len(records) != 0 {
		t.Fatalf("report persistence wrote task checkpoint records: %v, %v", records, err)
	}
	var output bytes.Buffer
	if err := report.WriteJSON(&output, archived); err != nil {
		t.Fatal(err)
	}
	var saved report.Report
	if err := json.Unmarshal(output.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if next := saved.Continuation; next == nil || next.Reason != report.ContinuationRunBudgetExpired || next.RunBudget != 90*time.Minute || next.TaskTimeoutSum != time.Second || next.RemainingTasks != 1 {
		t.Fatalf("saved continuation = %#v, want the expired budget and the known queue", next)
	}
	if got := saved.Coverage; got == nil || got.State != report.CoveragePartial || got.RequiredChecks != 3 || got.CompletedRequiredChecks != 1 || got.PendingChecks != 1 || got.SkippedChecks != 1 {
		t.Fatalf("saved coverage = %#v, want complete, pending, and skipped checks", got)
	}
	if len(saved.ModuleExecutions) != 3 || saved.ModuleExecutions[1].Status != report.ExecutionDeniedScope || saved.ModuleExecutions[2].Status != "pending" || !saved.ModuleExecutions[2].StartedAt.IsZero() || !saved.ModuleExecutions[2].CompletedAt.IsZero() {
		t.Fatalf("saved executions = %#v, want ordered outcomes without a fabricated start or finish", saved.ModuleExecutions)
	}
	if len(results) != 1 || plan.Tasks[1].Checks != nil {
		t.Fatal("building the report changed recorded results or the plan")
	}
	output.Reset()
	if err := report.WriteMarkdownWithOptions(&output, saved, report.MarkdownOptions{Variant: report.ReportVariantTechnical, Language: report.ReportLanguageAll}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"No outcome recorded yet", "Результат пока не сохранён", "Общий лимит времени истёк", "| Tasks remaining | 1 |", "| Задач к продолжению | 1 |", "| Сумма заданных тайм-аутов задач | 1s |"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("saved Markdown is missing %q", want)
		}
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
	mu            sync.Mutex
	reportErr     error
	statusErr     error
	reportCalls   int
	statusCalls   int
	writeContext  bool
	statusSummary []byte
	planUpdates   int
	lastPlanJSON  []byte
	attemptWrites []storage.TaskRecord
}

func (probe *scanPersistenceProbe) UpsertTask(context.Context, string, storage.TaskRecord) error {
	return nil
}

func (probe *scanPersistenceProbe) UpsertTaskForAttempt(_ context.Context, _ string, _ int, _ storage.TaskRecord, attempt storage.TaskRecord) error {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	probe.attemptWrites = append(probe.attemptWrites, attempt)
	return nil
}

func (probe *scanPersistenceProbe) PersistScanReport(ctx context.Context, _, _ string, _ report.Report) error {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	probe.reportCalls++
	_, hasDeadline := ctx.Deadline()
	probe.writeContext = probe.writeContext || hasDeadline && ctx.Err() == nil
	return probe.reportErr
}

func (probe *scanPersistenceProbe) UpdateScanPlan(_ context.Context, _ string, plan []byte) error {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	probe.planUpdates++
	probe.lastPlanJSON = append([]byte(nil), plan...)
	return nil
}

func (probe *scanPersistenceProbe) UpdateScanStatus(ctx context.Context, _, _ string, _ time.Time, summary []byte) error {
	probe.mu.Lock()
	defer probe.mu.Unlock()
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

func TestWebParameterValidationIsRegisteredAndSelectableWithScopedGET(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatalf("load module registry: %v", err)
	}
	module, ok := registry.Get("web-parameter-validation")
	if !ok || module.Status != modules.StatusImplemented || !module.OptIn || len(module.RequiredTools) != 0 {
		t.Fatalf("web-parameter-validation metadata = %#v, found=%t; want implemented, opt-in, in-process module", module, ok)
	}
	adapters, err := buildScanAdapters(scanDependencies{}, t.TempDir())
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	if _, ok := adapters["web-parameter-validation"].(webvalidationadapter.Adapter); !ok {
		t.Fatalf("web-parameter-validation adapter = %T", adapters["web-parameter-validation"])
	}
	parsedTargets, err := target.Parse("http://127.0.0.1:8081")
	if err != nil {
		t.Fatal(err)
	}
	currentScope := scope.Scope{
		Engagement: scope.Engagement{Name: "local integration fixture", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 4, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{8081}, AllowedMethods: []string{"GET"}, AllowedCategories: []string{"http"},
		},
	}
	plan, err := scanner.BuildPlanWithPorts("web-application", []string{"web-parameter-validation"}, nil, "standard", parsedTargets, currentScope, registry, []int{8081})
	if err != nil {
		t.Fatalf("BuildPlanWithPorts(): %v", err)
	}
	if len(plan.Tasks) != 1 || plan.Tasks[0].ModuleID != "web-parameter-validation" || plan.Tasks[0].Method != "GET" || plan.Tasks[0].Category != "http" {
		t.Fatalf("web-parameter-validation plan = %#v; want one scoped GET task", plan.Tasks)
	}
}

func TestAuthenticatedObjectAccessIsRegisteredAndRequiresAuthenticatedScope(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatalf("load module registry: %v", err)
	}
	module, ok := registry.Get("authenticated-object-access")
	if !ok || module.Status != modules.StatusImplemented || !module.OptIn || len(module.RequiredTools) != 0 {
		t.Fatalf("authenticated-object-access metadata = %#v found=%t; want implemented opt-in in-process module", module, ok)
	}
	adapters, err := buildScanAdapters(scanDependencies{}, t.TempDir())
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	if _, ok := adapters["authenticated-object-access"].(webdiscoveryadapter.Adapter); !ok {
		t.Fatalf("authenticated-object-access adapter = %T", adapters["authenticated-object-access"])
	}
	targets, err := target.Parse("https://127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	currentScope := scope.Scope{
		Engagement: scope.Engagement{Name: "local authenticated object fixture", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy: scope.Policy{
			ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 4, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"GET"}, AllowedCategories: []string{"http"},
		},
	}
	plan, err := scanner.BuildPlanWithPorts("blackbox-full", []string{"web-route-discovery", "authenticated-object-access"}, nil, "standard", targets, currentScope, registry, []int{443})
	if err != nil {
		t.Fatalf("BuildPlanWithPorts(): %v", err)
	}
	found := false
	for _, task := range plan.Tasks {
		if task.ModuleID == "authenticated-object-access" {
			found = true
			if task.Action != scope.ActionAuthenticated || task.Method != "GET" || task.Category != "http" {
				t.Fatalf("authenticated object-access task escaped its contract: %#v", task)
			}
		}
	}
	if !found {
		t.Fatalf("plan omitted explicitly selected authenticated-object-access: %#v", plan.Tasks)
	}
	currentScope.Policy.AuthenticatedAudit = false
	deniedPlan, err := scanner.BuildPlanWithPorts("blackbox-full", []string{"web-route-discovery", "authenticated-object-access"}, nil, "standard", targets, currentScope, registry, []int{443})
	if err != nil {
		t.Fatalf("BuildPlanWithPorts() without authenticated grant: %v", err)
	}
	for _, task := range deniedPlan.Tasks {
		if task.ModuleID == "authenticated-object-access" && task.InitialStatus != report.ExecutionDeniedScope {
			t.Fatalf("authenticated object-access bypassed scope permission: %#v", task)
		}
	}
}

func TestAdaptiveWebRouteTasksRequireMatchingHTTPServiceEvidence(t *testing.T) {
	parsedTargets, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	currentScope := scope.Scope{
		Engagement: scope.Engagement{Name: "local adaptive fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 3, MaxConcurrency: 2, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "GET"}, AllowedCategories: []string{"http"}},
	}
	seed := scanner.Task{ID: "scan-http-task", ModuleID: "http-analysis", ProfileID: "blackbox-full", Target: parsedTargets[0], Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: 10 * time.Second, AuthorizedScope: currentScope}
	result := scanner.TaskResult{TaskID: seed.ID, ModuleID: seed.ModuleID, Target: seed.Target.Host, Port: seed.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "web-service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 401}}}}

	first := buildAdaptiveWebRouteTasks(scanner.Plan{ProfileID: "blackbox-full", Tasks: []scanner.Task{seed}}, map[string]scanner.TaskResult{seed.ID: result})
	second := buildAdaptiveWebRouteTasks(scanner.Plan{ProfileID: "blackbox-full", Tasks: []scanner.Task{seed}}, map[string]scanner.TaskResult{seed.ID: result})
	if len(first) != 1 || first[0].ModuleID != "web-route-discovery" || first[0].Method != "GET" || first[0].Action != scope.ActionActive {
		t.Fatalf("adaptive route tasks = %#v; want one scoped GET discovery task", first)
	}
	if first[0].Rate != seed.Rate || first[0].Concurrency != seed.Concurrency || first[0].Target != seed.Target || first[0].Port != seed.Port || first[0].Timeout != 5*time.Minute || first[0].AuthorizedScope.Policy.AllowedMethods[0] != "HEAD" {
		t.Fatalf("adaptive route task did not inherit the source controls and scope: %#v", first[0])
	}
	if first[0].ID != second[0].ID {
		t.Fatalf("adaptive route task ID is not stable: %q != %q", first[0].ID, second[0].ID)
	}
	capped := buildAdaptiveWebRouteTasks(scanner.Plan{ProfileID: "blackbox-full", TaskTimeoutOverride: 2 * time.Second, Tasks: []scanner.Task{seed}}, map[string]scanner.TaskResult{seed.ID: result})
	if len(capped) != 1 || capped[0].Timeout != 2*time.Second {
		t.Fatalf("adaptive route task ignored the explicit task timeout cap: %#v", capped)
	}
	wrongTarget := result
	wrongTarget.Assets = []report.Asset{{ID: "web-service-other", Type: "web_service", Address: "other.example.test:443", Metadata: map[string]any{"status_code": 200}}}
	if got := buildAdaptiveWebRouteTasks(scanner.Plan{ProfileID: "blackbox-full", Tasks: []scanner.Task{seed}}, map[string]scanner.TaskResult{seed.ID: wrongTarget}); len(got) != 0 {
		t.Fatalf("mismatched HTTP service evidence produced route tasks: %#v", got)
	}
	failed := result
	failed.Status = report.ExecutionFailedStart
	if got := buildAdaptiveWebRouteTasks(scanner.Plan{ProfileID: "blackbox-full", Tasks: []scanner.Task{seed}}, map[string]scanner.TaskResult{seed.ID: failed}); len(got) != 0 {
		t.Fatalf("failed HTTP discovery produced route tasks: %#v", got)
	}
	if got := buildAdaptiveWebRouteTasks(scanner.Plan{ProfileID: "web-application", Tasks: []scanner.Task{seed}}, map[string]scanner.TaskResult{seed.ID: result}); len(got) != 0 {
		t.Fatalf("non-blackbox profile produced adaptive route tasks: %#v", got)
	}
}

func TestAdaptiveWebStagesRespectExplicitModuleExclusion(t *testing.T) {
	endpoints, err := target.Parse("http://127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy: scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{8080}, AllowedMethods: []string{"HEAD", "GET"}, AllowedCategories: []string{"http"}},
	}
	source := scanner.Task{ID: "http-task", ModuleID: "http-analysis", ProfileID: "blackbox-full", Target: endpoints[0],
		Port: 8080, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 1, Concurrency: 1,
		HostsRequested: 1, Timeout: time.Second, AuthorizedScope: authorized}
	result := scanner.TaskResult{TaskID: source.ID, ModuleID: source.ModuleID, Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "web", Type: "web_service", Address: "127.0.0.1:8080", Metadata: map[string]any{"status_code": 200}}}}
	plan := scanner.Plan{ProfileID: source.ProfileID, Tasks: []scanner.Task{source}, ExcludeModules: []string{"web-route-discovery"}}
	results := map[string]scanner.TaskResult{source.ID: result}
	budget := newScanFinalizationBudget(context.Background())
	defer budget.Close()
	updated, _, err := runAdaptiveWebStages(context.Background(), budget, &scanPersistenceProbe{}, "scan-local", "eng-local", 1,
		plan, nil, scanner.SchedulerLimits{Rate: 1, Concurrency: 1}, results, "test")
	if err != nil || len(updated.Tasks) != 1 {
		t.Fatalf("excluded discovery was appended to the current plan: tasks=%v error=%v", len(updated.Tasks), err)
	}

	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	records := []storage.StoredScanTask{{TaskRecord: storage.TaskRecord{
		ID: source.ID, ModuleID: source.ModuleID, Status: string(result.Status), ResultJSON: encoded,
	}}}
	restored, _, err := restoreAdaptiveWebTasks(plan, plan, records, authorized)
	if err != nil || len(restored) != 0 {
		t.Fatalf("excluded discovery was appended on resume: tasks=%v error=%v", len(restored), err)
	}

	// Older binaries could persist a task even when its module was excluded.
	legacy := plan
	legacy.Tasks = append(append([]scanner.Task(nil), plan.Tasks...), buildAdaptiveWebRouteTasks(plan, results)...)
	restored, _, err = restoreAdaptiveWebTasks(plan, legacy, records, authorized)
	if err != nil || len(restored) != 1 || restored[0].InitialStatus != report.ExecutionDeniedScope {
		t.Fatalf("resume did not deny the previously persisted excluded task: tasks=%#v error=%v", restored, err)
	}
}

func TestAdaptiveWebStagesDoNotRunForOtherProfiles(t *testing.T) {
	parsedTargets, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	source := scanner.Task{ID: "scan-http-non-full-profile", ModuleID: "http-analysis", ProfileID: "web-application", Target: parsedTargets[0], Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 1, Concurrency: 1, HostsRequested: 1, Timeout: time.Second}
	results := map[string]scanner.TaskResult{source.ID: {
		TaskID: source.ID, ModuleID: source.ModuleID, Target: source.Target.Host, Port: source.Port,
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "web-service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 200}}},
	}}
	adapterCalls := 0
	adapters := map[string]scanner.Adapter{
		"web-route-discovery": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
			adapterCalls++
			return scanner.ModuleResult{Status: report.ExecutionCompleted}
		}),
		"web-parameter-validation": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
			adapterCalls++
			return scanner.ModuleResult{Status: report.ExecutionCompleted}
		}),
	}
	store := &scanPersistenceProbe{}
	budget := newScanFinalizationBudget(context.Background())
	defer budget.Close()
	plan, _, err := runAdaptiveWebStages(context.Background(), budget, store, "scan-non-full", "eng-local", 1,
		scanner.Plan{ProfileID: "web-application", Tasks: []scanner.Task{source}}, adapters, scanner.SchedulerLimits{Rate: 1, Concurrency: 1}, results, "test")
	if err != nil {
		t.Fatalf("runAdaptiveWebStages(): %v", err)
	}
	if adapterCalls != 0 || store.planUpdates != 0 || len(plan.Tasks) != 1 {
		t.Fatalf("non-blackbox profile ran adaptive work: calls=%d plan updates=%d tasks=%#v", adapterCalls, store.planUpdates, plan.Tasks)
	}
	route := source
	route.ID = "route-discovery-non-full-profile"
	route.ModuleID = "web-route-discovery"
	route.Method = "GET"
	routeResult := scanner.TaskResult{TaskID: route.ID, ModuleID: route.ModuleID, Target: route.Target.Host, Port: route.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{
		ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}},
	}}}
	if tasks, warnings := buildAdaptiveWebValidationTasks(scanner.Plan{ProfileID: "web-application", Tasks: []scanner.Task{route}}, map[string]scanner.TaskResult{route.ID: routeResult}); len(tasks) != 0 || len(warnings) != 0 {
		t.Fatalf("non-blackbox profile built adaptive validation work: tasks=%#v warnings=%#v", tasks, warnings)
	}
}

func TestBuildAdaptiveWebValidationTasksReportsSkippedCandidateCount(t *testing.T) {
	parsedTargets, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	discovery := scanner.Task{ID: "route-discovery-skipped", ModuleID: "web-route-discovery", ProfileID: "blackbox-full", Target: parsedTargets[0], Port: 443, Action: scope.ActionActive, Method: "GET", Category: "http", Rate: 1, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: scope.Scope{
		Engagement: scope.Engagement{Name: "local fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"GET"}, AllowedCategories: []string{"http"}},
	}}
	result := scanner.TaskResult{TaskID: discovery.ID, ModuleID: discovery.ModuleID, Target: discovery.Target.Host, Port: discovery.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{
		ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q", "token"}},
	}}}
	tasks, warnings := buildAdaptiveWebValidationTasks(scanner.Plan{ProfileID: "blackbox-full", Tasks: []scanner.Task{discovery}}, map[string]scanner.TaskResult{discovery.ID: result})
	if len(tasks) != 1 || len(warnings) != 1 || !strings.Contains(warnings[0], "skipped 1 discovered candidate") {
		t.Fatalf("validation result tasks=%#v warnings=%#v; want safe task plus an aggregate skip count", tasks, warnings)
	}
	if strings.Contains(warnings[0], "token") || strings.Contains(warnings[0], "q") {
		t.Fatalf("skip warning exposed parameter names: %#v", warnings)
	}
}

func TestBuildAdaptiveAuthenticatedTasksRequiresCompletedRoutesAndExplicitScope(t *testing.T) {
	parsedTargets, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "local authenticated fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}, IPs: []string{"192.0.2.10"}},
		Policy: scope.Policy{
			ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"GET"}, AllowedCategories: []string{"http"},
		},
	}
	route := scanner.Task{ID: "route-source", ModuleID: "web-route-discovery", ProfileID: "blackbox-full", Target: parsedTargets[0], Port: 443, Action: scope.ActionActive, Method: "GET", Category: "http", Rate: 4, Concurrency: 2, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: authorized}
	plan := scanner.Plan{ProfileID: "blackbox-full", AuthProfileID: "fixture-accounts", AuthActors: []scanner.AuthActor{
		{ID: "user_b", Role: "user", Type: "cookie-env"}, {ID: "user_a", Role: "user", Type: "bearer-env"}, {ID: "form_user", Role: "user", Type: "form-env"},
	}, Tasks: []scanner.Task{route}}
	results := map[string]scanner.TaskResult{route.ID: {TaskID: route.ID, ModuleID: route.ModuleID, Status: report.ExecutionCompleted}}
	tasks, warnings := buildAdaptiveAuthenticatedTasks(plan, results)
	if len(tasks) != 2 || len(warnings) != 1 || !strings.Contains(warnings[0], "unsupported authentication type") {
		t.Fatalf("authenticated tasks=%#v warnings=%v, want two supported tasks and an unsupported-auth warning", tasks, warnings)
	}
	wantActors := []string{"user_a", "user_b"}
	for index, task := range tasks {
		if task.ModuleID != "authenticated-web-observation" || task.Action != scope.ActionAuthenticated || task.Method != "GET" || task.Category != "http" || task.AuthProfileID != "fixture-accounts" || task.AuthActorID != wantActors[index] {
			t.Fatalf("authenticated task %d has unsafe or incomplete contract: %#v", index, task)
		}
		if task.InitialStatus != "" {
			t.Fatalf("explicit authenticated scope denied actor %q: %s (%s)", task.AuthActorID, task.InitialStatus, task.InitialReason)
		}
	}

	results[route.ID] = scanner.TaskResult{TaskID: route.ID, ModuleID: route.ModuleID, Status: report.ExecutionRunning}
	if tasks, _ := buildAdaptiveAuthenticatedTasks(plan, results); len(tasks) != 0 {
		t.Fatalf("incomplete route inventory scheduled authenticated work: %#v", tasks)
	}

	plan.Tasks = []scanner.Task{route}
	plan.Tasks[0].AuthorizedScope.Policy.AuthenticatedAudit = false
	results[route.ID] = scanner.TaskResult{TaskID: route.ID, ModuleID: route.ModuleID, Status: report.ExecutionCompleted}
	tasks, _ = buildAdaptiveAuthenticatedTasks(plan, results)
	if len(tasks) != 2 || tasks[0].InitialStatus != report.ExecutionDeniedScope || tasks[1].InitialStatus != report.ExecutionDeniedScope {
		t.Fatalf("ordinary active scope authorized authenticated tasks: %#v", tasks)
	}
}

func TestBuildAdaptiveObjectAccessTasksPairsSameRoleActorsOnDiscoveredGETRoutes(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "BOLA planner fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy: scope.Policy{ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"GET", "HEAD"}, AllowedCategories: []string{"http"}},
	}
	routeTask := scanner.Task{ID: "route-discovery", ModuleID: "web-route-discovery", ProfileID: "blackbox-full", Target: parsed[0], Port: 443,
		Action: scope.ActionActive, Method: "GET", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: authorized}
	routeResult := scanner.TaskResult{TaskID: routeTask.ID, ModuleID: routeTask.ModuleID, Target: routeTask.Target.Host, Port: routeTask.Port, Status: report.ExecutionCompleted,
		Assets: []report.Asset{
			{ID: "orders-collection", Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": "/api/orders", "parameters": []string{}, "parameter_locations": []string{}, "source": "openapi"}},
			{ID: "order-detail", Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": "/api/orders/{order_id}", "parameters": []string{"path:order_id"}, "parameter_locations": []string{"path"}, "source": "openapi"}},
			{ID: "order-update", Type: "api_operation", Metadata: map[string]any{"method": "PUT", "path": "/api/orders/{order_id}", "parameters": []string{"path:order_id"}, "parameter_locations": []string{"path"}, "source": "openapi"}},
		},
	}
	plan := scanner.Plan{ProfileID: "blackbox-full", AuthProfileID: "fixture-accounts", AuthActors: []scanner.AuthActor{
		{ID: "user_a", Role: "user", Type: "bearer-env"}, {ID: "user_b", Role: "user", Type: "cookie-env"}, {ID: "admin", Role: "admin", Type: "bearer-env"},
	}, Tasks: []scanner.Task{routeTask}}
	tasks, warnings := buildAdaptiveObjectAccessTasks(plan, map[string]scanner.TaskResult{routeTask.ID: routeResult})
	if len(tasks) != 2 || len(warnings) != 0 {
		t.Fatalf("object access tasks=%#v warnings=%#v; want two same-role owner tasks and no warning", tasks, warnings)
	}
	owners := map[string]bool{}
	for _, task := range tasks {
		owners[task.AuthActorID] = true
		if task.ModuleID != "authenticated-object-access" || task.Action != scope.ActionAuthenticated || task.Method != "GET" || task.Category != "http" || task.AuthProfileID != "fixture-accounts" || task.AuthActorRole != "user" {
			t.Fatalf("unsafe or unbound access-check task: %#v", task)
		}
		if len(task.AuthObjectProbes) != 1 || task.AuthObjectProbes[0] != (scanner.AuthObjectProbe{
			ObjectSet: "orders", CollectionPath: "/api/orders", ObjectPathTemplate: "/api/orders/{order_id}", PathParameter: "order_id",
		}) {
			t.Fatalf("object route probe = %#v; want exact discovered GET collection/detail pair", task.AuthObjectProbes)
		}
	}
	if !owners["user_a"] || !owners["user_b"] || owners["admin"] {
		t.Fatalf("same-role owner tasks = %#v; admin or one actor was incorrectly selected", owners)
	}

	unauthorized := authorized
	unauthorized.Policy.AuthenticatedAudit = false
	deniedRoute := routeTask
	deniedRoute.AuthorizedScope = unauthorized
	deniedPlan := plan
	deniedPlan.Tasks = []scanner.Task{deniedRoute}
	denied, _ := buildAdaptiveObjectAccessTasks(deniedPlan, map[string]scanner.TaskResult{routeTask.ID: routeResult})
	for _, task := range denied {
		if task.InitialStatus != report.ExecutionDeniedScope {
			t.Fatalf("object check escaped the explicit authenticated scope: %#v", task)
		}
	}
}

func TestBuildAdaptiveFunctionAccessTasksRequiresExactObservedOpenAPIRoute(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "function access planner fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy: scope.Policy{ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"GET", "HEAD"}, AllowedCategories: []string{"http"}},
	}
	routeTask := scanner.Task{ID: "function-route", ModuleID: "web-route-discovery", ProfileID: "blackbox-full", Target: parsed[0], Port: 443,
		Action: scope.ActionActive, Method: "GET", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: authorized}
	allowedObservation := scanner.Task{ID: "function-admin-observation", ModuleID: "authenticated-web-observation", Target: parsed[0], Port: 443, AuthActorID: "admin_a", AuthActorRole: "admin"}
	deniedObservation := scanner.Task{ID: "function-user-observation", ModuleID: "authenticated-web-observation", Target: parsed[0], Port: 443, AuthActorID: "user_a", AuthActorRole: "user"}
	plan := scanner.Plan{
		ProfileID: "blackbox-full", AuthProfileID: "fixture-profile",
		AuthActors:         []scanner.AuthActor{{ID: "admin_a", Role: "admin", Type: "bearer-env"}, {ID: "user_a", Role: "user", Type: "bearer-env"}},
		AuthFunctionAccess: []scanner.AuthFunctionExpectation{{Path: "/api/admin/reports", Method: "GET", AllowRoles: []string{"admin"}, DenyRoles: []string{"user"}}},
		Tasks:              []scanner.Task{routeTask, allowedObservation, deniedObservation},
	}
	results := map[string]scanner.TaskResult{
		routeTask.ID: {TaskID: routeTask.ID, ModuleID: routeTask.ModuleID, Target: routeTask.Target.Host, Port: routeTask.Port, Status: report.ExecutionCompleted,
			Assets: []report.Asset{{Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": "/api/admin/reports", "source": "openapi"}}}},
		allowedObservation.ID: {TaskID: allowedObservation.ID, ModuleID: allowedObservation.ModuleID, Target: allowedObservation.Target.Host, Port: allowedObservation.Port, Status: report.ExecutionCompleted,
			Assets: []report.Asset{{Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/api/admin/reports", "actor_id": "admin_a", "status": 200}}}},
		deniedObservation.ID: {TaskID: deniedObservation.ID, ModuleID: deniedObservation.ModuleID, Target: deniedObservation.Target.Host, Port: deniedObservation.Port, Status: report.ExecutionCompleted,
			Assets: []report.Asset{{Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/api/admin/reports", "actor_id": "user_a", "status": 200}}}},
	}

	tasks, warnings := buildAdaptiveFunctionAccessTasks(plan, results)
	if len(tasks) != 1 || len(warnings) != 0 {
		t.Fatalf("function-access tasks=%#v warnings=%#v; want one exact observed role comparison", tasks, warnings)
	}
	if tasks[0].ModuleID != "authenticated-function-access" || tasks[0].Target.Host != routeTask.Target.Host || len(tasks[0].AuthFunctionProbes) != 1 {
		t.Fatalf("function-access task not bound to route target: %#v", tasks[0])
	}
	probe := tasks[0].AuthFunctionProbes[0]
	if probe.Path != "/api/admin/reports" || probe.RouteEvidenceSource != "openapi" || probe.AllowedActorID != "admin_a" || probe.DeniedActorID != "user_a" || probe.AllowedObservedStatus != 200 || probe.DeniedObservedStatus != 200 {
		t.Fatalf("function-access probe = %#v; want exact OpenAPI route and role observations", probe)
	}
	deniedResult := results[deniedObservation.ID]
	deniedResult.Assets = []report.Asset{{Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/api/admin/reports", "actor_id": "user_a", "status": 403}}}
	deniedResults := make(map[string]scanner.TaskResult, len(results))
	for key, value := range results {
		deniedResults[key] = value
	}
	deniedResults[deniedObservation.ID] = deniedResult
	deniedTasks, deniedWarnings := buildAdaptiveFunctionAccessTasks(plan, deniedResults)
	if len(deniedTasks) != 1 || len(deniedWarnings) != 0 || deniedTasks[0].AuthFunctionProbes[0].DeniedObservedStatus != 403 {
		t.Fatalf("explicit denied-role observation was not scheduled for verification: tasks=%#v warnings=%#v", deniedTasks, deniedWarnings)
	}

	for _, mutate := range []func(map[string]scanner.TaskResult){
		func(results map[string]scanner.TaskResult) {
			result := results[deniedObservation.ID]
			result.Assets[0].Type = "api_operation"
			results[deniedObservation.ID] = result
		},
		func(results map[string]scanner.TaskResult) {
			result := results[deniedObservation.ID]
			result.Assets[0].Metadata["path"] = "/api/admin/other"
			results[deniedObservation.ID] = result
		},
	} {
		mutated := make(map[string]scanner.TaskResult, len(results))
		for key, value := range results {
			assets := append([]report.Asset(nil), value.Assets...)
			for index := range assets {
				metadata := make(map[string]any, len(assets[index].Metadata))
				for metadataKey, metadataValue := range assets[index].Metadata {
					metadata[metadataKey] = metadataValue
				}
				assets[index].Metadata = metadata
			}
			value.Assets = assets
			mutated[key] = value
		}
		mutate(mutated)
		got, gotWarnings := buildAdaptiveFunctionAccessTasks(plan, mutated)
		if len(got) != 0 || len(gotWarnings) == 0 {
			t.Fatalf("unobserved route scheduled function comparison: tasks=%#v warnings=%#v", got, gotWarnings)
		}
	}

	rootPlan := plan
	rootPlan.AuthFunctionAccess = []scanner.AuthFunctionExpectation{{Path: "/", Method: "GET", AllowRoles: []string{"admin"}, DenyRoles: []string{"user"}}}
	rootResults := make(map[string]scanner.TaskResult, len(results))
	for key, value := range results {
		assets := append([]report.Asset(nil), value.Assets...)
		for index := range assets {
			if assets[index].Type == "api_operation" || assets[index].Type == "web_endpoint" {
				metadata := make(map[string]any, len(assets[index].Metadata))
				for metadataKey, metadataValue := range assets[index].Metadata {
					metadata[metadataKey] = metadataValue
				}
				metadata["path"] = "/"
				assets[index].Metadata = metadata
			}
		}
		value.Assets = assets
		rootResults[key] = value
	}
	rootTasks, rootWarnings := buildAdaptiveFunctionAccessTasks(rootPlan, rootResults)
	if len(rootTasks) != 1 || len(rootWarnings) != 0 || rootTasks[0].AuthFunctionProbes[0].Path != "/" {
		t.Fatalf("root GET function-access tasks=%#v warnings=%#v; explicit safe root expectation should be schedulable", rootTasks, rootWarnings)
	}
}

func TestBuildAdaptiveFunctionAccessTasksAcceptsExactSafeCrawlerRoute(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "function access crawler fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy: scope.Policy{ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"GET", "HEAD"}, AllowedCategories: []string{"http"}},
	}
	routeTask := scanner.Task{ID: "function-crawler-route", ModuleID: "web-route-discovery", ProfileID: "blackbox-full", Target: parsed[0], Port: 443,
		Action: scope.ActionActive, Method: "GET", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: authorized}
	allowedObservation := scanner.Task{ID: "function-admin-observation", ModuleID: "authenticated-web-observation", Target: parsed[0], Port: 443, AuthActorID: "admin_a", AuthActorRole: "admin"}
	deniedObservation := scanner.Task{ID: "function-user-observation", ModuleID: "authenticated-web-observation", Target: parsed[0], Port: 443, AuthActorID: "user_a", AuthActorRole: "user"}
	plan := scanner.Plan{
		ProfileID: "blackbox-full", AuthProfileID: "fixture-profile",
		AuthActors:         []scanner.AuthActor{{ID: "admin_a", Role: "admin", Type: "bearer-env"}, {ID: "user_a", Role: "user", Type: "bearer-env"}},
		AuthFunctionAccess: []scanner.AuthFunctionExpectation{{Path: "/api/admin/reports", Method: "GET", AllowRoles: []string{"admin"}, DenyRoles: []string{"user"}}},
		Tasks:              []scanner.Task{routeTask, allowedObservation, deniedObservation},
	}
	results := map[string]scanner.TaskResult{
		routeTask.ID: {TaskID: routeTask.ID, ModuleID: routeTask.ModuleID, Target: routeTask.Target.Host, Port: routeTask.Port, Status: report.ExecutionCompleted,
			Assets: []report.Asset{{Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/api/admin/reports", "source": "bounded-get-crawl", "status": 200}}}},
		allowedObservation.ID: {TaskID: allowedObservation.ID, ModuleID: allowedObservation.ModuleID, Target: allowedObservation.Target.Host, Port: allowedObservation.Port, Status: report.ExecutionCompleted,
			Assets: []report.Asset{{Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/api/admin/reports", "actor_id": "admin_a", "status": 200}}}},
		deniedObservation.ID: {TaskID: deniedObservation.ID, ModuleID: deniedObservation.ModuleID, Target: deniedObservation.Target.Host, Port: deniedObservation.Port, Status: report.ExecutionCompleted,
			Assets: []report.Asset{{Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/api/admin/reports", "actor_id": "user_a", "status": 200}}}},
	}

	tasks, warnings := buildAdaptiveFunctionAccessTasks(plan, results)
	if len(tasks) != 1 || len(warnings) != 0 {
		t.Fatalf("function-access tasks=%#v warnings=%#v; want one comparison for an exact safe crawler route", tasks, warnings)
	}
	if got := tasks[0].AuthFunctionProbes[0].Path; got != "/api/admin/reports" {
		t.Fatalf("function-access path = %q; want exact crawler path", got)
	}
	if got := tasks[0].AuthFunctionProbes[0].RouteEvidenceSource; got != "safe-crawler" {
		t.Fatalf("route evidence source = %q; want safe-crawler", got)
	}
	linkResults := make(map[string]scanner.TaskResult, len(results))
	for key, value := range results {
		linkResults[key] = value
	}
	routeLinkResult := linkResults[routeTask.ID]
	routeLinkResult.Assets = append([]report.Asset(nil), routeLinkResult.Assets...)
	routeLinkResult.Assets[0].Metadata = map[string]any{"method": "GET", "path": "/api/admin/reports", "source": "same-origin-link"}
	linkResults[routeTask.ID] = routeLinkResult
	if got, gotWarnings := buildAdaptiveFunctionAccessTasks(plan, linkResults); len(got) != 1 || len(gotWarnings) != 0 || got[0].AuthFunctionProbes[0].RouteEvidenceSource != "safe-crawler" {
		t.Fatalf("exact same-origin crawler link was not accepted with actor fetch evidence: tasks=%#v warnings=%#v", got, gotWarnings)
	}

	unknownSourceResults := make(map[string]scanner.TaskResult, len(results))
	for key, value := range results {
		unknownSourceResults[key] = value
	}
	routeResult := unknownSourceResults[routeTask.ID]
	routeResult.Assets = append([]report.Asset(nil), routeResult.Assets...)
	routeResult.Assets[0].Metadata = map[string]any{"method": "GET", "path": "/api/admin/reports", "source": "external-tool", "status": 200}
	unknownSourceResults[routeTask.ID] = routeResult
	if got, gotWarnings := buildAdaptiveFunctionAccessTasks(plan, unknownSourceResults); len(got) != 0 || len(gotWarnings) == 0 {
		t.Fatalf("unknown route provenance scheduled a function comparison: tasks=%#v warnings=%#v", got, gotWarnings)
	}
}

func TestBuildAdaptiveObjectAccessTasksKeepsOpenAPIRoutesBoundToTheirTarget(t *testing.T) {
	parsedOrders, err := target.Parse("https://orders.example.test")
	if err != nil {
		t.Fatal(err)
	}
	parsedProjects, err := target.Parse("https://projects.example.test")
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "target-bound object access fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"orders.example.test", "projects.example.test"}},
		Policy: scope.Policy{ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 2,
			AllowedPorts: []int{443}, AllowedMethods: []string{"GET", "HEAD"}, AllowedCategories: []string{"http"}},
	}
	first := scanner.Task{ID: "orders-route", ModuleID: "web-route-discovery", ProfileID: "blackbox-full", Target: parsedOrders[0], Port: 443,
		Action: scope.ActionActive, Method: "GET", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 2, AuthorizedScope: authorized}
	second := first
	second.ID = "projects-route"
	second.Target = parsedProjects[0]
	apiAssets := func(collection, detail, parameter string) []report.Asset {
		return []report.Asset{
			{Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": collection, "parameters": []string{}, "source": "openapi"}},
			{Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": detail, "parameters": []string{"path:" + parameter}, "source": "openapi"}},
		}
	}
	results := map[string]scanner.TaskResult{
		first.ID:  {TaskID: first.ID, ModuleID: first.ModuleID, Target: first.Target.Host, Port: 443, Status: report.ExecutionCompleted, Assets: apiAssets("/api/orders", "/api/orders/{order_id}", "order_id")},
		second.ID: {TaskID: second.ID, ModuleID: second.ModuleID, Target: second.Target.Host, Port: 443, Status: report.ExecutionCompleted, Assets: apiAssets("/api/projects", "/api/projects/{project_id}", "project_id")},
	}
	plan := scanner.Plan{ProfileID: "blackbox-full", AuthProfileID: "fixture-accounts", AuthActors: []scanner.AuthActor{
		{ID: "user_a", Role: "user", Type: "bearer-env"}, {ID: "user_b", Role: "user", Type: "bearer-env"},
	}, Tasks: []scanner.Task{first, second}}
	tasks, warnings := buildAdaptiveObjectAccessTasks(plan, results)
	if len(tasks) != 4 || len(warnings) != 0 {
		t.Fatalf("object tasks=%#v warnings=%#v; want two actors scoped to each of two targets", tasks, warnings)
	}
	for _, task := range tasks {
		wantPrefix := "/api/orders"
		if task.Target.Host == "projects.example.test" {
			wantPrefix = "/api/projects"
		}
		if task.Target.Host != "orders.example.test" && task.Target.Host != "projects.example.test" {
			t.Fatalf("object task target escaped route inventory: %#v", task)
		}
		if len(task.AuthObjectProbes) != 1 || !strings.HasPrefix(task.AuthObjectProbes[0].CollectionPath, wantPrefix) {
			t.Fatalf("route pair crossed target boundary: %#v expected prefix %q", task, wantPrefix)
		}
	}
}

func TestBuildAdaptiveWebValidationTasksReportsScopeDenialReason(t *testing.T) {
	parsedTargets, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	discovery := scanner.Task{ID: "route-discovery-denied", ModuleID: "web-route-discovery", ProfileID: "blackbox-full", Target: parsedTargets[0], Port: 443, Action: scope.ActionActive, Method: "GET", Category: "http", Rate: 1, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: scope.Scope{
		Engagement: scope.Engagement{Name: "local fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD"}, AllowedCategories: []string{"http"}},
	}}
	result := scanner.TaskResult{TaskID: discovery.ID, ModuleID: discovery.ModuleID, Target: discovery.Target.Host, Port: discovery.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{
		ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}},
	}}}
	tasks, warnings := buildAdaptiveWebValidationTasks(scanner.Plan{ProfileID: "blackbox-full", Tasks: []scanner.Task{discovery}}, map[string]scanner.TaskResult{discovery.ID: result})
	if len(tasks) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "denied by the authorized scope") {
		t.Fatalf("scope-denied validation tasks=%#v warnings=%#v; want an explicit scope denial", tasks, warnings)
	}
}

func TestBuildAdaptiveWebValidationTasksSchedulesPOSTMarkersOnlyWithScopeAndRunConsent(t *testing.T) {
	parsedTargets, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	discovery := scanner.Task{ID: "route-discovery-post", ModuleID: "web-route-discovery", ProfileID: "blackbox-full", Target: parsedTargets[0], Port: 443, Action: scope.ActionActive, Method: "GET", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: scope.Scope{
		Engagement: scope.Engagement{Name: "local fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, AllowPost: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"GET", "POST"}, AllowedCategories: []string{"http"}},
	}}
	result := scanner.TaskResult{TaskID: discovery.ID, ModuleID: discovery.ModuleID, Target: discovery.Target.Host, Port: discovery.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{
		{ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}}},
		{ID: "feedback", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/feedback", "fields": []map[string]any{{"name": "message", "type": "textarea"}}}},
	}}
	results := map[string]scanner.TaskResult{discovery.ID: result}

	withoutConsent, warnings := buildAdaptiveWebValidationTasks(scanner.Plan{ProfileID: "blackbox-full", Tasks: []scanner.Task{discovery}}, results)
	if len(withoutConsent) != 1 || withoutConsent[0].WebProbeTargets[0].Method != "GET" || len(warnings) != 1 || !strings.Contains(warnings[0], "--allow-post") {
		t.Fatalf("without POST consent tasks=%#v warnings=%#v; want GET only and explicit POST coverage note", withoutConsent, warnings)
	}

	withConsent, warnings := buildAdaptiveWebValidationTasks(scanner.Plan{ProfileID: "blackbox-full", PostConsentGranted: true, PostRouteApprovals: []string{"/feedback"}, Tasks: []scanner.Task{discovery}}, results)
	if len(withConsent) != 2 || len(warnings) != 1 || !strings.Contains(warnings[0], "may remain") {
		t.Fatalf("with POST consent tasks=%#v warnings=%#v; want GET validation, a POST marker task, and a remaining-marker note", withConsent, warnings)
	}
	var foundPOST bool
	for _, task := range withConsent {
		for _, candidate := range task.WebProbeTargets {
			if candidate.Method == "POST" {
				foundPOST = true
				if task.Method != "GET" || !task.PostConsent || !candidate.MarkerAllowed || candidate.Parameter != "message" || candidate.URL != "https://app.example.test/feedback" {
					t.Fatalf("POST marker task lost a required run/scope contract: %#v candidate=%#v", task, candidate)
				}
			}
		}
	}
	if !foundPOST {
		t.Fatalf("explicitly authorized POST marker target missing: %#v", withConsent)
	}

	deniedDiscovery := discovery
	deniedDiscovery.AuthorizedScope.Policy.AllowPost = false
	denied, deniedWarnings := buildAdaptiveWebValidationTasks(scanner.Plan{ProfileID: "blackbox-full", PostConsentGranted: true, PostRouteApprovals: []string{"/feedback"}, Tasks: []scanner.Task{deniedDiscovery}}, results)
	if len(denied) != 1 || len(deniedWarnings) == 0 || !strings.Contains(strings.Join(deniedWarnings, " "), "scope") {
		t.Fatalf("scope-denied POST marker tasks=%#v warnings=%#v; want GET only and an explicit scope note", denied, deniedWarnings)
	}
}

func TestValidatePOSTRouteApprovalsForInvocation(t *testing.T) {
	tests := []struct {
		name       string
		profile    string
		consent    bool
		routes     []string
		wantRoutes []string
		wantError  string
	}{
		{name: "exact reviewed paths", profile: "blackbox-full", consent: true, routes: []string{"/reviews/", "/feedback", "/feedback"}, wantRoutes: []string{"/feedback", "/reviews"}},
		{name: "flag requires exact route", profile: "blackbox-full", consent: true, wantError: "exact --allow-post-route"},
		{name: "route requires POST flag", profile: "blackbox-full", routes: []string{"/feedback"}, wantError: "requires --allow-post"},
		{name: "only full profile supports route review", profile: "web-application", consent: true, routes: []string{"/feedback"}, wantError: "only by the blackbox-full"},
		{name: "unsafe path rejected", profile: "blackbox-full", consent: true, routes: []string{"https://app.example.test/feedback"}, wantError: "safe exact path"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := validatePOSTRouteApprovalsForInvocation(test.profile, test.consent, test.routes)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("validation error = %v; want containing %q", err, test.wantError)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, test.wantRoutes) {
				t.Fatalf("validated routes=%#v err=%v; want %#v", got, err, test.wantRoutes)
			}
		})
	}
}

func TestScheduleAndPersistStageWritesPOSTIntentBeforeAdapterContinues(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	scoped := scope.Scope{
		Engagement: scope.Engagement{Name: "local durable POST fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy: scope.Policy{ActiveScanning: true, AllowPost: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"GET", "POST"}, AllowedCategories: []string{"http"}},
	}
	task := scanner.Task{ID: "post-intent-task", ModuleID: "web-parameter-validation", ProfileID: "blackbox-full", Target: parsed[0], Port: 443,
		Action: scope.ActionActive, Method: "GET", PostConsent: true, Category: "http", Rate: 1, Concurrency: 1, HostsRequested: 1,
		Timeout: time.Minute, AuthorizedScope: scoped,
		WebProbeTargets: []scanner.WebProbeTarget{{URL: "https://app.example.test/comments", Method: "POST", Parameter: "message", CheckXSS: true, MarkerAllowed: true}},
	}
	store := &scanPersistenceProbe{}
	budget := newScanFinalizationBudget(context.Background())
	defer budget.Close()
	postCalls := 0
	adapter := scannerAdapterFunc(func(ctx context.Context, got scanner.Task) scanner.ModuleResult {
		postCalls++
		attempt := requestgate.POSTMarkerAttempt{TaskID: got.ID, Method: "POST", URL: got.WebProbeTargets[0].URL, Parameter: got.WebProbeTargets[0].Parameter, MarkerID: "marker-fixture-01"}
		if err := requestgate.RecordPOSTMarkerAttempt(ctx, attempt); err != nil {
			return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "durable intent callback failed"}
		}
		store.mu.Lock()
		if len(store.attemptWrites) == 0 {
			store.mu.Unlock()
			t.Errorf("adapter continued after POST intent callback without a durable task write")
			return scanner.ModuleResult{Status: report.ExecutionFailedStart}
		}
		intent := store.attemptWrites[0]
		store.mu.Unlock()
		var persisted scanner.TaskResult
		if err := json.Unmarshal(intent.ResultJSON, &persisted); err != nil {
			return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "durable intent checkpoint was invalid"}
		}
		if intent.Status != string(report.ExecutionPartial) || len(persisted.Evidence) != 1 || persisted.Evidence[0].Kind != "web_post_marker_attempt" || !strings.Contains(persisted.Evidence[0].Content, "submission_outcome_unknown") {
			t.Errorf("durable pre-send checkpoint omitted ambiguity metadata: %#v %#v", intent, persisted)
		}
		return scanner.ModuleResult{Status: report.ExecutionCompleted}
	})
	plan := scanner.Plan{ProfileID: "blackbox-full", MaxRate: 1, MaxConcurrency: 1, Tasks: []scanner.Task{task}}
	_, err = scheduleAndPersistStage(context.Background(), budget, store, "scan-post-intent", "eng-post-intent", 1, plan, plan,
		map[string]scanner.Adapter{"web-parameter-validation": adapter}, scanner.SchedulerLimits{Rate: 1, Concurrency: 1}, map[string]scanner.TaskResult{}, "test")
	if err != nil || postCalls != 1 || len(store.attemptWrites) != 2 {
		t.Fatalf("scheduleAndPersistStage() err=%v adapter calls=%d durable task writes=%d", err, postCalls, len(store.attemptWrites))
	}
}

func TestAdaptiveWebStagesPersistBeforeRunningAndPassRouteParameters(t *testing.T) {
	parsedTargets, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	currentScope := scope.Scope{
		Engagement: scope.Engagement{Name: "local adaptive fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 3, MaxConcurrency: 2, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "GET"}, AllowedCategories: []string{"http"}},
	}
	seed := scanner.Task{ID: "scan-http-stage", ModuleID: "http-analysis", ProfileID: "blackbox-full", Target: parsedTargets[0], Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: 10 * time.Second, AuthorizedScope: currentScope}
	results := map[string]scanner.TaskResult{seed.ID: {TaskID: seed.ID, ModuleID: seed.ModuleID, Target: seed.Target.Host, Port: seed.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "web-service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 401}}}}}
	var validationTargets []scanner.WebProbeTarget
	adapters := map[string]scanner.Adapter{
		"web-route-discovery": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
			if task.Method != "GET" || task.Target.Host != seed.Target.Host {
				t.Errorf("route-discovery task escaped the scoped GET origin: %#v", task)
			}
			return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{
				{ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q", "token"}}},
				{ID: "orders-collection", Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": "/api/orders", "parameters": []string{}, "source": "openapi"}},
				{ID: "order-detail", Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": "/api/orders/{order_id}", "parameters": []string{"path:order_id"}, "source": "openapi"}},
			}}
		}),
		"authenticated-web-observation": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
			if task.Action != scope.ActionAuthenticated || task.AuthActorID == "" {
				t.Errorf("authenticated route task lost actor/scope metadata: %#v", task)
			}
			return scanner.ModuleResult{Status: report.ExecutionCompleted}
		}),
		"authenticated-object-access": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
			if task.Action != scope.ActionAuthenticated || task.AuthActorID == "" || len(task.AuthObjectProbes) != 1 {
				t.Errorf("object-access task lost actor/route/scope metadata: %#v", task)
			}
			return scanner.ModuleResult{Status: report.ExecutionCompleted}
		}),
		"web-parameter-validation": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
			validationTargets = append([]scanner.WebProbeTarget(nil), task.WebProbeTargets...)
			return scanner.ModuleResult{Status: report.ExecutionCompleted}
		}),
	}
	store := &scanPersistenceProbe{}
	budget := newScanFinalizationBudget(context.Background())
	defer budget.Close()
	plan, _, err := runAdaptiveWebStages(context.Background(), budget, store, "scan-adaptive-fixture", "eng-adaptive-fixture", 1, scanner.Plan{
		ProfileID: "blackbox-full", AuthProfileID: "fixture-accounts", AuthActors: []scanner.AuthActor{{ID: "user_a", Role: "user", Type: "bearer-env"}, {ID: "user_b", Role: "user", Type: "cookie-env"}},
		Targets: parsedTargets, MaxRate: 2, MaxConcurrency: 1, Tasks: []scanner.Task{seed},
	}, adapters, scanner.SchedulerLimits{Rate: 2, Concurrency: 1}, results, "test")
	if err != nil {
		t.Fatalf("runAdaptiveWebStages(): %v", err)
	}
	if store.planUpdates != 4 || !json.Valid(store.lastPlanJSON) {
		t.Fatalf("dynamic stages were not persisted before execution: updates=%d last=%s", store.planUpdates, store.lastPlanJSON)
	}
	if len(plan.Tasks) != 7 || len(validationTargets) != 1 || validationTargets[0].Method != "GET" || validationTargets[0].Parameter != "q" || validationTargets[0].MarkerAllowed {
		t.Fatalf("adaptive handoff did not execute a bounded GET validation: tasks=%#v targets=%#v", plan.Tasks, validationTargets)
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "skipped 1 discovered candidate") || strings.Contains(plan.Warnings[0], "token") {
		t.Fatalf("adaptive coverage warning did not report only a safe aggregate count: %#v", plan.Warnings)
	}
	if strings.Contains(string(store.lastPlanJSON), "token") || !strings.Contains(string(store.lastPlanJSON), "skipped 1 discovered candidate") {
		t.Fatalf("persisted adaptive plan lost or exposed candidate coverage: %s", store.lastPlanJSON)
	}
	if _, ok := results[plan.Tasks[1].ID]; !ok {
		t.Fatalf("route discovery result was not retained: results=%#v", results)
	}
	objectAccessResults := 0
	for _, task := range plan.Tasks {
		if task.ModuleID == "authenticated-object-access" {
			objectAccessResults++
			if _, ok := results[task.ID]; !ok {
				t.Fatalf("object-access result was not retained: task=%#v results=%#v", task, results)
			}
		}
	}
	if objectAccessResults != 2 {
		t.Fatalf("adaptive object-access task count=%d; want one owner task per same-role actor", objectAccessResults)
	}
	if _, ok := results[plan.Tasks[len(plan.Tasks)-1].ID]; !ok {
		t.Fatalf("parameter validation result was not retained: results=%#v", results)
	}
}

func TestScanCommandRunsAdaptiveWebStagesAndPersistsExpandedPlan(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := filepath.Join(t.TempDir(), "scope.yaml")
	if err := os.WriteFile(scopePath, []byte("engagement:\n  name: local adaptive pipeline fixture\n  authorized: true\ntargets:\n  domains: [app.example.test]\npolicy:\n  active_scanning: true\n  max_rate: 2\n  max_concurrency: 1\n  max_hosts: 1\n  allowed_ports: [443]\n  allowed_methods: [HEAD, GET]\n  allowed_categories: [http]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var executed []string
	var validationTargets []scanner.WebProbeTarget
	adapter := func(moduleID string, run func(scanner.Task) scanner.ModuleResult) scanner.Adapter {
		return scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
			executed = append(executed, moduleID)
			return run(task)
		})
	}
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{
				"http-analysis": adapter("http-analysis", func(task scanner.Task) scanner.ModuleResult {
					return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 401}}}}
				}),
				"web-route-discovery": adapter("web-route-discovery", func(task scanner.Task) scanner.ModuleResult {
					return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}}}}}
				}),
				"web-parameter-validation": adapter("web-parameter-validation", func(task scanner.Task) scanner.ModuleResult {
					validationTargets = append([]scanner.WebProbeTarget(nil), task.WebProbeTargets...)
					return scanner.ModuleResult{Status: report.ExecutionCompleted}
				}),
			}, nil
		},
		OpenStore:  storage.Open,
		NewScanID:  func() (string, error) { return "scan-20261223-0123456789abcdef01234567", nil },
		AppVersion: "adaptive-test",
	}
	command := newScanCommandWithDependencies(dependencies)
	var output strings.Builder
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "blackbox-full", "--target", "https://app.example.test", "--modules", "http-analysis", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("adaptive scan: %v; output=%s", err, output.String())
	}
	var finalReport report.Report
	if err := json.Unmarshal([]byte(output.String()), &finalReport); err != nil {
		t.Fatalf("decode adaptive report: %v", err)
	}
	if err := finalReport.Validate(); err != nil {
		t.Fatalf("adaptive report validation: %v", err)
	}
	if strings.Join(executed, ",") != "http-analysis,web-route-discovery,web-parameter-validation" {
		t.Fatalf("adaptive module order = %v", executed)
	}
	if len(validationTargets) != 1 || validationTargets[0].Method != "GET" || validationTargets[0].Parameter != "q" || validationTargets[0].URL != "https://app.example.test/search" {
		t.Fatalf("adaptive validation targets = %#v", validationTargets)
	}
	store, err := storage.Open(filepath.Join(root, ".local", "share", "penta", "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saved, err := store.GetScan(context.Background(), finalReport.ID)
	if err != nil {
		t.Fatal(err)
	}
	var plan scanner.Plan
	if err := json.Unmarshal(saved.PlanJSON, &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Tasks) != 3 {
		t.Fatalf("saved adaptive plan tasks=%#v; want all three stages", plan.Tasks)
	}
	for _, result := range finalReport.ModuleExecutions {
		if result.Status != report.ExecutionCompleted {
			t.Errorf("adaptive execution %s status=%s reason=%s", result.ModuleID, result.Status, result.Reason)
		}
	}
}

func TestScanCommandSchedulesPOSTMarkerOnlyWithCurrentConsent(t *testing.T) {
	for _, consent := range []bool{false, true} {
		name := "without-consent"
		if consent {
			name = "with-consent"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PENTA_ROOT", root)
			scopePath := filepath.Join(t.TempDir(), "scope.yaml")
			if err := os.WriteFile(scopePath, []byte("engagement:\n  name: local POST pipeline fixture\n  authorized: true\ntargets:\n  domains: [app.example.test]\npolicy:\n  active_scanning: true\n  allow_post: true\n  max_rate: 2\n  max_concurrency: 1\n  max_hosts: 1\n  allowed_ports: [443]\n  allowed_methods: [HEAD, GET, POST]\n  allowed_categories: [http]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var markerTasks []scanner.Task
			dependencies := scanDependencies{
				Adapters: func(string) (map[string]scanner.Adapter, error) {
					return map[string]scanner.Adapter{
						"http-analysis": scannerAdapterFunc(func(_ context.Context, _ scanner.Task) scanner.ModuleResult {
							return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 200}}}}
						}),
						"web-route-discovery": scannerAdapterFunc(func(_ context.Context, _ scanner.Task) scanner.ModuleResult {
							return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "feedback-form", Type: "web_form", Metadata: map[string]any{
								"method": "POST", "path": "/feedback", "fields": []map[string]any{{"name": "message", "type": "textarea"}},
							}}}}
						}),
						"web-parameter-validation": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
							if taskHasPOSTMarker(task) {
								markerTasks = append(markerTasks, task)
							}
							return scanner.ModuleResult{Status: report.ExecutionCompleted}
						}),
					}, nil
				},
				OpenStore: storage.Open,
				NewScanID: func() (string, error) {
					if consent {
						return "scan-post-consent-fixture", nil
					}
					return "scan-post-no-consent-fixture", nil
				},
				AppVersion: "adaptive-post-test",
			}
			command := newScanCommandWithDependencies(dependencies)
			var output strings.Builder
			command.SetOut(&output)
			command.SetErr(&output)
			args := []string{"--profile", "blackbox-full", "--target", "https://app.example.test", "--modules", "http-analysis", "--scope", scopePath, "--ack-authorized", "--json"}
			if consent {
				args = append(args, "--allow-post", "--allow-post-route", "/feedback")
			}
			command.SetArgs(args)
			err := command.Execute()
			if consent {
				if err == nil || !strings.Contains(err.Error(), "POST confirmation is available only through resume after route discovery") {
					t.Fatalf("initial scan should reject pre-discovery POST consent, got %v; output=%s", err, output.String())
				}
				if len(markerTasks) != 0 {
					t.Fatalf("initial scan scheduled POST marker work before route review: %#v", markerTasks)
				}
				return
			}
			if err != nil {
				t.Fatalf("adaptive POST scan: %v; output=%s", err, output.String())
			}
			if len(markerTasks) != 0 {
				t.Fatalf("POST marker task reached the adapter without current consent: %#v", markerTasks)
			}
			var finalReport report.Report
			if err := json.Unmarshal([]byte(output.String()), &finalReport); err != nil {
				t.Fatalf("decode scan report: %v", err)
			}
			if finalReport.Scope.Restrictions == nil || finalReport.Scope.Restrictions.PostConsent || finalReport.Scope.Restrictions.AllowPost != true {
				t.Fatalf("report did not record scope permission and current-run consent separately: %#v", finalReport.Scope.Restrictions)
			}
		})
	}
}

func TestBlackboxRunBudgetPausesAndPreservesWorkForResume(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := filepath.Join(t.TempDir(), "scope.yaml")
	if err := os.WriteFile(scopePath, []byte("engagement:\n  name: local run-budget fixture\n  authorized: true\ntargets:\n  domains: [app.example.test]\npolicy:\n  active_scanning: true\n  max_rate: 2\n  max_concurrency: 1\n  max_hosts: 1\n  allowed_ports: [443]\n  allowed_methods: [HEAD, GET]\n  allowed_categories: [http]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var httpCalls, routeCalls, validationCalls int
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{
				"http-analysis": scannerAdapterFunc(func(ctx context.Context, _ scanner.Task) scanner.ModuleResult {
					httpCalls++
					if httpCalls == 1 {
						<-ctx.Done()
						return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "synthetic fixture stopped at the overall run deadline"}
					}
					return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 401}}}}
				}),
				"web-route-discovery": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
					routeCalls++
					return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}}}}}
				}),
				"web-parameter-validation": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
					validationCalls++
					return scanner.ModuleResult{Status: report.ExecutionCompleted}
				}),
			}, nil
		},
		OpenStore: storage.Open,
		NewScanID: func() (string, error) { return "scan-20261228-budget-0123456789abcdef", nil },
	}

	scanCommand := newScanCommandWithDependencies(dependencies)
	var firstOutput strings.Builder
	scanCommand.SetOut(&firstOutput)
	scanCommand.SetErr(&firstOutput)
	runContext, cancelRun := context.WithTimeout(context.Background(), 500*time.Millisecond)
	scanCommand.SetContext(runContext)
	scanCommand.SetArgs([]string{"--profile", "blackbox-full", "--target", "https://app.example.test", "--modules", "http-analysis", "--scope", scopePath, "--ack-authorized"})
	if err := scanCommand.Execute(); err != nil {
		cancelRun()
		t.Fatalf("budget-limited scan: %v; output=%s", err, firstOutput.String())
	}
	cancelRun()
	if !strings.Contains(firstOutput.String(), "Audit paused with 1 resumable task(s) saved") ||
		!strings.Contains(firstOutput.String(), "penta resume scan-20261228-budget-0123456789abcdef") ||
		!strings.Contains(firstOutput.String(), "Known queued task-time envelope:") ||
		!strings.Contains(firstOutput.String(), "not a wall-clock forecast") {
		t.Fatalf("budget pause did not list saved work and resume command: %s", firstOutput.String())
	}

	store, err := storage.Open(filepath.Join(root, ".local", "share", "penta", "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saved, err := store.GetScan(context.Background(), "scan-20261228-budget-0123456789abcdef")
	if err != nil || saved.Status != "paused" {
		t.Fatalf("saved scan status = %q, err=%v; want paused", saved.Status, err)
	}
	firstReport, err := store.GetScanReport(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("load saved partial report: %v", err)
	}
	encoded, err := json.Marshal(firstReport)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"continuation":`, `"reason":"parent_deadline"`, `"remaining_tasks":1`} {
		if !bytes.Contains(encoded, []byte(want)) {
			t.Fatalf("saved report JSON omitted %s", want)
		}
	}
	warningFound := false
	for _, warning := range firstReport.Warnings {
		warningFound = warningFound || warning == parentDeadlineWarning
	}
	if firstReport.ExecutionStatus != report.ExecutionPartial || !warningFound {
		t.Fatalf("saved partial report = %#v", firstReport)
	}
	tasks, err := store.GetScanTasks(context.Background(), saved.ID)
	if err != nil || len(tasks) != 1 || tasks[0].Status != string(report.ExecutionCancelled) {
		t.Fatalf("saved task queue = %#v, err=%v; want one resumable cancelled task", tasks, err)
	}

	resumeCommand := newResumeCommandWithDependencies(dependencies)
	var resumeOutput strings.Builder
	resumeCommand.SetOut(&resumeOutput)
	resumeCommand.SetErr(&resumeOutput)
	resumeCommand.SetArgs([]string{saved.ID, "--scope", scopePath, "--ack-authorized", "--json"})
	if err := resumeCommand.Execute(); err != nil {
		t.Fatalf("resume paused audit: %v; output=%s", err, resumeOutput.String())
	}
	var resumed report.Report
	if err := json.Unmarshal([]byte(resumeOutput.String()), &resumed); err != nil {
		t.Fatalf("decode resumed report: %v", err)
	}
	if resumed.ID != saved.ID || resumed.ExecutionStatus != report.ExecutionCompleted || resumed.Continuation != nil {
		t.Fatalf("resumed report = %#v, want completed report for selected scan %q", resumed, saved.ID)
	}
	if httpCalls != 2 || routeCalls != 1 || validationCalls != 1 {
		t.Fatalf("resume call counts = http:%d route:%d validation:%d", httpCalls, routeCalls, validationCalls)
	}
	resumedScan, err := store.GetScan(context.Background(), saved.ID)
	if err != nil || resumedScan.Status != "completed" {
		t.Fatalf("resumed scan status = %q, err=%v; want completed", resumedScan.Status, err)
	}
}

func TestResumeScanContinuesAdaptiveWebStageWithoutRepeatingCompletedWork(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := filepath.Join(t.TempDir(), "scope.yaml")
	if err := os.WriteFile(scopePath, []byte("engagement:\n  name: local adaptive resume fixture\n  authorized: true\ntargets:\n  domains: [app.example.test]\npolicy:\n  active_scanning: true\n  max_rate: 2\n  max_concurrency: 1\n  max_hosts: 1\n  allowed_ports: [443]\n  allowed_methods: [HEAD, GET]\n  allowed_categories: [http]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var httpCalls, routeCalls, validationCalls int
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{
				"http-analysis": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
					httpCalls++
					return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 401}}}}
				}),
				"web-route-discovery": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
					routeCalls++
					return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}}}}}
				}),
				"web-parameter-validation": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
					validationCalls++
					if len(task.WebProbeTargets) != 1 || task.WebProbeTargets[0].Parameter != "q" || task.WebProbeTargets[0].Method != "GET" {
						t.Errorf("resumed webvalidation task = %#v", task.WebProbeTargets)
					}
					if validationCalls == 1 {
						return scanner.ModuleResult{Status: report.ExecutionFailedTimeout, Reason: "synthetic local fixture timeout"}
					}
					return scanner.ModuleResult{Status: report.ExecutionCompleted}
				}),
			}, nil
		},
		OpenStore:  storage.Open,
		NewScanID:  func() (string, error) { return "scan-20261223-1123456789abcdef01234567", nil },
		AppVersion: "adaptive-resume-test",
	}
	scanCommand := newScanCommandWithDependencies(dependencies)
	var scanOutput strings.Builder
	scanCommand.SetOut(&scanOutput)
	scanCommand.SetErr(&scanOutput)
	scanCommand.SetArgs([]string{"--profile", "blackbox-full", "--target", "https://app.example.test", "--modules", "http-analysis", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := scanCommand.Execute(); err != nil {
		t.Fatalf("initial interrupted adaptive scan: %v; output=%s", err, scanOutput.String())
	}
	if httpCalls != 1 || routeCalls != 1 || validationCalls != 1 {
		t.Fatalf("unexpected initial calls: http=%d route=%d validation=%d", httpCalls, routeCalls, validationCalls)
	}
	resumeCommand := newResumeCommandWithDependencies(dependencies)
	var resumeOutput strings.Builder
	resumeCommand.SetOut(&resumeOutput)
	resumeCommand.SetErr(&resumeOutput)
	resumeCommand.SetArgs([]string{"scan-20261223-1123456789abcdef01234567", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := resumeCommand.Execute(); err != nil {
		t.Fatalf("resume interrupted adaptive scan: %v; output=%s", err, resumeOutput.String())
	}
	var resumed report.Report
	if err := json.Unmarshal([]byte(resumeOutput.String()), &resumed); err != nil {
		t.Fatalf("decode resumed report: %v", err)
	}
	if err := resumed.Validate(); err != nil {
		t.Fatalf("resumed report validation: %v", err)
	}
	if httpCalls != 1 || routeCalls != 1 || validationCalls != 2 {
		t.Fatalf("resume repeated completed stages or failed to continue: http=%d route=%d validation=%d", httpCalls, routeCalls, validationCalls)
	}
	if resumed.ExecutionStatus != report.ExecutionCompleted {
		t.Fatalf("resumed status = %s, want completed", resumed.ExecutionStatus)
	}
}

func TestResumeDoesNotReplayPOSTMarkerWithUnknownPriorOutcome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := filepath.Join(t.TempDir(), "scope.yaml")
	if err := os.WriteFile(scopePath, []byte("engagement:\n  name: local POST resume fixture\n  authorized: true\ntargets:\n  domains: [app.example.test]\npolicy:\n  active_scanning: true\n  allow_post: true\n  max_rate: 2\n  max_concurrency: 1\n  max_hosts: 1\n  allowed_ports: [443]\n  allowed_methods: [HEAD, GET, POST]\n  allowed_categories: [http]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var httpCalls, routeCalls, ambiguousMarkerCalls, pendingMarkerCalls int
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{
				"http-analysis": scannerAdapterFunc(func(_ context.Context, _ scanner.Task) scanner.ModuleResult {
					httpCalls++
					return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 200}}}}
				}),
				"web-route-discovery": scannerAdapterFunc(func(_ context.Context, _ scanner.Task) scanner.ModuleResult {
					routeCalls++
					return scanner.ModuleResult{Status: report.ExecutionCompleted, Assets: []report.Asset{
						{ID: "feedback", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/feedback", "fields": []map[string]any{{"name": "message", "type": "textarea"}}}},
						{ID: "review", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/reviews", "fields": []map[string]any{{"name": "comment", "type": "text"}}}},
					}}
				}),
				"web-parameter-validation": scannerAdapterFunc(func(ctx context.Context, task scanner.Task) scanner.ModuleResult {
					if !taskHasPOSTMarker(task) {
						return scanner.ModuleResult{Status: report.ExecutionCompleted}
					}
					candidate := task.WebProbeTargets[0]
					if strings.HasSuffix(candidate.URL, "/feedback") {
						ambiguousMarkerCalls++
						attempt := requestgate.POSTMarkerAttempt{TaskID: task.ID, Method: "POST", URL: candidate.URL, Parameter: candidate.Parameter, MarkerID: "marker-unknown-outcome"}
						if err := requestgate.RecordPOSTMarkerAttempt(ctx, attempt); err != nil {
							return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "durable POST marker checkpoint was unavailable"}
						}
						return scanner.ModuleResult{Status: report.ExecutionPartial, Reason: "synthetic response failure after request attempt"}
					}
					pendingMarkerCalls++
					if pendingMarkerCalls == 1 {
						return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "synthetic interruption before this marker was sent"}
					}
					return scanner.ModuleResult{Status: report.ExecutionCompleted}
				}),
			}, nil
		},
		OpenStore:  storage.Open,
		NewScanID:  func() (string, error) { return "scan-20261228-post-resume-0123456789abcdef", nil },
		AppVersion: "post-resume-test",
	}
	scanCommand := newScanCommandWithDependencies(dependencies)
	var scanOutput strings.Builder
	scanCommand.SetOut(&scanOutput)
	scanCommand.SetErr(&scanOutput)
	scanCommand.SetArgs([]string{"--profile", "blackbox-full", "--target", "https://app.example.test", "--modules", "http-analysis", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := scanCommand.Execute(); err != nil {
		t.Fatalf("initial POST marker audit: %v; output=%s", err, scanOutput.String())
	}
	if httpCalls != 1 || routeCalls != 1 || ambiguousMarkerCalls != 0 || pendingMarkerCalls != 0 {
		t.Fatalf("initial call counts = http:%d route:%d ambiguous:%d pending:%d; want each candidate scheduled once", httpCalls, routeCalls, ambiguousMarkerCalls, pendingMarkerCalls)
	}

	resumeCommand := newResumeCommandWithDependencies(dependencies)
	var resumeOutput strings.Builder
	resumeCommand.SetOut(&resumeOutput)
	resumeCommand.SetErr(&resumeOutput)
	resumeCommand.SetArgs([]string{"scan-20261228-post-resume-0123456789abcdef", "--scope", scopePath, "--ack-authorized", "--allow-post", "--allow-post-route", "/feedback", "--allow-post-route", "/reviews", "--json"})
	if err := resumeCommand.Execute(); err != nil {
		t.Fatalf("resume POST marker audit: %v; output=%s", err, resumeOutput.String())
	}
	if httpCalls != 1 || routeCalls != 1 || ambiguousMarkerCalls != 1 || pendingMarkerCalls != 1 {
		t.Fatalf("first resume call counts = http:%d route:%d ambiguous:%d pending:%d; want one attempt per reviewed route", httpCalls, routeCalls, ambiguousMarkerCalls, pendingMarkerCalls)
	}

	resumeWithoutPOST := newResumeCommandWithDependencies(dependencies)
	var resumeWithoutPOSTOutput strings.Builder
	resumeWithoutPOST.SetOut(&resumeWithoutPOSTOutput)
	resumeWithoutPOST.SetErr(&resumeWithoutPOSTOutput)
	resumeWithoutPOST.SetArgs([]string{"scan-20261228-post-resume-0123456789abcdef", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := resumeWithoutPOST.Execute(); err != nil {
		t.Fatalf("resume without fresh POST consent should preserve pending work: %v; output=%s", err, resumeWithoutPOSTOutput.String())
	}
	if httpCalls != 1 || routeCalls != 1 || ambiguousMarkerCalls != 1 || pendingMarkerCalls != 1 {
		t.Fatalf("resume without POST consent sent or repeated work: http:%d route:%d ambiguous:%d pending:%d", httpCalls, routeCalls, ambiguousMarkerCalls, pendingMarkerCalls)
	}

	resumeAgain := newResumeCommandWithDependencies(dependencies)
	var resumeAgainOutput strings.Builder
	resumeAgain.SetOut(&resumeAgainOutput)
	resumeAgain.SetErr(&resumeAgainOutput)
	resumeAgain.SetArgs([]string{"scan-20261228-post-resume-0123456789abcdef", "--scope", scopePath, "--ack-authorized", "--allow-post", "--allow-post-route", "/feedback", "--allow-post-route", "/reviews", "--json"})
	if err := resumeAgain.Execute(); err != nil {
		t.Fatalf("second resume POST marker audit: %v; output=%s", err, resumeAgainOutput.String())
	}
	var resumed report.Report
	if err := json.Unmarshal([]byte(resumeAgainOutput.String()), &resumed); err != nil {
		t.Fatalf("decode resumed report: %v", err)
	}
	if err := resumed.Validate(); err != nil {
		t.Fatalf("resumed report validation: %v", err)
	}
	if resumed.ExecutionStatus != report.ExecutionPartial {
		t.Fatalf("resumed status = %s; want partial because the earlier marker outcome remains unknown", resumed.ExecutionStatus)
	}
	if httpCalls != 1 || routeCalls != 1 || ambiguousMarkerCalls != 1 || pendingMarkerCalls != 2 {
		t.Fatalf("resume replayed the ambiguous marker or skipped pending form work: http:%d route:%d ambiguous:%d pending:%d", httpCalls, routeCalls, ambiguousMarkerCalls, pendingMarkerCalls)
	}
}

func TestBlackboxFullProfileSelectsOnlyItsStaticDiscoveryBase(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	parsedTargets, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	currentScope := scope.Scope{
		Engagement: scope.Engagement{Name: "local profile fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "GET", "OPTIONS"}, AllowedCategories: []string{"dns", "http", "tls", "vulnerability"}},
	}
	plan, err := scanner.BuildPlanWithPorts("blackbox-full", nil, nil, "standard", parsedTargets, currentScope, registry, []int{443})
	if err != nil {
		t.Fatalf("BuildPlanWithPorts(): %v", err)
	}
	modulesSeen := make(map[string]bool)
	for _, task := range plan.Tasks {
		modulesSeen[task.ModuleID] = true
		if task.ModuleID == "web-route-discovery" || task.ModuleID == "web-parameter-validation" {
			t.Fatalf("adaptive task %q was scheduled before its evidence stage", task.ModuleID)
		}
	}
	for _, moduleID := range []string{"dns-inventory", "tls-audit", "http-analysis", "web-template-audit"} {
		if !modulesSeen[moduleID] {
			t.Errorf("blackbox-full omitted baseline module %q", moduleID)
		}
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

func TestScanAuthProfileDryRunPersistsOnlySafeActorDescriptors(t *testing.T) {
	t.Setenv("PENTA_USER_A_TOKEN", "fixture-secret-value")
	root := t.TempDir()
	scopePath := filepath.Join(root, "scope.yaml")
	scopeContents := strings.Join([]string{
		"engagement:", "  name: local auth-profile dry-run", "  authorized: true",
		"targets:", "  domains: [app.example.test]", "policy:",
		"  active_scanning: true", "  authenticated_audit: true", "  max_rate: 4",
		"  max_concurrency: 1", "  max_hosts: 1", "  allowed_ports: [443]",
		"  allowed_methods: [HEAD, GET, TLS_HANDSHAKE, NUCLEI_HTTP_SAFE]",
		"  allowed_categories: [dns, tls, http, vulnerability]",
	}, "\n")
	if err := os.WriteFile(scopePath, []byte(scopeContents), 0o600); err != nil {
		t.Fatal(err)
	}
	authProfilePath := filepath.Join(root, "accounts.yaml")
	profileContents := strings.Join([]string{
		"version: 1", "id: fixture-accounts", "origin: https://app.example.test", "actors:",
		"  - id: user_a", "    role: user", "    auth:", "      type: bearer-env", "      token_env: PENTA_USER_A_TOKEN",
	}, "\n")
	if err := os.WriteFile(authProfilePath, []byte(profileContents), 0o600); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	command := newScanCommandWithDependencies(scanDependencies{})
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "blackbox-full", "--target", "https://app.example.test", "--scope", scopePath, "--ack-authorized", "--auth-profile", authProfilePath, "--modules", "http-analysis", "--dry-run", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("scan dry-run with auth-profile: %v (output %q)", err, output.String())
	}
	var plan scanner.Plan
	if err := json.Unmarshal([]byte(output.String()), &plan); err != nil {
		t.Fatalf("decode dry-run plan: %v (output %q)", err, output.String())
	}
	if plan.AuthProfileID != "fixture-accounts" || len(plan.AuthActors) != 1 || plan.AuthActors[0] != (scanner.AuthActor{ID: "user_a", Role: "user", Type: "bearer-env"}) {
		t.Fatalf("dry-run plan auth metadata = %#v/%#v", plan.AuthProfileID, plan.AuthActors)
	}
	for _, forbidden := range []string{"PENTA_USER_A_TOKEN", "fixture-secret-value", authProfilePath} {
		if strings.Contains(output.String(), forbidden) {
			t.Fatalf("dry-run plan leaked auth reference, credential, or local profile path %q", forbidden)
		}
	}
}

func TestBindAndResumeAuthProfileRequireSameSafeActorContract(t *testing.T) {
	profile := &authprofile.Profile{Version: 1, ID: "fixture-accounts", Origin: "https://app.example.test", Actors: []authprofile.Actor{
		{ID: "user_b", Role: "user", Auth: authprofile.Auth{Type: "cookie-env", CookieEnv: "PENTA_USER_B_COOKIE"}},
		{ID: "user_a", Role: "user", Auth: authprofile.Auth{Type: "bearer-env", TokenEnv: "PENTA_USER_A_TOKEN"}},
	}}
	plan := scanner.Plan{ProfileID: "blackbox-full"}
	if err := bindAuthProfile(&plan, profile); err != nil {
		t.Fatalf("bindAuthProfile(): %v", err)
	}
	if plan.AuthProfileID != "fixture-accounts" || plan.AuthProfileFingerprint == "" || len(plan.AuthActors) != 2 || plan.AuthActors[0].ID != "user_a" || plan.AuthActors[1].ID != "user_b" {
		t.Fatalf("plan auth descriptors are incomplete or unstable: %#v", plan)
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"PENTA_USER_A_TOKEN", "PENTA_USER_B_COOKIE", "token_env", "cookie_env"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("persisted plan exposed auth reference %q: %s", forbidden, encoded)
		}
	}
	if err := validateResumeAuthProfile(plan, profile); err != nil {
		t.Fatalf("same auth-profile could not resume: %v", err)
	}
	if err := validateResumeAuthProfile(plan, nil); err == nil {
		t.Fatal("resume accepted a scan with actor tasks without requiring its auth-profile")
	}
	changed := *profile
	changed.Actors = append([]authprofile.Actor(nil), profile.Actors...)
	changed.Actors[0].Role = "admin"
	if err := validateResumeAuthProfile(plan, &changed); err == nil {
		t.Fatal("resume accepted changed actor role semantics")
	}
	changedOrigin := *profile
	changedOrigin.Origin = "https://other.example.test"
	if err := validateResumeAuthProfile(plan, &changedOrigin); err == nil {
		t.Fatal("resume accepted a changed auth-profile origin")
	}
	changedReference := *profile
	changedReference.Actors = append([]authprofile.Actor(nil), profile.Actors...)
	changedReference.Actors[1].Auth.TokenEnv = "PENTA_USER_A_REPLACEMENT_TOKEN"
	if err := validateResumeAuthProfile(plan, &changedReference); err == nil {
		t.Fatal("resume accepted a changed credential environment reference")
	}
	if err := validateResumeAuthProfile(scanner.Plan{ProfileID: "blackbox-full"}, profile); err == nil {
		t.Fatal("resume accepted new actors for a scan that had no auth-profile")
	}
}
