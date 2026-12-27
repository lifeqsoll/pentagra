package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"penta/internal/report"
	"penta/internal/security"
)

const (
	maxGraphNodes              = 50000
	maxGraphEdges              = 100000
	maxDashboardScans          = 100
	maxDashboardNotes          = 200
	maxDashboardHistory        = 500
	maxNoteExportCount         = 5000
	maxNoteExportFiles         = 5000
	maxNoteExportBytes         = 32 << 20
	maxNoteTitleBytes          = 512
	maxNoteContentBytes        = 256 << 10
	maxNoteTagsJSONBytes       = 16 << 10
	maxDashboardNoteReferences = 1024
)

var ErrDashboardNoteExportLimit = errors.New("dashboard note export limit exceeded")

var wikiLinkPattern = regexp.MustCompile(`\[\[([^\]\n]{1,128})\]\]`)

type DashboardOverview struct {
	Assets       int            `json:"assets"`
	Domains      int            `json:"domains"`
	IPs          int            `json:"ips"`
	Hosts        int            `json:"hosts"`
	Services     int            `json:"services"`
	Panels       int            `json:"panels"`
	VPNNodes     int            `json:"vpn_nodes"`
	Findings     int            `json:"findings"`
	Notes        int            `json:"notes"`
	BySeverity   map[string]int `json:"by_severity"`
	RecentScans  []ScanSummary  `json:"recent_scans"`
	UpdatedAtUTC time.Time      `json:"updated_at"`
}

type ScanSummary struct {
	ID          string     `json:"id"`
	Engagement  string     `json:"engagement,omitempty"`
	Profile     string     `json:"profile"`
	Preset      string     `json:"preset,omitempty"`
	Status      string     `json:"status"`
	Targets     []string   `json:"targets"`
	StartedAt   time.Time  `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

type DashboardReportSummary struct {
	Scan            ScanSummary             `json:"scan"`
	Title           string                  `json:"title,omitempty"`
	Summary         string                  `json:"summary,omitempty"`
	GeneratedAt     *time.Time              `json:"generated_at,omitempty"`
	ExecutionStatus report.ExecutionStatus  `json:"execution_status,omitempty"`
	Coverage        *report.CoverageSummary `json:"coverage,omitempty"`
	Limitations     []string                `json:"limitations,omitempty"`
	ToolVersions    map[string]string       `json:"tool_versions,omitempty"`
	AssetCount      int                     `json:"asset_count"`
	FindingCount    int                     `json:"finding_count"`
	EvidenceCount   int                     `json:"evidence_count"`
}

type GraphQuery struct {
	Search string
	Types  []string
	Limit  int
	Offset int
}

type DashboardGraph struct {
	Nodes []DashboardNode `json:"nodes"`
	Edges []DashboardEdge `json:"edges"`
	Limit int             `json:"limit"`
	More  bool            `json:"more"`
}

type DashboardNode struct {
	ID         string         `json:"id"`
	ScanID     string         `json:"scan_id,omitempty"`
	Type       string         `json:"type"`
	Label      string         `json:"label"`
	Confidence *float64       `json:"confidence,omitempty"`
	Severity   string         `json:"severity,omitempty"`
	Status     string         `json:"status,omitempty"`
	CVSS       *float64       `json:"cvss,omitempty"`
	SourceTool string         `json:"source_tool,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	FirstSeen  string         `json:"first_seen,omitempty"`
	LastSeen   string         `json:"last_seen,omitempty"`
}

