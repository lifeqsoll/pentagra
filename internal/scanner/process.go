package scanner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"penta/internal/report"
	"penta/internal/security"
	"penta/internal/tools"
)

const (
	defaultProcessTimeout = 30 * time.Second
	maxProcessTimeout     = 5 * time.Minute
	defaultOutputLimit    = 8 << 20
	maxProcessOutputLimit = 64 << 20
)

// ToolStatusResolver is implemented by the Tool Manager. Adapters identify a
// tool by catalog ID and never discover or construct executable paths.
type ToolStatusResolver interface {
	StatusForIDs(context.Context, []string) ([]tools.ToolStatus, error)
}

type ProcessLimits struct {
	Timeout        time.Duration
	MaxOutputBytes int
	Environment    []string
	Stdin          []byte
}

// ProcessRunner executes a Tool Manager-verified binary directly, without a
// shell. Workspace is required so the child working directory, home, and temp
// files remain on the selected project disk. Captured output is bounded and
// redacted before it leaves the runner.
type ProcessRunner struct {
	Tools     ToolStatusResolver
	Workspace string
}

type ProcessResult struct {
	ToolID      string
	Status      report.ExecutionStatus
	Reason      string
	Stdout      []byte
	Stderr      []byte
	ExitCode    *int
	StartedAt   time.Time
	CompletedAt time.Time
	Duration    time.Duration
}

var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (runner ProcessRunner) Run(ctx context.Context, toolID string, args []string, limits ProcessLimits) ProcessResult {
	started := time.Now().UTC()
	result := ProcessResult{ToolID: toolID, StartedAt: started}
	finish := func(status report.ExecutionStatus, reason string) ProcessResult {
		result.Status = status
		result.Reason = security.Redact(reason)
		result.CompletedAt = time.Now().UTC()
		result.Duration = result.CompletedAt.Sub(started)
		result.Stdout = redactOutput(result.Stdout)
		result.Stderr = redactOutput(result.Stderr)
		return result
	}
	if ctx == nil {
		return finish(report.ExecutionFailedStart, "execution context is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return finish(report.ExecutionCancelled, "execution cancelled before tool resolution")
	}
	if strings.TrimSpace(toolID) == "" {
		return finish(report.ExecutionFailedStart, "tool catalog ID is required")
	}
	if runner.Tools == nil {
		return finish(report.ExecutionFailedStart, "Tool Manager is unavailable")
	}
	if err := validateArguments(args); err != nil {
		return finish(report.ExecutionFailedStart, err.Error())
	}

	statuses, err := runner.Tools.StatusForIDs(ctx, []string{toolID})
	if err != nil {
		if ctx.Err() != nil {
			return finish(report.ExecutionCancelled, "execution cancelled during tool resolution")
		}
		return finish(report.ExecutionFailedStart, "Tool Manager status lookup failed")
	}
	status, found := statusForID(statuses, toolID)
	if !found || status.Status == tools.StatusMissing {
		return finish(report.ExecutionSkippedMissingTool, "tool is not installed according to Tool Manager")
	}
	if status.Status != tools.StatusInstalled || strings.TrimSpace(status.Version) == "" || !verifiedExecutable(status.Path) {
		return finish(report.ExecutionSkippedUnverifiedTool, "Tool Manager did not verify an executable path and version")
	}

	timeout := limits.Timeout
	if timeout == 0 {
		timeout = defaultProcessTimeout
	}
	if timeout < 0 || timeout > maxProcessTimeout {
		return finish(report.ExecutionFailedStart, "configured timeout is outside the supported range")
	}
	outputLimit := limits.MaxOutputBytes
	if outputLimit == 0 {
		outputLimit = defaultOutputLimit
	}
	if outputLimit < 1 || outputLimit > maxProcessOutputLimit {
		return finish(report.ExecutionFailedStart, "configured output limit is outside the supported range")
	}
	if len(limits.Stdin) > 1<<20 {
		return finish(report.ExecutionFailedStart, "configured tool input exceeds the supported byte limit")
	}
	workDir, cleanup, err := runner.workspace()
	if err != nil {
		return finish(report.ExecutionFailedStart, "workspace-local process directory is unavailable")
	}
	defer cleanup()

	processCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output := &boundedProcessOutput{limit: outputLimit, cancel: cancel}
	command := exec.CommandContext(processCtx, status.Path, args...)
	configureProcessLifetime(command)
	defer cleanupProcessLifetime(command)
	command.Dir = workDir
	command.Env, err = processEnvironment(workDir, limits.Environment)
	if err != nil {
		return finish(report.ExecutionFailedStart, "process environment is invalid")
	}
	command.Stdout = output.stream(false)
	command.Stderr = output.stream(true)
	command.Stdin = bytes.NewReader(limits.Stdin)

	runErr := command.Run()
	result.Stdout = output.bytes(false)
	result.Stderr = output.bytes(true)
	if output.exceeded() {
		return finish(report.ExecutionFailedOutputLimit, "tool output exceeded the configured byte limit")
	}
	if ctx.Err() != nil {
		return finish(report.ExecutionCancelled, "execution cancelled")
	}
	if errors.Is(processCtx.Err(), context.DeadlineExceeded) {
		return finish(report.ExecutionFailedTimeout, "tool exceeded the configured timeout")
	}
	if errors.Is(runErr, exec.ErrWaitDelay) {
		return finish(report.ExecutionFailedExit, "tool left a child process holding output streams open")
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			code := exitErr.ExitCode()
			result.ExitCode = &code
			return finish(report.ExecutionFailedExit, "tool exited with a non-zero status")
		}
		return finish(report.ExecutionFailedStart, "tool process could not be started")
	}
	code := 0
	result.ExitCode = &code
	return finish(report.ExecutionCompleted, "")
}

