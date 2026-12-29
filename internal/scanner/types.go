package scanner

import (
	"context"
	"encoding/json"
	"time"

	"penta/internal/report"
	"penta/internal/requestgate"
	"penta/internal/scope"
	"penta/internal/target"
)

type Plan struct {
	ExecutionAttempt       int                       `json:"execution_attempt,omitempty"`
	PostConsentGranted     bool                      `json:"post_consent_granted,omitempty"`
	PostRouteApprovals     []string                  `json:"-"`
	Warnings               []string                  `json:"warnings,omitempty"`
	ProfileID              string                    `json:"profile_id"`
	EngagementName         string                    `json:"engagement_name,omitempty"`
	EngagementID           string                    `json:"engagement_id,omitempty"`
	AuthProfileID          string                    `json:"auth_profile_id,omitempty"`
	AuthProfileFingerprint string                    `json:"auth_profile_fingerprint,omitempty"`
	AuthActors             []AuthActor               `json:"auth_actors,omitempty"`
	AuthFunctionAccess     []AuthFunctionExpectation `json:"auth_function_access,omitempty"`
	ScopeReference         string                    `json:"scope_reference,omitempty"`
	ModuleVersions         map[string]string         `json:"module_versions,omitempty"`
	Preset                 string                    `json:"preset"`
	TaskTimeoutOverride    time.Duration             `json:"task_timeout_override,omitempty"`
	Targets                []target.Target           `json:"targets"`
	Tasks                  []Task                    `json:"tasks"`
	TotalHosts             int                       `json:"total_hosts"`
	MaxRate                int                       `json:"max_rate"`
	MaxConcurrency         int                       `json:"max_concurrency"`
	IncludeModules         []string                  `json:"include_modules,omitempty"`
	ExcludeModules         []string                  `json:"exclude_modules,omitempty"`
	Ports                  []int                     `json:"ports,omitempty"`
	ScopeExclusions        []string                  `json:"scope_exclusions,omitempty"`
	ScopeRestrictions      *report.ScopeRestrictions `json:"scope_restrictions,omitempty"`

	ScopeGrants *report.ScopeGrants        `json:"-"`
	ResumeScope *report.ScopeAuthorization `json:"-"`
}

type Task struct {
	ID                   string                 `json:"id"`
	ModuleID             string                 `json:"module_id"`
	ModuleVersion        string                 `json:"module_version,omitempty"`
	ProfileID            string                 `json:"profile_id"`
	Target               target.Target          `json:"target"`
	Port                 int                    `json:"port,omitempty"`
	Checks               []report.CheckResult   `json:"checks,omitempty"`
	Action               scope.Action           `json:"action"`
	Method               string                 `json:"method"`
	PostConsent          bool                   `json:"-"`
	Category             string                 `json:"category"`
	Rate                 int                    `json:"rate"`
	Concurrency          int                    `json:"concurrency"`
	HostsRequested       int                    `json:"hosts_requested"`
	MaxDiscoveredHosts   int                    `json:"max_discovered_hosts,omitempty"`
	MaxResolvedAddresses int                    `json:"max_resolved_addresses,omitempty"`
	DKIMSelectors        []string               `json:"dkim_selectors,omitempty"`
	WebProbeTargets      []WebProbeTarget       `json:"web_probe_targets,omitempty"`
	AuthProfileID        string                 `json:"auth_profile_id,omitempty"`
	AuthActorID          string                 `json:"auth_actor_id,omitempty"`
	AuthActorRole        string                 `json:"auth_actor_role,omitempty"`
	AuthActorType        string                 `json:"auth_actor_type,omitempty"`
	AuthObjectProbes     []AuthObjectProbe      `json:"auth_object_probes,omitempty"`
	AuthFunctionProbes   []AuthFunctionProbe    `json:"auth_function_probes,omitempty"`
	AXFRZone             string                 `json:"axfr_zone,omitempty"`
	Preset               string                 `json:"preset"`
	Timeout              time.Duration          `json:"timeout"`
	Dependencies         []string               `json:"dependencies,omitempty"`
	InitialStatus        report.ExecutionStatus `json:"initial_status,omitempty"`
	InitialReason        string                 `json:"initial_reason,omitempty"`
	AuthorizedScope      scope.Scope            `json:"-"`
}

// AuthActor stores only an auth-profile alias, role, and mechanism. Credential
// references and values never enter the persisted scan plan.
type AuthActor struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	Type string `json:"type"`
}

// AuthObjectProbe is a route pair for an in-memory owner/cross-actor GET
// comparison. It contains only route templates; discovered object IDs remain
// transient inside the adapter and are never stored in the scan plan.
type AuthObjectProbe struct {
	ObjectSet          string `json:"object_set"`
	CollectionPath     string `json:"collection_path"`
	ObjectPathTemplate string `json:"object_path_template"`
	PathParameter      string `json:"path_parameter"`
}

// AuthFunctionExpectation describes explicitly allowed and denied roles for
// an exact, read-only API function. It contains no credentials or object IDs.
type AuthFunctionExpectation struct {
	Path       string   `json:"path"`
	Method     string   `json:"method"`
	AllowRoles []string `json:"allow_roles"`
	DenyRoles  []string `json:"deny_roles"`
}

