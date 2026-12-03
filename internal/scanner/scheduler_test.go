package scanner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scope"
)

func TestTaskResultOmitsUnknownTimestampsFromJSON(t *testing.T) {
	encoded, err := json.Marshal(TaskResult{TaskID: "task-1", ModuleID: "fixture", Status: report.ExecutionCompleted})
	if err != nil {
		t.Fatalf("Marshal(TaskResult): %v", err)
	}
	if strings.Contains(string(encoded), "0001-01-01T00:00:00Z") || strings.Contains(string(encoded), `"started_at"`) || strings.Contains(string(encoded), `"completed_at"`) {
		t.Fatalf("task JSON represented unknown times as fabricated timestamps: %s", encoded)
	}
}

type adapterFunc func(context.Context, Task) ModuleResult

func (function adapterFunc) Run(ctx context.Context, task Task) ModuleResult {
	return function(ctx, task)
}

func simpleTask(id, module string, dependencies ...string) Task {
	return Task{ID: id, ModuleID: module, Dependencies: dependencies, Timeout: 2 * time.Second}
}

func completedResult(_ Task) ModuleResult {
	return ModuleResult{Status: report.ExecutionCompleted}
}

func TestSchedulerRunsDependenciesBeforeDependentsAndContinuesIndependentTasks(t *testing.T) {
	plan := Plan{MaxConcurrency: 1, MaxRate: 100, Tasks: []Task{
		simpleTask("dns", "dns-inventory"),
		simpleTask("tls", "tls-audit", "dns"),
		simpleTask("http", "http-analysis", "tls"),
		simpleTask("independent", "independent-probe"),
	}}
	var mu sync.Mutex
	var order []string
	adapters := map[string]Adapter{}
	for _, module := range []string{"dns-inventory", "tls-audit", "http-analysis", "independent-probe"} {
		moduleID := module
		adapters[moduleID] = adapterFunc(func(_ context.Context, task Task) ModuleResult {
			mu.Lock()
			order = append(order, task.ID)
			mu.Unlock()
			if task.ID == "tls" {
				return ModuleResult{Status: report.ExecutionFailedExit, Reason: "test failure"}
			}
			_ = moduleID
			return completedResult(task)
		})
	}
	result := (Scheduler{}).Run(context.Background(), plan, adapters, SchedulerLimits{}, nil)
	if len(result.Tasks) != 4 {
		t.Fatalf("task results = %#v", result.Tasks)
	}
	if result.Tasks[0].Status != report.ExecutionCompleted || result.Tasks[1].Status != report.ExecutionFailedExit ||
		result.Tasks[2].Status != report.ExecutionBlockedDependency || result.Tasks[3].Status != report.ExecutionCompleted {
		t.Fatalf("dependency and independent outcomes = %#v", result.Tasks)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 3 || order[0] != "dns" || order[1] != "independent" || order[2] != "tls" {
		t.Fatalf("adapter run order = %v", order)
	}
}

func TestSchedulerFinalizesDeclaredAndFallbackCheckResults(t *testing.T) {
	planned := Task{ID: "first", ModuleID: "probe", Timeout: 3 * time.Second}
	planned.Checks = plannedTaskChecks(planned)
	skipped := Task{ID: "second", ModuleID: "probe", InitialStatus: report.ExecutionDeniedScope, InitialReason: "outside authorized scope"}
	result := (Scheduler{}).Run(context.Background(), Plan{
		MaxConcurrency: 1, MaxRate: 10, Tasks: []Task{planned, skipped},
	}, map[string]Adapter{"probe": adapterFunc(func(context.Context, Task) ModuleResult {
		return ModuleResult{Status: report.ExecutionCompleted}
	})}, SchedulerLimits{}, nil)
	if len(result.Tasks) != 2 {
		t.Fatalf("task results = %#v", result.Tasks)
	}
	completed := result.Tasks[0].Checks
	if len(completed) != 1 || completed[0].ID != "probe-task" || completed[0].Status != report.CheckCompleted || completed[0].ConfiguredBudgetMS != 3000 || completed[0].FinishedAt == nil {
		t.Fatalf("completed task check = %#v", completed)
	}
	denied := result.Tasks[1].Checks
	if len(denied) != 1 || denied[0].Status != report.CheckSkipped || denied[0].SkipReason != "outside authorized scope" || denied[0].StartedAt != nil || denied[0].FinishedAt != nil {
		t.Fatalf("preflight-denied task check = %#v", denied)
	}
}

func TestSchedulerAssignsTypedFailuresToTerminalOutcomes(t *testing.T) {
	result := (Scheduler{}).Run(context.Background(), Plan{
		MaxConcurrency: 1,
		MaxRate:        10,
		Tasks: []Task{{
			ID: "denied", ModuleID: "probe", InitialStatus: report.ExecutionDeniedScope,
			InitialReason: "outside authorized scope",
		}},
	}, nil, SchedulerLimits{}, nil)
	if len(result.Tasks) != 1 || result.Tasks[0].Failure == nil {
		t.Fatalf("terminal task has no typed failure: %#v", result.Tasks)
	}
	failure := result.Tasks[0].Failure
	if failure.Code != report.ErrorScopeDenied || failure.Component != "probe" || failure.Retryable {
		t.Fatalf("scope denial failure = %#v", failure)
	}
}

func TestSchedulerRejectsMissingTaskBudgetBeforeAdapterStart(t *testing.T) {
	called := false
	result := (Scheduler{}).Run(context.Background(), Plan{
		MaxConcurrency: 1, MaxRate: 10,
		Tasks: []Task{{ID: "missing-budget", ModuleID: "probe", Action: scope.ActionActive, Rate: 1, Concurrency: 1}},
	}, map[string]Adapter{"probe": adapterFunc(func(context.Context, Task) ModuleResult {
		called = true
		return ModuleResult{Status: report.ExecutionCompleted}
	})}, SchedulerLimits{}, nil)
	if called || len(result.Tasks) != 1 || result.Tasks[0].Status != report.ExecutionFailedStart || result.Tasks[0].Failure == nil || result.Tasks[0].Failure.Code != report.ErrorInvalidConfiguration || !strings.Contains(result.Tasks[0].Reason, "positive configured execution budget") {
		t.Fatalf("missing budget was not rejected before adapter start: called=%t result=%#v", called, result.Tasks)
	}
}

func TestSchedulerBoundsConcurrencyAndEmitsProgress(t *testing.T) {
	plan := Plan{MaxConcurrency: 2, MaxRate: 1000, Tasks: []Task{
		simpleTask("a", "probe"), simpleTask("b", "probe"), simpleTask("c", "probe"),
	}}
	started := make(chan string, 3)
	release := make(chan struct{}, 3)
	adapter := adapterFunc(func(ctx context.Context, task Task) ModuleResult {
		started <- task.ID
		select {
		case <-release:
			return completedResult(task)
		case <-ctx.Done():
			return ModuleResult{Status: report.ExecutionCancelled, Reason: "cancelled"}
		}
	})
	progress := make(chan TaskResult, 3)
	finished := make(chan ScanResult, 1)
	go func() {
		finished <- (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"probe": adapter}, SchedulerLimits{Concurrency: 8}, func(result TaskResult) { progress <- result })
	}()
	first, second := receiveStart(t, started), receiveStart(t, started)
	if first == second {
		t.Fatalf("same task started twice: %q", first)
	}
	select {
	case extra := <-started:
		t.Fatalf("third task started beyond plan concurrency: %s", extra)
	case <-time.After(30 * time.Millisecond):
	}
	release <- struct{}{}
	third := receiveStart(t, started)
	if third == first || third == second {
		t.Fatalf("task started more than once: %s", third)
	}
	release <- struct{}{}
	release <- struct{}{}
	select {
	case result := <-finished:
		if len(result.Tasks) != 3 || len(progress) != 3 {
			t.Fatalf("results=%d progress=%d", len(result.Tasks), len(progress))
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not finish")
	}
}

func TestSchedulerPreservesAdapterResultsAfterParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	plan := Plan{MaxConcurrency: 1, MaxRate: 1000, Tasks: []Task{{ID: "cancelled-partial", ModuleID: "probe", Timeout: time.Second}}}
	adapter := adapterFunc(func(ctx context.Context, _ Task) ModuleResult {
		close(started)
		<-ctx.Done()
		return ModuleResult{
			Status: report.ExecutionCancelled, Reason: "connection stopped",
			Evidence:          []report.Evidence{{ID: "evidence-before-cancel", Kind: "fixture", Content: "completed observation"}},
			ProcessExecutions: []report.ProcessExecution{{ToolID: "fixture", Status: report.ExecutionCancelled, Cancelled: true}},
		}
	})
	finished := make(chan ScanResult, 1)
	go func() {
		finished <- (Scheduler{}).Run(ctx, plan, map[string]Adapter{"probe": adapter}, SchedulerLimits{}, nil)
	}()
	<-started
	cancel()
	result := <-finished
	if len(result.Tasks) != 1 || result.Tasks[0].Status != report.ExecutionCancelled {
		t.Fatalf("task result = %#v, want one cancelled task", result.Tasks)
	}
	if len(result.Tasks[0].Evidence) != 1 || result.Tasks[0].Evidence[0].ID != "evidence-before-cancel" {
		t.Fatalf("completed evidence was discarded on parent cancellation: %#v", result.Tasks[0])
	}
	if len(result.Tasks[0].ProcessExecutions) != 1 || !result.Tasks[0].ProcessExecutions[0].Cancelled {
		t.Fatalf("process lifecycle was discarded after cancellation: %#v", result.Tasks[0].ProcessExecutions)
	}
}

