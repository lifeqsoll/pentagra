package storage

import (
	"context"
	"database/sql"
	"fmt"
)

// ValidateGraphIntegrity checks SQLite foreign keys and the report graph's
// evidence-node invariants before a graph is exported.
func (store *Store) ValidateGraphIntegrity(ctx context.Context) error {
	rows, err := store.db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("check SQLite foreign keys: %w", err)
	}
	for rows.Next() {
		var table, parent string
		var rowID sql.NullInt64
		var foreignKey int
		if err := rows.Scan(&table, &rowID, &parent, &foreignKey); err != nil {
			rows.Close()
			return fmt.Errorf("read SQLite foreign key check: %w", err)
		}
		rows.Close()
		return fmt.Errorf("SQLite foreign key violation in %s", table)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate SQLite foreign key check: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close SQLite foreign key check: %w", err)
	}
	var edgeID string
	err = store.db.QueryRowContext(ctx, `SELECT e.id FROM graph_edges e
		WHERE e.type='EVIDENCED_BY' AND NOT EXISTS (
			SELECT 1 FROM graph_nodes source
			JOIN graph_nodes target ON target.id=e.target_id
			WHERE source.id=e.source_id AND target.type='evidence' AND target.scan_id IS source.scan_id
		) ORDER BY e.id LIMIT 1`).Scan(&edgeID)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("check graph evidence edges: %w", err)
	}
	if err == nil {
		return fmt.Errorf("graph evidence edge %q does not target evidence from the same scan", edgeID)
	}
	var nodeID string
	err = store.db.QueryRowContext(ctx, `SELECT n.id FROM graph_nodes n
		WHERE n.type='evidence' AND NOT EXISTS (
			SELECT 1 FROM evidence e WHERE e.id=n.id AND e.scan_id=n.scan_id
		) ORDER BY n.id LIMIT 1`).Scan(&nodeID)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("check graph evidence nodes: %w", err)
	}
	if err == nil {
		return fmt.Errorf("graph evidence node %q has no matching evidence record", nodeID)
	}
	var evidenceID string
	err = store.db.QueryRowContext(ctx, `SELECT e.id FROM evidence e
		WHERE NOT EXISTS (
			SELECT 1 FROM graph_nodes n WHERE n.id=e.id AND n.scan_id=e.scan_id AND n.type='evidence'
		) ORDER BY e.id LIMIT 1`).Scan(&evidenceID)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("check evidence graph nodes: %w", err)
	}
	if err == nil {
		return fmt.Errorf("evidence record %q has no matching graph node", evidenceID)
	}
	return nil
}
