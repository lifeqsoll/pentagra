package scanner

import (
	"context"
	"fmt"
	"sync"
	"time"

	"penta/internal/report"
	"penta/internal/requestgate"
	"penta/internal/scope"
)

type Scheduler struct{}

type schedulerRateGates struct {
	scan   *rateGate
	module *rateGate
}

func (gates schedulerRateGates) Wait(ctx context.Context) error {
	if gates.module != nil {
		if err := gates.module.Wait(ctx); err != nil {
			return err
		}
	}
	if gates.scan != nil && gates.scan != gates.module {
		return gates.scan.Wait(ctx)
	}
	return nil
}

// WaitForAdditionalRequest consumes another slot from the scan-wide and
// module-specific rate gates for adapter operations performed after the
// scheduler starts a task. It returns paced=false when the context was not
// created by Scheduler.
func WaitForAdditionalRequest(ctx context.Context) (paced bool, err error) {
	if ctx == nil {
		return false, nil
	}
	return requestgate.Wait(ctx)
}

func (Scheduler) Run(ctx context.Context, plan Plan, adapters map[string]Adapter, requested SchedulerLimits, progress func(TaskResult)) ScanResult {
	if ctx == nil {
		ctx = context.Background()
	}
	limits := clampSchedulerLimits(plan, requested)
	result := ScanResult{Plan: plan, Limits: limits, Tasks: make([]TaskResult, 0, len(plan.Tasks))}
	if len(plan.Tasks) == 0 {
		return result
	}
	seenTaskIDs := make(map[string]struct{}, len(plan.Tasks))
	for _, task := range plan.Tasks {
		if task.ID == "" {
			return invalidPlanResult(plan, limits, progress)
		}
		if _, duplicate := seenTaskIDs[task.ID]; duplicate {
			return invalidPlanResult(plan, limits, progress)
		}
		seenTaskIDs[task.ID] = struct{}{}
	}

	pending := make(map[string]Task, len(plan.Tasks))
	order := make([]string, 0, len(plan.Tasks))
	allIDs := make(map[string]struct{}, len(plan.Tasks))
	for _, task := range plan.Tasks {
		if task.ID == "" {
			continue
		}
		allIDs[task.ID] = struct{}{}
		if _, exists := pending[task.ID]; !exists {
			pending[task.ID] = task
			order = append(order, task.ID)
		}
	}
	done := make(map[string]TaskResult, len(plan.Tasks))
	rateGate := newRateGate(limits.Rate)
	moduleRateGates := buildModuleRateGates(plan.Tasks, limits.Rate)
	for len(pending) > 0 {
		var ready []Task
		var resolved []TaskResult
		for _, taskID := range order {
			task, waiting := pending[taskID]
			if !waiting {
				continue
			}
			if task.InitialStatus != "" {
				resolved = append(resolved, initialTaskResult(task))
				delete(pending, taskID)
				continue
			}
			if ctx.Err() != nil {
				resolved = append(resolved, taskResult(task, report.ExecutionCancelled, "execution cancelled before task start", time.Time{}))
				delete(pending, taskID)
				continue
			}
			dependencyWaiting := false
			dependencyFailed := false
			for _, dependencyID := range task.Dependencies {
				dependency, complete := done[dependencyID]
				if !complete {
					if _, exists := allIDs[dependencyID]; !exists {
						dependencyFailed = true
						break
					}
					dependencyWaiting = true
					continue
				}
				if dependency.Status != report.ExecutionCompleted {
					dependencyFailed = true
					break
				}
			}
			if dependencyFailed {
				resolved = append(resolved, taskResult(task, report.ExecutionBlockedDependency, "a required dependency did not complete", time.Time{}))
				delete(pending, taskID)
				continue
			}
			if !dependencyWaiting {
				ready = append(ready, task)
			}
		}
		for _, taskResult := range resolved {
			done[taskResult.TaskID] = taskResult
			if progress != nil {
				progress(taskResult)
			}
		}
		if len(ready) == 0 {
			if len(pending) == 0 {
				break
			}
			if len(resolved) > 0 {
				continue
			}
			for _, taskID := range order {
				task, exists := pending[taskID]
				if !exists {
					continue
				}
				blocked := taskResult(task, report.ExecutionBlockedDependency, "task dependency cycle or missing dependency", time.Time{})
				done[taskID] = blocked
				delete(pending, taskID)
				if progress != nil {
					progress(blocked)
				}
			}
			continue
		}

		runWave(ctx, ready, adapters, limits, rateGate, moduleRateGates, func(taskResult TaskResult) {
			done[taskResult.TaskID] = taskResult
			delete(pending, taskResult.TaskID)
			if progress != nil {
				progress(taskResult)
			}
		})
	}
	for _, task := range plan.Tasks {
		if taskResult, ok := done[task.ID]; ok {
			result.Tasks = append(result.Tasks, taskResult)
			continue
		}
		result.Tasks = append(result.Tasks, taskResult(task, report.ExecutionFailedStart, "scheduler could not resolve task state", time.Time{}))
	}
	return result
}

