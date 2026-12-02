//go:build linux

package scanner

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const processPipeWaitDelay = 250 * time.Millisecond

func configureProcessLifetime(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.WaitDelay = processPipeWaitDelay
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}
		return killProcessGroup(command.Process.Pid)
	}
}

func cleanupProcessLifetime(command *exec.Cmd) {
	if command.Process != nil {
		_ = killProcessGroup(command.Process.Pid)
	}
}

func killProcessGroup(pid int) error {
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
