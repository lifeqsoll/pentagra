//go:build !linux

package storage

import (
	"fmt"
	"runtime"
)

func acquireScanFileLock(_, _ string) (*scanFileLock, error) {
	return nil, fmt.Errorf("persistent scan execution locks are currently supported only on Linux; current platform is %s", runtime.GOOS)
}

func releaseScanFileLock(*scanFileLock) error { return nil }

func scanLockProtocol() string { return "unsupported" }
