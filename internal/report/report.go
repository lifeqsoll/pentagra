package report

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"penta/internal/scope"
)

type Report struct {
	SchemaVersion      string                     `json:"schema_version"`
	ID                 string                     `json:"id,omitempty"`
	Title              string                     `json:"title,omitempty"`
	Summary            string                     `json:"summary,omitempty"`
	GeneratedAt        time.Time                  `json:"generated_at"`
	Scope              AuditScope                 `json:"scope"`
	Methodology        []string                   `json:"methodology,omitempty"`
	Assets             []Asset                    `json:"assets,omitempty"`
	Findings           []Finding                  `json:"findings,omitempty"`
	Evidence           []Evidence                 `json:"evidence,omitempty"`
	SensitiveEvidence  []SensitiveEvidenceSummary `json:"sensitive_evidence,omitempty"`
	Relations          []Relation                 `json:"relations,omitempty"`
	ModuleExecutions   []ModuleExecution          `json:"module_executions,omitempty"`
	ExecutionStatus    ExecutionStatus            `json:"execution_status,omitempty"`
	Continuation       *AuditContinuation         `json:"continuation,omitempty"`
	Coverage           *CoverageSummary           `json:"coverage,omitempty"`
	Limitations        []string                   `json:"limitations,omitempty"`
	Warnings           []string                   `json:"warnings,omitempty"`
	Recommendations    []string                   `json:"recommendations,omitempty"`
	RemediationRoadmap []RoadmapItem              `json:"remediation_roadmap,omitempty"`
	RetestResults      []RetestResult             `json:"retest_results,omitempty"`
	ToolVersions       map[string]string          `json:"tool_versions,omitempty"`
	Tools              []ToolSnapshot             `json:"tools,omitempty"`
	Reproducibility    Reproducibility            `json:"reproducibility,omitempty"`
	Appendix           []string                   `json:"appendix,omitempty"`
}

const ReportSchemaVersion = "3"

type ContinuationReason string

const (
	ContinuationRunBudgetExpired ContinuationReason = "run_budget_expired"
	ContinuationParentDeadline   ContinuationReason = "parent_deadline"
)

type AuditContinuation struct {
	Reason                      ContinuationReason `json:"reason"`
	RunBudget                   time.Duration      `json:"run_budget_ns,omitempty"`
	RemainingTasks              int                `json:"remaining_tasks"`
	TaskTimeoutSum              time.Duration      `json:"task_timeout_sum_ns"`
	TasksWithoutTimeout         int                `json:"tasks_without_timeout,omitempty"`
	AdapterRequestVolumeUnknown bool               `json:"adapter_request_volume_unknown,omitempty"`
	AdditionalWorkUnknown       bool               `json:"additional_work_unknown,omitempty"`
}

const (
	VersionDetectionDetected    = "detected"
	VersionDetectionUnknown     = "unknown"
	VersionDetectionFailed      = "failed"
	VersionDetectionConflicted  = "conflicted"
	ToolAvailabilityAvailable   = "available"
	ToolAvailabilityUnavailable = "unavailable"
	ToolAvailabilityUnknown     = "unknown"
	ToolUsageUsed               = "used"
	ToolUsageNotUsed            = "not_used"
)

type ToolSnapshot struct {
	ToolID                 string `json:"tool_id"`
	DisplayName            string `json:"display_name"`
	DetectedVersion        string `json:"detected_version"`
	VersionDetectionStatus string `json:"version_detection_status"`
	Availability           string `json:"availability"`
	DetectionError         string `json:"detection_error,omitempty"`
	UsageStatus            string `json:"usage_status"`
}

type Reproducibility struct {
	EngagementID         string            `json:"engagement_id,omitempty"`
	AttemptNumber        int               `json:"attempt_number,omitempty"`
	LatestAttemptNumber  int               `json:"latest_attempt_number,omitempty"`
	ScopeReference       string            `json:"scope_reference,omitempty"`
	ProfileReference     string            `json:"profile_reference,omitempty"`
	ModuleVersions       map[string]string `json:"module_versions,omitempty"`
	ConfigurationDigest  string            `json:"configuration_digest,omitempty"`
	ExecutionStartedAt   *time.Time        `json:"execution_started_at,omitempty"`
	ExecutionCompletedAt *time.Time        `json:"execution_completed_at,omitempty"`
}

type AuditScope struct {
	Engagement   string              `json:"engagement,omitempty"`
	Targets      []string            `json:"targets,omitempty"`
	Exclusions   []string            `json:"exclusions,omitempty"`
	Restrictions *ScopeRestrictions  `json:"restrictions,omitempty"`
	Grants       *ScopeGrants        `json:"grants,omitempty"`
	ResumeScope  *ScopeAuthorization `json:"resume_scope,omitempty"`
}

// ScopeGrants records the declarations in a scope document separately from
// the targets selected by the operator.
type ScopeGrants struct {
	DeclaredAuthorized bool     `json:"declared_authorized"`
	ExactDomains       []string `json:"exact_domains,omitempty"`
	WildcardDomains    []string `json:"wildcard_domains,omitempty"`
	IPs                []string `json:"ips,omitempty"`
	CIDRs              []string `json:"cidrs,omitempty"`
	ExpiresAt          string   `json:"expires_at,omitempty"`
}

type ScopeAuthorization struct {
	Grants       *ScopeGrants       `json:"grants,omitempty"`
	Exclusions   []string           `json:"exclusions,omitempty"`
	Restrictions *ScopeRestrictions `json:"restrictions,omitempty"`
}

