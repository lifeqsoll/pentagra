package scanner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/tools"
)

type statusResolverStub struct {
	statuses  []tools.ToolStatus
	err       error
	requested []string
}

func (stub *statusResolverStub) StatusForIDs(_ context.Context, ids []string) ([]tools.ToolStatus, error) {
	stub.requested = append([]string(nil), ids...)
	return stub.statuses, stub.err
}

func TestProcessRunnerChildHelper(t *testing.T) {
	mode := os.Getenv("PENTA_PROCESS_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "success":
		fmt.Fprint(os.Stdout, "helper stdout")
		fmt.Fprint(os.Stderr, "helper stderr")
	case "exit":
		fmt.Fprint(os.Stderr, "password: hunter2")
		os.Exit(7)
	case "sleep":
		time.Sleep(2 * time.Second)
	case "spawn-child":
		child := exec.Command(os.Args[0], "-test.run=^TestProcessRunnerChildHelper$")
		child.Env = []string{"PENTA_PROCESS_HELPER_MODE=sleep"}
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(98)
		}
		if pidPath := os.Getenv("PENTA_PROCESS_CHILD_PID_FILE"); pidPath != "" {
			if err := os.WriteFile(pidPath, []byte(fmt.Sprint(child.Process.Pid)), 0o600); err != nil {
				os.Exit(95)
			}
		}
		fmt.Fprintln(os.Stdout, "child started")
		os.Exit(0)
	case "large":
		_, _ = os.Stdout.Write([]byte(strings.Repeat("x", 64<<10)))
	case "stdin":
		data, _ := io.ReadAll(os.Stdin)
		_, _ = os.Stdout.Write(data)
	case "empty":
		os.Exit(0)
	case "workspace":
		workingDirectory, err := os.Getwd()
		if err != nil {
			os.Exit(97)
		}
		fmt.Fprint(os.Stdout, workingDirectory)
	case "cancel-active":
		readyFile := os.Getenv("PENTA_PROCESS_READY_FILE")
		if readyFile == "" || os.WriteFile(readyFile, []byte("ready"), 0o600) != nil {
			os.Exit(96)
		}
		time.Sleep(30 * time.Second)
	default:
		os.Exit(99)
	}
}

func TestProcessRunnerRemovesIsolatedWorkspaceAfterExit(t *testing.T) {
	workspace := t.TempDir()
	runner := ProcessRunner{Tools: helperResolver(t), Workspace: workspace}
	result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{
		Environment: []string{"PENTA_PROCESS_HELPER_MODE=workspace"},
	})
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("workspace helper status = %s, reason=%q", result.Status, result.Reason)
	}
	workDir := strings.TrimSpace(string(result.Stdout))
	base := filepath.Join(workspace, ".cache", "penta-process")
	if !filepath.IsAbs(workDir) || !strings.HasPrefix(workDir, base+string(os.PathSeparator)) {
		t.Fatalf("helper working directory %q is outside private workspace %q", workDir, base)
	}
	if _, err := os.Stat(workDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated process directory remains after Run(): stat error = %v", err)
	}
}

func helperResolver(t *testing.T) *statusResolverStub {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &statusResolverStub{statuses: []tools.ToolStatus{{
		ToolID: "helper", Name: "test helper", Status: tools.StatusInstalled,
		Version: "test-helper-1", Path: executable,
	}}}
}

func helperArgs() []string {
	return []string{"-test.run=^TestProcessRunnerChildHelper$"}
}

func TestProcessRunnerRequiresToolManagerResolution(t *testing.T) {
	resolver := &statusResolverStub{statuses: []tools.ToolStatus{{ToolID: "helper", Status: tools.StatusMissing}}}
	runner := ProcessRunner{Tools: resolver, Workspace: t.TempDir()}
	result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{})
	if result.Status != report.ExecutionSkippedMissingTool || result.Reason == "" {
		t.Fatalf("result = %#v, want explicit missing-tool skip", result)
	}
	if execution := result.ReportExecution(""); execution.Availability != report.ToolAvailabilityUnavailable || execution.UsageStatus != report.ToolUsageNotUsed || execution.ToolVersion != "unknown" || execution.ToolName != "helper" {
		t.Fatalf("missing tool snapshot = %#v", execution)
	}
	if len(resolver.requested) != 1 || resolver.requested[0] != "helper" {
		t.Fatalf("resolved tool IDs = %v", resolver.requested)
	}
}

