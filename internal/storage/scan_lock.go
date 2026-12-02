package storage

import (
	"fmt"
	"os"
	"path/filepath"
)

type scanFileLock struct {
	file *os.File
}

// acquireScanExecutionLock returns false when this Store already owns the
// scan's in-process lock. Persistent stores also use an OS lock so another
// process can distinguish a live scan from an interrupted one.
func (store *Store) acquireScanExecutionLock(scanID string) (bool, error) {
	if store == nil || !stableIDPattern.MatchString(scanID) {
		return false, fmt.Errorf("scan execution lock identifier is invalid")
	}
	store.lockMu.Lock()
	defer store.lockMu.Unlock()
	if store.scanLocks == nil {
		store.scanLocks = make(map[string]*scanFileLock)
	}
	if _, held := store.scanLocks[scanID]; held {
		return false, nil
	}
	if store.path == "" {
		store.scanLocks[scanID] = nil
		return true, nil
	}
	lock, err := acquireScanFileLock(store.path, scanID)
	if err != nil {
		return false, err
	}
	store.scanLocks[scanID] = lock
	return true, nil
}

func (store *Store) releaseScanExecutionLock(scanID string) error {
	if store == nil {
		return nil
	}
	store.lockMu.Lock()
	lock, held := store.scanLocks[scanID]
	delete(store.scanLocks, scanID)
	store.lockMu.Unlock()
	if !held || lock == nil {
		return nil
	}
	return releaseScanFileLock(lock)
}

func scanLockPath(databasePath, scanID string) string {
	return filepath.Join(filepath.Dir(databasePath), ".scan-locks", scanID+".lock")
}
