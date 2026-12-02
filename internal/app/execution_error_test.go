package app

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"penta/internal/report"
)

func TestScanResultTextIncludesTypedFailureContext(t *testing.T) {
	command := &cobra.Command{}
	var output bytes.Buffer
	command.SetOut(&output)
	failure := report.NewExecutionFailure(report.ErrorScopeDenied, "http-analysis", "authorization scope ended", false, nil)
	if err := writeScanResult(command, report.Report{
		ID: "scan-typed-failure",
		ModuleExecutions: []report.ModuleExecution{{
			ID: "task-1", ModuleID: "http-analysis", Status: report.ExecutionDeniedScope,
			Reason: "authorization scope ended", Failure: failure,
		}},
	}, "", false); err != nil {
		t.Fatalf("writeScanResult(): %v", err)
	}
	for _, expected := range []string{"scope_denied", "component=http-analysis", "retryable=false", "authorization scope ended"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("scan output omitted typed error field %q: %s", expected, output.String())
		}
	}
}

func TestScanResultTextEscapesTerminalControls(t *testing.T) {
	command := &cobra.Command{}
	var output bytes.Buffer
	command.SetOut(&output)
	if err := writeScanResult(command, report.Report{
		ID:       "scan-\x1b[2J",
		Warnings: []string{"warning-\x1b[2J"},
		ModuleExecutions: []report.ModuleExecution{{
			ID: "task-1", ModuleID: "http-\x1b[2J", Status: report.ExecutionPartial,
			Reason: "partial-\x1b[2J",
		}},
	}, "", false); err != nil {
		t.Fatalf("writeScanResult(): %v", err)
	}
	got := output.String()
	if strings.ContainsRune(got, '\x1b') {
		t.Fatalf("scan summary contains a terminal control rune: %q", got)
	}
	for _, expected := range []string{`scan-\u001B[2J`, `warning-\u001B[2J`, `http-\u001B[2J`, `partial-\u001B[2J`} {
		if !strings.Contains(got, expected) {
			t.Fatalf("scan summary did not visibly escape %q: %q", expected, got)
		}
	}
}

func TestPersistenceFailureUsesTypedSafeErrorAndPreservesCause(t *testing.T) {
	cause := errors.New("sqlite path token=private-value")
	err := persistenceFailure("could not persist the scan checkpoint", cause)
	var failure *report.ExecutionFailure
	if !errors.As(err, &failure) || failure.Code != report.ErrorPersistenceFailed || failure.Component != "storage" || !errors.Is(err, cause) {
		t.Fatalf("persistence error = %#v; typed details or causal identity were lost", err)
	}
	if strings.Contains(err.Error(), "private-value") {
		t.Fatalf("persistence error leaked its cause: %v", err)
	}
}