func TestSchedulerPreservesAdapterParsingAndNormalizationDurations(t *testing.T) {
	const parsingDuration = 125 * time.Microsecond
	const normalizationDuration = 250 * time.Microsecond
	plan := Plan{MaxConcurrency: 1, MaxRate: 1000, Tasks: []Task{{ID: "timed-phases", ModuleID: "fixture-tool", Timeout: time.Second}}}
	adapter := adapterFunc(func(context.Context, Task) ModuleResult {
		return ModuleResult{
			Status: report.ExecutionCompleted, ParsingDuration: parsingDuration,
			NormalizationDuration: normalizationDuration,
		}
	})
	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"fixture-tool": adapter}, SchedulerLimits{}, nil)
	if len(result.Tasks) != 1 {
		t.Fatalf("task results = %#v", result.Tasks)
	}
	got := result.Tasks[0]
	if got.ParsingDuration != parsingDuration || got.NormalizationDuration != normalizationDuration {
		t.Fatalf("task phase durations = %s/%s, want %s/%s", got.ParsingDuration, got.NormalizationDuration, parsingDuration, normalizationDuration)
	}
}

func TestSchedulerAppliesCentralConfidencePolicyToLegacyAdapterScores(t *testing.T) {
	plan := Plan{MaxConcurrency: 1, MaxRate: 1000, Tasks: []Task{{ID: "confidence-policy", ModuleID: "fixture-adapter", Timeout: time.Second}}}
	adapter := adapterFunc(func(context.Context, Task) ModuleResult {
		return ModuleResult{
			Status:    report.ExecutionCompleted,
			Evidence:  []report.Evidence{{ID: "evidence", Kind: "observation", SourceTool: "fixture-tool", Content: "synthetic observation"}},
			Assets:    []report.Asset{{ID: "asset", Type: "host", Confidence: 0.99, EvidenceIDs: []string{"evidence"}, Services: []report.Service{{ID: "service", Port: 443, Protocol: "tcp", Confidence: 0.98, EvidenceIDs: []string{"evidence"}}}}},
			Findings:  []report.Finding{{ID: "finding", Title: "Synthetic finding", Severity: "low", Rationale: "Fixture result.", Confidence: 0.97, EvidenceID: "evidence", EvidenceIDs: []string{"evidence"}}},
			Relations: []report.Relation{{ID: "relation", FromID: "asset", ToID: "service", Type: report.RelationRuns, Confidence: 0.96, EvidenceIDs: []string{"evidence"}}},
		}
	})
	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"fixture-adapter": adapter}, SchedulerLimits{}, nil)
	if len(result.Tasks) != 1 {
		t.Fatalf("task results = %#v", result.Tasks)
	}
	taskResult := result.Tasks[0]
	if taskResult.Evidence[0].CollectorID != "fixture-tool" || taskResult.Evidence[0].SourceType != "adapter_observation" || taskResult.Evidence[0].ObservationType != "observation" || taskResult.Evidence[0].ConfidenceClass != report.ConfidenceUnknown {
		t.Errorf("evidence provenance/assessment = %#v", taskResult.Evidence[0])
	}
	if asset := taskResult.Assets[0]; asset.Confidence != 0 || asset.ConfidenceClass != report.ConfidenceUnknown || asset.ConfidenceRationale == "" {
		t.Errorf("asset retained an uncalibrated score: %#v", asset)
	}
	if service := taskResult.Assets[0].Services[0]; service.Confidence != 0 || service.ConfidenceClass != report.ConfidenceUnknown {
		t.Errorf("service retained an uncalibrated score: %#v", service)
	}
	if finding := taskResult.Findings[0]; finding.Confidence != 0 || finding.ConfidenceClass != report.ConfidenceUnknown {
		t.Errorf("finding retained an uncalibrated score: %#v", finding)
	}
	if relation := taskResult.Relations[0]; relation.Confidence != 0 || relation.ConfidenceClass != report.ConfidenceUnknown {
		t.Errorf("relation retained an uncalibrated score: %#v", relation)
	}
}

