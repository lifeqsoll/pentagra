//go:build linux

package storage

import (
	"errors"
	"fmt"
	"syscall"
)

func scanLockProtocol() string { return "linux-flock-v1" }

func acquireScanFileLock(databasePath, scanID string) (*scanFileLock, error) {
	lockPath := scanLockPath(databasePath, scanID)
	file, err := openPrivateLockFile(lockPath)
	if err != nil {
		return nil, fmt.Errorf("open scan lock: %w", err)
	}
	fd := int(file.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrScanAlreadyRunning
		}
		return nil, fmt.Errorf("acquire scan lock: %w", err)
	}
	return &scanFileLock{file: file}, nil
}

func releaseScanFileLock(lock *scanFileLock) error {
	if lock == nil || lock.file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(lock.file.Fd()), syscall.LOCK_UN)
	closeErr := lock.file.Close()
	if unlockErr != nil {
		unlockErr = fmt.Errorf("release scan lock: %w", unlockErr)
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("close scan lock file: %w", closeErr)
	}
	return errors.Join(unlockErr, closeErr)
}
