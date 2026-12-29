package storage

import (
	"database/sql"
	"fmt"
	"time"
)

type migration struct {
	version    int
	statements []string
}

var schemaMigrations = []migration{{
	version: 1,
	statements: []string{
		`CREATE TABLE projects (
			id TEXT PRIMARY KEY NOT NULL,
			name TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE engagements (
			id TEXT PRIMARY KEY NOT NULL,
			project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			authorized INTEGER NOT NULL CHECK (authorized IN (0, 1)),
			expires_at TEXT,
			created_at TEXT NOT NULL,
			metadata TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE scopes (
			id TEXT PRIMARY KEY NOT NULL,
			engagement_id TEXT NOT NULL REFERENCES engagements(id) ON DELETE CASCADE,
			scope_yaml TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE targets (
			id TEXT PRIMARY KEY NOT NULL,
			scope_id TEXT NOT NULL REFERENCES scopes(id) ON DELETE CASCADE,
			kind TEXT NOT NULL,
			value TEXT NOT NULL,
			excluded INTEGER NOT NULL DEFAULT 0 CHECK (excluded IN (0, 1)),
			UNIQUE(scope_id, kind, value, excluded)
		)`,
		`CREATE TABLE hosts (
			id TEXT PRIMARY KEY NOT NULL,
			engagement_id TEXT NOT NULL REFERENCES engagements(id) ON DELETE CASCADE,
			address TEXT NOT NULL,
			hostname TEXT,
			os TEXT,
			first_seen TEXT NOT NULL,
			last_seen TEXT NOT NULL,
			metadata TEXT NOT NULL DEFAULT '{}',
			UNIQUE(engagement_id, address)
		)`,
		`CREATE TABLE services (
			id TEXT PRIMARY KEY NOT NULL,
			host_id TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
			port INTEGER NOT NULL CHECK (port BETWEEN 1 AND 65535),
			protocol TEXT NOT NULL,
			name TEXT,
			version TEXT,
			first_seen TEXT NOT NULL,
			last_seen TEXT NOT NULL,
			metadata TEXT NOT NULL DEFAULT '{}',
			UNIQUE(host_id, port, protocol)
		)`,
		`CREATE TABLE profiles (
			id TEXT PRIMARY KEY NOT NULL,
			name TEXT NOT NULL,
			version TEXT NOT NULL,
			status TEXT NOT NULL,
			metadata TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE modules (
			id TEXT PRIMARY KEY NOT NULL,
			version TEXT NOT NULL,
			status TEXT NOT NULL,
			metadata TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE scans (
			id TEXT PRIMARY KEY NOT NULL,
			engagement_id TEXT NOT NULL REFERENCES engagements(id) ON DELETE CASCADE,
			profile_id TEXT,
			status TEXT NOT NULL,
			preset TEXT,
			started_at TEXT NOT NULL,
			completed_at TEXT,
			summary TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE tasks (
			id TEXT PRIMARY KEY NOT NULL,
			scan_id TEXT NOT NULL REFERENCES scans(id) ON DELETE CASCADE,
			module_id TEXT NOT NULL,
			status TEXT NOT NULL,
			started_at TEXT,
			completed_at TEXT,
			error TEXT,
			result TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE findings (
			id TEXT PRIMARY KEY NOT NULL,
			scan_id TEXT NOT NULL REFERENCES scans(id) ON DELETE CASCADE,
			title TEXT NOT NULL,
			description TEXT NOT NULL,
			severity TEXT NOT NULL,
			cvss REAL,
			cwe TEXT,
			cve TEXT,
			affected_asset TEXT,
			affected_service TEXT,
			evidence_id TEXT,
			source_tool TEXT,
			confidence REAL,
			reproducibility TEXT,
			impact TEXT,
			remediation TEXT,
			references_json TEXT NOT NULL DEFAULT '[]',
			first_seen TEXT NOT NULL,
			last_seen TEXT NOT NULL,
			status TEXT NOT NULL
		)`,
		`CREATE TABLE evidence (
			id TEXT PRIMARY KEY NOT NULL,
			scan_id TEXT NOT NULL REFERENCES scans(id) ON DELETE CASCADE,
			host_id TEXT REFERENCES hosts(id) ON DELETE SET NULL,
			service_id TEXT REFERENCES services(id) ON DELETE SET NULL,
			kind TEXT NOT NULL,
			source_tool TEXT,
			content TEXT,
			storage_path TEXT,
			sha256 TEXT,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE tools (
			id TEXT PRIMARY KEY NOT NULL,
			name TEXT NOT NULL UNIQUE,
			version TEXT,
			path TEXT,
			source TEXT,
			installed_at TEXT,
			metadata TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE tool_versions (
			id TEXT PRIMARY KEY NOT NULL,
			tool_id TEXT NOT NULL REFERENCES tools(id) ON DELETE CASCADE,
			version TEXT NOT NULL,
			checked_at TEXT NOT NULL,
			source TEXT NOT NULL
		)`,
		`CREATE TABLE sessions (
			id TEXT PRIMARY KEY NOT NULL,
			engagement_id TEXT,
			scan_id TEXT REFERENCES scans(id) ON DELETE SET NULL,
			status TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			metadata TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE reports (
			id TEXT PRIMARY KEY NOT NULL,
			scan_id TEXT REFERENCES scans(id) ON DELETE CASCADE,
			format TEXT NOT NULL,
			path TEXT,
			created_at TEXT NOT NULL,
			metadata TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE audit_logs (
			id TEXT PRIMARY KEY NOT NULL,
			engagement_id TEXT,
			action TEXT NOT NULL,
			target TEXT NOT NULL DEFAULT '',
			result TEXT NOT NULL,
			timestamp TEXT NOT NULL,
			metadata TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE graph_nodes (
			id TEXT PRIMARY KEY NOT NULL,
			project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
			scan_id TEXT REFERENCES scans(id) ON DELETE SET NULL,
			type TEXT NOT NULL,
			label TEXT NOT NULL,
			confidence REAL,
			metadata TEXT NOT NULL DEFAULT '{}',
			first_seen TEXT,
			last_seen TEXT
		)`,
		`CREATE TABLE graph_edges (
			id TEXT PRIMARY KEY NOT NULL,
			source_id TEXT NOT NULL REFERENCES graph_nodes(id) ON DELETE CASCADE,
			target_id TEXT NOT NULL REFERENCES graph_nodes(id) ON DELETE CASCADE,
			type TEXT NOT NULL,
			evidence_id TEXT REFERENCES evidence(id) ON DELETE SET NULL,
			confidence REAL,
			first_seen TEXT,
			last_seen TEXT,
			metadata TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE notes (
			id TEXT PRIMARY KEY NOT NULL,
			project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE note_links (
			id TEXT PRIMARY KEY NOT NULL,
			note_id TEXT NOT NULL REFERENCES notes(id) ON DELETE CASCADE,
			target_type TEXT NOT NULL,
			target_id TEXT NOT NULL,
			created_at TEXT NOT NULL,
			UNIQUE(note_id, target_type, target_id)
		)`,
		`CREATE TABLE note_tags (
			id TEXT PRIMARY KEY NOT NULL,
			note_id TEXT NOT NULL REFERENCES notes(id) ON DELETE CASCADE,
			tag TEXT NOT NULL,
			UNIQUE(note_id, tag)
		)`,
		`CREATE TABLE relationships (
			id TEXT PRIMARY KEY NOT NULL,
			source_type TEXT NOT NULL,
			source_id TEXT NOT NULL,
			target_type TEXT NOT NULL,
			target_id TEXT NOT NULL,
			type TEXT NOT NULL,
			source TEXT NOT NULL,
			confidence REAL,
			first_seen TEXT,
			last_seen TEXT,
			metadata TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE graph_snapshots (
			id TEXT PRIMARY KEY NOT NULL,
			project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
			scan_id TEXT REFERENCES scans(id) ON DELETE SET NULL,
			created_at TEXT NOT NULL,
			graph_json TEXT NOT NULL
		)`,
	},
}, {
	version: 2,
	statements: []string{
		`ALTER TABLE scans ADD COLUMN scope_id TEXT REFERENCES scopes(id)`,
		`ALTER TABLE scans ADD COLUMN targets_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE scans ADD COLUMN modules_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE scans ADD COLUMN plan_json TEXT NOT NULL DEFAULT '{}'`,
		`CREATE INDEX idx_tasks_scan_status ON tasks(scan_id, status)`,
		`CREATE TABLE scan_reports (
			scan_id TEXT PRIMARY KEY NOT NULL REFERENCES scans(id) ON DELETE CASCADE,
			report_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
	},
}, {
	version: 3,
	statements: []string{
		`CREATE TABLE note_versions (
			note_id TEXT NOT NULL REFERENCES notes(id) ON DELETE CASCADE,
			revision INTEGER NOT NULL CHECK (revision > 0),
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			tags_json TEXT NOT NULL DEFAULT '[]',
			updated_at TEXT NOT NULL,
			PRIMARY KEY(note_id, revision)
		)`,
		`CREATE INDEX idx_graph_nodes_scan_type ON graph_nodes(scan_id, type)`,
		`CREATE INDEX idx_graph_edges_source ON graph_edges(source_id)`,
		`CREATE INDEX idx_graph_edges_target ON graph_edges(target_id)`,
		`CREATE INDEX idx_findings_scan_severity ON findings(scan_id, severity)`,
		`CREATE INDEX idx_notes_updated ON notes(updated_at DESC)`,
	},
}, {
	version: 4,
	statements: []string{
		`CREATE TABLE note_attachments (
			id TEXT PRIMARY KEY NOT NULL,
			note_id TEXT NOT NULL REFERENCES notes(id) ON DELETE CASCADE,
			filename TEXT NOT NULL,
			content_type TEXT NOT NULL,
			size INTEGER NOT NULL CHECK (size BETWEEN 1 AND 5242880),
			sha256 TEXT NOT NULL,
			content BLOB NOT NULL,
			created_at TEXT NOT NULL,
			UNIQUE(note_id, filename)
		)`,
		`CREATE INDEX idx_note_attachments_note ON note_attachments(note_id, created_at)`,
	},
}, {
	version: 5,
	statements: []string{
		`CREATE TABLE scan_attempts (
			scan_id TEXT NOT NULL REFERENCES scans(id) ON DELETE CASCADE,
			attempt_number INTEGER NOT NULL CHECK (attempt_number > 0),
			status TEXT NOT NULL,
			started_at TEXT NOT NULL,
			completed_at TEXT,
			scope_reference TEXT NOT NULL DEFAULT '',
			configuration_digest TEXT NOT NULL DEFAULT '',
			schema_version TEXT NOT NULL DEFAULT 'legacy',
			summary TEXT NOT NULL DEFAULT '{}',
			PRIMARY KEY(scan_id, attempt_number)
		)`,
		`CREATE TABLE scan_attempt_tasks (
			scan_id TEXT NOT NULL,
			attempt_number INTEGER NOT NULL,
			task_id TEXT NOT NULL,
			module_id TEXT NOT NULL,
			status TEXT NOT NULL,
			started_at TEXT,
			completed_at TEXT,
			error TEXT,
			result TEXT NOT NULL DEFAULT '{}',
			PRIMARY KEY(scan_id, attempt_number, task_id),
			FOREIGN KEY(scan_id, attempt_number) REFERENCES scan_attempts(scan_id, attempt_number) ON DELETE CASCADE
		)`,
		`CREATE INDEX idx_scan_attempts_scan ON scan_attempts(scan_id, attempt_number DESC)`,
		`CREATE INDEX idx_scan_attempt_tasks_attempt ON scan_attempt_tasks(scan_id, attempt_number, task_id)`,
		`CREATE UNIQUE INDEX idx_scan_attempt_one_running ON scan_attempts(scan_id) WHERE status='running'`,
		`INSERT INTO scan_attempts(scan_id, attempt_number, status, started_at, completed_at, scope_reference, configuration_digest, schema_version, summary)
			SELECT id, 1, CASE WHEN status IN ('running','paused','completed','partial','cancelled','failed') THEN status ELSE 'failed' END,
			started_at, completed_at, '', '', 'legacy', summary FROM scans`,
		`INSERT INTO scan_attempt_tasks(scan_id, attempt_number, task_id, module_id, status, started_at, completed_at, error, result)
			SELECT scan_id, 1, id, module_id, status, started_at, completed_at, error, result FROM tasks`,
	},
}, {
	version: 6,
	statements: []string{
		`ALTER TABLE scan_attempts ADD COLUMN ownership_protocol TEXT NOT NULL DEFAULT 'legacy'`,
	},
}, {
	version: 7,
	statements: []string{
		`CREATE TABLE finding_identities (
			id TEXT PRIMARY KEY NOT NULL,
			engagement_id TEXT NOT NULL REFERENCES engagements(id) ON DELETE CASCADE,
			identity_key TEXT NOT NULL CHECK (length(identity_key)=64),
			first_seen TEXT,
			last_seen TEXT,
			status TEXT NOT NULL,
			latest_scan_id TEXT REFERENCES scans(id) ON DELETE SET NULL,
			latest_observed_at TEXT,
			updated_at TEXT NOT NULL,
			UNIQUE(engagement_id, identity_key)
		)`,
		`CREATE TABLE finding_history (
			id TEXT PRIMARY KEY NOT NULL,
			identity_id TEXT NOT NULL REFERENCES finding_identities(id) ON DELETE CASCADE,
			scan_id TEXT NOT NULL REFERENCES scans(id) ON DELETE CASCADE,
			status TEXT NOT NULL,
			first_seen TEXT,
			last_seen TEXT,
			observed_at TEXT,
			snapshot_json TEXT NOT NULL CHECK (json_valid(snapshot_json)),
			created_at TEXT NOT NULL,
			UNIQUE(identity_id, scan_id)
		)`,
		`CREATE TABLE finding_history_evidence (
			history_id TEXT NOT NULL REFERENCES finding_history(id) ON DELETE CASCADE,
			evidence_id TEXT NOT NULL REFERENCES evidence(id) ON DELETE CASCADE,
			PRIMARY KEY(history_id, evidence_id)
		)`,
		`CREATE TABLE finding_identity_evidence (
			identity_id TEXT NOT NULL REFERENCES finding_identities(id) ON DELETE CASCADE,
			evidence_id TEXT NOT NULL REFERENCES evidence(id) ON DELETE CASCADE,
			PRIMARY KEY(identity_id, evidence_id)
		)`,
		`ALTER TABLE findings ADD COLUMN canonical_id TEXT REFERENCES finding_identities(id) ON DELETE SET NULL`,
		`CREATE INDEX idx_finding_identities_engagement_last_seen ON finding_identities(engagement_id, last_seen DESC)`,
		`CREATE INDEX idx_finding_history_identity_seen ON finding_history(identity_id, observed_at, scan_id)`,
		`CREATE INDEX idx_finding_history_evidence_id ON finding_history_evidence(evidence_id)`,
		`CREATE INDEX idx_finding_identity_evidence_evidence_id ON finding_identity_evidence(evidence_id)`,
	},
}, {
	version: 8,
	statements: []string{
		`CREATE TABLE scan_attempt_reports (
			scan_id TEXT NOT NULL,
			attempt_number INTEGER NOT NULL,
			report_json TEXT NOT NULL CHECK (json_valid(report_json)),
			PRIMARY KEY(scan_id, attempt_number),
			FOREIGN KEY(scan_id, attempt_number) REFERENCES scan_attempts(scan_id, attempt_number) ON DELETE CASCADE
		)`,
	},
}}

func applyMigrations(db *sql.DB, migrations []migration) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	var current int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	ordered := append([]migration(nil), migrations...)
	for i := 1; i < len(ordered); i++ {
		if ordered[i].version <= ordered[i-1].version {
			return fmt.Errorf("migration versions must be strictly increasing")
		}
	}
	if len(ordered) > 0 && current > ordered[len(ordered)-1].version {
		return fmt.Errorf("database schema version %d is newer than this PENTA build", current)
	}
	for _, migration := range ordered {
		if migration.version <= current {
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", migration.version, err)
		}
		for _, statement := range migration.statements {
			if _, err := tx.Exec(statement); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %d statement failed: %w", migration.version, err)
			}
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`, migration.version, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			tx.Rollback()
			return fmt.Errorf("record migration %d: %w", migration.version, err)
		}
		if err := tx.Commit(); err != nil {
			tx.Rollback()
			return fmt.Errorf("commit migration %d: %w", migration.version, err)
		}
		current = migration.version
	}
	return nil
}