func TestSchedulerPersistsCompletedTaskBeforeWaveFinishes(t *testing.T) {
	plan := Plan{MaxConcurrency: 2, MaxRate: 1000, Tasks: []Task{
		simpleTask("fast", "fast"), simpleTask("slow", "slow"),
	}}
	fastReturned := make(chan struct{})
	slowStarted := make(chan struct{})
	slowRelease := make(chan struct{})
	progress := make(chan TaskResult, 2)
	finished := make(chan ScanResult, 1)
	adapters := map[string]Adapter{
		"fast": adapterFunc(func(context.Context, Task) ModuleResult {
			close(fastReturned)
			return ModuleResult{Status: report.ExecutionCompleted}
		}),
		"slow": adapterFunc(func(ctx context.Context, _ Task) ModuleResult {
			close(slowStarted)
			select {
			case <-slowRelease:
				return ModuleResult{Status: report.ExecutionCompleted}
			case <-ctx.Done():
				return ModuleResult{Status: report.ExecutionCancelled, Reason: "cancelled"}
			}
		}),
	}
	go func() {
		finished <- (Scheduler{}).Run(context.Background(), plan, adapters, SchedulerLimits{}, func(result TaskResult) { progress <- result })
	}()
	select {
	case <-slowStarted:
	case <-time.After(time.Second):
		close(slowRelease)
		t.Fatal("slow task did not start")
	}
	select {
	case <-fastReturned:
	case <-time.After(time.Second):
		close(slowRelease)
		t.Fatal("fast task did not return")
	}
	select {
	case result := <-progress:
		if result.TaskID != "fast" || result.Status != report.ExecutionCompleted {
			close(slowRelease)
			t.Fatalf("first persisted result = %#v, want completed fast task", result)
		}
	case <-time.After(100 * time.Millisecond):
		close(slowRelease)
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Fatal("scheduler did not finish after releasing the slow task")
		}
		t.Fatal("completed fast task was not checkpointed while the slow task remained active")
	}
	close(slowRelease)
	select {
	case result := <-finished:
		if len(result.Tasks) != 2 {
			t.Fatalf("scheduler tasks = %d, want 2", len(result.Tasks))
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not finish after releasing the slow task")
	}
}

