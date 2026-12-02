//go:build linux

package tools

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const toolProcessPipeWaitDelay = 250 * time.Millisecond

func configureToolProcessLifetime(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.WaitDelay = toolProcessPipeWaitDelay
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}
		return killToolProcessGroup(command.Process.Pid)
	}
}

func cleanupToolProcessLifetime(command *exec.Cmd) {
	if command.Process != nil {
		_ = killToolProcessGroup(command.Process.Pid)
	}
}

func killToolProcessGroup(pid int) error {
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
