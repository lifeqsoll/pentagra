package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db        *sql.DB
	path      string
	lockMu    sync.Mutex
	scanLocks map[string]*scanFileLock
}

func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("database path must not be empty")
	}
	dsn, localPath, err := makeDSN(path)
	if err != nil {
		return nil, err
	}
	if localPath != "" {
		if err := os.MkdirAll(filepath.Dir(localPath), 0o700); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
		if info, err := os.Lstat(localPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("database path %q must not be a symlink", localPath)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect database path: %w", err)
		}
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open SQLite database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var migrationRelease func() error
	var migrationLockCleanup func() error
	if localPath != "" {
		migrationRelease, err = acquireDatabaseMigrationLock(ctx, localPath)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("acquire SQLite migration lock: %w", err)
		}
		if migrationRelease != nil {
			migrationLockCleanup = migrationRelease
			defer func() {
				if migrationLockCleanup != nil {
					_ = migrationLockCleanup()
				}
			}()
		}
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to SQLite database: %w", err)
	}
	if err := applyMigrations(db, schemaMigrations); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate SQLite database: %w", err)
	}
	if localPath != "" {
		if err := os.Chmod(localPath, 0o600); err != nil {
			db.Close()
			return nil, fmt.Errorf("secure database file permissions: %w", err)
		}
	}
	if migrationRelease != nil {
		releaseErr := migrationRelease()
		migrationRelease = nil
		migrationLockCleanup = nil
		if releaseErr != nil {
			_ = db.Close()
			return nil, fmt.Errorf("release SQLite migration lock: %w", releaseErr)
		}
	}
	return &Store{db: db, path: localPath}, nil
}

// OpenReadOnly opens an existing SQLite database without applying migrations
// or changing its permissions. It is intended for report and comparison reads.
func OpenReadOnly(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" || strings.HasPrefix(path, "file:") || path == ":memory:" {
		return nil, errors.New("read-only SQLite path must name an existing filesystem database")
	}
	localPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve read-only database path: %w", err)
	}
	info, err := os.Lstat(localPath)
	if err != nil {
		return nil, fmt.Errorf("inspect read-only database: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("read-only database must be a regular non-symlink file")
	}
	query := url.Values{}
	query.Set("mode", "ro")
	query.Add("_pragma", "busy_timeout(5000)")
	dsn := (&url.URL{Scheme: "file", Path: localPath, RawQuery: query.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open read-only SQLite database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to read-only SQLite database: %w", err)
	}
	return &Store{db: db, path: localPath}, nil
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	if s.db != nil {
		closeErr = s.db.Close()
	}
	s.lockMu.Lock()
	locks := s.scanLocks
	s.scanLocks = nil
	s.lockMu.Unlock()
	for _, lock := range locks {
		if lock != nil {
			closeErr = errors.Join(closeErr, releaseScanFileLock(lock))
		}
	}
	return closeErr
}

func makeDSN(path string) (dsn string, localPath string, err error) {
	if path == ":memory:" {
		query := pragmaQuery()
		return "file::memory:?" + query.Encode(), "", nil
	}
	if strings.HasPrefix(path, "file:") {
		return "", "", fmt.Errorf("SQLite URI paths are not accepted; provide a filesystem path")
	}
	localPath, err = filepath.Abs(path)
	if err != nil {
		return "", "", fmt.Errorf("resolve database path: %w", err)
	}
	fileURL := url.URL{Scheme: "file", Path: localPath, RawQuery: pragmaQuery().Encode()}
	return fileURL.String(), localPath, nil
}

func pragmaQuery() url.Values {
	query := make(url.Values)
	query.Add("_pragma", "foreign_keys(1)")
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(FULL)")
	query.Add("_pragma", "secure_delete(ON)")
	return query
}
