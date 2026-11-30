//go:build linux

package tools

import (
	"fmt"
	"syscall"
)

func platformAvailableDiskSpace(path string) (uint64, error) {
	var stats syscall.Statfs_t
	if err := syscall.Statfs(path, &stats); err != nil {
		return 0, fmt.Errorf("read filesystem space: %w", err)
	}
	return uint64(stats.Bavail) * uint64(stats.Bsize), nil
}
