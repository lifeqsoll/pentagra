package scanner

import (
	"testing"
	"time"

	"penta/internal/scope"
)

func TestEstimatePlanWorkReportsOnlyKnownSchedulerBounds(t *testing.T) {
	plan := Plan{
		ProfileID:      "web-application",
		MaxRate:        4,
		MaxConcurrency: 3,
		Tasks: []Task{
			{ID: "web-a", Action: scope.ActionActive, Timeout: 5 * time.Second},
			{ID: "web-b", Action: scope.ActionAuthenticated, Timeout: 2 * time.Second},
			{ID: "local", Action: scope.ActionConfigRead, Timeout: 8 * time.Second},
			{ID: "denied", Action: scope.ActionActive, InitialStatus: "denied_scope", Timeout: 10 * time.Second},
		},
	}

	got := EstimatePlanWork(plan, SchedulerLimits{})
	if got.PlannedTasks != 4 || got.RunnableTasks != 3 || got.PreResolvedTasks != 1 {
		t.Fatalf("task counts = %#v", got)
	}
	if got.EffectiveConcurrency != 3 || got.EffectiveRatePerSecond != 4 {
		t.Fatalf("effective scheduler limits = %#v", got)
	}
	if got.PotentialRateLimitedTaskStarts != 2 || got.MinimumGlobalStartRatePacing != 250*time.Millisecond {
		t.Fatalf("rate gate bound = %#v, want two starts over 250ms at 4/s", got)
	}
	if got.TaskTimeoutEnvelope != 15*time.Second || got.UnbudgetedTasks != 0 {
		t.Fatalf("timeout envelope = %#v, want 15s with all runnable tasks budgeted", got)
	}
	if !got.AdapterRequestVolumeUnknown || got.DynamicTasksUnknown {
		t.Fatalf("unexpected uncertainty flags = %#v", got)
	}
	if got.Confidence != EstimateConfidenceIncomplete {
		t.Fatalf("confidence = %q, want incomplete while adapter request volume is unknown", got.Confidence)
	}
}

func TestEstimatePlanWorkLabelsGlobalPacingAndModuleRateCaps(t *testing.T) {
	plan := Plan{
		ProfileID:      "web-application",
		MaxRate:        4,
		MaxConcurrency: 3,
		Tasks: []Task{
			{ID: "one", ModuleID: "slow-module", Action: scope.ActionActive, Rate: 1, Timeout: time.Second},
			{ID: "two", ModuleID: "slow-module", Action: scope.ActionActive, Rate: 1, Timeout: time.Second},
			{ID: "three", ModuleID: "slow-module", Action: scope.ActionActive, Rate: 1, Timeout: time.Second},
		},
	}

	got := EstimatePlanWork(plan, SchedulerLimits{})
	if got.MinimumGlobalStartRatePacing != 500*time.Millisecond {
		t.Fatalf("minimum global start-rate pacing span = %s, want 500ms at 4/s", got.MinimumGlobalStartRatePacing)
	}
	if !got.ModuleRateCapsMayExtendSpan || !containsEstimateCaveat(got.Caveats, "Per-module rate caps can extend actual task start pacing beyond the global-rate minimum.") {
		t.Fatalf("estimate did not report the slower per-module cap: %#v", got)
	}
}

func TestEstimatePlanWorkIncludesPreResolvedModuleRateCaps(t *testing.T) {
	plan := Plan{
		MaxRate: 4,
		Tasks: []Task{
			{ID: "one", ModuleID: "shared-module", Action: scope.ActionActive, Rate: 4, Timeout: time.Second},
			{ID: "two", ModuleID: "shared-module", Action: scope.ActionActive, Rate: 4, Timeout: time.Second},
			{ID: "denied-cap", ModuleID: "shared-module", Action: scope.ActionActive, Rate: 1, InitialStatus: "denied_scope"},
		},
	}

	got := EstimatePlanWork(plan, SchedulerLimits{})
	if got.RunnableTasks != 2 || got.PotentialRateLimitedTaskStarts != 2 {
		t.Fatalf("pre-resolved task was counted as runnable: %#v", got)
	}
	if !got.ModuleRateCapsMayExtendSpan {
		t.Fatalf("pre-resolved module task cap was not reflected in pacing caveat: %#v", got)
	}
}

