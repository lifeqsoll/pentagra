package scanner

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"

	"penta/internal/report"
	"penta/internal/tools"
)

type processBenchmarkResolver []tools.ToolStatus

func (resolver processBenchmarkResolver) StatusForIDs(context.Context, []string) ([]tools.ToolStatus, error) {
	return []tools.ToolStatus(resolver), nil
}

// BenchmarkProcessRunnerSyntheticHelper compares the bounded Tool Manager
// process path with direct execution of the same local test helper. The helper
// emits fixed synthetic text and performs no network or filesystem activity.
func BenchmarkProcessRunnerSyntheticHelper(b *testing.B) {
	executable, err := os.Executable()
	if err != nil {
		b.Fatal(err)
	}
	args := []string{"-test.run=^TestProcessRunnerChildHelper$"}
	environment := []string{"PENTA_PROCESS_HELPER_MODE=success"}
	workspace := b.TempDir()
	resolver := processBenchmarkResolver{{
		ToolID: "helper", Name: "synthetic process helper", Status: tools.StatusInstalled,
		Version: "test-helper-1", Path: executable,
	}}
	runner := ProcessRunner{Tools: resolver, Workspace: workspace}

	b.Run("direct_exec", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			command := exec.Command(executable, args...)
			command.Dir = workspace
			command.Env = environment
			command.Stdout = io.Discard
			command.Stderr = io.Discard
			if err := command.Run(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("managed_process_runner", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			result := runner.Run(context.Background(), "helper", args, ProcessLimits{
				Environment: environment, MaxOutputBytes: 1024,
			})
			if result.Status != report.ExecutionCompleted || !result.OutputAvailable || result.OutputTruncated {
				b.Fatalf("synthetic helper result = %#v", result)
			}
		}
	})
}