func ScopeGrantsFromDocument(input scope.Scope) *ScopeGrants {
	grants := &ScopeGrants{
		DeclaredAuthorized: input.Engagement.Authorized, ExpiresAt: input.Engagement.ExpiresAt,
		IPs: append([]string(nil), input.Targets.IPs...), CIDRs: append([]string(nil), input.Targets.CIDRs...),
	}
	for _, domain := range input.Targets.Domains {
		if strings.HasPrefix(domain, "*.") {
			grants.WildcardDomains = append(grants.WildcardDomains, domain)
		} else {
			grants.ExactDomains = append(grants.ExactDomains, domain)
		}
	}
	return grants
}

// ScopeRestrictions snapshots the authorization policy that bounded a scan.
// It contains only policy limits and permissions, never credentials.
type ScopeRestrictions struct {
	Passive            bool              `json:"passive"`
	ActiveScanning     bool              `json:"active_scanning"`
	AuthenticatedAudit bool              `json:"authenticated_audit"`
	SubdomainDiscovery bool              `json:"subdomain_discovery"`
	AllowPost          bool              `json:"allow_post"`
	PostConsent        bool              `json:"post_consent"`
	Exploitation       bool              `json:"exploitation"`
	DoS                bool              `json:"dos"`
	CredentialAttacks  bool              `json:"credential_attacks"`
	MaxRate            int               `json:"max_rate"`
	MaxConcurrency     int               `json:"max_concurrency"`
	MaxHosts           int               `json:"max_hosts"`
	AllowedPorts       []int             `json:"allowed_ports,omitempty"`
	AllowedMethods     []string          `json:"allowed_methods,omitempty"`
	AllowedCategories  []string          `json:"allowed_categories,omitempty"`
	TimeWindows        []ScopeTimeWindow `json:"time_windows,omitempty"`
}

type ScopeTimeWindow struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// ScopeRestrictionsFromPolicy snapshots an authorized policy for report output.
// Slices are copied so later plan or policy mutation cannot change the report.
func ScopeRestrictionsFromPolicy(policy scope.Policy) *ScopeRestrictions {
	restrictions := &ScopeRestrictions{
		Passive: policy.Passive, ActiveScanning: policy.ActiveScanning, AuthenticatedAudit: policy.AuthenticatedAudit,
		SubdomainDiscovery: policy.SubdomainDiscovery, AllowPost: policy.AllowPost,
		Exploitation: policy.Exploitation, DoS: policy.DoS, CredentialAttacks: policy.CredentialAttacks,
		MaxRate: policy.MaxRate, MaxConcurrency: policy.MaxConcurrency, MaxHosts: policy.MaxHosts,
		AllowedPorts: append([]int(nil), policy.AllowedPorts...), AllowedMethods: append([]string(nil), policy.AllowedMethods...),
		AllowedCategories: append([]string(nil), policy.AllowedCategories...),
		TimeWindows:       make([]ScopeTimeWindow, 0, len(policy.TimeWindows)),
	}
	for _, window := range policy.TimeWindows {
		restrictions.TimeWindows = append(restrictions.TimeWindows, ScopeTimeWindow{Start: window.Start, End: window.End})
	}
	return restrictions
}

type Asset struct {
	ID                  string             `json:"id,omitempty"`
	Type                string             `json:"type"`
	Name                string             `json:"name,omitempty"`
	Address             string             `json:"address,omitempty"`
	Description         string             `json:"description,omitempty"`
	Source              string             `json:"source,omitempty"`
	Confidence          float64            `json:"confidence,omitempty"`
	ConfidenceClass     ConfidenceClass    `json:"confidence_class,omitempty"`
	ConfidenceRationale string             `json:"confidence_rationale,omitempty"`
	VerificationStatus  VerificationStatus `json:"verification_status,omitempty"`
	EvidenceIDs         []string           `json:"evidence_ids,omitempty"`
	Services            []Service          `json:"services,omitempty"`
	Metadata            map[string]any     `json:"metadata,omitempty"`
}

type Service struct {
	ID                  string             `json:"id,omitempty"`
	Port                int                `json:"port"`
	Protocol            string             `json:"protocol"`
	State               string             `json:"state,omitempty"`
	Name                string             `json:"name,omitempty"`
	Version             string             `json:"version,omitempty"`
	Source              string             `json:"source,omitempty"`
	Confidence          float64            `json:"confidence,omitempty"`
	ConfidenceClass     ConfidenceClass    `json:"confidence_class,omitempty"`
	ConfidenceRationale string             `json:"confidence_rationale,omitempty"`
	VerificationStatus  VerificationStatus `json:"verification_status,omitempty"`
	EvidenceIDs         []string           `json:"evidence_ids,omitempty"`
}

