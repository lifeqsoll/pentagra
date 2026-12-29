package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

func TestOpenCreatesRequiredSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "penta.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()

	rows, err := store.db.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	defer rows.Close()
	got := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		got[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table names: %v", err)
	}
	required := []string{
		"projects", "engagements", "scopes", "targets", "hosts", "services", "profiles", "modules", "scans", "tasks", "findings", "evidence", "tools", "tool_versions", "sessions", "reports", "audit_logs", "graph_nodes", "graph_edges", "notes", "note_links", "note_tags", "note_versions", "note_attachments", "relationships", "graph_snapshots", "scan_reports", "scan_attempts", "scan_attempt_tasks", "finding_identities", "finding_history", "finding_history_evidence", "finding_identity_evidence",
		"scan_attempt_reports",
	}
	for _, name := range required {
		if !got[name] {
			t.Errorf("required table %q is missing", name)
		}
	}
	var version int
	if err := store.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	if version != 8 {
		t.Fatalf("schema version = %d, want 8", version)
	}
}

func TestOpenIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "penta.db")
	first, err := Open(path)
	if err != nil {
		t.Fatalf("first Open() error = %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	second, err := Open(path)
	if err != nil {
		t.Fatalf("second Open() error = %v", err)
	}
	defer second.Close()
	var version int
	if err := second.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	if version != 8 {
		t.Fatalf("schema version = %d, want 8", version)
	}
}

func TestConcurrentOpenAppliesMigrationsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	const openerCount = 8
	start := make(chan struct{})
	type openResult struct {
		store *Store
		err   error
	}
	results := make(chan openResult, openerCount)
	var wait sync.WaitGroup
	for index := 0; index < openerCount; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			store, err := Open(path)
			results <- openResult{store: store, err: err}
		}()
	}
	close(start)
	wait.Wait()
	close(results)

	var opened []*Store
	for result := range results {
		if result.err != nil {
			t.Errorf("concurrent Open(): %v", result.err)
			continue
		}
		opened = append(opened, result.store)
	}
	for _, store := range opened {
		defer store.Close()
	}
	if len(opened) != openerCount {
		t.Fatalf("opened %d/%d stores", len(opened), openerCount)
	}
	var version, migrations int
	if err := opened[0].db.QueryRow(`SELECT MAX(version), COUNT(*) FROM schema_migrations`).Scan(&version, &migrations); err != nil {
		t.Fatalf("read concurrently migrated schema: %v", err)
	}
	if version != 8 || migrations != 8 {
		t.Fatalf("schema after concurrent open = version %d with %d migrations, want v8 with eight migrations", version, migrations)
	}
}

func TestMigration7PreservesLegacyScanFindings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		t.Fatalf("enable foreign keys: %v", err)
	}
	if err := applyMigrations(db, schemaMigrations[:6]); err != nil {
		t.Fatalf("apply schema through version 6: %v", err)
	}
	for _, statement := range []string{
		`INSERT INTO engagements(id, name, authorized, created_at, metadata) VALUES ('eng-legacy-history', 'synthetic lab', 1, '2026-11-01T00:00:00Z', '{}')`,
		`INSERT INTO scans(id, engagement_id, profile_id, status, started_at, summary) VALUES ('scan-legacy-history', 'eng-legacy-history', 'web-application', 'completed', '2026-11-01T00:00:00Z', '{}')`,
		`INSERT INTO findings(id, scan_id, title, description, severity, first_seen, last_seen, status) VALUES ('finding-legacy-history', 'scan-legacy-history', 'Synthetic legacy finding', 'Legacy fixture', 'low', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z', 'new')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("seed legacy database: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatalf("migrate legacy database: %v", err)
	}
	defer store.Close()
	var title string
	var canonicalID sql.NullString
	if err := store.db.QueryRowContext(context.Background(), `SELECT title, canonical_id FROM findings WHERE id='finding-legacy-history'`).Scan(&title, &canonicalID); err != nil {
		t.Fatalf("read migrated finding: %v", err)
	}
	if title != "Synthetic legacy finding" || canonicalID.Valid {
		t.Fatalf("legacy finding was modified during migration: title=%q canonical_id=%#v", title, canonicalID)
	}
}

func TestMigration7FailureRollsBackIdentitySchema(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		t.Fatalf("enable foreign keys: %v", err)
	}
	if err := applyMigrations(db, schemaMigrations[:6]); err != nil {
		t.Fatalf("apply schema through version 6: %v", err)
	}
	failing := migration{version: 7, statements: append(append([]string(nil), schemaMigrations[6].statements[:2]...), `THIS IS NOT VALID SQL`)}
	if err := applyMigrations(db, append(append([]migration(nil), schemaMigrations[:6]...), failing)); err == nil {
		t.Fatal("applyMigrations() succeeded despite invalid migration statement")
	}
	for _, table := range []string{"finding_identities", "finding_history"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("failed migration left table %q: count=%d err=%v", table, count, err)
		}
	}
	var version int
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil || version != 6 {
		t.Fatalf("failed migration recorded schema version=%d err=%v, want 6", version, err)
	}
	if err := applyMigrations(db, schemaMigrations); err != nil {
		t.Fatalf("retry valid migration after rollback: %v", err)
	}
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil || version != 8 {
		t.Fatalf("recovered migration schema version=%d err=%v, want 8", version, err)
	}
	for _, table := range []string{"finding_identities", "finding_history"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("successful retry did not create table %q: count=%d err=%v", table, count, err)
		}
	}
}

func TestOpenCreatesPrivateDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("database permissions = %04o, want no group/other access", info.Mode().Perm())
	}
}

func TestOpenReadOnlyDoesNotCreateOrMutateDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "readonly.db")
	writer, err := Open(path)
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly(): %v", err)
	}
	defer reader.Close()
	var tables int
	if err := reader.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil || tables == 0 {
		t.Fatalf("read-only query failed: tables=%d err=%v", tables, err)
	}
	if _, err := reader.db.ExecContext(context.Background(), `CREATE TABLE forbidden_write (id INTEGER)`); err == nil {
		t.Fatal("read-only database accepted a write")
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	if _, err := OpenReadOnly(missing); err == nil {
		t.Fatal("OpenReadOnly() created or accepted a missing database")
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing database appeared after read-only open: %v", err)
	}
	link := filepath.Join(t.TempDir(), "database-link.db")
	if err := os.Symlink(path, link); err != nil {
		t.Skipf("symlink creation is unavailable: %v", err)
	}
	if _, err := OpenReadOnly(link); err == nil {
		t.Fatal("OpenReadOnly() accepted a symlink")
	}
}

func TestFailedMigrationRollsBack(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	defer db.Close()

	err = applyMigrations(db, []migration{{
		version: 1,
		statements: []string{
			`CREATE TABLE transient_marker (id INTEGER PRIMARY KEY)`,
			`THIS IS NOT VALID SQL`,
		},
	}})
	if err == nil {
		t.Fatal("applyMigrations() error = nil, want failed statement error")
	}
	var count int
	if queryErr := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='transient_marker'`).Scan(&count); queryErr != nil {
		t.Fatalf("check rollback: %v", queryErr)
	}
	if count != 0 {
		t.Fatal("failed migration left a partially-created table")
	}
}
