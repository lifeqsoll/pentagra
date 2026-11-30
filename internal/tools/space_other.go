//go:build !linux

package tools

import "fmt"

func platformAvailableDiskSpace(string) (uint64, error) {
	return 0, fmt.Errorf("free-space checks are currently supported only on Linux")
}
