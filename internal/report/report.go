package report

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

type Report struct {
	ID                 string            `json:"id,omitempty"`
	Title              string            `json:"title,omitempty"`
	Summary            string            `json:"summary,omitempty"`
	GeneratedAt        time.Time         `json:"generated_at"`
	Scope              AuditScope        `json:"scope"`
	Methodology        []string          `json:"methodology,omitempty"`
	Assets             []Asset           `json:"assets,omitempty"`
	Findings           []Finding         `json:"findings,omitempty"`
	Evidence           []Evidence        `json:"evidence,omitempty"`
	Relations          []Relation        `json:"relations,omitempty"`
	ModuleExecutions   []ModuleExecution `json:"module_executions,omitempty"`
	Recommendations    []string          `json:"recommendations,omitempty"`
	RemediationRoadmap []RoadmapItem     `json:"remediation_roadmap,omitempty"`
	RetestResults      []RetestResult    `json:"retest_results,omitempty"`
	ToolVersions       map[string]string `json:"tool_versions,omitempty"`
	Appendix           []string          `json:"appendix,omitempty"`
}

type AuditScope struct {
	Engagement string   `json:"engagement,omitempty"`
	Targets    []string `json:"targets,omitempty"`
	Exclusions []string `json:"exclusions,omitempty"`
}

type Asset struct {
	ID          string         `json:"id,omitempty"`
	Type        string         `json:"type"`
	Name        string         `json:"name,omitempty"`
	Address     string         `json:"address,omitempty"`
	Description string         `json:"description,omitempty"`
	Source      string         `json:"source,omitempty"`
	Confidence  float64        `json:"confidence,omitempty"`
	EvidenceIDs []string       `json:"evidence_ids,omitempty"`
	Services    []Service      `json:"services,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

type Service struct {
	ID          string   `json:"id,omitempty"`
	Port        int      `json:"port"`
	Protocol    string   `json:"protocol"`
	State       string   `json:"state,omitempty"`
	Name        string   `json:"name,omitempty"`
	Version     string   `json:"version,omitempty"`
	Source      string   `json:"source,omitempty"`
	Confidence  float64  `json:"confidence,omitempty"`
	EvidenceIDs []string `json:"evidence_ids,omitempty"`
}

type Finding struct {
	ID              string   `json:"id,omitempty"`
	Title           string   `json:"title"`
	Description     string   `json:"description,omitempty"`
	Rationale       string   `json:"rationale,omitempty"`
	Category        string   `json:"category,omitempty"`
	Severity        string   `json:"severity"`
	CVSS            *float64 `json:"cvss,omitempty"`
	CWE             string   `json:"cwe,omitempty"`
	CVE             string   `json:"cve,omitempty"`
	Asset           string   `json:"affected_asset,omitempty"`
	Service         string   `json:"affected_service,omitempty"`
	EvidenceID      string   `json:"evidence_id,omitempty"`
	EvidenceIDs     []string `json:"evidence_ids,omitempty"`
	SourceTool      string   `json:"source_tool,omitempty"`
	Confidence      float64  `json:"confidence,omitempty"`
	Reproducibility string   `json:"reproducibility,omitempty"`
	Impact          string   `json:"impact,omitempty"`
	Remediation     string   `json:"remediation,omitempty"`
	References      []string `json:"references,omitempty"`
	FirstSeen       string   `json:"first_seen,omitempty"`
	LastSeen        string   `json:"last_seen,omitempty"`
	Status          string   `json:"status,omitempty"`
}

type Evidence struct {
	ID          string         `json:"id,omitempty"`
	Kind        string         `json:"kind"`
	SourceTool  string         `json:"source_tool,omitempty"`
	Summary     string         `json:"summary,omitempty"`
	Content     string         `json:"content,omitempty"`
	CollectedAt time.Time      `json:"collected_at,omitempty"`
	SHA256      string         `json:"sha256,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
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
	ID          string       `json:"id"`
	FromID      string       `json:"from_id"`
	ToID        string       `json:"to_id"`
	Type        RelationType `json:"type"`
	Source      string       `json:"source"`
	Confidence  float64      `json:"confidence"`
	EvidenceIDs []string     `json:"evidence_ids"`
}

type ExecutionStatus string

const (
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
	ID          string          `json:"id"`
	ModuleID    string          `json:"module_id"`
	ToolID      string          `json:"tool_id,omitempty"`
	Status      ExecutionStatus `json:"status"`
	Reason      string          `json:"reason,omitempty"`
	StartedAt   time.Time       `json:"started_at,omitempty"`
	CompletedAt time.Time       `json:"completed_at,omitempty"`
	DurationMS  int64           `json:"duration_ms,omitempty"`
	ExitCode    *int            `json:"exit_code,omitempty"`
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
	cvePattern = regexp.MustCompile(`^CVE-[0-9]{4}-[0-9]{4,}$`)
	cwePattern = regexp.MustCompile(`^CWE-[0-9]+$`)
)

func (r Report) validate() error {
	if r.GeneratedAt.IsZero() {
		return fmt.Errorf("generated_at is required")
	}
	evidenceIDs := make(map[string]struct{}, len(r.Evidence))
	for i, evidence := range r.Evidence {
		if evidence.ID == "" {
			continue
		}
		if _, exists := evidenceIDs[evidence.ID]; exists {
			return fmt.Errorf("evidence[%d].id is duplicated", i)
		}
		evidenceIDs[evidence.ID] = struct{}{}
	}
	entityIDs := make(map[string]struct{}, len(r.Assets)+len(r.Findings))
	for i, asset := range r.Assets {
		if strings.TrimSpace(asset.Type) == "" {
			return fmt.Errorf("assets[%d].type is required", i)
		}
		if asset.Confidence < 0 || asset.Confidence > 1 {
			return fmt.Errorf("assets[%d].confidence must be between 0 and 1", i)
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
		if !validExecutionStatus(execution.Status) {
			return fmt.Errorf("module_executions[%d].status is invalid", i)
		}
		if execution.Status != ExecutionCompleted && strings.TrimSpace(execution.Reason) == "" {
			return fmt.Errorf("module_executions[%d].reason is required for status %q", i, execution.Status)
		}
		if !execution.StartedAt.IsZero() && !execution.CompletedAt.IsZero() && execution.CompletedAt.Before(execution.StartedAt) {
			return fmt.Errorf("module_executions[%d].completed_at cannot precede started_at", i)
		}
		if execution.DurationMS < 0 {
			return fmt.Errorf("module_executions[%d].duration_ms cannot be negative", i)
		}
	}
	for i, item := range r.RemediationRoadmap {
		if strings.TrimSpace(item.Action) == "" {
			return fmt.Errorf("remediation_roadmap[%d].action is required", i)
		}
	}
	return nil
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

func validExecutionStatus(value ExecutionStatus) bool {
	switch value {
	case ExecutionCompleted, ExecutionPartial, ExecutionSkippedConfiguration, ExecutionSkippedMissingTool, ExecutionSkippedUnverifiedTool, ExecutionDeniedScope,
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
