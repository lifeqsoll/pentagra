package report

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestExecutionFailureSupportsErrorsIsAndAsWithoutSerializingCause(t *testing.T) {
	var nilFailure *ExecutionFailure
	if nilFailure.Error() != "" {
		t.Fatal("nil ExecutionFailure.Error() should be empty")
	}
	if got := (&ExecutionFailure{Code: ErrorCancelled}).Error(); got != string(ErrorCancelled) {
		t.Fatalf("empty-message execution failure = %q, want code %q", got, ErrorCancelled)
	}
	cause := errors.New("password=private-value")
	failure := NewExecutionFailure(ErrorDeadlineExceeded, "http-analysis", "task timed out token=secret-value", true, cause)
	if !errors.Is(failure, ErrDeadlineExceeded) || !errors.Is(failure, cause) {
		t.Fatalf("errors.Is did not preserve typed and causal identity: %v", failure)
	}
	var typed *ExecutionFailure
	if !errors.As(failure, &typed) || typed != failure {
		t.Fatalf("errors.As() = %#v, want the original typed failure", typed)
	}
	if strings.Contains(failure.Error(), "secret-value") || strings.Contains(failure.Error(), "private-value") {
		t.Fatalf("Error() exposed a secret: %q", failure.Error())
	}
	encoded, err := json.Marshal(failure)
	if err != nil {
		t.Fatalf("Marshal(ExecutionFailure): %v", err)
	}
	if strings.Contains(string(encoded), "secret-value") || strings.Contains(string(encoded), "private-value") || strings.Contains(string(encoded), "Cause") {
		t.Fatalf("serialized execution failure exposed sensitive cause data: %s", encoded)
	}
}

func TestExecutionFailureForStatusUsesStableCodes(t *testing.T) {
	tests := []struct {
		status    ExecutionStatus
		wantCode  ExecutionErrorCode
		wantRetry bool
	}{
		{ExecutionSkippedConfiguration, ErrorInvalidConfiguration, false},
		{ExecutionDeniedScope, ErrorScopeDenied, false},
		{ExecutionSkippedMissingTool, ErrorDependencyUnavailable, true},
		{ExecutionBlockedDependency, ErrorDependencyUnavailable, true},
		{ExecutionFailedStart, ErrorInitializationFailed, false},
		{ExecutionFailedExit, ErrorExecutionFailed, true},
		{ExecutionFailedTimeout, ErrorDeadlineExceeded, true},
		{ExecutionCancelled, ErrorCancelled, false},
		{ExecutionFailedOutputLimit, ErrorOutputInvalid, false},
		{ExecutionFailedParse, ErrorOutputInvalid, false},
	}
	for _, test := range tests {
		t.Run(string(test.status), func(t *testing.T) {
			failure := ExecutionFailureForStatus(test.status, "http-analysis", "safe message", nil)
			if failure == nil || failure.Code != test.wantCode || failure.Component != "http-analysis" || failure.Retryable != test.wantRetry {
				t.Fatalf("ExecutionFailureForStatus(%q) = %#v", test.status, failure)
			}
		})
	}
	if failure := ExecutionFailureForStatus(ExecutionCompleted, "http-analysis", "", nil); failure != nil {
		t.Fatalf("completed execution has failure %#v", failure)
	}
}

func TestJSONAndMarkdownExposeRedactedTypedExecutionFailure(t *testing.T) {
	input := sampleReport()
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "http-analysis", Status: ExecutionFailedTimeout,
		Reason: "task timed out token=secret-value",
		Failure: &ExecutionFailure{
			Code: ErrorDeadlineExceeded, Component: "http-analysis",
			Message: "deadline exceeded token=secret-value", Retryable: true,
			Cause: errors.New("password=private-value"),
		},
	}}
	var output strings.Builder
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON(): %v", err)
	}
	if strings.Contains(output.String(), "secret-value") || strings.Contains(output.String(), "private-value") {
		t.Fatalf("JSON exposed a sensitive execution error: %s", output.String())
	}
	var decoded Report
	if err := json.Unmarshal([]byte(output.String()), &decoded); err != nil {
		t.Fatalf("Unmarshal(report): %v", err)
	}
	if len(decoded.ModuleExecutions) != 1 || decoded.ModuleExecutions[0].Failure == nil || decoded.ModuleExecutions[0].Failure.Code != ErrorDeadlineExceeded || !decoded.ModuleExecutions[0].Failure.Retryable {
		t.Fatalf("typed execution failure did not round-trip: %#v", decoded.ModuleExecutions)
	}
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	if !strings.Contains(output.String(), "deadline\\_exceeded") || !strings.Contains(output.String(), "retryable") || strings.Contains(output.String(), "secret-value") || strings.Contains(output.String(), "private-value") {
		t.Fatalf("Markdown omitted typed failure details or leaked a secret: %s", output.String())
	}
}