func statusForID(statuses []tools.ToolStatus, toolID string) (tools.ToolStatus, bool) {
	for _, status := range statuses {
		if status.ToolID == toolID {
			return status, true
		}
	}
	return tools.ToolStatus{}, false
}

func verifiedExecutable(path string) bool {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return false
	}
	return true
}

func validateArguments(args []string) error {
	for _, argument := range args {
		if strings.ContainsRune(argument, 0) {
			return fmt.Errorf("command argument contains an invalid NUL byte")
		}
	}
	return nil
}

func (runner ProcessRunner) workspace() (string, func(), error) {
	if strings.TrimSpace(runner.Workspace) == "" || !filepath.IsAbs(runner.Workspace) {
		return "", func() {}, fmt.Errorf("workspace must be an absolute path")
	}
	base := filepath.Join(runner.Workspace, ".cache", "penta-process")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", func() {}, err
	}
	if err := os.Chmod(base, 0o700); err != nil {
		return "", func() {}, err
	}
	workDir, err := os.MkdirTemp(base, "run-")
	if err != nil {
		return "", func() {}, err
	}
	if err := os.Chmod(workDir, 0o700); err != nil {
		_ = os.RemoveAll(workDir)
		return "", func() {}, err
	}
	return workDir, func() { _ = os.RemoveAll(workDir) }, nil
}

func processEnvironment(workDir string, explicit []string) ([]string, error) {
	values := map[string]string{
		"PATH":            os.Getenv("PATH"),
		"HOME":            workDir,
		"USERPROFILE":     workDir,
		"TMPDIR":          filepath.Join(workDir, "tmp"),
		"TMP":             filepath.Join(workDir, "tmp"),
		"TEMP":            filepath.Join(workDir, "tmp"),
		"XDG_CONFIG_HOME": filepath.Join(workDir, "config"),
		"XDG_CACHE_HOME":  filepath.Join(workDir, "cache"),
		"XDG_DATA_HOME":   filepath.Join(workDir, "data"),
		"XDG_STATE_HOME":  filepath.Join(workDir, "state"),
		"LANG":            "C.UTF-8",
		"LC_ALL":          "C.UTF-8",
	}
	if runtime.GOOS == "windows" {
		for _, key := range []string{"SystemRoot", "WINDIR", "PATHEXT"} {
			if value := os.Getenv(key); value != "" {
				values[key] = value
			}
		}
	}
	for _, entry := range explicit {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || !environmentName.MatchString(key) || strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("invalid explicit environment entry")
		}
		if reservedProcessEnvironmentKey(key) {
			return nil, fmt.Errorf("explicit environment cannot override process workspace variables")
		}
		values[key] = value
	}
	if err := os.MkdirAll(filepath.Join(workDir, "tmp"), 0o700); err != nil {
		return nil, err
	}
	for _, child := range []string{"config", "cache", "data", "state"} {
		if err := os.MkdirAll(filepath.Join(workDir, child), 0o700); err != nil {
			return nil, err
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env, nil
}

func reservedProcessEnvironmentKey(key string) bool {
	upper := strings.ToUpper(key)
	if upper == "PATH" || upper == "HOME" || upper == "USERPROFILE" || upper == "TMPDIR" || upper == "TMP" || upper == "TEMP" || upper == "SYSTEMROOT" || upper == "WINDIR" {
		return true
	}
	return strings.HasPrefix(upper, "XDG_")
}

func redactOutput(data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	return []byte(security.Redact(string(data)))
}

type boundedProcessOutput struct {
	mu       sync.Mutex
	limit    int
	total    int
	stdout   []byte
	stderr   []byte
	wasLimit bool
	cancel   context.CancelFunc
}

type processOutputStream struct {
	output *boundedProcessOutput
	stderr bool
}

func (output *boundedProcessOutput) stream(stderr bool) *processOutputStream {
	return &processOutputStream{output: output, stderr: stderr}
}

func (stream *processOutputStream) Write(data []byte) (int, error) {
	output := stream.output
	output.mu.Lock()
	remaining := output.limit - output.total
	if remaining < 0 {
		remaining = 0
	}
	kept := len(data)
	if kept > remaining {
		kept = remaining
		output.wasLimit = true
	}
	if kept > 0 {
		if stream.stderr {
			output.stderr = append(output.stderr, data[:kept]...)
		} else {
			output.stdout = append(output.stdout, data[:kept]...)
		}
		output.total += kept
	}
	exceeded := output.wasLimit
	output.mu.Unlock()
	if exceeded {
		output.cancel()
	}
	return len(data), nil
}

func (output *boundedProcessOutput) bytes(stderr bool) []byte {
	output.mu.Lock()
	defer output.mu.Unlock()
	if stderr {
		return append([]byte(nil), output.stderr...)
	}
	return append([]byte(nil), output.stdout...)
}

func (output *boundedProcessOutput) exceeded() bool {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.wasLimit
}
