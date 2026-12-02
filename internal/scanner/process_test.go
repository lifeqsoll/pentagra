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
		fmt.Fprintln(os.Stdout, "child started")
		os.Exit(0)
	case "large":
		_, _ = os.Stdout.Write([]byte(strings.Repeat("x", 64<<10)))
	case "stdin":
		data, _ := io.ReadAll(os.Stdin)
		_, _ = os.Stdout.Write(data)
	default:
		os.Exit(99)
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
