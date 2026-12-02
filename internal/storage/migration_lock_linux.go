//go:build linux

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func acquireMigrationLock(ctx context.Context, lockPath string) (func() error, error) {
	file, err := openPrivateLockFile(lockPath)
	if err != nil {
		return nil, fmt.Errorf("open migration lock: %w", err)
	}
	fd := int(file.Fd())
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() error {
				unlockErr := syscall.Flock(fd, syscall.LOCK_UN)
				closeErr := file.Close()
				if unlockErr != nil {
					unlockErr = fmt.Errorf("unlock migration file: %w", unlockErr)
				}
				if closeErr != nil {
					closeErr = fmt.Errorf("close migration lock file: %w", closeErr)
				}
				return errors.Join(unlockErr, closeErr)
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = file.Close()
			return nil, fmt.Errorf("lock migration file: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func openPrivateLockFile(lockPath string) (*os.File, error) {
	lockDirectory := filepath.Dir(lockPath)
	if err := os.Mkdir(lockDirectory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	info, err := os.Lstat(lockDirectory)
	if err != nil {
		return nil, fmt.Errorf("inspect lock directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("lock directory must be a regular directory")
	}
	if err := os.Chmod(lockDirectory, 0o700); err != nil {
		return nil, fmt.Errorf("secure lock directory: %w", err)
	}
	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	file := os.NewFile(uintptr(fd), lockPath)
	if file == nil {
		_ = syscall.Close(fd)
		return nil, errors.New("open lock returned an invalid file")
	}
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		if err != nil {
			return nil, fmt.Errorf("inspect lock file: %w", err)
		}
		return nil, errors.New("lock file must be a regular file")
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure lock file: %w", err)
	}
	return file, nil
}