type Finding struct {
	ID                   string                `json:"id,omitempty"`
	Title                string                `json:"title"`
	Description          string                `json:"description,omitempty"`
	Rationale            string                `json:"rationale,omitempty"`
	Category             string                `json:"category,omitempty"`
	Severity             string                `json:"severity"`
	CVSS                 *float64              `json:"cvss,omitempty"`
	CWE                  string                `json:"cwe,omitempty"`
	CVE                  string                `json:"cve,omitempty"`
	Asset                string                `json:"affected_asset,omitempty"`
	Service              string                `json:"affected_service,omitempty"`
	EvidenceID           string                `json:"evidence_id,omitempty"`
	EvidenceIDs          []string              `json:"evidence_ids,omitempty"`
	SourceTool           string                `json:"source_tool,omitempty"`
	Confidence           float64               `json:"confidence,omitempty"`
	ConfidenceClass      ConfidenceClass       `json:"confidence_class,omitempty"`
	ConfidenceRationale  string                `json:"confidence_rationale,omitempty"`
	VerificationStatus   VerificationStatus    `json:"verification_status,omitempty"`
	Reproducibility      string                `json:"reproducibility,omitempty"`
	Impact               string                `json:"impact,omitempty"`
	Remediation          string                `json:"remediation,omitempty"`
	Classification       FindingClassification `json:"classification,omitempty"`
	References           []string              `json:"references,omitempty"`
	LifecycleEvidenceIDs []string              `json:"lifecycle_evidence_ids,omitempty"`
	FirstSeen            string                `json:"first_seen,omitempty"`
	LastSeen             string                `json:"last_seen,omitempty"`
	Status               string                `json:"status,omitempty"`
	LifecycleRationale   string                `json:"lifecycle_rationale,omitempty"`
}

// EvidenceRedactionPolicyV1 identifies the credential sanitizer used by
// canonical report serialization.
const EvidenceRedactionPolicyV1 = "credential-redaction-v1"

// EvidenceRedaction records that canonical report serialization applied the
// named redaction policy before evidence was persisted or presented.
type EvidenceRedaction struct {
	Applied bool   `json:"applied"`
	Policy  string `json:"policy"`
}

type Evidence struct {
	ID                  string             `json:"id,omitempty"`
	Kind                string             `json:"kind"`
	SourceTool          string             `json:"source_tool,omitempty"`
	CollectorID         string             `json:"collector_id,omitempty"`
	SubjectID           string             `json:"subject_id,omitempty"`
	SourceType          string             `json:"source_type,omitempty"`
	ObservationType     string             `json:"observation_type,omitempty"`
	ObservedValue       string             `json:"observed_value,omitempty"`
	Interpretation      string             `json:"interpretation,omitempty"`
	UpstreamConfidence  string             `json:"upstream_confidence,omitempty"`
	ConfidenceClass     ConfidenceClass    `json:"confidence_class,omitempty"`
	ConfidenceRationale string             `json:"confidence_rationale,omitempty"`
	VerificationStatus  VerificationStatus `json:"verification_status,omitempty"`
	Summary             string             `json:"summary,omitempty"`
	Content             string             `json:"content,omitempty"`
	CollectedAt         time.Time          `json:"collected_at,omitempty"`
	SHA256              string             `json:"sha256,omitempty"`
	Metadata            map[string]any     `json:"metadata,omitempty"`
	Redaction           EvidenceRedaction  `json:"redaction"`
	Imported            bool               `json:"imported,omitempty"`
}

// SensitiveEvidenceSummary contains only safe metadata about a detected
// secret. It intentionally has no raw-value or sample field; callers may add a
// one-way SHA-256 fingerprint when correlation is needed.
type SensitiveEvidenceSummary struct {
	EvidenceID        string `json:"evidence_id"`
	ModuleID          string `json:"module_id"`
	Experiment        string `json:"experiment"`
	URL               string `json:"url,omitempty"`
	Field             string `json:"field"`
	Category          string `json:"category"`
	Severity          string `json:"severity"`
	FingerprintSHA256 string `json:"fingerprint_sha256"`
	Recommendation    string `json:"recommendation"`
}

func (evidence Evidence) MarshalJSON() ([]byte, error) {
	type evidenceAlias Evidence
	var collectedAt *time.Time
	if !evidence.CollectedAt.IsZero() {
		value := evidence.CollectedAt.UTC()
		collectedAt = &value
	}
	return json.Marshal(struct {
		evidenceAlias
		CollectedAt *time.Time `json:"collected_at,omitempty"`
	}{evidenceAlias: evidenceAlias(evidence), CollectedAt: collectedAt})
}

// MarkImported marks evidence from a user-supplied report file as externally
// imported so its claimed provenance cannot establish local verification.
func MarkImported(input Report) Report {
	input.Evidence = append([]Evidence(nil), input.Evidence...)
	for index := range input.Evidence {
		input.Evidence[index].Imported = true
	}
	return input
}

type RelationType string

const (
	RelationExposes          RelationType = "EXPOSES"
	RelationRuns             RelationType = "RUNS"
	RelationConnectsTo       RelationType = "CONNECTS_TO"
	RelationResolvesTo       RelationType = "RESOLVES_TO"
	RelationHostedOn         RelationType = "HOSTED_ON"
	RelationManagedBy        RelationType = "MANAGED_BY"
	RelationDependsOn        RelationType = "DEPENDS_ON"
	RelationReverseProxiedBy RelationType = "REVERSE_PROXIED_BY"
	RelationTerminatesTLS    RelationType = "TERMINATES_TLS"
	RelationUsesProtocol     RelationType = "USES_PROTOCOL"
	RelationRoutesTo         RelationType = "ROUTES_TO"
	RelationAssociatedWith   RelationType = "ASSOCIATED_WITH"
	RelationFoundBy          RelationType = "FOUND_BY"
	RelationEvidencedBy      RelationType = "EVIDENCED_BY"
	RelationDocumentedIn     RelationType = "DOCUMENTED_IN"
	RelationFixedBy          RelationType = "FIXED_BY"
	RelationAffects          RelationType = "AFFECTS"
	RelationBelongsToScope   RelationType = "BELONGS_TO_SCOPE"
	RelationRelatedTo        RelationType = "RELATED_TO"
)

