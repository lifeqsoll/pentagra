package storage

import (
	"context"
	"path/filepath"
)

func migrationLockPath(databasePath string) string {
	return filepath.Join(filepath.Dir(databasePath), ".scan-locks", "schema-migration.lock")
}

// acquireDatabaseMigrationLock serializes database initialization before any
// connection-level pragmas or schema statements can race with another opener.
func acquireDatabaseMigrationLock(ctx context.Context, databasePath string) (func() error, error) {
	return acquireMigrationLock(ctx, migrationLockPath(databasePath))
}
