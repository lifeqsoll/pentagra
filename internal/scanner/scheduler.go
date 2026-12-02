package scanner

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"penta/internal/report"
	"penta/internal/scope"
)

type Scheduler struct{}

type schedulerRateGateKey struct{}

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
	gates, ok := ctx.Value(schedulerRateGateKey{}).(schedulerRateGates)
	if !ok || gates.scan == nil && gates.module == nil {
		return false, nil
	}
	return true, gates.Wait(ctx)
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

		waveResults := runWave(ctx, ready, adapters, limits, rateGate, moduleRateGates)
		for _, taskResult := range waveResults {
			done[taskResult.TaskID] = taskResult
			delete(pending, taskResult.TaskID)
			if progress != nil {
				progress(taskResult)
			}
		}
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
	return SchedulerLimits{Concurrency: concurrency, Rate: rate}
}

func runWave(ctx context.Context, tasks []Task, adapters map[string]Adapter, limits SchedulerLimits, rateGate *rateGate, moduleRateGates map[string]*rateGate) []TaskResult {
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
				results <- runTask(ctx, task, adapters[task.ModuleID], rateGate, moduleRateGates[task.ModuleID])
			}
		}()
	}
	out := make([]TaskResult, 0, len(tasks))
	for index := 0; index < len(tasks); index++ {
		out = append(out, <-results)
	}
	group.Wait()
	sort.SliceStable(out, func(i, j int) bool { return out[i].TaskID < out[j].TaskID })
	return out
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

func runTask(parent context.Context, task Task, adapter Adapter, rateGate, moduleRateGate *rateGate) (result TaskResult) {
	startedAt := time.Now()
	started := startedAt.UTC()
	result = taskResult(task, report.ExecutionFailedStart, "adapter did not return a task result", started)
	timeout := task.Timeout
	if timeout <= 0 {
		timeout = defaultProcessTimeout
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
		}
	}()
	ctx = context.WithValue(ctx, schedulerRateGateKey{}, schedulerRateGates{scan: rateGate, module: moduleRateGate})
	moduleResult := adapter.Run(ctx, task)
	if parent.Err() != nil {
		return taskResult(task, report.ExecutionCancelled, "execution cancelled", started)
	}
	if ctx.Err() == context.DeadlineExceeded {
		if scopeDeadlineActive && !time.Now().Before(scopeDeadline) {
			return taskResult(task, report.ExecutionDeniedScope, "authorization scope ended during the task", started)
		}
		return taskResult(task, report.ExecutionFailedTimeout, "task exceeded its configured timeout", started)
	}
	if !validTaskStatus(moduleResult.Status) {
		return taskResult(task, report.ExecutionFailedStart, "module adapter returned an unsupported status", started)
	}
	result = taskResult(task, moduleResult.Status, moduleResult.Reason, started)
	result.Assets = moduleResult.Assets
	result.Findings = moduleResult.Findings
	result.Evidence = moduleResult.Evidence
	result.Relations = moduleResult.Relations
	if result.Status != report.ExecutionCompleted && result.Reason == "" {
		result.Reason = "module adapter reported " + string(result.Status)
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
		TaskID: task.ID, ModuleID: task.ModuleID, Target: task.Target.Host, Port: task.Port,
		Status: status, Reason: reason,
	}
	if !started.IsZero() {
		result.StartedAt = started
		result.CompletedAt = time.Now().UTC()
		result.DurationMS = result.CompletedAt.Sub(started).Milliseconds()
	}
	return result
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