// Relation connects normalized report entities with evidence-backed provenance.
type Relation struct {
	ID                  string             `json:"id"`
	FromID              string             `json:"from_id"`
	ToID                string             `json:"to_id"`
	Type                RelationType       `json:"type"`
	Source              string             `json:"source"`
	Confidence          float64            `json:"confidence"`
	ConfidenceClass     ConfidenceClass    `json:"confidence_class,omitempty"`
	ConfidenceRationale string             `json:"confidence_rationale,omitempty"`
	VerificationStatus  VerificationStatus `json:"verification_status,omitempty"`
	EvidenceIDs         []string           `json:"evidence_ids"`
}

type ExecutionStatus string

const (
	// ExecutionPending is a report entry for a planned module without an outcome.
	ExecutionPending               ExecutionStatus = "pending"
	ExecutionRunning               ExecutionStatus = "running"
	ExecutionCompleted             ExecutionStatus = "completed"
	ExecutionPartial               ExecutionStatus = "partial"
	ExecutionSkippedConfiguration  ExecutionStatus = "skipped_configuration"
	ExecutionSkippedMissingTool    ExecutionStatus = "skipped_missing_tool"
	ExecutionSkippedUnverifiedTool ExecutionStatus = "skipped_unverified_tool"
	ExecutionDeniedScope           ExecutionStatus = "denied_scope"
	ExecutionFailedStart           ExecutionStatus = "failed_start"
	ExecutionFailedTimeout         ExecutionStatus = "failed_timeout"
	ExecutionFailedExit            ExecutionStatus = "failed_exit"
	ExecutionFailedOutputLimit     ExecutionStatus = "failed_output_limit"
	ExecutionFailedParse           ExecutionStatus = "failed_parse"
	ExecutionCancelled             ExecutionStatus = "cancelled"
	ExecutionBlockedDependency     ExecutionStatus = "blocked_dependency"
)

// ModuleExecution records a module or tool adapter outcome, including skips
// and failures, so partial scans remain understandable.
type ModuleExecution struct {
	ID                      string             `json:"id"`
	ModuleID                string             `json:"module_id"`
	ModuleVersion           string             `json:"module_version,omitempty"`
	ToolID                  string             `json:"tool_id,omitempty"`
	Status                  ExecutionStatus    `json:"status"`
	Reason                  string             `json:"reason,omitempty"`
	Failure                 *ExecutionFailure  `json:"failure,omitempty"`
	StartedAt               time.Time          `json:"started_at,omitempty"`
	CompletedAt             time.Time          `json:"completed_at,omitempty"`
	DurationMS              int64              `json:"duration_ms,omitempty"`
	ParsingDurationNS       int64              `json:"parsing_duration_ns,omitempty"`
	NormalizationDurationNS int64              `json:"normalization_duration_ns,omitempty"`
	ExitCode                *int               `json:"exit_code,omitempty"`
	Processes               []ProcessExecution `json:"processes,omitempty"`
	Checks                  []CheckResult      `json:"checks,omitempty"`
	Coverage                *CoverageSummary   `json:"coverage,omitempty"`
}

func (execution ModuleExecution) MarshalJSON() ([]byte, error) {
	type executionAlias ModuleExecution
	var startedAt, completedAt *time.Time
	if !execution.StartedAt.IsZero() {
		value := execution.StartedAt.UTC()
		startedAt = &value
	}
	if !execution.CompletedAt.IsZero() {
		value := execution.CompletedAt.UTC()
		completedAt = &value
	}
	return json.Marshal(struct {
		executionAlias
		StartedAt   *time.Time `json:"started_at,omitempty"`
		CompletedAt *time.Time `json:"completed_at,omitempty"`
	}{executionAlias: executionAlias(execution), StartedAt: startedAt, CompletedAt: completedAt})
}

// ProcessExecution contains bounded, sanitized metadata about an external
// process invocation. Output bytes and command arguments are deliberately not
// included; parsing is recorded by the adapter that consumed the output.
type ProcessExecution struct {
	ToolID                            string          `json:"tool_id"`
	ToolName                          string          `json:"tool_name,omitempty"`
	ToolVersion                       string          `json:"tool_version,omitempty"`
	VersionDetectionStatus            string          `json:"version_detection_status,omitempty"`
	Availability                      string          `json:"availability,omitempty"`
	DetectionError                    string          `json:"detection_error,omitempty"`
	UsageStatus                       string          `json:"usage_status,omitempty"`
	Status                            ExecutionStatus `json:"status"`
	StartedAt                         *time.Time      `json:"started_at,omitempty"`
	ProcessStartedAt                  *time.Time      `json:"process_started_at,omitempty"`
	CompletedAt                       *time.Time      `json:"completed_at,omitempty"`
	DurationMS                        int64           `json:"duration_ms,omitempty"`
	ConfigurationValidationDurationNS int64           `json:"configuration_validation_duration_ns,omitempty"`
	ToolResolutionDurationMS          int64           `json:"tool_resolution_duration_ms,omitempty"`
	PreparationDurationMS             int64           `json:"preparation_duration_ms,omitempty"`
	StartupDurationMS                 int64           `json:"startup_duration_ms,omitempty"`
	ExecutionDurationMS               int64           `json:"execution_duration_ms,omitempty"`
	OutputCollectionDurationMS        int64           `json:"output_collection_duration_ms,omitempty"`
	ExitCode                          *int            `json:"exit_code,omitempty"`
	TerminationReason                 string          `json:"termination_reason,omitempty"`
	TimedOut                          bool            `json:"timed_out,omitempty"`
	Cancelled                         bool            `json:"cancelled,omitempty"`
	OutputAvailable                   bool            `json:"output_available"`
	OutputTruncated                   bool            `json:"output_truncated,omitempty"`
	ParsingStatus                     string          `json:"parsing_status,omitempty"`
}