type DashboardEdge struct {
	ID         string         `json:"id"`
	Source     string         `json:"source"`
	Target     string         `json:"target"`
	Type       string         `json:"type"`
	EvidenceID string         `json:"evidence_id,omitempty"`
	Confidence *float64       `json:"confidence,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type DashboardEvidence struct {
	ID        string         `json:"id"`
	ScanID    string         `json:"scan_id"`
	HostID    string         `json:"host_id,omitempty"`
	ServiceID string         `json:"service_id,omitempty"`
	Kind      string         `json:"kind"`
	Source    string         `json:"source_tool,omitempty"`
	Content   string         `json:"content,omitempty"`
	SHA256    string         `json:"sha256,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

type DashboardNote struct {
	ID          string                    `json:"id"`
	Title       string                    `json:"title"`
	Content     string                    `json:"content"`
	Tags        []string                  `json:"tags"`
	Links       []string                  `json:"links"`
	Backlinks   []string                  `json:"backlinks"`
	Attachments []DashboardAttachmentInfo `json:"attachments"`
	CreatedAt   time.Time                 `json:"created_at"`
	UpdatedAt   time.Time                 `json:"updated_at"`
}

type DashboardNoteVersion struct {
	Revision  int       `json:"revision"`
	Title     string    `json:"title"`
	Content   string    `json:"content"`
	Tags      []string  `json:"tags"`
	UpdatedAt time.Time `json:"updated_at"`
}

type DashboardTimelineEvent struct {
	ID         string     `json:"id"`
	Timestamp  *time.Time `json:"timestamp,omitempty"`
	EventType  string     `json:"event_type"`
	EntityType string     `json:"entity_type"`
	EntityID   string     `json:"entity_id"`
	Label      string     `json:"label"`
	ScanID     string     `json:"scan_id,omitempty"`
	Details    string     `json:"details,omitempty"`
}

func (store *Store) GetDashboardOverview(ctx context.Context) (DashboardOverview, error) {
	var result DashboardOverview
	result.BySeverity = make(map[string]int)
	query := `SELECT
		COALESCE(SUM(CASE WHEN lower(type) NOT IN ('finding','vulnerability','risk','evidence','note','document','tag','reference','project','audit_session','audit-session','recommendation','remediation_task') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN lower(type) IN ('domain','subdomain') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN lower(type) IN ('ip','ip_address','ip-address') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN lower(type) IN ('host','server','workstation') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN lower(type) IN ('service','port') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN instr(lower(type), 'panel') > 0 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN instr(lower(type), 'vpn') > 0 OR lower(type) IN ('xray','sing-box','sing_box','hysteria','amneziawg','wireguard','proxy_server','proxy-server','tunnel') THEN 1 ELSE 0 END), 0),
		(SELECT COUNT(*) FROM findings), (SELECT COUNT(*) FROM notes)
		FROM graph_nodes`
	if err := store.db.QueryRowContext(ctx, query).Scan(&result.Assets, &result.Domains, &result.IPs, &result.Hosts, &result.Services, &result.Panels, &result.VPNNodes, &result.Findings, &result.Notes); err != nil {
		return DashboardOverview{}, fmt.Errorf("read dashboard overview: %w", err)
	}
	rows, err := store.db.QueryContext(ctx, `SELECT lower(severity), COUNT(*) FROM findings GROUP BY lower(severity)`)
	if err != nil {
		return DashboardOverview{}, fmt.Errorf("read finding severity counts: %w", err)
	}
	for rows.Next() {
		var severity string
		var count int
		if err := rows.Scan(&severity, &count); err != nil {
			rows.Close()
			return DashboardOverview{}, fmt.Errorf("read finding severity count: %w", err)
		}
		result.BySeverity[severity] = count
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return DashboardOverview{}, fmt.Errorf("iterate finding severity counts: %w", err)
	}
	if err := rows.Close(); err != nil {
		return DashboardOverview{}, fmt.Errorf("close finding severity counts: %w", err)
	}
	result.RecentScans, err = store.ListDashboardScans(ctx, 10)
	if err != nil {
		return DashboardOverview{}, err
	}
	result.UpdatedAtUTC = time.Now().UTC()
	return result, nil
}

func (store *Store) GetDashboardGraph(ctx context.Context, query GraphQuery) (DashboardGraph, error) {
	if len(query.Search) > 256 || !utf8.ValidString(query.Search) {
		return DashboardGraph{}, errors.New("graph search must be valid UTF-8 and at most 256 bytes")
	}
	if query.Limit == 0 {
		query.Limit = 20000
	}
	if query.Limit < 1 || query.Limit > maxGraphNodes || query.Offset < 0 || query.Offset > 1_000_000 {
		return DashboardGraph{}, fmt.Errorf("graph limit must be 1..%d and offset must be 0..1000000", maxGraphNodes)
	}
	if len(query.Types) > 32 {
		return DashboardGraph{}, errors.New("graph type filter supports at most 32 values")
	}
	for index, value := range query.Types {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || len(value) > 64 || !simpleGraphType.MatchString(value) {
			return DashboardGraph{}, fmt.Errorf("graph type filter %d is invalid", index)
		}
		query.Types[index] = value
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DashboardGraph{}, fmt.Errorf("begin dashboard graph snapshot: %w", err)
	}
	defer tx.Rollback()
	where, args := graphWhere(query)
	nodeRows, err := tx.QueryContext(ctx, dashboardNodes+`, visible AS (
		SELECT id FROM dashboard_nodes n `+where+` ORDER BY lower(n.type), lower(n.label), n.id LIMIT ? OFFSET ?
	) SELECT n.id, COALESCE(n.scan_id,''), n.type, n.label, n.confidence, n.metadata, COALESCE(n.first_seen,''), COALESCE(n.last_seen,''),
		COALESCE(f.severity,''), COALESCE(f.status,''), f.cvss, COALESCE(f.source_tool,'')
		FROM dashboard_nodes n LEFT JOIN findings f ON f.id=n.id WHERE n.id IN (SELECT id FROM visible) ORDER BY lower(n.type), lower(n.label), n.id`, append(append([]any(nil), args...), query.Limit+1, query.Offset)...)
	if err != nil {
		return DashboardGraph{}, fmt.Errorf("query dashboard graph nodes: %w", err)
	}
	result := DashboardGraph{Limit: query.Limit, Nodes: make([]DashboardNode, 0, query.Limit)}
	visibleIDs := make(map[string]struct{}, query.Limit)
	for nodeRows.Next() {
		var node DashboardNode
		var confidence, cvss sql.NullFloat64
		var metadata string
		if err := nodeRows.Scan(&node.ID, &node.ScanID, &node.Type, &node.Label, &confidence, &metadata, &node.FirstSeen, &node.LastSeen, &node.Severity, &node.Status, &cvss, &node.SourceTool); err != nil {
			nodeRows.Close()
			return DashboardGraph{}, fmt.Errorf("read dashboard graph node: %w", err)
		}
		if len(result.Nodes) == query.Limit {
			result.More = true
			break
		}
		if confidence.Valid {
			value := confidence.Float64
			node.Confidence = &value
		}
		if cvss.Valid {
			value := cvss.Float64
			node.CVSS = &value
		}
		node.Label = security.Redact(node.Label)
		if node.Type == "finding" {
			node.Status = report.NormalizeFindingLifecycleStatus(node.Status)
		}
		node.Metadata = decodeSafeMetadata(metadata)
		result.Nodes = append(result.Nodes, node)
		visibleIDs[node.ID] = struct{}{}
	}
	if err := nodeRows.Err(); err != nil {
		nodeRows.Close()
		return DashboardGraph{}, fmt.Errorf("iterate dashboard graph nodes: %w", err)
	}
	if err := nodeRows.Close(); err != nil {
		return DashboardGraph{}, fmt.Errorf("close dashboard graph nodes: %w", err)
	}
	if len(visibleIDs) == 0 {
		result.Edges = []DashboardEdge{}
		if err := tx.Commit(); err != nil {
			return DashboardGraph{}, fmt.Errorf("finish dashboard graph snapshot: %w", err)
		}
		return result, nil
	}
	visibleJSON, err := json.Marshal(visibleIDs)
	if err != nil {
		return DashboardGraph{}, fmt.Errorf("encode visible dashboard nodes: %w", err)
	}
	edgeRows, err := tx.QueryContext(ctx, `WITH visible AS (
		SELECT key AS id FROM json_each(?)
	) SELECT e.id, e.source_id, e.target_id, e.type, COALESCE(e.evidence_id,''), e.confidence, e.metadata
		FROM graph_edges e WHERE e.source_id IN (SELECT id FROM visible) AND e.target_id IN (SELECT id FROM visible)
		ORDER BY e.id LIMIT ?`, string(visibleJSON), maxGraphEdges)
	if err != nil {
		return DashboardGraph{}, fmt.Errorf("query dashboard graph edges: %w", err)
	}
	result.Edges = make([]DashboardEdge, 0)
	for edgeRows.Next() {
		var edge DashboardEdge
		var confidence sql.NullFloat64
		var metadata string
		if err := edgeRows.Scan(&edge.ID, &edge.Source, &edge.Target, &edge.Type, &edge.EvidenceID, &confidence, &metadata); err != nil {
			return DashboardGraph{}, fmt.Errorf("read dashboard graph edge: %w", err)
		}
		if _, exists := visibleIDs[edge.Source]; !exists {
			continue
		}
		if _, exists := visibleIDs[edge.Target]; !exists {
			continue
		}
		if confidence.Valid {
			value := confidence.Float64
			edge.Confidence = &value
		}
		edge.Metadata = decodeSafeMetadata(metadata)
		result.Edges = append(result.Edges, edge)
	}
	if err := edgeRows.Err(); err != nil {
		return DashboardGraph{}, fmt.Errorf("iterate dashboard graph edges: %w", err)
	}
	if err := edgeRows.Close(); err != nil {
		return DashboardGraph{}, fmt.Errorf("close dashboard graph edges: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return DashboardGraph{}, fmt.Errorf("finish dashboard graph snapshot: %w", err)
	}
	return result, nil
}

var simpleGraphType = regexp.MustCompile(`^[a-z0-9_-]+$`)

func graphWhere(query GraphQuery) (string, []any) {
	conditions := make([]string, 0, 2)
	args := make([]any, 0, len(query.Types)+1)
	if strings.TrimSpace(query.Search) != "" {
		conditions = append(conditions, "instr(lower(n.label), lower(?)) > 0")
		args = append(args, strings.TrimSpace(query.Search))
	}
	if len(query.Types) > 0 {
		placeholders := make([]string, len(query.Types))
		for index, value := range query.Types {
			placeholders[index] = "?"
			args = append(args, value)
		}
		conditions = append(conditions, "lower(n.type) IN ("+strings.Join(placeholders, ",")+")")
	}
	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}
	return where, args
}

func decodeSafeMetadata(encoded string) map[string]any {
	var value map[string]any
	if err := json.Unmarshal([]byte(encoded), &value); err != nil {
		return map[string]any{}
	}
	return security.RedactMap(value)
}

func (store *Store) ListDashboardScans(ctx context.Context, limit int) ([]ScanSummary, error) {
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > maxDashboardScans {
		return nil, fmt.Errorf("scan list limit must be 1..%d", maxDashboardScans)
	}
	rows, err := store.db.QueryContext(ctx, `SELECT s.id, COALESCE(e.name,''), s.profile_id, COALESCE(s.preset,''), s.status, s.targets_json, s.started_at, s.completed_at FROM scans s LEFT JOIN engagements e ON e.id=s.engagement_id ORDER BY s.started_at DESC, s.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("query dashboard scan history: %w", err)
	}
	defer rows.Close()
	result := make([]ScanSummary, 0)
	for rows.Next() {
		var item ScanSummary
		var targets, started string
		var completed sql.NullString
		if err := rows.Scan(&item.ID, &item.Engagement, &item.Profile, &item.Preset, &item.Status, &targets, &started, &completed); err != nil {
			return nil, fmt.Errorf("read dashboard scan: %w", err)
		}
		item.Engagement = security.Redact(item.Engagement)
		if err := json.Unmarshal([]byte(targets), &item.Targets); err != nil {
			return nil, fmt.Errorf("decode dashboard scan targets")
		}
		for index, target := range item.Targets {
			item.Targets[index] = security.Redact(target)
		}
		item.StartedAt, err = parseTime(started)
		if err != nil {
			return nil, fmt.Errorf("parse dashboard scan started_at: %w", err)
		}
		if completed.Valid {
			parsed, err := parseTime(completed.String)
			if err != nil {
				return nil, fmt.Errorf("parse dashboard scan completed_at: %w", err)
			}
			item.CompletedAt = &parsed
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dashboard scan history: %w", err)
	}
	return result, nil
}

func (store *Store) ListDashboardReports(ctx context.Context, limit int) ([]DashboardReportSummary, error) {
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > maxDashboardScans {
		return nil, fmt.Errorf("report list limit must be 1..%d", maxDashboardScans)
	}
	rows, err := store.db.QueryContext(ctx, `SELECT
		s.id, COALESCE(e.name,''), s.profile_id, COALESCE(s.preset,''), s.status, s.targets_json, s.started_at, s.completed_at,
		COALESCE(json_extract(r.report_json, '$.title'), ''), COALESCE(json_extract(r.report_json, '$.summary'), ''),
		json_extract(r.report_json, '$.generated_at'), COALESCE(json_extract(r.report_json, '$.execution_status'), ''),
		json_extract(r.report_json, '$.coverage'), json_extract(r.report_json, '$.limitations'), json_extract(r.report_json, '$.tool_versions'),
		COALESCE(json_array_length(r.report_json, '$.assets'), 0), COALESCE(json_array_length(r.report_json, '$.findings'), 0), COALESCE(json_array_length(r.report_json, '$.evidence'), 0)
		FROM scan_reports r JOIN scans s ON s.id=r.scan_id LEFT JOIN engagements e ON e.id=s.engagement_id
		ORDER BY r.updated_at DESC, s.started_at DESC, s.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("query dashboard reports: %w", err)
	}
	defer rows.Close()
	result := make([]DashboardReportSummary, 0)
	for rows.Next() {
		var item DashboardReportSummary
		var targets, started string
		var completed, generated, coverage, limitations, toolVersions sql.NullString
		var executionStatus string
		if err := rows.Scan(
			&item.Scan.ID, &item.Scan.Engagement, &item.Scan.Profile, &item.Scan.Preset, &item.Scan.Status, &targets, &started, &completed,
			&item.Title, &item.Summary, &generated, &executionStatus, &coverage, &limitations, &toolVersions,
			&item.AssetCount, &item.FindingCount, &item.EvidenceCount,
		); err != nil {
			return nil, fmt.Errorf("read dashboard report summary: %w", err)
		}
		item.Scan.Engagement = security.Redact(item.Scan.Engagement)
		item.Title = security.Redact(item.Title)
		item.Summary = security.Redact(item.Summary)
		if err := json.Unmarshal([]byte(targets), &item.Scan.Targets); err != nil {
			return nil, fmt.Errorf("decode dashboard report targets")
		}
		for index, target := range item.Scan.Targets {
			item.Scan.Targets[index] = security.Redact(target)
		}
		item.Scan.StartedAt, err = parseTime(started)
		if err != nil {
			return nil, fmt.Errorf("parse dashboard report started_at: %w", err)
		}
		if completed.Valid {
			parsed, err := parseTime(completed.String)
			if err != nil {
				return nil, fmt.Errorf("parse dashboard report completed_at: %w", err)
			}
			item.Scan.CompletedAt = &parsed
		}
		if generated.Valid {
			parsed, err := parseTime(generated.String)
			if err != nil {
				return nil, fmt.Errorf("parse dashboard report generated_at: %w", err)
			}
			if !parsed.IsZero() {
				item.GeneratedAt = &parsed
			}
		}
		item.ExecutionStatus = report.ExecutionStatus(executionStatus)
		if coverage.Valid && coverage.String != "null" {
			var value report.CoverageSummary
			if err := json.Unmarshal([]byte(coverage.String), &value); err != nil {
				return nil, fmt.Errorf("decode dashboard report coverage")
			}
			item.Coverage = &value
		}
		if limitations.Valid && limitations.String != "null" {
			if err := json.Unmarshal([]byte(limitations.String), &item.Limitations); err != nil {
				return nil, fmt.Errorf("decode dashboard report limitations")
			}
		}
		for index, limitation := range item.Limitations {
			item.Limitations[index] = security.Redact(limitation)
		}
		if toolVersions.Valid && toolVersions.String != "null" {
			if err := json.Unmarshal([]byte(toolVersions.String), &item.ToolVersions); err != nil {
				return nil, fmt.Errorf("decode dashboard report tool versions")
			}
			for tool, version := range item.ToolVersions {
				item.ToolVersions[tool] = security.Redact(version)
			}
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dashboard reports: %w", err)
	}
	return result, nil
}

func (store *Store) ListDashboardTimeline(ctx context.Context, limit int) ([]DashboardTimelineEvent, error) {
	if limit == 0 {
		limit = 200
	}
	if limit < 1 || limit > 1000 {
		return nil, errors.New("timeline limit must be between 1 and 1000")
	}
	query := dashboardNodes + ` SELECT id, event_at, event_type, entity_type, entity_id, label, scan_id, details FROM (
		SELECT id, started_at AS event_at, 'scan' AS event_type, 'scan' AS entity_type, id AS entity_id, profile_id AS label, id AS scan_id, status AS details FROM scans
		UNION ALL
		SELECT id || ':first', first_seen AS event_at, 'asset' AS event_type, type AS entity_type, id AS entity_id, label, COALESCE(scan_id,'') AS scan_id, 'First observed' AS details FROM dashboard_nodes WHERE first_seen IS NOT NULL AND (lower(type)<>'finding' OR json_extract(metadata, '$.canonical_id') IS NULL)
		UNION ALL
		SELECT h.id, h.observed_at AS event_at, 'finding' AS event_type, 'finding' AS entity_type, h.identity_id AS entity_id, COALESCE(json_extract(h.snapshot_json, '$.title'), h.identity_id) AS label, h.scan_id, 'Status: ' || h.status AS details FROM finding_history h
		UNION ALL
		SELECT id || ':last', last_seen AS event_at, 'changed' AS event_type, type AS entity_type, id AS entity_id, label, COALESCE(scan_id,'') AS scan_id, 'Last observed' AS details FROM dashboard_nodes WHERE last_seen IS NOT NULL AND last_seen<>first_seen
		UNION ALL
		SELECT id || ':edge', first_seen AS event_at, 'relationship' AS event_type, type AS entity_type, id AS entity_id, source_id || ' → ' || target_id AS label, COALESCE((SELECT scan_id FROM graph_nodes WHERE id=source_id), '') AS scan_id, 'Relationship recorded' AS details FROM graph_edges WHERE first_seen IS NOT NULL
	) ORDER BY event_at DESC, id DESC LIMIT ?`
	rows, err := store.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("query dashboard timeline: %w", err)
	}
	defer rows.Close()
	result := make([]DashboardTimelineEvent, 0)
	for rows.Next() {
		var item DashboardTimelineEvent
		var timestamp sql.NullString
		if err := rows.Scan(&item.ID, &timestamp, &item.EventType, &item.EntityType, &item.EntityID, &item.Label, &item.ScanID, &item.Details); err != nil {
			return nil, fmt.Errorf("read dashboard timeline event: %w", err)
		}
		if timestamp.Valid && timestamp.String != "" {
			parsed, parseErr := parseTime(timestamp.String)
			if parseErr != nil {
				return nil, fmt.Errorf("parse dashboard timeline timestamp: %w", parseErr)
			}
			item.Timestamp = &parsed
		}
		item.Label, item.Details = security.Redact(item.Label), security.Redact(item.Details)
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dashboard timeline: %w", err)
	}
	return result, nil
}

func (store *Store) GetDashboardEvidence(ctx context.Context, id string) (DashboardEvidence, error) {
	if !stableIDPattern.MatchString(id) {
		return DashboardEvidence{}, errors.New("evidence ID is invalid")
	}
	var item DashboardEvidence
	var hostID, serviceID, source, content, hash sql.NullString
	var created string
	var metadata string
	err := store.db.QueryRowContext(ctx, dashboardDetailIDs+` SELECT e.id, e.scan_id, e.host_id, e.service_id, e.kind, e.source_tool,
		CASE WHEN s.id IS NULL THEN e.content END, CASE WHEN s.id IS NULL THEN e.sha256 END, e.created_at,
		CASE WHEN s.id IS NULL THEN COALESCE(n.metadata,'{}') ELSE '{}' END
		FROM evidence e LEFT JOIN graph_nodes n ON n.id=e.id AND n.type='evidence' LEFT JOIN sensitive_ids s ON s.id=e.id WHERE e.id=?1`, id).
		Scan(&item.ID, &item.ScanID, &hostID, &serviceID, &item.Kind, &source, &content, &hash, &created, &metadata)
	if err != nil {
		return DashboardEvidence{}, err
	}
	item.HostID, item.ServiceID = hostID.String, serviceID.String
	item.Source, item.Content, item.SHA256 = source.String, content.String, hash.String
	item.Content = security.Redact(item.Content)
	item.Source = security.Redact(item.Source)
	item.Metadata = decodeSafeMetadata(metadata)
	item.CreatedAt, err = parseTime(created)
	if err != nil {
		return DashboardEvidence{}, fmt.Errorf("parse evidence created_at: %w", err)
	}
	return item, nil
}

func (store *Store) SaveDashboardNote(ctx context.Context, input DashboardNote) (DashboardNote, error) {
	input.Title = strings.TrimSpace(input.Title)
	updating := input.ID != ""
	if input.ID != "" && !stableIDPattern.MatchString(input.ID) {
		return DashboardNote{}, errors.New("note ID is invalid")
	}
	if input.Title == "" || len(input.Title) > maxNoteTitleBytes || !utf8.ValidString(input.Title) || strings.ContainsRune(input.Title, '\x00') {
		return DashboardNote{}, fmt.Errorf("note title must be valid UTF-8, non-empty, and at most %d bytes", maxNoteTitleBytes)
	}
	if len(input.Content) > maxNoteContentBytes || !utf8.ValidString(input.Content) || strings.ContainsRune(input.Content, '\x00') {
		return DashboardNote{}, fmt.Errorf("note content must be valid UTF-8 and at most %d bytes", maxNoteContentBytes)
	}
	if len(input.Tags) > 32 {
		return DashboardNote{}, errors.New("a note may have at most 32 tags")
	}
	input.Title = security.Redact(input.Title)
	input.Content = security.Redact(input.Content)
	if len(input.Title) > maxNoteTitleBytes || len(input.Content) > maxNoteContentBytes {
		return DashboardNote{}, errors.New("redacted note exceeds its size limit")
	}
	input.Tags = normalizeDashboardTags(input.Tags)
	if input.ID == "" {
		id, err := newID()
		if err != nil {
			return DashboardNote{}, fmt.Errorf("generate note ID: %w", err)
		}
		input.ID = id
	}
	links := extractWikiLinks(input.Content)
	filteredLinks := links[:0]
	for _, target := range links {
		if !strings.EqualFold(target, input.Title) {
			filteredLinks = append(filteredLinks, target)
		}
	}
	links = filteredLinks
	if len(links) > maxDashboardNoteReferences {
		return DashboardNote{}, fmt.Errorf("note may have at most %d wiki links", maxDashboardNoteReferences)
	}
	now := time.Now().UTC()
	tagsJSON, err := json.Marshal(input.Tags)
	if err != nil {
		return DashboardNote{}, fmt.Errorf("encode note tags: %w", err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return DashboardNote{}, fmt.Errorf("begin note save: %w", err)
	}
	defer tx.Rollback()
	var created string
	err = tx.QueryRowContext(ctx, `SELECT created_at FROM notes WHERE id=?`, input.ID).Scan(&created)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return DashboardNote{}, fmt.Errorf("read existing note: %w", err)
	}
	if errors.Is(err, sql.ErrNoRows) {
		if updating {
			return DashboardNote{}, sql.ErrNoRows
		}
		created = formatTime(now)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO notes(id, project_id, title, content, created_at, updated_at) VALUES (?, NULL, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET title=excluded.title, content=excluded.content, updated_at=excluded.updated_at`, input.ID, input.Title, input.Content, created, formatTime(now)); err != nil {
		return DashboardNote{}, fmt.Errorf("upsert note: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM note_tags WHERE note_id=?`, input.ID); err != nil {
		return DashboardNote{}, fmt.Errorf("replace note tags: %w", err)
	}
	for _, tag := range input.Tags {
		id := deterministicID("note-tag", input.ID+"\x00"+strings.ToLower(tag))
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_tags(id, note_id, tag) VALUES (?, ?, ?)`, id, input.ID, tag); err != nil {
			return DashboardNote{}, fmt.Errorf("save note tag: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM note_links WHERE note_id=?`, input.ID); err != nil {
		return DashboardNote{}, fmt.Errorf("replace note links: %w", err)
	}
	for _, target := range links {
		linkType, targetID := "reference", strings.ToLower(target)
		var existingID string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM notes WHERE lower(title)=lower(?) AND id<>? ORDER BY updated_at DESC LIMIT 1`, target, input.ID).Scan(&existingID); err == nil {
			linkType, targetID = "note", existingID
		} else if !errors.Is(err, sql.ErrNoRows) {
			return DashboardNote{}, fmt.Errorf("resolve linked note: %w", err)
		}
		linkID := deterministicID("note-link", input.ID+"\x00"+linkType+"\x00"+targetID)
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_links(id, note_id, target_type, target_id, created_at) VALUES (?, ?, ?, ?, ?)`, linkID, input.ID, linkType, targetID, formatTime(now)); err != nil {
			return DashboardNote{}, fmt.Errorf("save note link: %w", err)
		}
	}
	var revision int
	var previousTitle, previousContent, previousTags sql.NullString
	var previousTitleLength, previousContentLength, previousTagsLength int
	err = tx.QueryRowContext(ctx, `SELECT revision,
		CASE WHEN length(CAST(title AS BLOB)) <= ? THEN title ELSE NULL END,
		CASE WHEN length(CAST(content AS BLOB)) <= ? THEN content ELSE NULL END,
		CASE WHEN length(CAST(tags_json AS BLOB)) <= ? THEN tags_json ELSE NULL END,
		length(CAST(title AS BLOB)), length(CAST(content AS BLOB)), length(CAST(tags_json AS BLOB))
		FROM note_versions WHERE note_id=? ORDER BY revision DESC LIMIT 1`, maxNoteTitleBytes, maxNoteContentBytes, maxNoteTagsJSONBytes, input.ID).
		Scan(&revision, &previousTitle, &previousContent, &previousTags, &previousTitleLength, &previousContentLength, &previousTagsLength)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return DashboardNote{}, fmt.Errorf("read note history: %w", err)
	}
	if errors.Is(err, sql.ErrNoRows) {
		revision = 1
	} else {
		if !previousTitle.Valid || !previousContent.Valid || !previousTags.Valid || previousTitleLength > maxNoteTitleBytes || previousContentLength > maxNoteContentBytes || previousTagsLength > maxNoteTagsJSONBytes {
			return DashboardNote{}, errors.New("stored note history size is invalid")
		}
		if previousTitle.String == input.Title && previousContent.String == input.Content && previousTags.String == string(tagsJSON) {
			revision = 0
		} else {
			revision++
		}
	}
	if revision > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_versions(note_id, revision, title, content, tags_json, updated_at) VALUES (?, ?, ?, ?, ?, ?)`, input.ID, revision, input.Title, input.Content, string(tagsJSON), formatTime(now)); err != nil {
			return DashboardNote{}, fmt.Errorf("save note history: %w", err)
		}
	}
	noteNodeID := "note-" + input.ID
	noteMetadata := jsonString(map[string]any{"tags": input.Tags, "source": "user-note"})
	if _, err := tx.ExecContext(ctx, `INSERT INTO graph_nodes(id, project_id, scan_id, type, label, confidence, metadata, first_seen, last_seen) VALUES (?, NULL, NULL, 'note', ?, 1, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET type='note', label=excluded.label, metadata=excluded.metadata, last_seen=excluded.last_seen`, noteNodeID, input.Title, noteMetadata, created, formatTime(now)); err != nil {
		return DashboardNote{}, fmt.Errorf("upsert note graph node: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_edges WHERE source_id=?`, noteNodeID); err != nil {
		return DashboardNote{}, fmt.Errorf("replace note graph links: %w", err)
	}
	for _, target := range links {
		var targetNodeID string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM graph_nodes WHERE lower(label)=lower(?) AND id<>? ORDER BY COALESCE(last_seen,'') DESC, id LIMIT 1`, target, noteNodeID).Scan(&targetNodeID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				targetNodeID = deterministicID("reference", strings.ToLower(target))
				stubMetadata := jsonString(map[string]any{"source": "markdown-wikilink", "resolution": "unresolved-reference"})
				if _, insertErr := tx.ExecContext(ctx, `INSERT INTO graph_nodes(id, project_id, scan_id, type, label, metadata, first_seen, last_seen) VALUES (?, NULL, NULL, 'reference', ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET type='reference', label=excluded.label, metadata=excluded.metadata, last_seen=excluded.last_seen`, targetNodeID, security.Redact(target), stubMetadata, created, formatTime(now)); insertErr != nil {
					return DashboardNote{}, fmt.Errorf("create linked reference node: %w", insertErr)
				}
			} else {
				return DashboardNote{}, fmt.Errorf("resolve linked graph node: %w", err)
			}
		}
		edgeID := deterministicID("note-edge", input.ID+"\x00"+targetNodeID)
		metadata := jsonString(map[string]any{"source": "markdown-wikilink", "confidence_basis": "explicit user-authored link"})
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_edges(id, source_id, target_id, type, confidence, first_seen, last_seen, metadata) VALUES (?, ?, ?, 'RELATED_TO', 1, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET source_id=excluded.source_id, target_id=excluded.target_id, type=excluded.type, confidence=excluded.confidence, last_seen=excluded.last_seen, metadata=excluded.metadata`, edgeID, noteNodeID, targetNodeID, created, formatTime(now), metadata); err != nil {
			return DashboardNote{}, fmt.Errorf("save note graph link: %w", err)
		}
	}
	// Resolve older [[title]] references when a note with that title is created.
	incomingRows, err := tx.QueryContext(ctx, `SELECT note_id FROM note_links WHERE target_type='reference' AND lower(target_id)=lower(?) AND note_id<>? ORDER BY note_id`, input.Title, input.ID)
	if err != nil {
		return DashboardNote{}, fmt.Errorf("query incoming note links: %w", err)
	}
	incoming := make([]string, 0)
	for incomingRows.Next() {
		var sourceNoteID string
		if err := incomingRows.Scan(&sourceNoteID); err != nil {
			incomingRows.Close()
			return DashboardNote{}, fmt.Errorf("read incoming note link: %w", err)
		}
		incoming = append(incoming, sourceNoteID)
	}
	if err := incomingRows.Err(); err != nil {
		incomingRows.Close()
		return DashboardNote{}, fmt.Errorf("iterate incoming note links: %w", err)
	}
	if err := incomingRows.Close(); err != nil {
		return DashboardNote{}, fmt.Errorf("close incoming note links: %w", err)
	}
	for _, sourceNoteID := range incoming {
		sourceNodeID := "note-" + sourceNoteID
		stubID := deterministicID("reference", strings.ToLower(input.Title))
		if _, err := tx.ExecContext(ctx, `DELETE FROM graph_edges WHERE source_id=? AND target_id=?`, sourceNodeID, stubID); err != nil {
			return DashboardNote{}, fmt.Errorf("replace unresolved note edge: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE note_links SET target_type='note', target_id=? WHERE note_id=? AND target_type='reference' AND lower(target_id)=lower(?)`, input.ID, sourceNoteID, input.Title); err != nil {
			return DashboardNote{}, fmt.Errorf("resolve incoming note link: %w", err)
		}
		edgeID := deterministicID("note-edge", sourceNoteID+"\x00"+noteNodeID)
		metadata := jsonString(map[string]any{"source": "markdown-wikilink", "confidence_basis": "explicit user-authored link"})
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_edges(id, source_id, target_id, type, confidence, first_seen, last_seen, metadata) VALUES (?, ?, ?, 'RELATED_TO', 1, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET last_seen=excluded.last_seen`, edgeID, sourceNodeID, noteNodeID, formatTime(now), formatTime(now), metadata); err != nil {
			return DashboardNote{}, fmt.Errorf("create resolved note edge: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_nodes WHERE type='reference' AND NOT EXISTS (SELECT 1 FROM note_links WHERE target_type='reference' AND lower(target_id)=lower(graph_nodes.label))`); err != nil {
		return DashboardNote{}, fmt.Errorf("remove resolved reference node: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return DashboardNote{}, fmt.Errorf("commit note save: %w", err)
	}
	input.Links, input.Backlinks = links, []string{}
	input.CreatedAt, input.UpdatedAt = now, now
	return store.getDashboardNote(ctx, input.ID)
}

func normalizeDashboardTags(tags []string) []string {
	seen := make(map[string]struct{}, len(tags))
	result := make([]string, 0, len(tags))
	for _, tag := range tags {
		tag = strings.TrimSpace(security.Redact(tag))
		if tag == "" || len(tag) > 64 || !utf8.ValidString(tag) || strings.ContainsRune(tag, '\x00') {
			continue
		}
		key := strings.ToLower(tag)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, tag)
	}
	sort.Slice(result, func(i, j int) bool { return strings.ToLower(result[i]) < strings.ToLower(result[j]) })
	return result
}

func extractWikiLinks(content string) []string {
	seen := make(map[string]struct{})
	result := make([]string, 0)
	for _, match := range wikiLinkPattern.FindAllStringSubmatch(content, -1) {
		target := strings.TrimSpace(match[1])
		if target == "" || len(target) > 128 || !utf8.ValidString(target) || strings.ContainsRune(target, '\x00') {
			continue
		}
		key := strings.ToLower(target)
		if _, exists := seen[key]; exists {
			continue
		}
		if len(result) >= maxDashboardNoteReferences {
			return append(result, target)
		}
		seen[key] = struct{}{}
		result = append(result, target)
	}
	return result
}

func deterministicID(namespace, value string) string {
	hash := sha256.Sum256([]byte(namespace + "\x00" + value))
	return namespace + "-" + hex.EncodeToString(hash[:16])
}

func (store *Store) ListDashboardNotes(ctx context.Context, search string, limit int) ([]DashboardNote, error) {
	if !utf8.ValidString(search) || len(search) > 256 {
		return nil, errors.New("note search must be valid UTF-8 and at most 256 bytes")
	}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > maxDashboardNotes {
		return nil, fmt.Errorf("note list limit must be 1..%d", maxDashboardNotes)
	}
	var oversized int
	if err := store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notes WHERE length(CAST(id AS BLOB)) > 128 OR length(CAST(title AS BLOB)) > ? OR length(CAST(content AS BLOB)) > ? OR length(CAST(created_at AS BLOB)) > 64 OR length(CAST(updated_at AS BLOB)) > 64)`, maxNoteTitleBytes, maxNoteContentBytes).Scan(&oversized); err != nil {
		return nil, fmt.Errorf("check dashboard note sizes: %w", err)
	}
	if oversized != 0 {
		return nil, errors.New("stored dashboard note size is invalid")
	}
	query := `SELECT CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE NULL END,
		CASE WHEN length(CAST(title AS BLOB)) <= ? THEN title ELSE NULL END,
		CASE WHEN length(CAST(content AS BLOB)) <= ? THEN content ELSE NULL END,
		CASE WHEN length(CAST(created_at AS BLOB)) <= 64 THEN created_at ELSE NULL END,
		CASE WHEN length(CAST(updated_at AS BLOB)) <= 64 THEN updated_at ELSE NULL END,
		length(CAST(id AS BLOB)), length(CAST(title AS BLOB)), length(CAST(content AS BLOB)), length(CAST(created_at AS BLOB)), length(CAST(updated_at AS BLOB)) FROM notes`
	args := []any{maxNoteTitleBytes, maxNoteContentBytes}
	if strings.TrimSpace(search) != "" {
		query += ` WHERE length(CAST(title AS BLOB)) <= ? AND length(CAST(content AS BLOB)) <= ? AND length(CAST(created_at AS BLOB)) <= 64 AND length(CAST(updated_at AS BLOB)) <= 64 AND (instr(lower(title),lower(?))>0 OR instr(lower(content),lower(?))>0)`
		args = append(args, maxNoteTitleBytes, maxNoteContentBytes, strings.TrimSpace(search), strings.TrimSpace(search))
	}
	query += ` ORDER BY CASE WHEN length(CAST(updated_at AS BLOB)) <= 64 THEN updated_at ELSE '' END DESC,
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE '' END LIMIT ?`
	args = append(args, limit)
	rows, err := store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query dashboard notes: %w", err)
	}
	defer rows.Close()
	result := make([]DashboardNote, 0)
	for rows.Next() {
		var note DashboardNote
		var noteID, title, content, createdAt, updatedAt sql.NullString
		var idLength, titleLength, contentLength, createdLength, updatedLength int
		if err := rows.Scan(&noteID, &title, &content, &createdAt, &updatedAt, &idLength, &titleLength, &contentLength, &createdLength, &updatedLength); err != nil {
			return nil, fmt.Errorf("read dashboard note: %w", err)
		}
		if !noteID.Valid || idLength < 1 || idLength > 128 || !stableIDPattern.MatchString(noteID.String) || titleLength < 1 || titleLength > maxNoteTitleBytes || contentLength < 0 || contentLength > maxNoteContentBytes || createdLength < 1 || createdLength > 64 || updatedLength < 1 || updatedLength > 64 || !title.Valid || !content.Valid || !createdAt.Valid || !updatedAt.Valid {
			return nil, errors.New("stored dashboard note size is invalid")
		}
		note.ID = noteID.String
		note.Title, note.Content = security.Redact(title.String), security.Redact(content.String)
		if len(note.Title) > maxNoteTitleBytes || len(note.Content) > maxNoteContentBytes {
			return nil, errors.New("redacted dashboard note exceeds its size limit")
		}
		note.CreatedAt, err = parseTime(createdAt.String)
		if err != nil {
			return nil, fmt.Errorf("parse note created_at: %w", err)
		}
		note.UpdatedAt, err = parseTime(updatedAt.String)
		if err != nil {
			return nil, fmt.Errorf("parse note updated_at: %w", err)
		}
		result = append(result, note)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dashboard notes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close dashboard notes: %w", err)
	}
	for index := range result {
		if err := store.enrichDashboardNote(ctx, &result[index]); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (store *Store) ListDashboardNotesForExport(ctx context.Context) ([]DashboardNote, error) {
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin note export snapshot: %w", err)
	}
	defer tx.Rollback()
	var oversized int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notes WHERE length(CAST(id AS BLOB)) > 128 OR length(CAST(title AS BLOB)) > ? OR length(CAST(content AS BLOB)) > ? OR length(CAST(created_at AS BLOB)) > 64 OR length(CAST(updated_at AS BLOB)) > 64)`, maxNoteTitleBytes, maxNoteContentBytes).Scan(&oversized); err != nil {
		return nil, fmt.Errorf("check note export sizes: %w", err)
	}
	if oversized != 0 {
		return nil, fmt.Errorf("%w: note field size", ErrDashboardNoteExportLimit)
	}
	var tooManyNotes int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notes LIMIT 1 OFFSET ?)`, maxNoteExportCount).Scan(&tooManyNotes); err != nil {
		return nil, fmt.Errorf("check note count for export: %w", err)
	}
	if tooManyNotes != 0 {
		return nil, fmt.Errorf("%w: note count", ErrDashboardNoteExportLimit)
	}
	var rawNoteBytes int64
	if err := tx.QueryRowContext(ctx, `WITH export_notes AS (SELECT id FROM notes
		ORDER BY CASE WHEN length(CAST(title AS BLOB)) <= ? THEN lower(title) ELSE '' END,
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE '' END LIMIT ?)
		SELECT COALESCE(SUM(length(CAST(n.title AS BLOB)) + length(CAST(n.content AS BLOB))), 0)
		FROM notes n JOIN export_notes e ON e.id=n.id`, maxNoteTitleBytes, maxNoteExportCount).Scan(&rawNoteBytes); err != nil {
		return nil, fmt.Errorf("check raw note export bytes: %w", err)
	}
	if rawNoteBytes < 0 || rawNoteBytes > maxNoteExportBytes {
		return nil, fmt.Errorf("%w: raw note bytes", ErrDashboardNoteExportLimit)
	}
	rows, err := tx.QueryContext(ctx, `SELECT
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE NULL END,
		CASE WHEN length(CAST(title AS BLOB)) <= ? THEN title ELSE NULL END,
		CASE WHEN length(CAST(content AS BLOB)) <= ? THEN content ELSE NULL END,
		CASE WHEN length(CAST(created_at AS BLOB)) <= 64 THEN created_at ELSE NULL END,
		CASE WHEN length(CAST(updated_at AS BLOB)) <= 64 THEN updated_at ELSE NULL END,
		length(CAST(id AS BLOB)), length(CAST(title AS BLOB)), length(CAST(content AS BLOB)), length(CAST(created_at AS BLOB)), length(CAST(updated_at AS BLOB))
		FROM notes ORDER BY CASE WHEN length(CAST(title AS BLOB)) <= ? THEN lower(title) ELSE '' END,
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE '' END LIMIT ?`, maxNoteTitleBytes, maxNoteContentBytes, maxNoteTitleBytes, maxNoteExportCount)
	if err != nil {
		return nil, fmt.Errorf("query notes for export: %w", err)
	}
	defer rows.Close()
	result := make([]DashboardNote, 0)
	totalBytes := 0
	for rows.Next() {
		var note DashboardNote
		var noteID, title, content, created, updated sql.NullString
		var idLength, titleLength, contentLength, createdLength, updatedLength int
		if err := rows.Scan(&noteID, &title, &content, &created, &updated, &idLength, &titleLength, &contentLength, &createdLength, &updatedLength); err != nil {
			return nil, fmt.Errorf("read note for export: %w", err)
		}
		if len(result) >= maxNoteExportCount || idLength < 1 || idLength > 128 || titleLength < 1 || titleLength > maxNoteTitleBytes || contentLength < 0 || contentLength > maxNoteContentBytes || createdLength < 1 || createdLength > 64 || updatedLength < 1 || updatedLength > 64 || !noteID.Valid || !title.Valid || !content.Valid || !created.Valid || !updated.Valid || !stableIDPattern.MatchString(noteID.String) {
			return nil, fmt.Errorf("%w: note count or size", ErrDashboardNoteExportLimit)
		}
		note.ID = noteID.String
		note.Title, note.Content = security.Redact(title.String), security.Redact(content.String)
		if len(note.Title) > maxNoteTitleBytes || len(note.Content) > maxNoteContentBytes {
			return nil, fmt.Errorf("%w: redacted note size", ErrDashboardNoteExportLimit)
		}
		totalBytes += len(note.Title) + len(note.Content)
		if totalBytes > maxNoteExportBytes {
			return nil, fmt.Errorf("%w: redacted archive size", ErrDashboardNoteExportLimit)
		}
		note.CreatedAt, err = parseTime(created.String)
		if err != nil {
			return nil, fmt.Errorf("parse exported note created_at: %w", err)
		}
		note.UpdatedAt, err = parseTime(updated.String)
		if err != nil {
			return nil, fmt.Errorf("parse exported note updated_at: %w", err)
		}
		result = append(result, note)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate notes for export: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close notes for export: %w", err)
	}
	if len(result) == 0 {
		return result, nil
	}
	ids := make(map[string]int, len(result))
	for index := range result {
		ids[result[index].ID] = index
		result[index].Tags = []string{}
	}
	var excessiveTagNote int
	if err := tx.QueryRowContext(ctx, `WITH export_notes AS (SELECT id FROM notes
		ORDER BY CASE WHEN length(CAST(title AS BLOB)) <= ? THEN lower(title) ELSE '' END,
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE '' END LIMIT ?)
		SELECT EXISTS(SELECT 1 FROM export_notes n WHERE EXISTS(SELECT 1 FROM note_tags t WHERE t.note_id=n.id LIMIT 1 OFFSET 32))`, maxNoteTitleBytes, maxNoteExportCount).Scan(&excessiveTagNote); err != nil {
		return nil, fmt.Errorf("check note export tag counts: %w", err)
	}
	if excessiveTagNote != 0 {
		return nil, fmt.Errorf("%w: note tag count", ErrDashboardNoteExportLimit)
	}
	tagRows, err := tx.QueryContext(ctx, `WITH export_notes AS (SELECT id FROM notes
		ORDER BY CASE WHEN length(CAST(title AS BLOB)) <= ? THEN lower(title) ELSE '' END,
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE '' END LIMIT ?)
		SELECT t.note_id, CASE WHEN length(CAST(t.tag AS BLOB)) <= 64 THEN t.tag ELSE NULL END, length(CAST(t.tag AS BLOB))
		FROM note_tags t JOIN export_notes n ON n.id=t.note_id
		ORDER BY t.note_id, CASE WHEN length(CAST(t.tag AS BLOB)) <= 64 THEN lower(t.tag) ELSE '' END, t.rowid LIMIT ?`, maxNoteTitleBytes, maxNoteExportCount, maxNoteExportCount*32+1)
	if err != nil {
		return nil, fmt.Errorf("query note tags for export: %w", err)
	}
	for tagRows.Next() {
		var noteID string
		var tag sql.NullString
		var tagLength int
		if err := tagRows.Scan(&noteID, &tag, &tagLength); err != nil {
			return nil, fmt.Errorf("read exported note tag: %w", err)
		}
		if index, exists := ids[noteID]; exists {
			redactedTag := security.Redact(tag.String)
			if !tag.Valid || tagLength < 1 || tagLength > 64 || len(redactedTag) > 64 || len(result[index].Tags) >= 32 {
				return nil, fmt.Errorf("%w: note tag size or count", ErrDashboardNoteExportLimit)
			}
			totalBytes += len(redactedTag)
			if totalBytes > maxNoteExportBytes {
				return nil, fmt.Errorf("%w: redacted archive size", ErrDashboardNoteExportLimit)
			}
			result[index].Tags = append(result[index].Tags, redactedTag)
		}
	}
	if err := tagRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate note tags for export: %w", err)
	}
	if err := tagRows.Close(); err != nil {
		return nil, fmt.Errorf("close note tags for export: %w", err)
	}
	var tooManyAttachments int
	if err := tx.QueryRowContext(ctx, `WITH export_notes AS (SELECT id FROM notes
		ORDER BY CASE WHEN length(CAST(title AS BLOB)) <= ? THEN lower(title) ELSE '' END,
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE '' END LIMIT ?)
		SELECT EXISTS(SELECT 1 FROM note_attachments a JOIN export_notes n ON n.id=a.note_id LIMIT 1 OFFSET ?)`, maxNoteTitleBytes, maxNoteExportCount, maxNoteExportFiles).Scan(&tooManyAttachments); err != nil {
		return nil, fmt.Errorf("check note attachment export count: %w", err)
	}
	if tooManyAttachments != 0 {
		return nil, fmt.Errorf("%w: raw attachment count", ErrDashboardNoteExportLimit)
	}
	var rawAttachmentBytes int64
	if err := tx.QueryRowContext(ctx, `WITH export_notes AS (SELECT id FROM notes
		ORDER BY CASE WHEN length(CAST(title AS BLOB)) <= ? THEN lower(title) ELSE '' END,
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE '' END LIMIT ?)
		SELECT COALESCE(SUM(length(CAST(a.content AS BLOB))), 0)
		FROM note_attachments a JOIN export_notes n ON n.id=a.note_id`, maxNoteTitleBytes, maxNoteExportCount).Scan(&rawAttachmentBytes); err != nil {
		return nil, fmt.Errorf("check raw note attachment export bytes: %w", err)
	}
	if rawAttachmentBytes < 0 || rawAttachmentBytes > maxNoteExportBytes {
		return nil, fmt.Errorf("%w: raw attachment bytes", ErrDashboardNoteExportLimit)
	}
	attachmentRows, err := tx.QueryContext(ctx, `WITH export_notes AS (SELECT id FROM notes
		ORDER BY CASE WHEN length(CAST(title AS BLOB)) <= ? THEN lower(title) ELSE '' END,
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE '' END LIMIT ?)
		SELECT a.note_id, CASE WHEN length(CAST(a.id AS BLOB)) <= 128 THEN a.id ELSE NULL END,
			CASE WHEN length(CAST(a.filename AS BLOB)) <= 255 THEN a.filename ELSE NULL END,
			CASE WHEN length(CAST(a.content_type AS BLOB)) <= 128 THEN a.content_type ELSE NULL END,
			a.size,
			CASE WHEN length(CAST(a.sha256 AS BLOB)) <= 64 THEN a.sha256 ELSE NULL END,
			CASE WHEN length(CAST(a.created_at AS BLOB)) <= 64 THEN a.created_at ELSE NULL END,
			length(CAST(a.content AS BLOB)), CASE WHEN length(CAST(a.content AS BLOB)) <= ? THEN a.content ELSE NULL END,
			length(CAST(a.id AS BLOB)), length(CAST(a.sha256 AS BLOB)), length(CAST(a.created_at AS BLOB))
		FROM note_attachments a JOIN export_notes n ON n.id=a.note_id
		ORDER BY a.note_id, CASE WHEN length(CAST(a.filename AS BLOB)) <= 255 THEN lower(a.filename) ELSE '' END,
		CASE WHEN length(CAST(a.filename AS BLOB)) <= 255 THEN a.filename ELSE '' END LIMIT ?`, maxNoteTitleBytes, maxNoteExportCount, MaxDashboardAttachmentBytes, maxNoteExportFiles)
	if err != nil {
		return nil, fmt.Errorf("query note attachments for export: %w", err)
	}
	defer attachmentRows.Close()
	attachmentCount := 0
	for attachmentRows.Next() {
		var noteID string
		var attachment DashboardAttachmentInfo
		var id, filename, contentType, hashValue, created sql.NullString
		var contentLength, idLength, hashLength, createdLength int
		if err := attachmentRows.Scan(&noteID, &id, &filename, &contentType, &attachment.Size, &hashValue, &created, &contentLength, &attachment.Content, &idLength, &hashLength, &createdLength); err != nil {
			return nil, fmt.Errorf("read note attachment for export: %w", err)
		}
		index, exists := ids[noteID]
		if !exists {
			continue
		}
		attachmentCount++
		if attachmentCount > maxNoteExportFiles || !id.Valid || !stableIDPattern.MatchString(id.String) || idLength > 128 || !filename.Valid || !contentType.Valid || !hashValue.Valid || !created.Valid || !validDashboardAttachmentFilename(filename.String) || len(contentType.String) < 1 || len(contentType.String) > 128 || !validStoredAttachmentSHA256(hashValue.String) || hashLength != 64 || createdLength < 1 || createdLength > 64 || attachment.Size < 1 || attachment.Size > MaxDashboardAttachmentBytes || contentLength < 1 || contentLength > MaxDashboardAttachmentBytes {
			return nil, fmt.Errorf("%w: attachment count or size", ErrDashboardNoteExportLimit)
		}
		if attachment.Size != contentLength || contentLength != len(attachment.Content) {
			return nil, fmt.Errorf("stored note attachment size does not match its content")
		}
		attachment.ID, attachment.Filename = id.String, filename.String
		attachment.SHA256 = hashValue.String
		attachment.ContentType, err = normalizeStoredAttachmentContentType(attachment.Filename, contentType.String)
		if err != nil {
			return nil, fmt.Errorf("stored note attachment content type is invalid")
		}
		attachment.Content = redactStoredAttachmentContent(attachment.Filename, attachment.ContentType, attachment.Content)
		if len(attachment.Content) > MaxDashboardAttachmentBytes {
			return nil, fmt.Errorf("%w: redacted attachment size", ErrDashboardNoteExportLimit)
		}
		totalBytes += len(attachment.Filename) + len(attachment.Content)
		if totalBytes > maxNoteExportBytes {
			return nil, fmt.Errorf("%w: redacted archive size", ErrDashboardNoteExportLimit)
		}
		attachment.Size = len(attachment.Content)
		contentHash := sha256.Sum256(attachment.Content)
		attachment.SHA256 = hex.EncodeToString(contentHash[:])
		attachment.CreatedAt, err = parseTime(created.String)
		if err != nil {
			return nil, fmt.Errorf("parse exported note attachment timestamp: %w", err)
		}
		result[index].Attachments = append(result[index].Attachments, attachment)
	}
	if err := attachmentRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate note attachments for export: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("finish note export snapshot: %w", err)
	}
	return result, nil
}

func (store *Store) GetDashboardNote(ctx context.Context, id string) (DashboardNote, error) {
	if !stableIDPattern.MatchString(id) {
		return DashboardNote{}, errors.New("note ID is invalid")
	}
	return store.getDashboardNote(ctx, id)
}

func (store *Store) getDashboardNote(ctx context.Context, id string) (DashboardNote, error) {
	var note DashboardNote
	var title, content sql.NullString
	var createdAt, updatedAt sql.NullString
	var titleLength, contentLength, createdLength, updatedLength int
	err := store.db.QueryRowContext(ctx, `SELECT id,
		CASE WHEN length(CAST(title AS BLOB)) <= ? THEN title ELSE NULL END,
		CASE WHEN length(CAST(content AS BLOB)) <= ? THEN content ELSE NULL END,
		CASE WHEN length(CAST(created_at AS BLOB)) <= 64 THEN created_at ELSE NULL END,
		CASE WHEN length(CAST(updated_at AS BLOB)) <= 64 THEN updated_at ELSE NULL END,
		length(CAST(title AS BLOB)), length(CAST(content AS BLOB)), length(CAST(created_at AS BLOB)), length(CAST(updated_at AS BLOB))
		FROM notes WHERE id=?`, maxNoteTitleBytes, maxNoteContentBytes, id).
		Scan(&note.ID, &title, &content, &createdAt, &updatedAt, &titleLength, &contentLength, &createdLength, &updatedLength)
	if err != nil {
		return DashboardNote{}, err
	}
	if titleLength < 1 || titleLength > maxNoteTitleBytes || contentLength < 0 || contentLength > maxNoteContentBytes || createdLength < 1 || createdLength > 64 || updatedLength < 1 || updatedLength > 64 || !title.Valid || !content.Valid || !createdAt.Valid || !updatedAt.Valid {
		return DashboardNote{}, errors.New("stored dashboard note size is invalid")
	}
	note.Title, note.Content = security.Redact(title.String), security.Redact(content.String)
	if len(note.Title) > maxNoteTitleBytes || len(note.Content) > maxNoteContentBytes {
		return DashboardNote{}, errors.New("redacted dashboard note exceeds its size limit")
	}
	if note.CreatedAt, err = parseTime(createdAt.String); err != nil {
		return DashboardNote{}, fmt.Errorf("parse note created_at: %w", err)
	}
	if note.UpdatedAt, err = parseTime(updatedAt.String); err != nil {
		return DashboardNote{}, fmt.Errorf("parse note updated_at: %w", err)
	}
	if err := store.enrichDashboardNote(ctx, &note); err != nil {
		return DashboardNote{}, err
	}
	return note, nil
}

func (store *Store) enrichDashboardNote(ctx context.Context, note *DashboardNote) error {
	tagRows, err := store.db.QueryContext(ctx, `SELECT CASE WHEN length(CAST(tag AS BLOB)) <= 64 THEN tag ELSE NULL END, length(CAST(tag AS BLOB))
		FROM note_tags WHERE note_id=? ORDER BY CASE WHEN length(CAST(tag AS BLOB)) <= 64 THEN lower(tag) ELSE '' END, id LIMIT 33`, note.ID)
	if err != nil {
		return fmt.Errorf("query note tags: %w", err)
	}
	note.Tags = []string{}
	for tagRows.Next() {
		var tag sql.NullString
		var tagLength int
		if err := tagRows.Scan(&tag, &tagLength); err != nil {
			tagRows.Close()
			return fmt.Errorf("read note tag: %w", err)
		}
		if !tag.Valid || tagLength < 1 || tagLength > 64 || len(note.Tags) >= 32 {
			tagRows.Close()
			return errors.New("stored dashboard note tags exceed their size or count limit")
		}
		redactedTag := security.Redact(tag.String)
		if len(redactedTag) > 64 {
			tagRows.Close()
			return errors.New("redacted dashboard note tag exceeds its size limit")
		}
		note.Tags = append(note.Tags, redactedTag)
	}
	if err := tagRows.Err(); err != nil {
		tagRows.Close()
		return fmt.Errorf("iterate note tags: %w", err)
	}
	if err := tagRows.Close(); err != nil {
		return fmt.Errorf("close note tags: %w", err)
	}
	linkRows, err := store.db.QueryContext(ctx, `SELECT
		CASE WHEN length(CAST(COALESCE(target.title, link.target_id) AS BLOB)) <= ? THEN COALESCE(target.title, link.target_id) ELSE NULL END,
		length(CAST(COALESCE(target.title, link.target_id) AS BLOB))
		FROM note_links link LEFT JOIN notes target ON link.target_type='note' AND target.id=link.target_id
		WHERE link.note_id=? ORDER BY CASE WHEN length(CAST(COALESCE(target.title, link.target_id) AS BLOB)) <= ? THEN lower(COALESCE(target.title, link.target_id)) ELSE '' END,
		link.rowid LIMIT ?`, maxNoteTitleBytes, note.ID, maxNoteTitleBytes, maxDashboardNoteReferences+1)
	if err != nil {
		return fmt.Errorf("query note links: %w", err)
	}
	note.Links = []string{}
	for linkRows.Next() {
		var target sql.NullString
		var targetLength int
		if err := linkRows.Scan(&target, &targetLength); err != nil {
			linkRows.Close()
			return fmt.Errorf("read note link: %w", err)
		}
		if !target.Valid || targetLength < 1 || targetLength > maxNoteTitleBytes || len(note.Links) >= maxDashboardNoteReferences {
			linkRows.Close()
			return errors.New("stored dashboard note links exceed their size or count limit")
		}
		redactedTarget := security.Redact(target.String)
		if len(redactedTarget) > maxNoteTitleBytes {
			linkRows.Close()
			return errors.New("redacted dashboard note link exceeds its size limit")
		}
		note.Links = append(note.Links, redactedTarget)
	}
	if err := linkRows.Err(); err != nil {
		linkRows.Close()
		return fmt.Errorf("iterate note links: %w", err)
	}
	if err := linkRows.Close(); err != nil {
		return fmt.Errorf("close note links: %w", err)
	}
	backlinkRows, err := store.db.QueryContext(ctx, `SELECT DISTINCT
		CASE WHEN length(CAST(n.title AS BLOB)) <= ? THEN n.title ELSE NULL END,
		length(CAST(n.title AS BLOB))
		FROM note_links l JOIN notes n ON n.id=l.note_id
		WHERE (l.target_type='note' AND l.target_id=?) OR (l.target_type IN ('reference','entity','finding','service','evidence','host','domain','ip') AND lower(l.target_id)=lower(?))
		ORDER BY CASE WHEN length(CAST(n.title AS BLOB)) <= ? THEN lower(n.title) ELSE '' END LIMIT ?`, maxNoteTitleBytes, note.ID, note.Title, maxNoteTitleBytes, maxDashboardNoteReferences+1)
	if err != nil {
		return fmt.Errorf("query note backlinks: %w", err)
	}
	note.Backlinks = []string{}
	for backlinkRows.Next() {
		var sourceTitle sql.NullString
		var titleLength int
		if err := backlinkRows.Scan(&sourceTitle, &titleLength); err != nil {
			backlinkRows.Close()
			return fmt.Errorf("read note backlink: %w", err)
		}
		if !sourceTitle.Valid || titleLength < 1 || titleLength > maxNoteTitleBytes || len(note.Backlinks) >= maxDashboardNoteReferences {
			backlinkRows.Close()
			return errors.New("stored dashboard note backlinks exceed their size or count limit")
		}
		redactedTitle := security.Redact(sourceTitle.String)
		if len(redactedTitle) > maxNoteTitleBytes {
			backlinkRows.Close()
			return errors.New("redacted dashboard note backlink exceeds its size limit")
		}
		note.Backlinks = append(note.Backlinks, redactedTitle)
	}
	if err := backlinkRows.Err(); err != nil {
		backlinkRows.Close()
		return fmt.Errorf("iterate note backlinks: %w", err)
	}
	if err := backlinkRows.Close(); err != nil {
		return fmt.Errorf("close note backlinks: %w", err)
	}
	note.Attachments, err = store.ListDashboardAttachments(ctx, note.ID)
	if err != nil {
		return err
	}
	return nil
}

func (store *Store) GetDashboardNoteHistory(ctx context.Context, id string) ([]DashboardNoteVersion, error) {
	if !stableIDPattern.MatchString(id) {
		return nil, errors.New("note ID is invalid")
	}
	var totalBytes int
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(version_bytes), 0) FROM (
		SELECT length(CAST(title AS BLOB)) + length(CAST(content AS BLOB)) + length(CAST(tags_json AS BLOB)) + length(CAST(updated_at AS BLOB)) AS version_bytes
		FROM note_versions WHERE note_id=? ORDER BY revision DESC LIMIT ?)`, id, maxDashboardHistory).Scan(&totalBytes); err != nil {
		return nil, fmt.Errorf("check note history size: %w", err)
	}
	if totalBytes > maxNoteExportBytes {
		return nil, fmt.Errorf("%w: note history size", ErrDashboardNoteExportLimit)
	}
	rows, err := store.db.QueryContext(ctx, `SELECT revision,
		CASE WHEN length(CAST(title AS BLOB)) <= ? THEN title ELSE NULL END,
		CASE WHEN length(CAST(content AS BLOB)) <= ? THEN content ELSE NULL END,
		CASE WHEN length(CAST(tags_json AS BLOB)) <= ? THEN tags_json ELSE NULL END,
		CASE WHEN length(CAST(updated_at AS BLOB)) <= 64 THEN updated_at ELSE NULL END,
		length(CAST(title AS BLOB)), length(CAST(content AS BLOB)), length(CAST(tags_json AS BLOB)), length(CAST(updated_at AS BLOB))
		FROM note_versions WHERE note_id=? ORDER BY revision DESC LIMIT ?`, maxNoteTitleBytes, maxNoteContentBytes, 16<<10, id, maxDashboardHistory)
	if err != nil {
		return nil, fmt.Errorf("query note history: %w", err)
	}
	defer rows.Close()
	result := make([]DashboardNoteVersion, 0)
	returnedBytes := 0
	for rows.Next() {
		var item DashboardNoteVersion
		var title, content, tags sql.NullString
		var updated sql.NullString
		var titleLength, contentLength, tagsLength, updatedLength int
		if err := rows.Scan(&item.Revision, &title, &content, &tags, &updated, &titleLength, &contentLength, &tagsLength, &updatedLength); err != nil {
			return nil, fmt.Errorf("read note history: %w", err)
		}
		if titleLength < 1 || titleLength > maxNoteTitleBytes || contentLength < 0 || contentLength > maxNoteContentBytes || tagsLength < 2 || tagsLength > 16<<10 || updatedLength < 1 || updatedLength > 64 || !title.Valid || !content.Valid || !tags.Valid || !updated.Valid {
			return nil, fmt.Errorf("%w: note history field size", ErrDashboardNoteExportLimit)
		}
		item.Title, item.Content = security.Redact(title.String), security.Redact(content.String)
		if len(item.Title) > maxNoteTitleBytes || len(item.Content) > maxNoteContentBytes {
			return nil, fmt.Errorf("%w: redacted note history size", ErrDashboardNoteExportLimit)
		}
		returnedBytes += len(item.Title) + len(item.Content)
		if returnedBytes > maxNoteExportBytes {
			return nil, fmt.Errorf("%w: redacted note history aggregate size", ErrDashboardNoteExportLimit)
		}
		if err := json.Unmarshal([]byte(tags.String), &item.Tags); err != nil {
			return nil, fmt.Errorf("decode note history tags")
		}
		if len(item.Tags) > 32 {
			return nil, fmt.Errorf("%w: note history tag count", ErrDashboardNoteExportLimit)
		}
		for index, tag := range item.Tags {
			if len(tag) > 64 || !utf8.ValidString(tag) {
				return nil, fmt.Errorf("%w: note history tag size", ErrDashboardNoteExportLimit)
			}
			item.Tags[index] = security.Redact(tag)
			if len(item.Tags[index]) > 64 {
				return nil, fmt.Errorf("%w: redacted note history tag size", ErrDashboardNoteExportLimit)
			}
			returnedBytes += len(item.Tags[index])
			if returnedBytes > maxNoteExportBytes {
				return nil, fmt.Errorf("%w: redacted note history aggregate size", ErrDashboardNoteExportLimit)
			}
		}
		item.UpdatedAt, err = parseTime(updated.String)
		if err != nil {
			return nil, fmt.Errorf("parse note history timestamp: %w", err)
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate note history: %w", err)
	}
	return result, nil
}

