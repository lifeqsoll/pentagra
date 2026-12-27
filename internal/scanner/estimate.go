package scanner

import "time"

// EstimateConfidence describes how much of a plan's work can be bounded from
// its persisted shape. It never means that a target's behavior or findings are
// predictable.
type EstimateConfidence string

const (
	EstimateConfidenceExactEmpty EstimateConfidence = "exact_empty"
	EstimateConfidenceBounded    EstimateConfidence = "bounded"
	EstimateConfidenceIncomplete EstimateConfidence = "incomplete"
)

// PlanWorkEstimate reports scheduler-level facts and timeout budgets that can
// be derived from a Plan. Adapter request counts and response-dependent work
// are intentionally not guessed.
type PlanWorkEstimate struct {
	PlannedTasks                   int                `json:"planned_tasks"`
	RunnableTasks                  int                `json:"runnable_tasks"`
	PreResolvedTasks               int                `json:"pre_resolved_tasks"`
	UnbudgetedTasks                int                `json:"unbudgeted_tasks"`
	EffectiveConcurrency           int                `json:"effective_concurrency"`
	EffectiveRatePerSecond         int                `json:"effective_rate_per_second"`
	PotentialRateLimitedTaskStarts int                `json:"potential_rate_limited_task_starts"`
	MinimumGlobalStartRatePacing   time.Duration      `json:"minimum_global_start_rate_pacing_ns"`
	TaskTimeoutEnvelope            time.Duration      `json:"task_timeout_envelope_ns"`
	DynamicTasksUnknown            bool               `json:"dynamic_tasks_unknown"`
	AdapterRequestVolumeUnknown    bool               `json:"adapter_request_volume_unknown"`
	ModuleRateCapsMayExtendSpan    bool               `json:"module_rate_caps_may_extend_span"`
	Confidence                     EstimateConfidence `json:"confidence"`
	Caveats                        []string           `json:"caveats,omitempty"`
}

// EstimatePlanWork reports scheduler and configured-time bounds for the plan's
// current tasks. The optional requested limits are clamped exactly as they are
// by Scheduler.Run. For blackbox-full, adaptive work discovered after this
// planning point is reported as unknown.
func EstimatePlanWork(plan Plan, requested SchedulerLimits) PlanWorkEstimate {
	limits := clampSchedulerLimits(plan, requested)
	estimate := PlanWorkEstimate{
		PlannedTasks:           len(plan.Tasks),
		EffectiveConcurrency:   limits.Concurrency,
		EffectiveRatePerSecond: limits.Rate,
		Confidence:             EstimateConfidenceBounded,
	}
	moduleTaskCounts := make(map[string]int)
	moduleRates := make(map[string]int)
	if len(plan.Tasks) == 0 {
		estimate.Confidence = EstimateConfidenceExactEmpty
		return estimate
	}

	for _, task := range plan.Tasks {
		if requiresRateGate(task.Action) {
			moduleRate := task.Rate
			if moduleRate < 1 || moduleRate > limits.Rate {
				moduleRate = limits.Rate
			}
			if current, ok := moduleRates[task.ModuleID]; !ok || moduleRate < current {
				moduleRates[task.ModuleID] = moduleRate
			}
		}
		if task.InitialStatus != "" {
			estimate.PreResolvedTasks++
			continue
		}
		estimate.RunnableTasks++
		if requiresRateGate(task.Action) {
			estimate.PotentialRateLimitedTaskStarts++
			moduleTaskCounts[task.ModuleID]++
		}
		if task.Timeout <= 0 {
			estimate.UnbudgetedTasks++
			continue
		}
		estimate.TaskTimeoutEnvelope = saturatingDurationAdd(estimate.TaskTimeoutEnvelope, task.Timeout)
	}

	if estimate.PotentialRateLimitedTaskStarts > 1 && limits.Rate > 0 {
		interval := time.Second / time.Duration(limits.Rate)
		if interval > 0 {
			steps := time.Duration(estimate.PotentialRateLimitedTaskStarts - 1)
			if steps > 0 && interval > time.Duration(1<<63-1)/steps {
				estimate.MinimumGlobalStartRatePacing = time.Duration(1<<63 - 1)
			} else {
				estimate.MinimumGlobalStartRatePacing = interval * steps
			}
		}
	}
	for moduleID, count := range moduleTaskCounts {
		if count > 1 && moduleRates[moduleID] < limits.Rate {
			estimate.ModuleRateCapsMayExtendSpan = true
			break
		}
	}

	estimate.AdapterRequestVolumeUnknown = estimate.PotentialRateLimitedTaskStarts > 0
	estimate.DynamicTasksUnknown = plan.ProfileID == "blackbox-full"
	if estimate.AdapterRequestVolumeUnknown {
		estimate.Caveats = append(estimate.Caveats, "Adapter-internal request counts and response-dependent work are not encoded in the plan.")
		estimate.Caveats = append(estimate.Caveats, "Per-module rate caps, dependencies, adapter duration, and request-level rate waits can extend the minimum global task-start pacing span.")
		estimate.Confidence = EstimateConfidenceIncomplete
	}
	if estimate.DynamicTasksUnknown {
		estimate.Caveats = append(estimate.Caveats, "blackbox-full may add route and parameter tasks after discovery; this estimate covers only the current plan.")
	}
	if estimate.UnbudgetedTasks > 0 {
		estimate.Caveats = append(estimate.Caveats, "Some runnable tasks have no positive timeout budget and are excluded from the timeout envelope.")
		estimate.Confidence = EstimateConfidenceIncomplete
	}
	if estimate.DynamicTasksUnknown {
		estimate.Confidence = EstimateConfidenceIncomplete
	}
	if estimate.PotentialRateLimitedTaskStarts > 0 {
		estimate.Caveats = append(estimate.Caveats, "The minimum global pacing span covers only task starts and assumes every potential rate-limited task reaches its start gate; adapters may consume additional shared-rate slots.")
	}
	if estimate.ModuleRateCapsMayExtendSpan {
		estimate.Caveats = append(estimate.Caveats, "Per-module rate caps can extend actual task start pacing beyond the global-rate minimum.")
	}
	if estimate.TaskTimeoutEnvelope > 0 {
		estimate.Caveats = append(estimate.Caveats, "The task-timeout envelope is the sum of configured per-task budgets, not a predicted wall-clock duration; it assumes adapters honor their task contexts.")
	}
	return estimate
}

func saturatingDurationAdd(total, value time.Duration) time.Duration {
	if value <= 0 {
		return total
	}
	maxDuration := time.Duration(1<<63 - 1)
	if total > maxDuration-value {
		return maxDuration
	}
	return total + value
}
