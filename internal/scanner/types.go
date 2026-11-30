package scanner

import (
	"context"
	"time"

	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/target"
)

type Plan struct {
	ProfileID      string
	Preset         string
	Targets        []target.Target
	Tasks          []Task
	TotalHosts     int
	MaxRate        int
	MaxConcurrency int
}

type Task struct {
	ID             string
	ModuleID       string
	Target         target.Target
	Port           int
	Action         scope.Action
	Method         string
	Category       string
	Rate           int
	Concurrency    int
	HostsRequested int
	Preset         string
	Timeout        time.Duration
	Dependencies   []string
	InitialStatus  report.ExecutionStatus
	InitialReason  string
}

type SchedulerLimits struct {
	Concurrency int
	Rate        int
}

type Adapter interface {
	Run(context.Context, Task) TaskResult
}

type TaskResult struct {
	TaskID      string                 `json:"task_id"`
	ModuleID    string                 `json:"module_id"`
	Target      string                 `json:"target,omitempty"`
	Port        int                    `json:"port,omitempty"`
	Status      report.ExecutionStatus `json:"status"`
	Reason      string                 `json:"reason,omitempty"`
	StartedAt   time.Time              `json:"started_at,omitempty"`
	CompletedAt time.Time              `json:"completed_at,omitempty"`
	DurationMS  int64                  `json:"duration_ms,omitempty"`
}

type ScanResult struct {
	Plan   Plan            `json:"plan"`
	Limits SchedulerLimits `json:"limits"`
	Tasks  []TaskResult    `json:"tasks"`
}