func invalidPlanResult(plan Plan, limits SchedulerLimits, progress func(TaskResult)) ScanResult {
	result := ScanResult{Plan: plan, Limits: limits, Tasks: make([]TaskResult, 0, len(plan.Tasks))}
	for _, task := range plan.Tasks {
		failed := taskResult(task, report.ExecutionFailedStart, "plan task IDs must be non-empty and unique", time.Time{})
		result.Tasks = append(result.Tasks, failed)
		if progress != nil {
			progress(failed)
		}
	}
	return result
}

func clampSchedulerLimits(plan Plan, requested SchedulerLimits) SchedulerLimits {
	concurrency := plan.MaxConcurrency
	if concurrency < 1 {
		concurrency = 1
	}
	if requested.Concurrency > 0 && requested.Concurrency < concurrency {
		concurrency = requested.Concurrency
	}
	rate := plan.MaxRate
	if rate < 1 {
		rate = 1
	}
	if requested.Rate > 0 && requested.Rate < rate {
		rate = requested.Rate
	}
	return SchedulerLimits{Concurrency: concurrency, Rate: rate, POSTAttemptRecorder: requested.POSTAttemptRecorder}
}

func runWave(ctx context.Context, tasks []Task, adapters map[string]Adapter, limits SchedulerLimits, rateGate *rateGate, moduleRateGates map[string]*rateGate, onResult func(TaskResult)) {
	workers := limits.Concurrency
	if workers < 1 {
		workers = 1
	}
	if workers > len(tasks) {
		workers = len(tasks)
	}
	jobs := make(chan Task, len(tasks))
	results := make(chan TaskResult, len(tasks))
	for _, task := range tasks {
		jobs <- task
	}
	close(jobs)
	var group sync.WaitGroup
	for index := 0; index < workers; index++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for task := range jobs {
				task.Concurrency = capTaskLimit(task.Concurrency, limits.Concurrency)
				task.Rate = capTaskLimit(task.Rate, limits.Rate)
				results <- runTask(ctx, task, adapters[task.ModuleID], rateGate, moduleRateGates[task.ModuleID], limits.POSTAttemptRecorder)
			}
		}()
	}
	for index := 0; index < len(tasks); index++ {
		result := <-results
		if onResult != nil {
			onResult(result)
		}
	}
	group.Wait()
}

func capTaskLimit(taskLimit, schedulerLimit int) int {
	if schedulerLimit < 1 {
		schedulerLimit = 1
	}
	if taskLimit < 1 || taskLimit > schedulerLimit {
		return schedulerLimit
	}
	return taskLimit
}