type RoadmapItem struct {
	Priority string `json:"priority,omitempty"`
	Action   string `json:"action"`
	Owner    string `json:"owner,omitempty"`
	DueDate  string `json:"due_date,omitempty"`
}

type RetestResult struct {
	FindingID string `json:"finding_id"`
	Status    string `json:"status"`
	Notes     string `json:"notes,omitempty"`
}

var (
	cvePattern          = regexp.MustCompile(`^CVE-[0-9]{4}-[0-9]{4,}$`)
	cwePattern          = regexp.MustCompile(`^CWE-[0-9]+$`)
	toolIDPattern       = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	sha256DigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func (r Report) validate() error {
	if r.GeneratedAt.IsZero() {
		return fmt.Errorf("generated_at is required")
	}
	if r.Reproducibility.AttemptNumber < 0 {
		return fmt.Errorf("reproducibility.attempt_number cannot be negative")
	}
	if latest := r.Reproducibility.LatestAttemptNumber; latest != 0 && latest <= max(1, r.Reproducibility.AttemptNumber) {
		return fmt.Errorf("reproducibility.latest_attempt_number must identify a newer attempt")
	}
	if err := validateScopeRestrictions(r.Scope.Restrictions); err != nil {
		return err
	}
	if err := validateScopeGrants(r.Scope.Grants); err != nil {
		return fmt.Errorf("scope.grants: %w", err)
	}
	if resumed := r.Scope.ResumeScope; resumed != nil {
		if err := validateScopeGrants(resumed.Grants); err != nil {
			return fmt.Errorf("scope.resume_scope.grants: %w", err)
		}
		if err := validateScopeRestrictions(resumed.Restrictions); err != nil {
			return fmt.Errorf("invalid resume scope: %w", err)
		}
	}
	if err := validateCoverageSummary("coverage", r.Coverage); err != nil {
		return err
	}
	if r.ExecutionStatus != "" && !validExecutionStatus(r.ExecutionStatus) {
		return fmt.Errorf("execution_status is invalid")
	}
	if next := r.Continuation; next != nil {
		if r.ExecutionStatus != ExecutionPartial || next.RemainingTasks <= 0 || next.TaskTimeoutSum < 0 || next.TasksWithoutTimeout < 0 || next.TasksWithoutTimeout > next.RemainingTasks {
			return fmt.Errorf("continuation requires a partial report and valid remaining work")
		}
		switch next.Reason {
		case ContinuationRunBudgetExpired:
			if next.RunBudget <= 0 {
				return fmt.Errorf("continuation.run_budget_ns is required when the run budget expired")
			}
		case ContinuationParentDeadline:
			if next.RunBudget != 0 {
				return fmt.Errorf("continuation.run_budget_ns must be omitted for a parent deadline")
			}
		default:
			return fmt.Errorf("continuation.reason is invalid")
		}
	}
	for i, warning := range r.Warnings {
		if strings.TrimSpace(warning) == "" {
			return fmt.Errorf("warnings[%d] must not be empty", i)
		}
	}
	for i, limitation := range r.Limitations {
		if strings.TrimSpace(limitation) == "" {
			return fmt.Errorf("limitations[%d] must not be empty", i)
		}
	}
	toolIDs := make(map[string]struct{}, len(r.Tools))
	for i, tool := range r.Tools {
		if !toolIDPattern.MatchString(tool.ToolID) || strings.TrimSpace(tool.DisplayName) == "" || strings.TrimSpace(tool.DetectedVersion) == "" {
			return fmt.Errorf("tools[%d] requires a stable ID, display name, and explicit detected version", i)
		}
		if _, exists := toolIDs[tool.ToolID]; exists {
			return fmt.Errorf("tools[%d].tool_id is duplicated", i)
		}
		toolIDs[tool.ToolID] = struct{}{}
		if !validToolVersionStatus(tool.VersionDetectionStatus) || !validToolAvailability(tool.Availability) || !validToolUsage(tool.UsageStatus) {
			return fmt.Errorf("tools[%d] contains an invalid version, availability, or usage status", i)
		}
	}
	if r.Reproducibility.ConfigurationDigest != "" && !sha256DigestPattern.MatchString(r.Reproducibility.ConfigurationDigest) {
		return fmt.Errorf("reproducibility.configuration_digest must be a SHA-256 digest")
	}
	if r.Reproducibility.ExecutionStartedAt != nil && r.Reproducibility.ExecutionCompletedAt != nil && r.Reproducibility.ExecutionCompletedAt.Before(*r.Reproducibility.ExecutionStartedAt) {
		return fmt.Errorf("reproducibility.execution_completed_at cannot precede execution_started_at")
	}
	for moduleID, version := range r.Reproducibility.ModuleVersions {
		if !toolIDPattern.MatchString(moduleID) || strings.TrimSpace(version) == "" {
			return fmt.Errorf("reproducibility.module_versions contains an invalid module ID or empty version")
		}
	}
	evidenceIDs := make(map[string]struct{}, len(r.Evidence))
	for i, evidence := range r.Evidence {
		if err := validateAssessment(fmt.Sprintf("evidence[%d]", i), evidence.ConfidenceClass, evidence.VerificationStatus); err != nil {
			return err
		}
		if evidence.ID == "" {
			continue
		}
		if _, exists := evidenceIDs[evidence.ID]; exists {
			return fmt.Errorf("evidence[%d].id is duplicated", i)
		}
		evidenceIDs[evidence.ID] = struct{}{}
	}
	for index, summary := range r.SensitiveEvidence {
		path := fmt.Sprintf("sensitive_evidence[%d]", index)
		if strings.TrimSpace(summary.EvidenceID) == "" || strings.TrimSpace(summary.Experiment) == "" ||
			!toolIDPattern.MatchString(summary.ModuleID) || strings.TrimSpace(summary.Field) == "" ||
			strings.TrimSpace(summary.Category) == "" || strings.TrimSpace(summary.Severity) == "" ||
			strings.TrimSpace(summary.Recommendation) == "" {
			return fmt.Errorf("%s requires an evidence ID, module, experiment, field, category, severity, and recommendation", path)
		}
		if _, exists := evidenceIDs[summary.EvidenceID]; !exists {
			return fmt.Errorf("%s references unknown evidence %q", path, summary.EvidenceID)
		}
		if !sha256DigestPattern.MatchString(summary.FingerprintSHA256) {
			return fmt.Errorf("%s.fingerprint_sha256 must be a lowercase SHA-256 digest", path)
		}
	}
	entityIDs := make(map[string]struct{}, len(r.Assets)+len(r.Findings))
	for i, asset := range r.Assets {
		if strings.TrimSpace(asset.Type) == "" {
			return fmt.Errorf("assets[%d].type is required", i)
		}
		if asset.Confidence < 0 || asset.Confidence > 1 {
			return fmt.Errorf("assets[%d].confidence must be between 0 and 1", i)
		}
		if err := validateAssessment(fmt.Sprintf("assets[%d]", i), asset.ConfidenceClass, asset.VerificationStatus); err != nil {
			return err
		}
		if asset.ID != "" {
			if _, exists := entityIDs[asset.ID]; exists {
				return fmt.Errorf("assets[%d].id is duplicated", i)
			}
			entityIDs[asset.ID] = struct{}{}
		}
		if err := validateEvidenceReferences(fmt.Sprintf("assets[%d].evidence_ids", i), asset.EvidenceIDs, evidenceIDs, false); err != nil {
			return err
		}
		for j, service := range asset.Services {
			if service.Port < 1 || service.Port > 65535 {
				return fmt.Errorf("assets[%d].services[%d].port must be between 1 and 65535", i, j)
			}
			if service.Confidence < 0 || service.Confidence > 1 {
				return fmt.Errorf("assets[%d].services[%d].confidence must be between 0 and 1", i, j)
			}
			if err := validateAssessment(fmt.Sprintf("assets[%d].services[%d]", i, j), service.ConfidenceClass, service.VerificationStatus); err != nil {
				return err
			}
			if service.ID != "" {
				if _, exists := entityIDs[service.ID]; exists {
					return fmt.Errorf("assets[%d].services[%d].id is duplicated", i, j)
				}
				entityIDs[service.ID] = struct{}{}
			}
			if err := validateEvidenceReferences(fmt.Sprintf("assets[%d].services[%d].evidence_ids", i, j), service.EvidenceIDs, evidenceIDs, false); err != nil {
				return err
			}
		}
	}
	for i, finding := range r.Findings {
		if strings.TrimSpace(finding.Title) == "" {
			return fmt.Errorf("findings[%d].title is required", i)
		}
		if !validSeverity(finding.Severity) {
			return fmt.Errorf("findings[%d].severity is invalid", i)
		}
		if finding.CVSS != nil && (*finding.CVSS < 0 || *finding.CVSS > 10) {
			return fmt.Errorf("findings[%d].cvss must be between 0 and 10", i)
		}
		if finding.Confidence < 0 || finding.Confidence > 1 {
			return fmt.Errorf("findings[%d].confidence must be between 0 and 1", i)
		}
		if err := validateAssessment(fmt.Sprintf("findings[%d]", i), finding.ConfidenceClass, finding.VerificationStatus); err != nil {
			return err
		}
		if !validFindingClassification(finding.Classification) {
			return fmt.Errorf("findings[%d].classification is invalid", i)
		}
		if !validFindingLifecycle(finding.Status) {
			return fmt.Errorf("findings[%d].status is invalid", i)
		}
		if requiresFindingLifecycleRationale(finding) && strings.TrimSpace(finding.LifecycleRationale) == "" {
			return fmt.Errorf("findings[%d].lifecycle_rationale is required for status %q or classification %q", i, finding.Status, finding.Classification)
		}
		if strings.TrimSpace(finding.Rationale) == "" && strings.TrimSpace(finding.Description) == "" {
			return fmt.Errorf("findings[%d].rationale or description is required", i)
		}
		if finding.ID != "" {
			if _, exists := entityIDs[finding.ID]; exists {
				return fmt.Errorf("findings[%d].id is duplicated", i)
			}
			entityIDs[finding.ID] = struct{}{}
		}
		references := append([]string(nil), finding.EvidenceIDs...)
		if finding.EvidenceID != "" {
			references = append(references, finding.EvidenceID)
		}
		if err := validateEvidenceReferences(fmt.Sprintf("findings[%d].evidence_ids", i), references, evidenceIDs, true); err != nil {
			return err
		}
		if err := validateEvidenceReferences(fmt.Sprintf("findings[%d].lifecycle_evidence_ids", i), finding.LifecycleEvidenceIDs, evidenceIDs, false); err != nil {
			return err
		}
		if normalizeFindingLifecycle(finding.Status) == FindingStatusResolved && len(uniqueSortedStrings(finding.LifecycleEvidenceIDs)) == 0 {
			return fmt.Errorf("findings[%d].lifecycle_evidence_ids is required for a resolved finding", i)
		}
		firstSeen, firstSeenErr := parseFindingTimestamp(finding.FirstSeen)
		lastSeen, lastSeenErr := parseFindingTimestamp(finding.LastSeen)
		if firstSeenErr != nil {
			return fmt.Errorf("findings[%d].first_seen must be an RFC3339 timestamp", i)
		}
		if lastSeenErr != nil {
			return fmt.Errorf("findings[%d].last_seen must be an RFC3339 timestamp", i)
		}
		if !firstSeen.IsZero() && !lastSeen.IsZero() && lastSeen.Before(firstSeen) {
			return fmt.Errorf("findings[%d].last_seen cannot precede first_seen", i)
		}
		if finding.CVE != "" && !cvePattern.MatchString(finding.CVE) {
			return fmt.Errorf("findings[%d].cve must use CVE-YYYY-NNNN format", i)
		}
		if finding.CWE != "" && !cwePattern.MatchString(finding.CWE) {
			return fmt.Errorf("findings[%d].cwe must use CWE-N format", i)
		}
	}
	relationIDs := make(map[string]struct{}, len(r.Relations))
	for i, relation := range r.Relations {
		if strings.TrimSpace(relation.ID) == "" || strings.TrimSpace(relation.FromID) == "" || strings.TrimSpace(relation.ToID) == "" {
			return fmt.Errorf("relations[%d].id, from_id, and to_id are required", i)
		}
		if relation.FromID == relation.ToID {
			return fmt.Errorf("relations[%d] cannot connect an entity to itself", i)
		}
		if _, exists := relationIDs[relation.ID]; exists {
			return fmt.Errorf("relations[%d].id is duplicated", i)
		}
		relationIDs[relation.ID] = struct{}{}
		if !validRelationType(relation.Type) {
			return fmt.Errorf("relations[%d].type is invalid", i)
		}
		if strings.TrimSpace(relation.Source) == "" {
			return fmt.Errorf("relations[%d].source is required", i)
		}
		if relation.Confidence < 0 || relation.Confidence > 1 {
			return fmt.Errorf("relations[%d].confidence must be between 0 and 1", i)
		}
		if err := validateAssessment(fmt.Sprintf("relations[%d]", i), relation.ConfidenceClass, relation.VerificationStatus); err != nil {
			return err
		}
		for _, endpoint := range []string{relation.FromID, relation.ToID} {
			if _, exists := entityIDs[endpoint]; !exists {
				return fmt.Errorf("relations[%d] references unknown entity %q", i, endpoint)
			}
		}
		if err := validateEvidenceReferences(fmt.Sprintf("relations[%d].evidence_ids", i), relation.EvidenceIDs, evidenceIDs, true); err != nil {
			return err
		}
	}
	executionIDs := make(map[string]struct{}, len(r.ModuleExecutions))
	for i, execution := range r.ModuleExecutions {
		if strings.TrimSpace(execution.ID) == "" || strings.TrimSpace(execution.ModuleID) == "" {
			return fmt.Errorf("module_executions[%d].id and module_id are required", i)
		}
		if _, exists := executionIDs[execution.ID]; exists {
			return fmt.Errorf("module_executions[%d].id is duplicated", i)
		}
		executionIDs[execution.ID] = struct{}{}
		if execution.Status != ExecutionPending && !validExecutionStatus(execution.Status) {
			return fmt.Errorf("module_executions[%d].status is invalid", i)
		}
		if execution.Status != ExecutionCompleted && execution.Status != ExecutionRunning && strings.TrimSpace(execution.Reason) == "" {
			return fmt.Errorf("module_executions[%d].reason is required for status %q", i, execution.Status)
		}
		if execution.Failure != nil {
			if !validExecutionErrorCode(execution.Failure.Code) || strings.TrimSpace(execution.Failure.Component) == "" || strings.TrimSpace(execution.Failure.Message) == "" {
				return fmt.Errorf("module_executions[%d].failure requires a valid code, component, and message", i)
			}
		}
		if !execution.StartedAt.IsZero() && !execution.CompletedAt.IsZero() && execution.CompletedAt.Before(execution.StartedAt) {
			return fmt.Errorf("module_executions[%d].completed_at cannot precede started_at", i)
		}
		if err := validateCoverageSummary(fmt.Sprintf("module_executions[%d].coverage", i), execution.Coverage); err != nil {
			return err
		}
		if execution.DurationMS < 0 || execution.ParsingDurationNS < 0 || execution.NormalizationDurationNS < 0 {
			return fmt.Errorf("module_executions[%d] durations cannot be negative", i)
		}
		for j, process := range execution.Processes {
			if strings.TrimSpace(process.ToolID) == "" || !validExecutionStatus(process.Status) {
				return fmt.Errorf("module_executions[%d].processes[%d] requires a tool ID and valid status", i, j)
			}
			if process.Status != ExecutionCompleted && process.Status != ExecutionRunning && strings.TrimSpace(process.TerminationReason) == "" {
				return fmt.Errorf("module_executions[%d].processes[%d] requires a termination reason for status %q", i, j, process.Status)
			}
			if process.DurationMS < 0 || process.ConfigurationValidationDurationNS < 0 || process.ToolResolutionDurationMS < 0 || process.PreparationDurationMS < 0 ||
				process.StartupDurationMS < 0 || process.ExecutionDurationMS < 0 || process.OutputCollectionDurationMS < 0 {
				return fmt.Errorf("module_executions[%d].processes[%d] durations cannot be negative", i, j)
			}
			if process.StartedAt != nil && process.CompletedAt != nil && process.CompletedAt.Before(*process.StartedAt) {
				return fmt.Errorf("module_executions[%d].processes[%d].completed_at cannot precede started_at", i, j)
			}
		}
		if err := validateCheckResults(fmt.Sprintf("module_executions[%d].checks", i), execution.ModuleID, execution.Checks, evidenceIDs); err != nil {
			return err
		}
	}
	for i, item := range r.RemediationRoadmap {
		if strings.TrimSpace(item.Action) == "" {
			return fmt.Errorf("remediation_roadmap[%d].action is required", i)
		}
	}
	return nil
}

// Validate checks report structure and references without writing or
// sanitizing it. It is also used before accepting persisted resume data.
func (r Report) Validate() error {
	return r.validate()
}

func validToolVersionStatus(status string) bool {
	switch status {
	case VersionDetectionDetected, VersionDetectionUnknown, VersionDetectionFailed, VersionDetectionConflicted:
		return true
	default:
		return false
	}
}

func validToolAvailability(status string) bool {
	switch status {
	case ToolAvailabilityAvailable, ToolAvailabilityUnavailable, ToolAvailabilityUnknown:
		return true
	default:
		return false
	}
}

func validToolUsage(status string) bool {
	return status == ToolUsageUsed || status == ToolUsageNotUsed
}

func validateEvidenceReferences(field string, references []string, available map[string]struct{}, required bool) error {
	if required && len(references) == 0 {
		return fmt.Errorf("%s must include at least one evidence ID", field)
	}
	seen := make(map[string]struct{}, len(references))
	for _, id := range references {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("%s contains an empty evidence ID", field)
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		if _, exists := available[id]; !exists {
			return fmt.Errorf("%s references unknown evidence %q", field, id)
		}
	}
	return nil
}

func validRelationType(value RelationType) bool {
	switch value {
	case RelationExposes, RelationRuns, RelationConnectsTo, RelationResolvesTo, RelationHostedOn,
		RelationManagedBy, RelationDependsOn, RelationReverseProxiedBy, RelationTerminatesTLS,
		RelationUsesProtocol, RelationRoutesTo, RelationAssociatedWith, RelationFoundBy,
		RelationEvidencedBy, RelationDocumentedIn, RelationFixedBy, RelationAffects,
		RelationBelongsToScope, RelationRelatedTo:
		return true
	default:
		return false
	}
}

func validateScopeGrants(grants *ScopeGrants) error {
	if grants == nil || grants.ExpiresAt == "" {
		return nil
	}
	if _, err := time.Parse(time.RFC3339, grants.ExpiresAt); err != nil {
		return fmt.Errorf("expires_at must be an RFC3339 timestamp")
	}
	return nil
}

func validateScopeRestrictions(value *ScopeRestrictions) error {
	if value == nil {
		return nil
	}
	if value.MaxRate < 0 || value.MaxRate > 1000 || value.MaxConcurrency < 0 || value.MaxConcurrency > 64 || value.MaxHosts < 0 || value.MaxHosts > 1_000_000 {
		return fmt.Errorf("scope.restrictions contains a limit outside supported bounds")
	}
	for index, port := range value.AllowedPorts {
		if port < 1 || port > 65535 {
			return fmt.Errorf("scope.restrictions.allowed_ports[%d] is invalid", index)
		}
	}
	for _, values := range []struct {
		name  string
		items []string
	}{{"allowed_methods", value.AllowedMethods}, {"allowed_categories", value.AllowedCategories}} {
		for index, item := range values.items {
			if strings.TrimSpace(item) == "" || len(item) > 128 {
				return fmt.Errorf("scope.restrictions.%s[%d] is invalid", values.name, index)
			}
		}
	}
	for index, window := range value.TimeWindows {
		if strings.TrimSpace(window.Start) == "" || strings.TrimSpace(window.End) == "" || len(window.Start) > 64 || len(window.End) > 64 {
			return fmt.Errorf("scope.restrictions.time_windows[%d] is invalid", index)
		}
	}
	return nil
}

func validExecutionStatus(value ExecutionStatus) bool {
	switch value {
	case ExecutionRunning, ExecutionCompleted, ExecutionPartial, ExecutionSkippedConfiguration, ExecutionSkippedMissingTool, ExecutionSkippedUnverifiedTool, ExecutionDeniedScope,
		ExecutionFailedStart, ExecutionFailedTimeout, ExecutionFailedExit, ExecutionFailedOutputLimit, ExecutionFailedParse,
		ExecutionCancelled, ExecutionBlockedDependency:
		return true
	default:
		return false
	}
}

func validSeverity(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "critical", "high", "medium", "low", "informational":
		return true
	default:
		return false
	}
}