func receiveStart(t *testing.T, started <-chan string) string {
	t.Helper()
	select {
	case id := <-started:
		return id
	case <-time.After(time.Second):
		t.Fatal("scheduler did not start a task")
		return ""
	}
}

func TestSchedulerMarksUnstartedTasksCancelled(t *testing.T) {
	plan := Plan{MaxConcurrency: 1, MaxRate: 1000, Tasks: []Task{simpleTask("first", "probe"), simpleTask("second", "probe")}}
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	adapter := adapterFunc(func(ctx context.Context, task Task) ModuleResult {
		close(started)
		<-ctx.Done()
		return ModuleResult{Status: report.ExecutionCancelled, Reason: "cancelled"}
	})
	finished := make(chan ScanResult, 1)
	go func() {
		finished <- (Scheduler{}).Run(ctx, plan, map[string]Adapter{"probe": adapter}, SchedulerLimits{}, nil)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first task did not start")
	}
	cancel()
	select {
	case result := <-finished:
		if len(result.Tasks) != 2 || result.Tasks[0].Status != report.ExecutionCancelled || result.Tasks[1].Status != report.ExecutionCancelled {
			t.Fatalf("cancelled results = %#v", result.Tasks)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop after cancellation")
	}
}

func TestSchedulerClampsRequestedLimitsAndReportsMissingAdapter(t *testing.T) {
	plan := Plan{MaxConcurrency: 2, MaxRate: 3, Tasks: []Task{{ID: "one", ModuleID: "missing", Concurrency: 2, Rate: 3, Timeout: 2 * time.Second}}}
	called := atomic.Int32{}
	progress := []TaskResult{}
	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"missing": adapterFunc(func(_ context.Context, task Task) ModuleResult {
		called.Add(1)
		if task.Concurrency != 2 || task.Rate != 3 {
			return ModuleResult{Status: report.ExecutionFailedStart, Reason: "scheduler limits were not passed to the adapter"}
		}
		return completedResult(task)
	})}, SchedulerLimits{Concurrency: 64, Rate: 1000}, func(task TaskResult) { progress = append(progress, task) })
	if called.Load() != 1 || len(progress) != 1 || result.Tasks[0].Status != report.ExecutionCompleted {
		t.Fatalf("scheduler did not run registered adapter and report progress: %#v", result)
	}
	if result.Limits.Concurrency != 2 || result.Limits.Rate != 3 {
		t.Fatalf("requested limits exceeded plan caps: %#v", result.Limits)
	}
	missing := (Scheduler{}).Run(context.Background(), plan, nil, SchedulerLimits{}, nil)
	if missing.Tasks[0].Status != report.ExecutionFailedStart || missing.Tasks[0].Reason == "" {
		t.Fatalf("missing adapter status = %#v", missing.Tasks[0])
	}
}

