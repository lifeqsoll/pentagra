//go:build linux

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
)

func TestProcessRunnerCancellationStopsDescendantsAndCleansWorkspace(t *testing.T) {
	for attempt := 0; attempt < 3; attempt++ {
		workspace := t.TempDir()
		pidPath := filepath.Join(t.TempDir(), "child.pid")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		resultCh := make(chan ProcessResult, 1)
		runner := ProcessRunner{Tools: helperResolver(t), Workspace: workspace}
		go func() {
			resultCh <- runner.Run(ctx, "helper", helperArgs(), ProcessLimits{Environment: []string{
				"PENTA_PROCESS_HELPER_MODE=spawn-child",
				"PENTA_PROCESS_CHILD_PID_FILE=" + pidPath,
			}})
		}()

		childPID := waitForChildPID(t, pidPath, resultCh)
		if !processIsRunning(childPID) {
			cancel()
			t.Fatalf("attempt %d: helper child %d was not running before cancellation", attempt+1, childPID)
		}
		cancel()
		select {
		case result := <-resultCh:
			if result.Status != report.ExecutionCancelled || !result.Cancelled || result.TimedOut {
				t.Fatalf("attempt %d: process result = %#v, want cancelled", attempt+1, result)
			}
		case <-time.After(time.Second):
			t.Fatalf("attempt %d: ProcessRunner did not return after cancellation", attempt+1)
		}
		if err := waitForProcessExit(childPID, time.Second); err != nil {
			t.Fatalf("attempt %d: %v", attempt+1, err)
		}
		processRoot := filepath.Join(workspace, ".cache", "penta-process")
		entries, err := os.ReadDir(processRoot)
		if err != nil {
			t.Fatalf("attempt %d: read isolated process workspace: %v", attempt+1, err)
		}
		if len(entries) != 0 {
			t.Fatalf("attempt %d: isolated process workspace retained %d entries", attempt+1, len(entries))
		}
	}
}

func waitForChildPID(t *testing.T, path string, resultCh <-chan ProcessResult) int {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr != nil || pid <= 0 {
				t.Fatalf("invalid child PID %q: %v", data, parseErr)
			}
			return pid
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read child PID: %v", err)
		}
		select {
		case result := <-resultCh:
			t.Fatalf("process exited before child PID was recorded: %#v", result)
		case <-deadline.C:
			t.Fatal("process helper did not record its child PID")
		case <-poll.C:
		}
	}
}

func waitForProcessExit(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for processIsRunning(pid) {
		if time.Now().After(deadline) {
			return fmt.Errorf("helper child %d is still running after cancellation", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

func processIsRunning(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	closeCommand := strings.LastIndexByte(string(data), ')')
	if closeCommand < 0 {
		return true
	}
	fields := strings.Fields(string(data)[closeCommand+1:])
	return len(fields) == 0 || fields[0] != "Z"
}