func runTask(parent context.Context, task Task, adapter Adapter, rateGate, moduleRateGate *rateGate, postAttemptRecorder requestgate.POSTMarkerAttemptRecorder) (result TaskResult) {
	startedAt := time.Now()
	started := startedAt.UTC()
	result = taskResult(task, report.ExecutionFailedStart, "adapter did not return a task result", started)
	timeout := task.Timeout
	if timeout <= 0 {
		failed := taskResult(task, report.ExecutionFailedStart, "task requires a positive configured execution budget", started)
		failed.Failure = report.NewExecutionFailure(report.ErrorInvalidConfiguration, task.ModuleID, failed.Reason, false, nil)
		return failed
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	scopeDeadline, hasScopeDeadline := task.AuthorizedScope.ExecutionDeadline(startedAt)
	scopeDeadlineActive := hasScopeDeadline && scopeDeadline.Before(startedAt.Add(timeout))
	if scopeDeadlineActive {
		cancel()
		ctx, cancel = context.WithDeadline(parent, scopeDeadline)
	}
	defer cancel()
	if requiresRateGate(task.Action) {
		if err := (schedulerRateGates{scan: rateGate, module: moduleRateGate}).Wait(ctx); err != nil {
			if parent.Err() != nil {
				return taskResult(task, report.ExecutionCancelled, "execution cancelled while waiting for rate limit", started)
			}
			if scopeDeadlineActive && !time.Now().Before(scopeDeadline) {
				return taskResult(task, report.ExecutionDeniedScope, "authorization scope ended before the task started", started)
			}
			return taskResult(task, report.ExecutionFailedTimeout, "task timed out while waiting for rate limit", started)
		}
	}
	if err := ctx.Err(); err != nil {
		if parent.Err() != nil {
			return taskResult(task, report.ExecutionCancelled, "execution cancelled before adapter start", started)
		}
		if scopeDeadlineActive && !time.Now().Before(scopeDeadline) {
			return taskResult(task, report.ExecutionDeniedScope, "authorization scope ended before the task started", started)
		}
		return taskResult(task, report.ExecutionFailedTimeout, "task exceeded its timeout before adapter start", started)
	}
	if adapter == nil {
		return taskResult(task, report.ExecutionFailedStart, "no adapter is registered for the selected module", started)
	}
	defer func() {
		if recover() != nil {
			result = taskResult(task, report.ExecutionFailedStart, "module adapter panicked", started)
			result.Failure = report.NewExecutionFailure(report.ErrorInternal, task.ModuleID, "module adapter failed unexpectedly", false, nil)
		}
	}()
	ctx = requestgate.With(ctx, schedulerRateGates{scan: rateGate, module: moduleRateGate})
	ctx = requestgate.WithPOSTMarkerAttemptRecorder(ctx, postAttemptRecorder)
	moduleResult := adapter.Run(ctx, task)
	if parent.Err() != nil {
		reason := moduleResult.Reason
		if reason == "" {
			reason = "execution cancelled"
		}
		return taskResultFromModule(task, moduleResult, report.ExecutionCancelled, reason, started)
	}
	if ctx.Err() == context.DeadlineExceeded {
		if scopeDeadlineActive && !time.Now().Before(scopeDeadline) {
			reason := moduleResult.Reason
			if reason == "" {
				reason = "authorization scope ended during the task"
			}
			return taskResultFromModule(task, moduleResult, report.ExecutionDeniedScope, reason, started)
		}
		reason := moduleResult.Reason
		if reason == "" {
			reason = "task exceeded its configured timeout"
		}
		return taskResultFromModule(task, moduleResult, report.ExecutionFailedTimeout, reason, started)
	}
	if !validTaskStatus(moduleResult.Status) {
		return taskResult(task, report.ExecutionFailedStart, "module adapter returned an unsupported status", started)
	}
	result = taskResultFromModule(task, moduleResult, moduleResult.Status, moduleResult.Reason, started)
	if result.Status != report.ExecutionCompleted && result.Reason == "" {
		result.Reason = "module adapter reported " + string(result.Status)
	}
	return result
}

func taskResultFromModule(task Task, moduleResult ModuleResult, status report.ExecutionStatus, reason string, started time.Time) TaskResult {
	moduleResult = applyConfidencePolicy(task.ModuleID, moduleResult)
	result := taskResult(task, status, reason, started)
	result.ParsingDuration = moduleResult.ParsingDuration
	result.NormalizationDuration = moduleResult.NormalizationDuration
	result.Assets = moduleResult.Assets
	result.ToolSnapshots = moduleResult.ToolSnapshots
	result.Findings = moduleResult.Findings
	result.Evidence = moduleResult.Evidence
	result.Relations = moduleResult.Relations
	result.ProcessExecutions = moduleResult.ProcessExecutions
	if moduleResult.Failure != nil {
		result.Failure = report.NewExecutionFailure(
			moduleResult.Failure.Code,
			moduleResult.Failure.Component,
			moduleResult.Failure.Message,
			moduleResult.Failure.Retryable,
			moduleResult.Failure.Cause,
		)
	}
	if len(moduleResult.Checks) > 0 {
		result.Checks = moduleResult.Checks
	}
	return result
}

func buildModuleRateGates(tasks []Task, scanRate int) map[string]*rateGate {
	rates := make(map[string]int)
	for _, task := range tasks {
		if !requiresRateGate(task.Action) {
			continue
		}
		rate := task.Rate
		if rate < 1 || rate > scanRate {
			rate = scanRate
		}
		if current, exists := rates[task.ModuleID]; !exists || rate < current {
			rates[task.ModuleID] = rate
		}
	}
	gates := make(map[string]*rateGate)
	for moduleID, rate := range rates {
		if rate < scanRate {
			gates[moduleID] = newRateGate(rate)
		}
	}
	return gates
}

func initialTaskResult(task Task) TaskResult {
	reason := task.InitialReason
	if reason == "" {
		reason = "task was blocked before execution"
	}
	return taskResult(task, task.InitialStatus, reason, time.Time{})
}

func taskResult(task Task, status report.ExecutionStatus, reason string, started time.Time) TaskResult {
	result := TaskResult{
		TaskID: task.ID, ModuleID: task.ModuleID, ModuleVersion: task.ModuleVersion, Target: task.Target.Host, Port: task.Port,
		Status: status, Reason: reason,
		Failure: report.ExecutionFailureForStatus(status, task.ModuleID, reason, nil),
	}
	if !started.IsZero() {
		result.StartedAt = started
		result.CompletedAt = time.Now().UTC()
		result.DurationMS = result.CompletedAt.Sub(started).Milliseconds()
	}
	result.Checks = finalizeTaskChecks(task, status, reason, result.StartedAt, result.CompletedAt)
	return result
}

func finalizeTaskChecks(task Task, status report.ExecutionStatus, reason string, startedAt, finishedAt time.Time) []report.CheckResult {
	checks := task.Checks
	if len(checks) == 0 {
		checks = plannedTaskChecks(task)
	} else {
		checks = append([]report.CheckResult(nil), checks...)
	}
	var started, finished *time.Time
	if !startedAt.IsZero() {
		value := startedAt.UTC()
		started = &value
	}
	if !finishedAt.IsZero() {
		value := finishedAt.UTC()
		finished = &value
	}
	for index := range checks {
		check := &checks[index]
		check.ModuleID = task.ModuleID
		if task.Timeout > 0 {
			check.ConfiguredBudgetMS = task.Timeout.Milliseconds()
		}
		check.StartedAt, check.FinishedAt = started, finished
		check.EvidenceIDs = nil
		check.ErrorCode, check.ErrorMessage, check.SkipReason = "", "", ""
		switch status {
		case report.ExecutionPending:
			check.Status = report.CheckPending
		case report.ExecutionCompleted:
			check.Status = report.CheckCompleted
		case report.ExecutionFailedTimeout:
			check.Status, check.ErrorCode = report.CheckTimedOut, "deadline_exceeded"
		case report.ExecutionCancelled:
			check.Status, check.ErrorCode = report.CheckCancelled, "cancelled"
		case report.ExecutionDeniedScope, report.ExecutionSkippedConfiguration, report.ExecutionSkippedMissingTool,
			report.ExecutionSkippedUnverifiedTool, report.ExecutionBlockedDependency:
			check.Status, check.SkipReason = report.CheckSkipped, reason
			if check.SkipReason == "" {
				check.SkipReason = "execution prerequisite was unavailable"
			}
		default:
			check.Status, check.ErrorCode = report.CheckFailed, taskCheckErrorCode(status)
			check.ErrorMessage = reason
		}
	}
	return checks
}

// EnsureTaskChecks upgrades a legacy or externally restored task result with
// the check definition and terminal outcome carried by its current plan.
func EnsureTaskChecks(task Task, result TaskResult) TaskResult {
	if len(result.Checks) != 0 {
		return result
	}
	task.ModuleID = result.ModuleID
	result.Checks = finalizeTaskChecks(task, result.Status, result.Reason, result.StartedAt, result.CompletedAt)
	return result
}

func taskCheckErrorCode(status report.ExecutionStatus) string {
	switch status {
	case report.ExecutionFailedStart:
		return "start_failed"
	case report.ExecutionFailedParse:
		return "output_invalid"
	case report.ExecutionFailedOutputLimit:
		return "output_limit"
	case report.ExecutionFailedExit:
		return "exit_failed"
	case report.ExecutionPartial:
		return "partial_execution"
	default:
		return "execution_failed"
	}
}

func validTaskStatus(status report.ExecutionStatus) bool {
	switch status {
	case report.ExecutionCompleted, report.ExecutionPartial, report.ExecutionSkippedConfiguration, report.ExecutionSkippedMissingTool, report.ExecutionSkippedUnverifiedTool,
		report.ExecutionDeniedScope, report.ExecutionFailedStart, report.ExecutionFailedTimeout,
		report.ExecutionFailedExit, report.ExecutionFailedOutputLimit, report.ExecutionFailedParse,
		report.ExecutionCancelled, report.ExecutionBlockedDependency:
		return true
	default:
		return false
	}
}

func requiresRateGate(action scope.Action) bool {
	return action == scope.ActionPassive || action == scope.ActionActive || action == scope.ActionAuthenticated
}

type rateGate struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

func newRateGate(rate int) *rateGate {
	if rate < 1 {
		rate = 1
	}
	return &rateGate{interval: time.Second / time.Duration(rate)}
}

func (gate *rateGate) Wait(ctx context.Context) error {
	gate.mu.Lock()
	now := time.Now()
	wait := time.Duration(0)
	if gate.next.After(now) {
		wait = gate.next.Sub(now)
		gate.next = gate.next.Add(gate.interval)
	} else {
		gate.next = now.Add(gate.interval)
	}
	gate.mu.Unlock()
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (result TaskResult) Error() error {
	if result.Status == report.ExecutionCompleted {
		return nil
	}
	if result.Reason == "" {
		return fmt.Errorf("task %s ended with status %s", result.TaskID, result.Status)
	}
	return fmt.Errorf("task %s: %s", result.TaskID, result.Reason)
}
