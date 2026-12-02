//go:build !linux

package tools

import (
	"os/exec"
	"time"
)

func configureToolProcessLifetime(command *exec.Cmd) {
	command.WaitDelay = 250 * time.Millisecond
}

func cleanupToolProcessLifetime(command *exec.Cmd) {
	if command.Process != nil && command.ProcessState == nil {
		_ = command.Process.Kill()
	}
}