func TestProcessRunnerRejectsUnverifiedTools(t *testing.T) {
	for _, status := range []tools.ToolStatus{
		{ToolID: "helper", Status: tools.StatusIncompatible, Path: "/tmp/helper", Version: "1.0"},
		{ToolID: "helper", Status: tools.StatusInstalled, Path: "/tmp/helper"},
	} {
		t.Run(string(status.Status)+status.Version, func(t *testing.T) {
			runner := ProcessRunner{Tools: &statusResolverStub{statuses: []tools.ToolStatus{status}}, Workspace: t.TempDir()}
			result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{})
			if result.Status != report.ExecutionSkippedUnverifiedTool || result.Reason == "" {
				t.Fatalf("result = %#v, want explicit unverified-tool skip", result)
			}
		})
	}
}

func TestProcessRunnerCapturesSeparateStreams(t *testing.T) {
	runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
	result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{Environment: []string{"PENTA_PROCESS_HELPER_MODE=success"}})
	if result.Status != report.ExecutionCompleted || !strings.HasPrefix(string(result.Stdout), "helper stdout") || string(result.Stderr) != "helper stderr" {
		t.Fatalf("result = %#v", result)
	}
	if result.ExitCode == nil || *result.ExitCode != 0 || result.Duration < 0 || result.ToolVersion != "test-helper-1" ||
		!result.OutputAvailable || result.OutputTruncated || result.TimedOut || result.Cancelled || result.ProcessStartedAt.IsZero() ||
		result.StartupDuration < 0 || result.ExecutionDuration < 0 || result.OutputCollectionDuration < 0 {
		t.Fatalf("execution metadata = %#v", result)
	}
	execution := result.ReportExecution("valid")
	if execution.ToolName != "test helper" || execution.VersionDetectionStatus != report.VersionDetectionDetected || execution.Availability != report.ToolAvailabilityAvailable || execution.UsageStatus != report.ToolUsageUsed {
		t.Fatalf("used tool snapshot = %#v", execution)
	}
}

func TestProcessRunnerRecordsConfigurationValidationDuration(t *testing.T) {
	runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
	result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{Environment: []string{"PENTA_PROCESS_HELPER_MODE=success"}})
	if result.Status != report.ExecutionCompleted || result.ConfigurationValidationDuration <= 0 {
		t.Fatalf("configuration validation phase = %s / %s, want a completed process with a measured validation phase", result.Status, result.ConfigurationValidationDuration)
	}
	execution := result.ReportExecution("valid")
	if execution.ConfigurationValidationDurationNS != result.ConfigurationValidationDuration.Nanoseconds() {
		t.Fatalf("reported configuration validation duration = %d ns, process measurement = %d ns", execution.ConfigurationValidationDurationNS, result.ConfigurationValidationDuration.Nanoseconds())
	}
}

func TestProcessRunnerPassesBoundedInputToTool(t *testing.T) {
	runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
	result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{
		Environment: []string{"PENTA_PROCESS_HELPER_MODE=stdin"}, Stdin: []byte("example.org\n"),
	})
	if result.Status != report.ExecutionCompleted || !strings.HasPrefix(string(result.Stdout), "example.org\n") {
		t.Fatalf("stdin result = %#v", result)
	}
}

func TestProcessRunnerRecordsLaunchAndExitFailures(t *testing.T) {
	t.Run("launch", func(t *testing.T) {
		if os.PathSeparator == '\\' {
			t.Skip("invalid interpreter launch fixture is Unix-specific")
		}
		brokenExecutable := filepath.Join(t.TempDir(), "broken-tool")
		if err := os.WriteFile(brokenExecutable, []byte("#!/path/that/does/not/exist\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(brokenExecutable, 0o700); err != nil {
			t.Fatal(err)
		}
		resolver := &statusResolverStub{statuses: []tools.ToolStatus{{ToolID: "helper", Status: tools.StatusInstalled, Version: "1.0", Path: brokenExecutable}}}
		runner := ProcessRunner{Tools: resolver, Workspace: t.TempDir()}
		result := runner.Run(context.Background(), "helper", nil, ProcessLimits{})
		if result.Status != report.ExecutionFailedStart || result.Reason == "" {
			t.Fatalf("result = %#v, want launch failure", result)
		}
	})
	t.Run("nonzero exit", func(t *testing.T) {
		runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
		result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{Environment: []string{"PENTA_PROCESS_HELPER_MODE=exit"}})
		if result.Status != report.ExecutionFailedExit || result.ExitCode == nil || *result.ExitCode != 7 {
			t.Fatalf("result = %#v, want exit status 7", result)
		}
		if strings.Contains(string(result.Stderr), "hunter2") || strings.Contains(result.Reason, "hunter2") {
			t.Fatalf("secret was not redacted: %#v", result)
		}
	})
}

