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
	Services    []Service      `json:"services,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

type Service struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
	Name     string `json:"name,omitempty"`
	Version  string `json:"version,omitempty"`
}

type Finding struct {
	ID              string   `json:"id,omitempty"`
	Title           string   `json:"title"`
	Description     string   `json:"description,omitempty"`
	Category        string   `json:"category,omitempty"`
	Severity        string   `json:"severity"`
	CVSS            *float64 `json:"cvss,omitempty"`
	CWE             string   `json:"cwe,omitempty"`
	CVE             string   `json:"cve,omitempty"`
	Asset           string   `json:"affected_asset,omitempty"`
	Service         string   `json:"affected_service,omitempty"`
	EvidenceID      string   `json:"evidence_id,omitempty"`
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
	for i, asset := range r.Assets {
		if strings.TrimSpace(asset.Type) == "" {
			return fmt.Errorf("assets[%d].type is required", i)
		}
		for j, service := range asset.Services {
			if service.Port < 1 || service.Port > 65535 {
				return fmt.Errorf("assets[%d].services[%d].port must be between 1 and 65535", i, j)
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
		if finding.CVE != "" && !cvePattern.MatchString(finding.CVE) {
			return fmt.Errorf("findings[%d].cve must use CVE-YYYY-NNNN format", i)
		}
		if finding.CWE != "" && !cwePattern.MatchString(finding.CWE) {
			return fmt.Errorf("findings[%d].cwe must use CWE-N format", i)
		}
	}
	for i, item := range r.RemediationRoadmap {
		if strings.TrimSpace(item.Action) == "" {
			return fmt.Errorf("remediation_roadmap[%d].action is required", i)
		}
	}
	return nil
}

func validSeverity(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "critical", "high", "medium", "low", "informational":
		return true
	default:
		return false
	}
}