func TestSchedulerEnforcesLowerPerModuleRateAlongsideScanRate(t *testing.T) {
	plan := Plan{
		MaxConcurrency: 2,
		MaxRate:        10,
		Tasks: []Task{
			{ID: "module-one", ModuleID: "throttled-probe", Action: scope.ActionActive, Rate: 1, Concurrency: 2, Timeout: 3 * time.Second},
			{ID: "module-two", ModuleID: "throttled-probe", Action: scope.ActionActive, Rate: 1, Concurrency: 2, Timeout: 3 * time.Second},
		},
	}
	started := make(chan time.Time, 2)
	adapter := adapterFunc(func(_ context.Context, task Task) ModuleResult {
		started <- time.Now()
		return completedResult(task)
	})
	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"throttled-probe": adapter}, SchedulerLimits{Concurrency: 2, Rate: 10}, nil)
	if len(result.Tasks) != 2 || result.Tasks[0].Status != report.ExecutionCompleted || result.Tasks[1].Status != report.ExecutionCompleted {
		t.Fatalf("scheduled tasks = %#v, want both completed", result.Tasks)
	}
	first, second := <-started, <-started
	if gap := second.Sub(first); gap < 850*time.Millisecond && gap > -850*time.Millisecond {
		if gap < 0 {
			gap = -gap
		}
		t.Fatalf("same-module task starts were only %s apart; module rate=1 should apply under scan rate=10", gap)
	}
}

func TestSchedulerHonorsLowerRequestedLimits(t *testing.T) {
	plan := Plan{MaxConcurrency: 4, MaxRate: 10, Tasks: []Task{{ID: "one", ModuleID: "probe", Concurrency: 4, Rate: 10, Timeout: 2 * time.Second}}}
	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"probe": adapterFunc(func(_ context.Context, task Task) ModuleResult {
		if task.Concurrency != 1 || task.Rate != 2 {
			return ModuleResult{Status: report.ExecutionFailedStart, Reason: "lower scheduler limits were not applied"}
		}
		return completedResult(task)
	})}, SchedulerLimits{Concurrency: 1, Rate: 2}, nil)
	if result.Limits.Concurrency != 1 || result.Limits.Rate != 2 || result.Tasks[0].Status != report.ExecutionCompleted {
		t.Fatalf("lower requested limits were not applied: %#v", result)
	}
}

func TestSchedulerRecoversAdapterPanic(t *testing.T) {
	plan := Plan{MaxConcurrency: 1, MaxRate: 1, Tasks: []Task{simpleTask("panic", "probe")}}
	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"probe": adapterFunc(func(context.Context, Task) ModuleResult { panic("secret panic") })}, SchedulerLimits{}, nil)
	if result.Tasks[0].Status != report.ExecutionFailedStart || result.Tasks[0].Reason == "" || result.Tasks[0].Reason == fmt.Sprint("secret panic") {
		t.Fatalf("panic result = %#v", result.Tasks[0])
	}
}

func TestSchedulerAppliesTaskTimeout(t *testing.T) {
	plan := Plan{MaxConcurrency: 1, MaxRate: 1000, Tasks: []Task{{ID: "slow", ModuleID: "probe", Timeout: 20 * time.Millisecond}}}
	adapter := adapterFunc(func(ctx context.Context, task Task) ModuleResult {
		<-ctx.Done()
		return completedResult(task)
	})
	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"probe": adapter}, SchedulerLimits{}, nil)
	if result.Tasks[0].Status != report.ExecutionFailedTimeout || result.Tasks[0].Reason == "" {
		t.Fatalf("timeout result = %#v", result.Tasks[0])
	}
}