func TestProcessRunnerRecordsTimeoutAndCancellation(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
		result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{Timeout: 40 * time.Millisecond, Environment: []string{"PENTA_PROCESS_HELPER_MODE=sleep"}})
		if result.Status != report.ExecutionFailedTimeout || result.Reason == "" || !result.TimedOut || result.Cancelled || result.TerminationReason == "" {
			t.Fatalf("result = %#v, want timeout", result)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
		result := runner.Run(ctx, "helper", helperArgs(), ProcessLimits{Environment: []string{"PENTA_PROCESS_HELPER_MODE=success"}})
		if result.Status != report.ExecutionCancelled || !result.Cancelled || result.TimedOut {
			t.Fatalf("result = %#v, want cancelled", result)
		}
	})
	t.Run("parent deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
		result := runner.Run(ctx, "helper", helperArgs(), ProcessLimits{})
		if result.Status != report.ExecutionFailedTimeout || !result.TimedOut || result.Cancelled {
			t.Fatalf("result = %#v, want deadline outcome", result)
		}
	})
}

func TestProcessRunnerCancellationStopsActiveProcess(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "process-ready")
	runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resultCh := make(chan ProcessResult, 1)
	started := time.Now()
	go func() {
		resultCh <- runner.Run(ctx, "helper", helperArgs(), ProcessLimits{Environment: []string{
			"PENTA_PROCESS_HELPER_MODE=cancel-active",
			"PENTA_PROCESS_READY_FILE=" + readyFile,
		}})
	}()

	readyDeadline := time.NewTimer(2 * time.Second)
	defer readyDeadline.Stop()
	readyPoll := time.NewTicker(5 * time.Millisecond)
	defer readyPoll.Stop()
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat helper readiness marker: %v", err)
		}
		select {
		case result := <-resultCh:
			t.Fatalf("helper exited before becoming cancellable: %#v", result)
		case <-readyDeadline.C:
			t.Fatal("helper did not become ready for cancellation")
		case <-readyPoll.C:
		}
	}

	cancel()
	select {
	case result := <-resultCh:
		if result.Status != report.ExecutionCancelled || !result.Cancelled || result.TimedOut {
			t.Fatalf("active cancellation result = %#v", result)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("Run() took %s to stop after cancellation", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("Run() did not stop after cancelling an active helper process")
	}
}

func TestProcessRunnerReportsEmptyOutput(t *testing.T) {
	runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
	result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{
		Environment: []string{"PENTA_PROCESS_HELPER_MODE=empty", "GOCOVERDIR=" + t.TempDir()},
	})
	if result.Status != report.ExecutionCompleted || result.OutputAvailable || len(result.Stdout) != 0 || len(result.Stderr) != 0 || result.OutputTruncated {
		t.Fatalf("empty-output process result = %#v", result)
	}
}

func TestProcessRunnerTimeoutStopsDescendantsHoldingOutputPipes(t *testing.T) {
	runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
	started := time.Now()
	result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{
		Timeout: 50 * time.Millisecond, Environment: []string{"PENTA_PROCESS_HELPER_MODE=spawn-child"},
	})
	if result.Status != report.ExecutionFailedTimeout {
		t.Fatalf("result = %#v, want timeout", result)
	}
	if elapsed := time.Since(started); elapsed > 750*time.Millisecond {
		t.Fatalf("Run() took %s after timeout; a child may still hold the output pipe", elapsed)
	}
}

func TestProcessRunnerCapsOutput(t *testing.T) {
	runner := ProcessRunner{Tools: helperResolver(t), Workspace: t.TempDir()}
	result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{MaxOutputBytes: 128, Environment: []string{"PENTA_PROCESS_HELPER_MODE=large"}})
	if result.Status != report.ExecutionFailedOutputLimit || len(result.Stdout)+len(result.Stderr) > 128 || !result.OutputTruncated {
		t.Fatalf("result status=%s output bytes=%d", result.Status, len(result.Stdout)+len(result.Stderr))
	}
}

func TestProcessRunnerDoesNotLeakToolManagerErrors(t *testing.T) {
	resolver := &statusResolverStub{err: errors.New("password: hunter2")}
	runner := ProcessRunner{Tools: resolver, Workspace: t.TempDir()}
	result := runner.Run(context.Background(), "helper", helperArgs(), ProcessLimits{})
	if result.Status != report.ExecutionFailedStart || strings.Contains(result.Reason, "hunter2") {
		t.Fatalf("result = %#v, secret leaked or wrong status", result)
	}
}
