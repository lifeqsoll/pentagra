//go:build !linux

package scanner

import (
	"os/exec"
	"time"
)

func configureProcessLifetime(command *exec.Cmd) {
	command.WaitDelay = 250 * time.Millisecond
}

func cleanupProcessLifetime(command *exec.Cmd) {
	if command.Process != nil && command.ProcessState == nil {
		_ = command.Process.Kill()
	}
}
