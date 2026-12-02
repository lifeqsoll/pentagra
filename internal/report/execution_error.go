package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"penta/internal/security"
)

type ExecutionErrorCode string

const (
	ErrorInvalidConfiguration  ExecutionErrorCode = "invalid_configuration"
	ErrorScopeDenied           ExecutionErrorCode = "scope_denied"
	ErrorDependencyUnavailable ExecutionErrorCode = "dependency_unavailable"
	ErrorInitializationFailed  ExecutionErrorCode = "initialization_failed"
	ErrorExecutionFailed       ExecutionErrorCode = "execution_failed"
	ErrorDeadlineExceeded      ExecutionErrorCode = "deadline_exceeded"
	ErrorCancelled             ExecutionErrorCode = "cancelled"
	ErrorOutputInvalid         ExecutionErrorCode = "output_invalid"
	ErrorNormalizationFailed   ExecutionErrorCode = "normalization_failed"
	ErrorPersistenceFailed     ExecutionErrorCode = "persistence_failed"
	ErrorInternal              ExecutionErrorCode = "internal_error"
)

// ExecutionFailure is a safe, serializable failure contract. Cause remains
// local to the process and never enters reports or API responses.
type ExecutionFailure struct {
	Code      ExecutionErrorCode `json:"code"`
	Component string             `json:"component,omitempty"`
	Message   string             `json:"message"`
	Retryable bool               `json:"retryable"`
	Cause     error              `json:"-"`
}

func NewExecutionFailure(code ExecutionErrorCode, component, message string, retryable bool, cause error) *ExecutionFailure {
	return &ExecutionFailure{
		Code: code, Component: security.Redact(strings.TrimSpace(component)),
		Message: security.Redact(strings.TrimSpace(message)), Retryable: retryable, Cause: cause,
	}
}

func (failure *ExecutionFailure) Error() string {
	if failure == nil {
		return ""
	}
	if failure.Message == "" {
		return string(failure.Code)
	}
	return fmt.Sprintf("%s: %s", failure.Code, security.Redact(failure.Message))
}

func (failure ExecutionFailure) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Code      ExecutionErrorCode `json:"code"`
		Component string             `json:"component,omitempty"`
		Message   string             `json:"message"`
		Retryable bool               `json:"retryable"`
	}{
		Code: failure.Code, Component: security.Redact(failure.Component),
		Message: security.Redact(failure.Message), Retryable: failure.Retryable,
	})
}

func (failure *ExecutionFailure) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.Cause
}

func (failure *ExecutionFailure) Is(target error) bool {
	var expected *ExecutionFailure
	return errors.As(target, &expected) && expected.Code != "" && failure != nil && failure.Code == expected.Code
}

var (
	ErrInvalidConfiguration  = &ExecutionFailure{Code: ErrorInvalidConfiguration}
	ErrScopeDenied           = &ExecutionFailure{Code: ErrorScopeDenied}
	ErrDependencyUnavailable = &ExecutionFailure{Code: ErrorDependencyUnavailable}
	ErrInitializationFailed  = &ExecutionFailure{Code: ErrorInitializationFailed}
	ErrExecutionFailed       = &ExecutionFailure{Code: ErrorExecutionFailed}
	ErrDeadlineExceeded      = &ExecutionFailure{Code: ErrorDeadlineExceeded}
	ErrCancelled             = &ExecutionFailure{Code: ErrorCancelled}
	ErrOutputInvalid         = &ExecutionFailure{Code: ErrorOutputInvalid}
	ErrNormalizationFailed   = &ExecutionFailure{Code: ErrorNormalizationFailed}
	ErrPersistenceFailed     = &ExecutionFailure{Code: ErrorPersistenceFailed}
	ErrInternal              = &ExecutionFailure{Code: ErrorInternal}
)

// ExecutionFailureForStatus maps the stable execution state to a stable error
// category. Classification is state-based and never parses the human message.
func ExecutionFailureForStatus(status ExecutionStatus, component, message string, cause error) *ExecutionFailure {
	var code ExecutionErrorCode
	retryable := false
	switch status {
	case ExecutionSkippedConfiguration:
		code = ErrorInvalidConfiguration
	case ExecutionDeniedScope:
		code = ErrorScopeDenied
	case ExecutionSkippedMissingTool, ExecutionSkippedUnverifiedTool, ExecutionBlockedDependency:
		code, retryable = ErrorDependencyUnavailable, true
	case ExecutionFailedStart:
		code = ErrorInitializationFailed
	case ExecutionFailedExit, ExecutionPartial:
		code, retryable = ErrorExecutionFailed, true
	case ExecutionFailedTimeout:
		code, retryable = ErrorDeadlineExceeded, true
	case ExecutionCancelled:
		code = ErrorCancelled
	case ExecutionFailedOutputLimit, ExecutionFailedParse:
		code = ErrorOutputInvalid
	case ExecutionCompleted, ExecutionRunning:
		return nil
	default:
		code = ErrorInternal
	}
	return NewExecutionFailure(code, component, message, retryable, cause)
}

func validExecutionErrorCode(code ExecutionErrorCode) bool {
	switch code {
	case ErrorInvalidConfiguration, ErrorScopeDenied, ErrorDependencyUnavailable, ErrorInitializationFailed,
		ErrorExecutionFailed, ErrorDeadlineExceeded, ErrorCancelled, ErrorOutputInvalid,
		ErrorNormalizationFailed, ErrorPersistenceFailed, ErrorInternal:
		return true
	default:
		return false
	}
}
