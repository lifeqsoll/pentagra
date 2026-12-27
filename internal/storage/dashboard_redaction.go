package storage

import (
	"database/sql/driver"

	"modernc.org/sqlite"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("penta_evidence_id", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		scanID, okScan := args[0].(string)
		evidenceID, okEvidence := args[1].(string)
		if !okScan || !okEvidence {
			return nil, nil
		}
		return scanScopedID(scanID, "evidence:"+evidenceID), nil
	})
}

const dashboardSensitiveIDs = `WITH selected_evidence AS (
	SELECT id, scan_id, kind FROM evidence
), selected_reports AS (
	SELECT scan_id, report_json FROM scan_reports
)` + sensitiveEvidenceSQL

const dashboardDetailIDs = `WITH selected_evidence AS (
	SELECT id, scan_id, kind FROM evidence WHERE id=?1
), selected_reports AS (
	SELECT scan_id, report_json FROM scan_reports WHERE scan_id IN (SELECT scan_id FROM selected_evidence)
)` + sensitiveEvidenceSQL

const sensitiveEvidenceSQL = `, summaries AS MATERIALIZED (
	SELECT scan_id, CASE WHEN json_valid(report_json) THEN
		CASE WHEN json_type(report_json, '$.sensitive_evidence') IS NULL THEN '[]'
			WHEN json_type(report_json, '$.sensitive_evidence')='array' THEN json_extract(report_json, '$.sensitive_evidence')
		END
	END AS items FROM selected_reports
), sensitive_ids(id) AS (
	SELECT id FROM selected_evidence WHERE lower(trim(kind))='secret_observation'
		OR scan_id IN (SELECT scan_id FROM summaries WHERE items IS NULL)
	UNION
	SELECT penta_evidence_id(r.scan_id, json_extract(s.value, '$.evidence_id'))
	FROM summaries r, json_each(r.items) s WHERE s.type='object'
)`

const dashboardNodes = dashboardSensitiveIDs + `, dashboard_nodes AS (
	SELECT n.id, n.scan_id, n.type, n.confidence, n.first_seen, n.last_seen,
		CASE WHEN s.id IS NULL THEN n.label ELSE '[REDACTED]' END AS label,
		CASE WHEN s.id IS NULL THEN n.metadata ELSE '{}' END AS metadata
	FROM graph_nodes n LEFT JOIN sensitive_ids s ON s.id=n.id
)`