func TestEstimatePlanWorkMarksDynamicBlackboxWorkAndMissingBudgets(t *testing.T) {
	plan := Plan{
		ProfileID:      "blackbox-full",
		MaxRate:        0,
		MaxConcurrency: 0,
		Tasks: []Task{
			{ID: "http", Action: scope.ActionActive, Timeout: 20 * time.Second},
			{ID: "route", Action: scope.ActionActive},
		},
	}

	got := EstimatePlanWork(plan, SchedulerLimits{})
	if got.EffectiveConcurrency != 1 || got.EffectiveRatePerSecond != 1 {
		t.Fatalf("zero scheduler limits should match scheduler fallback: %#v", got)
	}
	if got.RunnableTasks != 2 || got.UnbudgetedTasks != 1 || got.TaskTimeoutEnvelope != 20*time.Second {
		t.Fatalf("task budget summary = %#v", got)
	}
	if !got.DynamicTasksUnknown || !got.AdapterRequestVolumeUnknown {
		t.Fatalf("dynamic and adapter work should be marked unknown: %#v", got)
	}
	if got.Confidence != EstimateConfidenceIncomplete {
		t.Fatalf("confidence = %q, want incomplete", got.Confidence)
	}
	if len(got.Caveats) < 2 {
		t.Fatalf("expected caveats for unknown dynamic and adapter work: %#v", got.Caveats)
	}
}

func TestEstimatePlanWorkDoesNotInventRateSlotsForLocalOrPreResolvedTasks(t *testing.T) {
	got := EstimatePlanWork(Plan{Tasks: []Task{
		{ID: "local", Action: scope.ActionConfigRead, Timeout: time.Second},
		{ID: "already-denied", Action: scope.ActionActive, InitialStatus: "denied_scope", Timeout: time.Second},
	}}, SchedulerLimits{})
	if got.PotentialRateLimitedTaskStarts != 0 || got.MinimumGlobalStartRatePacing != 0 {
		t.Fatalf("non-network or pre-resolved tasks consumed estimated rate slots: %#v", got)
	}
	if got.AdapterRequestVolumeUnknown {
		t.Fatalf("local config-read task marked network request volume unknown: %#v", got)
	}
	if got.RunnableTasks != 1 || got.PreResolvedTasks != 1 {
		t.Fatalf("task counts = %#v", got)
	}
}

func TestEstimatePlanWorkHandlesEmptyPlan(t *testing.T) {
	got := EstimatePlanWork(Plan{}, SchedulerLimits{})
	if got.PlannedTasks != 0 || got.RunnableTasks != 0 || got.PreResolvedTasks != 0 || got.TaskTimeoutEnvelope != 0 {
		t.Fatalf("empty plan estimate = %#v", got)
	}
	if got.DynamicTasksUnknown || got.AdapterRequestVolumeUnknown || got.Confidence != EstimateConfidenceExactEmpty {
		t.Fatalf("empty plan uncertainty = %#v", got)
	}
}

func TestEstimatePlanWorkUsesRequestedSchedulerCapsAndSaturatesTimeout(t *testing.T) {
	plan := Plan{
		MaxRate:        8,
		MaxConcurrency: 4,
		Tasks: []Task{
			{ID: "a", Action: scope.ActionActive, Timeout: time.Duration(1<<63 - 1)},
			{ID: "b", Action: scope.ActionActive, Timeout: time.Second},
			{ID: "c", Action: scope.ActionActive, Timeout: time.Second},
		},
	}
	got := EstimatePlanWork(plan, SchedulerLimits{Rate: 2, Concurrency: 1})
	if got.EffectiveConcurrency != 1 || got.EffectiveRatePerSecond != 2 {
		t.Fatalf("requested scheduler caps were ignored: %#v", got)
	}
	if got.MinimumGlobalStartRatePacing != time.Second {
		t.Fatalf("global rate pacing span = %s, want one second at 2/s for three starts", got.MinimumGlobalStartRatePacing)
	}
	if got.TaskTimeoutEnvelope != time.Duration(1<<63-1) {
		t.Fatalf("timeout sum did not saturate: %s", got.TaskTimeoutEnvelope)
	}
}

func containsEstimateCaveat(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
