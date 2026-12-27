package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
	"unicode"

	"penta/internal/security"
	"penta/internal/target"
)

const (
	maxSavedAudits       = 100
	maxSavedAuditTargets = 8
	maxSavedAuditReason  = 240
	maxSavedTargetBytes  = 4096
)

// SavedAuditTaskCounts summarizes existing task checkpoints without exposing
// their serialized results.
type SavedAuditTaskCounts struct {
	Total     int `json:"total"`
	Pending   int `json:"pending"`
	Running   int `json:"running"`
	Terminal  int `json:"terminal"`
	Completed int `json:"completed"`
	Cancelled int `json:"cancelled"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
}

// SavedAudit contains only metadata safe for a saved-audit selector. Targets
// are normalized to host/origin summaries; scope and task-result contents are
// never returned.
type SavedAudit struct {
	Coverage            string               `json:"coverage"`
	ID                  string               `json:"id"`
	EngagementID        string               `json:"engagement_id"`
	EngagementName      string               `json:"engagement_name"`
	ProfileID           string               `json:"profile_id"`
	Status              string               `json:"status"`
	Targets             []string             `json:"targets,omitempty"`
	TargetCount         int                  `json:"target_count"`
	LastUpdatedAt       time.Time            `json:"last_updated_at"`
	LatestAttemptNumber int                  `json:"latest_attempt_number"`
	LatestAttemptStatus string               `json:"latest_attempt_status,omitempty"`
	Tasks               SavedAuditTaskCounts `json:"tasks"`
	LastReason          string               `json:"last_reason,omitempty"`
}

type SavedAuditCursor struct {
	UpdatedAt time.Time
	ID        string
}

type AuditPage struct {
	Rows []SavedAudit
	Next *SavedAuditCursor
}

// ListSavedAudits returns at most limit independent scan records, newest
// update first. It reads existing scans, attempts, and task checkpoints only.
// The limit must be between 1 and maxSavedAudits.
func (store *Store) ListSavedAudits(ctx context.Context, limit int) ([]SavedAudit, error) {
	page, err := store.SavedAuditPage(ctx, limit, nil)
	return page.Rows, err
}

func (store *Store) SavedAuditPage(ctx context.Context, limit int, before *SavedAuditCursor) (AuditPage, error) {
	if store == nil || store.db == nil {
		return AuditPage{}, fmt.Errorf("list saved audits: storage is not open")
	}
	if limit < 1 || limit > maxSavedAudits {
		return AuditPage{}, fmt.Errorf("saved-audit limit must be between 1 and %d", maxSavedAudits)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// formatTime writes UTC RFC3339Nano. Strip Z before lexical comparisons
	// so exact seconds sort before their fractions, including nanosecond ties.
	query := `
WITH task_stats AS (
	SELECT scan_id,
		COUNT(*) AS total,
		SUM(CASE WHEN status='pending' THEN 1 ELSE 0 END) AS pending,
		SUM(CASE WHEN status='running' THEN 1 ELSE 0 END) AS running,
		SUM(CASE WHEN status NOT IN ('pending','running') THEN 1 ELSE 0 END) AS terminal,
		SUM(CASE WHEN status='completed' THEN 1 ELSE 0 END) AS completed,
		SUM(CASE WHEN status LIKE 'failed%' THEN 1 ELSE 0 END) AS failed,
 SUM(CASE WHEN status='cancelled' THEN 1 ELSE 0 END) AS cancelled,
		SUM(CASE WHEN status LIKE 'skipped%' OR status IN ('denied_scope','blocked_dependency') THEN 1 ELSE 0 END) AS skipped,
		MAX(rtrim(COALESCE(completed_at, started_at, ''),'Z')) AS latest_task_at
	FROM tasks GROUP BY scan_id
), latest_task_reason AS (
	SELECT scan_id, error FROM (
		SELECT scan_id, error,
			ROW_NUMBER() OVER (PARTITION BY scan_id ORDER BY rtrim(COALESCE(completed_at, started_at, ''),'Z') DESC, id DESC) AS row_number
		FROM tasks WHERE error IS NOT NULL AND trim(error)<>''
	) WHERE row_number=1
)
SELECT s.id, s.engagement_id, e.name, COALESCE(s.profile_id,''), s.status, s.targets_json,
	COALESCE(a.attempt_number,0), COALESCE(a.status,''),
	MAX(rtrim(COALESCE(s.started_at,''),'Z'), rtrim(COALESCE(s.completed_at,''),'Z'), rtrim(COALESCE(a.started_at,''),'Z'), rtrim(COALESCE(a.completed_at,''),'Z'), COALESCE(ts.latest_task_at,'')) AS audit_updated_at,
	COALESCE(ts.total,0), COALESCE(ts.pending,0), COALESCE(ts.running,0), COALESCE(ts.terminal,0),
	COALESCE(ts.completed,0), COALESCE(ts.failed,0), COALESCE(ts.cancelled,0), COALESCE(ts.skipped,0),
	COALESCE(ltr.error,''), s.summary,
 CASE WHEN json_valid(r.report_json) THEN
 CASE WHEN COALESCE(json_extract(r.report_json,'$.reproducibility.attempt_number'),1) != COALESCE(a.attempt_number,1)
 THEN 'unknown' ELSE CASE json_extract(r.report_json,'$.coverage.state')
 WHEN 'partial' THEN 'partial' WHEN 'full' THEN 'full' WHEN 'none' THEN 'none'
 ELSE 'unknown' END END ELSE 'unknown' END
FROM scans s
LEFT JOIN scan_reports r ON r.scan_id=s.id
JOIN engagements e ON e.id=s.engagement_id
LEFT JOIN task_stats ts ON ts.scan_id=s.id
LEFT JOIN scan_attempts a ON a.scan_id=s.id AND a.attempt_number=(SELECT MAX(a2.attempt_number) FROM scan_attempts a2 WHERE a2.scan_id=s.id)
LEFT JOIN latest_task_reason ltr ON ltr.scan_id=s.id
`
	var args []any
	if before != nil {
		query += " WHERE (audit_updated_at, s.id) < (?, ?) "
		args = append(args, strings.TrimSuffix(formatTime(before.UpdatedAt), "Z"), before.ID)
	}
	query += " ORDER BY audit_updated_at DESC, s.id DESC LIMIT ?"
	rows, err := store.db.QueryContext(ctx, query, append(args, limit+1)...)
	if err != nil {
		return AuditPage{}, fmt.Errorf("query saved audits: %w", err)
	}
	defer rows.Close()

	result := make([]SavedAudit, 0, min(limit, 16))
	for rows.Next() {
		if len(result) == limit {
			last := result[limit-1]
			return AuditPage{Rows: result, Next: &SavedAuditCursor{UpdatedAt: last.LastUpdatedAt, ID: last.ID}}, nil
		}
		var item SavedAudit
		var targetsJSON, updatedAt, taskReason, summary string
		if err := rows.Scan(
			&item.ID, &item.EngagementID, &item.EngagementName, &item.ProfileID, &item.Status, &targetsJSON,
			&item.LatestAttemptNumber, &item.LatestAttemptStatus, &updatedAt,
			&item.Tasks.Total, &item.Tasks.Pending, &item.Tasks.Running, &item.Tasks.Terminal,
			&item.Tasks.Completed, &item.Tasks.Failed, &item.Tasks.Cancelled, &item.Tasks.Skipped, &taskReason, &summary, &item.Coverage,
		); err != nil {
			return AuditPage{}, fmt.Errorf("read saved audit: %w", err)
		}
		item.LastUpdatedAt, err = parseTime(updatedAt + "Z")
		if err != nil {
			return AuditPage{}, fmt.Errorf("parse saved-audit update time: %w", err)
		}
		item.Targets, item.TargetCount, err = savedAuditTargets(targetsJSON)
		if err != nil {
			return AuditPage{}, fmt.Errorf("decode saved-audit targets: %w", err)
		}
		item.LastReason = safeSavedAuditReason(taskReason)
		if item.LastReason == "" {
			item.LastReason = scanSummaryReason(summary)
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return AuditPage{}, fmt.Errorf("iterate saved audits: %w", err)
	}
	return AuditPage{Rows: result}, nil
}

func savedAuditTargets(encoded string) ([]string, int, error) {
	if len(encoded) > 1<<20 {
		return nil, 0, fmt.Errorf("target list exceeds its read limit")
	}
	var rawTargets []string
	if err := json.Unmarshal([]byte(encoded), &rawTargets); err != nil {
		return nil, 0, err
	}
	result := make([]string, 0, min(len(rawTargets), maxSavedAuditTargets))
	for _, raw := range rawTargets {
		if len(raw) > maxSavedTargetBytes {
			continue
		}
		parsed, err := parseSavedTarget(raw)
		if err != nil || len(parsed) != 1 {
			continue
		}
		result = append(result, safeTargetSummary(parsed[0]))
	}
	return result[:min(len(result), maxSavedAuditTargets)], len(rawTargets), nil
}

func parseSavedTarget(raw string) ([]target.Target, error) {
	if strings.Contains(raw, "://") {
		parsedURL, err := url.Parse(raw)
		if err != nil || parsedURL == nil || parsedURL.Hostname() == "" ||
			(parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
			return nil, fmt.Errorf("invalid target URL")
		}
		origin := parsedURL.Scheme + "://" + parsedURL.Hostname()
		if parsedURL.Port() != "" {
			origin = parsedURL.Scheme + "://" + net.JoinHostPort(parsedURL.Hostname(), parsedURL.Port())
		}
		return target.Parse(origin)
	}
	return target.Parse(raw)
}

func safeTargetSummary(value target.Target) string {
	if value.Scheme == "" {
		if value.Port != 0 {
			return net.JoinHostPort(value.Host, fmt.Sprint(value.Port))
		}
		return value.Host
	}
	host := value.Host
	if value.Port != 0 {
		if (value.Scheme == "http" && value.Port != 80) || (value.Scheme == "https" && value.Port != 443) {
			host = net.JoinHostPort(host, fmt.Sprint(value.Port))
		} else if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	return value.Scheme + "://" + host
}

func scanSummaryReason(encoded string) string {
	var summary struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal([]byte(encoded), &summary) != nil {
		return ""
	}
	return safeSavedAuditReason(summary.Reason)
}

func safeSavedAuditReason(reason string) string {
	redacted := security.Redact(strings.TrimSpace(reason))
	redacted = strings.Map(func(character rune) rune {
		if unicode.IsControl(character) {
			return ' '
		}
		return character
	}, redacted)
	words := strings.Fields(redacted)
	for i, word := range words {
		if strings.Contains(word, "://") || strings.HasPrefix(word, "/") || strings.Contains(word, "?") {
			words[i] = "[REDACTED]"
		}
	}
	clean := strings.Join(words, " ")
	if clean == "" {
		return ""
	}
	runes := []rune(clean)
	if len(runes) > maxSavedAuditReason {
		clean = string(runes[:maxSavedAuditReason-1]) + "…"
	}
	return clean
}
