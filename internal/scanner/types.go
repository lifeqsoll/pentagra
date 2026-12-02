package scanner

import (
	"context"
	"time"

	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/target"
)

type Plan struct {
	ProfileID       string          `json:"profile_id"`
	Preset          string          `json:"preset"`
	Targets         []target.Target `json:"targets"`
	Tasks           []Task          `json:"tasks"`
	TotalHosts      int             `json:"total_hosts"`
	MaxRate         int             `json:"max_rate"`
	MaxConcurrency  int             `json:"max_concurrency"`
	IncludeModules  []string        `json:"include_modules,omitempty"`
	ExcludeModules  []string        `json:"exclude_modules,omitempty"`
	Ports           []int           `json:"ports,omitempty"`
	ScopeExclusions []string        `json:"scope_exclusions,omitempty"`
}

type Task struct {
	ID                   string                 `json:"id"`
	ModuleID             string                 `json:"module_id"`
	ProfileID            string                 `json:"profile_id"`
	Target               target.Target          `json:"target"`
	Port                 int                    `json:"port,omitempty"`
	Action               scope.Action           `json:"action"`
	Method               string                 `json:"method"`
	Category             string                 `json:"category"`
	Rate                 int                    `json:"rate"`
	Concurrency          int                    `json:"concurrency"`
	HostsRequested       int                    `json:"hosts_requested"`
	MaxDiscoveredHosts   int                    `json:"max_discovered_hosts,omitempty"`
	MaxResolvedAddresses int                    `json:"max_resolved_addresses,omitempty"`
	DKIMSelectors        []string               `json:"dkim_selectors,omitempty"`
	AXFRZone             string                 `json:"axfr_zone,omitempty"`
	Preset               string                 `json:"preset"`
	Timeout              time.Duration          `json:"timeout"`
	Dependencies         []string               `json:"dependencies,omitempty"`
	InitialStatus        report.ExecutionStatus `json:"initial_status,omitempty"`
	InitialReason        string                 `json:"initial_reason,omitempty"`
	AuthorizedScope      scope.Scope            `json:"-"`
}

type SchedulerLimits struct {
	Concurrency int
	Rate        int
}

type Adapter interface {
	Run(context.Context, Task) ModuleResult
}

type ModuleResult struct {
	Status    report.ExecutionStatus `json:"status"`
	Reason    string                 `json:"reason,omitempty"`
	Assets    []report.Asset         `json:"assets,omitempty"`
	Findings  []report.Finding       `json:"findings,omitempty"`
	Evidence  []report.Evidence      `json:"evidence,omitempty"`
	Relations []report.Relation      `json:"relations,omitempty"`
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
	Assets      []report.Asset         `json:"assets,omitempty"`
	Findings    []report.Finding       `json:"findings,omitempty"`
	Evidence    []report.Evidence      `json:"evidence,omitempty"`
	Relations   []report.Relation      `json:"relations,omitempty"`
}

type ScanResult struct {
	Plan   Plan            `json:"plan"`
	Limits SchedulerLimits `json:"limits"`
	Tasks  []TaskResult    `json:"tasks"`
}