const (
	AuthFunctionRouteSourceOpenAPI     = "openapi"
	AuthFunctionRouteSourceSafeCrawler = "safe-crawler"
)

// AuthFunctionProbe binds a function expectation to actor-attributed route
// observations before a bounded, in-memory response comparison.
type AuthFunctionProbe struct {
	Path                  string `json:"path"`
	RouteEvidenceSource   string `json:"route_evidence_source"`
	AllowedActorID        string `json:"allowed_actor_id"`
	DeniedActorID         string `json:"denied_actor_id"`
	AllowedRole           string `json:"allowed_role"`
	DeniedRole            string `json:"denied_role"`
	AllowedObservedStatus int    `json:"allowed_observed_status"`
	DeniedObservedStatus  int    `json:"denied_observed_status"`
}

// WebProbeTarget describes a route/parameter discovered in an authorized web
// surface. It deliberately carries no observed query or form values. POST
// markers require both MarkerAllowed and the task's fresh PostConsent gate.
type WebProbeTarget struct {
	URL           string `json:"url"`
	Method        string `json:"method"`
	Parameter     string `json:"parameter"`
	ValueType     string `json:"value_type,omitempty"`
	CheckSQLi     bool   `json:"check_sqli,omitempty"`
	CheckXSS      bool   `json:"check_xss,omitempty"`
	MarkerAllowed bool   `json:"marker_allowed,omitempty"`
}

type SchedulerLimits struct {
	Concurrency         int
	Rate                int
	POSTAttemptRecorder requestgate.POSTMarkerAttemptRecorder
}

type Adapter interface {
	Run(context.Context, Task) ModuleResult
}

type ModuleResult struct {
	Status                report.ExecutionStatus    `json:"status"`
	Reason                string                    `json:"reason,omitempty"`
	Failure               *report.ExecutionFailure  `json:"failure,omitempty"`
	ParsingDuration       time.Duration             `json:"parsing_duration_ns,omitempty"`
	NormalizationDuration time.Duration             `json:"normalization_duration_ns,omitempty"`
	Checks                []report.CheckResult      `json:"checks,omitempty"`
	ToolSnapshots         []report.ToolSnapshot     `json:"tool_snapshots,omitempty"`
	Assets                []report.Asset            `json:"assets,omitempty"`
	Findings              []report.Finding          `json:"findings,omitempty"`
	Evidence              []report.Evidence         `json:"evidence,omitempty"`
	Relations             []report.Relation         `json:"relations,omitempty"`
	ProcessExecutions     []report.ProcessExecution `json:"process_executions,omitempty"`
}

func plannedTaskChecks(task Task) []report.CheckResult {
	budget := task.Timeout.Milliseconds()
	if budget < 0 {
		budget = 0
	}
	return []report.CheckResult{{
		ID: task.ModuleID + "-task", Name: task.ModuleID + " scheduled task", ModuleID: task.ModuleID,
		Required: true, ConfiguredBudgetMS: budget, Status: report.CheckPending,
	}}
}

type TaskResult struct {
	TaskID                string                    `json:"task_id"`
	ModuleID              string                    `json:"module_id"`
	ModuleVersion         string                    `json:"module_version,omitempty"`
	ToolSnapshots         []report.ToolSnapshot     `json:"tool_snapshots,omitempty"`
	Target                string                    `json:"target,omitempty"`
	Port                  int                       `json:"port,omitempty"`
	Status                report.ExecutionStatus    `json:"status"`
	Reason                string                    `json:"reason,omitempty"`
	Failure               *report.ExecutionFailure  `json:"failure,omitempty"`
	Checks                []report.CheckResult      `json:"checks,omitempty"`
	StartedAt             time.Time                 `json:"started_at,omitempty"`
	CompletedAt           time.Time                 `json:"completed_at,omitempty"`
	DurationMS            int64                     `json:"duration_ms,omitempty"`
	ParsingDuration       time.Duration             `json:"parsing_duration_ns,omitempty"`
	NormalizationDuration time.Duration             `json:"normalization_duration_ns,omitempty"`
	Assets                []report.Asset            `json:"assets,omitempty"`
	Findings              []report.Finding          `json:"findings,omitempty"`
	Evidence              []report.Evidence         `json:"evidence,omitempty"`
	Relations             []report.Relation         `json:"relations,omitempty"`
	ProcessExecutions     []report.ProcessExecution `json:"process_executions,omitempty"`
}

func (result TaskResult) MarshalJSON() ([]byte, error) {
	type resultAlias TaskResult
	var startedAt, completedAt *time.Time
	if !result.StartedAt.IsZero() {
		value := result.StartedAt.UTC()
		startedAt = &value
	}
	if !result.CompletedAt.IsZero() {
		value := result.CompletedAt.UTC()
		completedAt = &value
	}
	return json.Marshal(struct {
		resultAlias
		StartedAt   *time.Time `json:"started_at,omitempty"`
		CompletedAt *time.Time `json:"completed_at,omitempty"`
	}{resultAlias: resultAlias(result), StartedAt: startedAt, CompletedAt: completedAt})
}

type ScanResult struct {
	Plan   Plan            `json:"plan"`
	Limits SchedulerLimits `json:"limits"`
	Tasks  []TaskResult    `json:"tasks"`
}