func (store *Store) DeleteDashboardNote(ctx context.Context, id string) error {
	if !stableIDPattern.MatchString(id) {
		return errors.New("note ID is invalid")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin note deletion: %w", err)
	}
	defer tx.Rollback()
	var title string
	if err := tx.QueryRowContext(ctx, `SELECT title FROM notes WHERE id=?`, id).Scan(&title); err != nil {
		return err
	}
	nodeID := "note-" + id
	incomingRows, err := tx.QueryContext(ctx, `SELECT DISTINCT note_id FROM note_links WHERE target_type='note' AND target_id=? AND note_id<>? ORDER BY note_id`, id, id)
	if err != nil {
		return fmt.Errorf("query incoming note references: %w", err)
	}
	incoming := make([]string, 0)
	for incomingRows.Next() {
		var sourceNoteID string
		if err := incomingRows.Scan(&sourceNoteID); err != nil {
			incomingRows.Close()
			return fmt.Errorf("read incoming note reference: %w", err)
		}
		incoming = append(incoming, sourceNoteID)
	}
	if err := incomingRows.Err(); err != nil {
		incomingRows.Close()
		return fmt.Errorf("iterate incoming note references: %w", err)
	}
	if err := incomingRows.Close(); err != nil {
		return fmt.Errorf("close incoming note references: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_edges WHERE source_id=? OR target_id=?`, nodeID, nodeID); err != nil {
		return fmt.Errorf("remove note graph edges: %w", err)
	}
	now := formatTime(time.Now().UTC())
	referenceID := deterministicID("reference", strings.ToLower(title))
	for _, sourceNoteID := range incoming {
		sourceNodeID := "note-" + sourceNoteID
		if _, err := tx.ExecContext(ctx, `UPDATE note_links SET target_type='reference', target_id=? WHERE note_id=? AND target_type='note' AND target_id=?`, title, sourceNoteID, id); err != nil {
			return fmt.Errorf("preserve incoming note reference: %w", err)
		}
		metadata := jsonString(map[string]any{"source": "markdown-wikilink", "resolution": "unresolved-reference"})
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_nodes(id, project_id, scan_id, type, label, metadata, first_seen, last_seen) VALUES (?, NULL, NULL, 'reference', ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET type='reference', label=excluded.label, metadata=excluded.metadata, last_seen=excluded.last_seen`, referenceID, security.Redact(title), metadata, now, now); err != nil {
			return fmt.Errorf("create unresolved note reference: %w", err)
		}
		edgeID := deterministicID("note-edge", sourceNodeID+"\x00"+referenceID)
		if _, err := tx.ExecContext(ctx, `INSERT INTO graph_edges(id, source_id, target_id, type, confidence, first_seen, last_seen, metadata) VALUES (?, ?, ?, 'RELATED_TO', 1, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET source_id=excluded.source_id, target_id=excluded.target_id, type=excluded.type, confidence=excluded.confidence, last_seen=excluded.last_seen, metadata=excluded.metadata`, edgeID, sourceNodeID, referenceID, now, now, metadata); err != nil {
			return fmt.Errorf("link note to unresolved reference: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_nodes WHERE id=?`, nodeID); err != nil {
		return fmt.Errorf("remove note graph node: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM notes WHERE id=?`, id)
	if err != nil {
		return fmt.Errorf("delete note: %w", err)
	}
	if count, _ := result.RowsAffected(); count != 1 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_nodes WHERE type='reference' AND NOT EXISTS (SELECT 1 FROM note_links WHERE target_type='reference' AND lower(target_id)=lower(graph_nodes.label))`); err != nil {
		return fmt.Errorf("remove unused note references: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit note deletion: %w", err)
	}
	return nil
}