func TestSchedulerCancelsTaskAtScopeTimeWindowEnd(t *testing.T) {
	start := time.Now().UTC()
	windowEnd := start.Add(150 * time.Millisecond)
	plan := Plan{MaxConcurrency: 1, MaxRate: 1000, Tasks: []Task{{
		ID: "scope-expiry", ModuleID: "probe", Action: scope.ActionActive,
		Rate: 1000, Timeout: 2 * time.Second,
		AuthorizedScope: scope.Scope{Policy: scope.Policy{TimeWindows: []scope.TimeWindow{{
			Start: start.Add(-time.Second).Format(time.RFC3339Nano),
			End:   windowEnd.Format(time.RFC3339Nano),
		}}}},
	}}}
	adapter := adapterFunc(func(ctx context.Context, task Task) ModuleResult {
		<-ctx.Done()
		return ModuleResult{Status: report.ExecutionCancelled, Reason: "context ended"}
	})

	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"probe": adapter}, SchedulerLimits{Rate: 1000}, nil)
	if len(result.Tasks) != 1 || result.Tasks[0].Status != report.ExecutionDeniedScope {
		t.Fatalf("scope expiry result = %#v, want denied_scope", result.Tasks)
	}
	if result.Tasks[0].DurationMS >= 1000 {
		t.Fatalf("task ran %dms past a 150ms scope window instead of its 2s timeout", result.Tasks[0].DurationMS)
	}
}

func TestSchedulerCarriesAdapterAssetsEvidenceAndRelations(t *testing.T) {
	plan := Plan{MaxConcurrency: 1, MaxRate: 1, Tasks: []Task{simpleTask("normalized", "probe")}}
	moduleResult := ModuleResult{
		Status:    report.ExecutionCompleted,
		Assets:    []report.Asset{{ID: "asset-host", Type: "host", Source: "probe", Confidence: 0.9}},
		Evidence:  []report.Evidence{{ID: "evidence-one", Kind: "probe", SourceTool: "probe"}},
		Relations: []report.Relation{{ID: "relation-one", FromID: "asset-host", ToID: "service-one", Type: report.RelationExposes, Source: "probe", Confidence: 0.9, EvidenceIDs: []string{"evidence-one"}}},
	}
	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"probe": adapterFunc(func(context.Context, Task) ModuleResult { return moduleResult })}, SchedulerLimits{}, nil)
	if result.Tasks[0].Status != report.ExecutionCompleted || len(result.Tasks[0].Assets) != 1 || len(result.Tasks[0].Evidence) != 1 || len(result.Tasks[0].Relations) != 1 {
		t.Fatalf("scheduler dropped normalized module data: %#v", result.Tasks[0])
	}
}

func TestSchedulerPreservesPartialAndConfigurationSkippedStatuses(t *testing.T) {
	for _, status := range []report.ExecutionStatus{report.ExecutionPartial, report.ExecutionSkippedConfiguration} {
		t.Run(string(status), func(t *testing.T) {
			plan := Plan{MaxConcurrency: 1, MaxRate: 1, Tasks: []Task{simpleTask("task-"+string(status), "postgres-inventory")}}
			adapter := adapterFunc(func(context.Context, Task) ModuleResult {
				return ModuleResult{Status: status, Reason: "fixture outcome"}
			})
			result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"postgres-inventory": adapter}, SchedulerLimits{Concurrency: 1, Rate: 1}, nil)
			if len(result.Tasks) != 1 || result.Tasks[0].Status != status {
				t.Fatalf("scheduler result = %#v, want status %q", result.Tasks, status)
			}
		})
	}
}

func TestSchedulerRejectsDuplicateTaskIDs(t *testing.T) {
	plan := Plan{MaxConcurrency: 1, MaxRate: 1, Tasks: []Task{simpleTask("duplicate", "probe"), simpleTask("duplicate", "probe")}}
	called := atomic.Int32{}
	result := (Scheduler{}).Run(context.Background(), plan, map[string]Adapter{"probe": adapterFunc(func(_ context.Context, task Task) ModuleResult {
		called.Add(1)
		return completedResult(task)
	})}, SchedulerLimits{}, nil)
	if called.Load() != 0 || len(result.Tasks) != 2 || result.Tasks[0].Status != report.ExecutionFailedStart || result.Tasks[1].Status != report.ExecutionFailedStart {
		t.Fatalf("duplicate plan IDs were not rejected before execution: %#v", result)
	}
}
