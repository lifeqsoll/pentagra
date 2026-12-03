package storage

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

func TestHistoricalSQLiteSchemasMigrateWithoutLosingRows(t *testing.T) {
	for startingVersion := 1; startingVersion < len(schemaMigrations); startingVersion++ {
		t.Run(fmt.Sprintf("v%d", startingVersion), func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatalf("sql.Open(): %v", err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err := db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
				t.Fatalf("enable fixture foreign keys: %v", err)
			}
			if err := applyMigrations(db, schemaMigrations[:startingVersion]); err != nil {
				t.Fatalf("create v%d fixture: %v", startingVersion, err)
			}
			seedHistoricalMigrationRows(t, db, startingVersion)
			if err := applyMigrations(db, schemaMigrations); err != nil {
				t.Fatalf("upgrade v%d fixture: %v", startingVersion, err)
			}
			ctx := context.Background()

			var version, migrationCount int
			if err := db.QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations`).Scan(&version, &migrationCount); err != nil {
				t.Fatalf("read migrated schema version: %v", err)
			}
			if version != schemaMigrations[len(schemaMigrations)-1].version || migrationCount != len(schemaMigrations) {
				t.Fatalf("migrated schema = version %d with %d records; want version %d with %d records", version, migrationCount, schemaMigrations[len(schemaMigrations)-1].version, len(schemaMigrations))
			}

			checks := []struct {
				name  string
				query string
				want  int
			}{
				{"engagement", `SELECT COUNT(*) FROM engagements WHERE id='eng-legacy' AND name='legacy engagement'`, 1},
				{"scope", `SELECT COUNT(*) FROM scopes WHERE id='scope-legacy' AND engagement_id='eng-legacy'`, 1},
				{"host", `SELECT COUNT(*) FROM hosts WHERE id='host-legacy' AND address='127.0.0.1'`, 1},
				{"service", `SELECT COUNT(*) FROM services WHERE id='service-legacy' AND host_id='host-legacy' AND port=8080`, 1},
				{"scan", `SELECT COUNT(*) FROM scans WHERE id='scan-legacy' AND engagement_id='eng-legacy' AND status='completed'`, 1},
				{"task", `SELECT COUNT(*) FROM tasks WHERE id='task-legacy' AND result='{"legacy":true}'`, 1},
				{"finding", `SELECT COUNT(*) FROM findings WHERE id='finding-legacy' AND title='legacy finding' AND canonical_id IS NULL`, 1},
				{"evidence", `SELECT COUNT(*) FROM evidence WHERE id='evidence-legacy' AND content='legacy evidence'`, 1},
				{"graph edge", `SELECT COUNT(*) FROM graph_edges WHERE id='edge-legacy' AND source_id='node-host' AND target_id='node-evidence' AND evidence_id='evidence-legacy'`, 1},
				{"note", `SELECT COUNT(*) FROM notes WHERE id='note-legacy' AND content='legacy note'`, 1},
			}
			for _, check := range checks {
				var got int
				if err := db.QueryRowContext(ctx, check.query).Scan(&got); err != nil {
					t.Errorf("read %s after migration: %v", check.name, err)
					continue
				}
				if got != check.want {
					t.Errorf("%s rows after migration = %d; want %d", check.name, got, check.want)
				}
			}

			if startingVersion >= 2 {
				assertHistoricalRowCount(t, db, "scan report", `SELECT COUNT(*) FROM scan_reports WHERE scan_id='scan-legacy' AND report_json='{"legacy":true}'`, 1)
			}
			if startingVersion >= 3 {
				assertHistoricalRowCount(t, db, "note revision", `SELECT COUNT(*) FROM note_versions WHERE note_id='note-legacy' AND revision=1 AND content='legacy revision'`, 1)
			}
			if startingVersion >= 4 {
				assertHistoricalRowCount(t, db, "note attachment", `SELECT COUNT(*) FROM note_attachments WHERE id='attachment-legacy' AND content=X'78'`, 1)
			}

			var attemptCount, attemptTaskCount int
			var ownershipProtocol string
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_attempts WHERE scan_id='scan-legacy'`).Scan(&attemptCount); err != nil {
				t.Fatalf("read migrated scan attempts: %v", err)
			}
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_attempt_tasks WHERE scan_id='scan-legacy' AND task_id='task-legacy' AND result='{"legacy":true}'`).Scan(&attemptTaskCount); err != nil {
				t.Fatalf("read migrated attempt task: %v", err)
			}
			if err := db.QueryRowContext(ctx, `SELECT ownership_protocol FROM scan_attempts WHERE scan_id='scan-legacy' AND attempt_number=1`).Scan(&ownershipProtocol); err != nil {
				t.Fatalf("read migrated ownership protocol: %v", err)
			}
			wantAttempts := 1
			if startingVersion >= 5 {
				wantAttempts = 2
			}
			if attemptCount != wantAttempts || attemptTaskCount != wantAttempts || ownershipProtocol != "legacy" {
				t.Fatalf("legacy attempt migration = attempts:%d tasks:%d ownership:%q; want %d/%d/legacy", attemptCount, attemptTaskCount, ownershipProtocol, wantAttempts, wantAttempts)
			}
			if startingVersion >= 6 {
				var protocol string
				if err := db.QueryRowContext(ctx, `SELECT ownership_protocol FROM scan_attempts WHERE scan_id='scan-legacy' AND attempt_number=2`).Scan(&protocol); err != nil || protocol != "linux-flock-v1" {
					t.Fatalf("v6 ownership protocol after migration = %q, err=%v; want linux-flock-v1", protocol, err)
				}
			}
		})
	}
}

func seedHistoricalMigrationRows(t *testing.T, db *sql.DB, version int) {
	t.Helper()
	ctx := context.Background()
	statements := []string{
		`INSERT INTO engagements(id, name, authorized, created_at) VALUES ('eng-legacy', 'legacy engagement', 1, '2026-01-01T00:00:00Z')`,
		`INSERT INTO scopes(id, engagement_id, scope_yaml, created_at) VALUES ('scope-legacy', 'eng-legacy', 'engagement: {}', '2026-01-01T00:00:00Z')`,
		`INSERT INTO hosts(id, engagement_id, address, first_seen, last_seen) VALUES ('host-legacy', 'eng-legacy', '127.0.0.1', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		`INSERT INTO services(id, host_id, port, protocol, first_seen, last_seen) VALUES ('service-legacy', 'host-legacy', 8080, 'tcp', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		`INSERT INTO scans(id, engagement_id, profile_id, status, started_at, completed_at, summary) VALUES ('scan-legacy', 'eng-legacy', 'legacy-profile', 'completed', '2026-01-01T00:00:00Z', '2026-01-01T00:01:00Z', '{"legacy":true}')`,
		`INSERT INTO tasks(id, scan_id, module_id, status, result) VALUES ('task-legacy', 'scan-legacy', 'legacy-module', 'completed', '{"legacy":true}')`,
		`INSERT INTO findings(id, scan_id, title, description, severity, first_seen, last_seen, status) VALUES ('finding-legacy', 'scan-legacy', 'legacy finding', 'legacy description', 'low', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 'new')`,
		`INSERT INTO evidence(id, scan_id, host_id, kind, content, created_at) VALUES ('evidence-legacy', 'scan-legacy', 'host-legacy', 'fixture', 'legacy evidence', '2026-01-01T00:00:00Z')`,
		`INSERT INTO graph_nodes(id, scan_id, type, label, first_seen, last_seen) VALUES ('node-host', 'scan-legacy', 'host', '127.0.0.1', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		`INSERT INTO graph_nodes(id, scan_id, type, label, first_seen, last_seen) VALUES ('node-evidence', 'scan-legacy', 'evidence', 'legacy evidence', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		`INSERT INTO graph_edges(id, source_id, target_id, type, evidence_id, first_seen, last_seen) VALUES ('edge-legacy', 'node-host', 'node-evidence', 'observed', 'evidence-legacy', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		`INSERT INTO notes(id, title, content, created_at, updated_at) VALUES ('note-legacy', 'legacy note', 'legacy note', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
	}
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed v%d migration fixture: %v", version, err)
		}
	}
	if version >= 2 {
		if _, err := db.ExecContext(ctx, `INSERT INTO scan_reports(scan_id, report_json, updated_at) VALUES ('scan-legacy', '{"legacy":true}', '2026-01-01T00:01:00Z')`); err != nil {
			t.Fatalf("seed v%d scan report: %v", version, err)
		}
	}
	if version >= 3 {
		if _, err := db.ExecContext(ctx, `INSERT INTO note_versions(note_id, revision, title, content, updated_at) VALUES ('note-legacy', 1, 'legacy note', 'legacy revision', '2026-01-01T00:01:00Z')`); err != nil {
			t.Fatalf("seed v%d note revision: %v", version, err)
		}
	}
	if version >= 4 {
		if _, err := db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES ('attachment-legacy', 'note-legacy', 'legacy.txt', 'text/plain', 1, 'fixture-hash', X'78', '2026-01-01T00:01:00Z')`); err != nil {
			t.Fatalf("seed v%d note attachment: %v", version, err)
		}
	}
	if version >= 5 {
		if _, err := db.ExecContext(ctx, `INSERT INTO scan_attempts(scan_id, attempt_number, status, started_at, completed_at, summary) VALUES ('scan-legacy', 1, 'completed', '2026-01-01T00:00:00Z', '2026-01-01T00:01:00Z', '{"legacy":true}')`); err != nil {
			t.Fatalf("seed v%d scan attempt: %v", version, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO scan_attempts(scan_id, attempt_number, status, started_at, completed_at, summary) VALUES ('scan-legacy', 2, 'completed', '2026-01-01T00:02:00Z', '2026-01-01T00:03:00Z', '{"legacy_attempt":2}')`); err != nil {
			t.Fatalf("seed v%d second scan attempt: %v", version, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO scan_attempt_tasks(scan_id, attempt_number, task_id, module_id, status, result) VALUES ('scan-legacy', 1, 'task-legacy', 'legacy-module', 'completed', '{"legacy":true}')`); err != nil {
			t.Fatalf("seed v%d scan attempt task: %v", version, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO scan_attempt_tasks(scan_id, attempt_number, task_id, module_id, status, result) VALUES ('scan-legacy', 2, 'task-legacy', 'legacy-module', 'completed', '{"legacy":true}')`); err != nil {
			t.Fatalf("seed v%d second scan attempt task: %v", version, err)
		}
		if version >= 6 {
			if _, err := db.ExecContext(ctx, `UPDATE scan_attempts SET ownership_protocol='linux-flock-v1' WHERE scan_id='scan-legacy' AND attempt_number=2`); err != nil {
				t.Fatalf("seed v%d ownership protocol: %v", version, err)
			}
		}
	}
}

func assertHistoricalRowCount(t *testing.T, db *sql.DB, name, query string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Errorf("read %s after migration: %v", name, err)
		return
	}
	if got != want {
		t.Errorf("%s rows after migration = %d; want %d", name, got, want)
	}
}
