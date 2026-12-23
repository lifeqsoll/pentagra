package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

type Status string

const (
	StatusInstalled      Status = "installed"
	StatusMissing        Status = "missing"
	StatusIncompatible   Status = "incompatible"
	StatusUnsupported    Status = "unsupported"
	StatusAlreadyPresent Status = "already_present"
	StatusFailed         Status = "failed"
)

type ToolStatus struct {
	ToolID  string `json:"tool_id"`
	Name    string `json:"name"`
	Status  Status `json:"status"`
	Version string `json:"version,omitempty"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message,omitempty"`
}

type Manager struct {
	Registry       *Registry
	ManagedDir     string
	Root           string
	Platform       Platform
	Runner         Runner
	Lookup         func(string) (string, error)
	GoExecutable   string
	AvailableSpace func(string) (uint64, error)
}

var versionNumberPattern = regexp.MustCompile(`v?[0-9]+(?:\.[0-9]+){0,3}(?:[-+][0-9A-Za-z.-]+)?`)

const statusCheckWorkers = 8

func (manager *Manager) Status(ctx context.Context) ([]ToolStatus, error) {
	if manager == nil || manager.Registry == nil {
		return nil, fmt.Errorf("tool registry is unavailable")
	}
	return manager.statusForTools(ctx, manager.Registry.List())
}

// StatusForIDs checks only the requested tools and their declared dependency
// closure. Unknown IDs fail before executable discovery or command execution.
func (manager *Manager) StatusForIDs(ctx context.Context, ids []string) ([]ToolStatus, error) {
	if manager == nil || manager.Registry == nil {
		return nil, fmt.Errorf("tool registry is unavailable")
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("at least one tool ID is required")
	}
	selected, err := manager.Registry.Resolve(ids)
	if err != nil {
		return nil, err
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].ID < selected[j].ID })
	return manager.statusForTools(ctx, selected)
}

func (manager *Manager) statusForTools(ctx context.Context, toolList []Tool) ([]ToolStatus, error) {
	if manager.Root != "" {
		root, managedDir, err := manager.workspacePaths()
		if err != nil {
			return nil, fmt.Errorf("validate managed directory: %w", err)
		}
		copy := *manager
		copy.Root = root
		copy.ManagedDir = managedDir
		manager = &copy
	}
	platform := manager.Platform
	if platform.OS == "" || platform.Arch == "" {
		platform = CurrentPlatform()
	}
	runner := manager.Runner
	if runner == nil {
		runner = &ExecRunner{}
	}
	lookup := manager.Lookup
	if lookup == nil {
		lookup = exec.LookPath
	}
	results := make([]ToolStatus, len(toolList))
	workers := statusCheckWorkers
	if workers > len(toolList) {
		workers = len(toolList)
	}
	if _, concurrentRunner := runner.(*ExecRunner); !concurrentRunner {
		workers = 1
	}
	var group sync.WaitGroup
	indices := make(chan int)
	for worker := 0; worker < workers; worker++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range indices {
				results[index] = manager.checkToolStatus(ctx, toolList[index], platform, runner, lookup)
			}
		}()
	}
	for index := range toolList {
		if ctx.Err() != nil {
			break
		}
		indices <- index
	}
	close(indices)
	group.Wait()
	if err := ctx.Err(); err != nil {
		return results, err
	}
	return results, nil
}

func (manager *Manager) checkToolStatus(ctx context.Context, tool Tool, platform Platform, runner Runner, lookup func(string) (string, error)) ToolStatus {
	result := ToolStatus{ToolID: tool.ID, Name: tool.Name}
	if !tool.Supports(platform) {
		result.Status = StatusUnsupported
		result.Message = fmt.Sprintf("not supported on %s/%s", platform.OS, platform.Arch)
		return result
	}
	binary, local, problem := manager.findExecutable(tool, platform, lookup)
	if problem != "" {
		result.Status = StatusIncompatible
		result.Message = problem
		return result
	}
	if binary == "" {
		result.Status = StatusMissing
		result.Message = "not found in the managed directory or PATH"
		return result
	}
	result.Path = binary
	if len(tool.VersionArgs) == 0 {
		result.Status = StatusIncompatible
		result.Message = "no safe version check is defined in the catalog"
		return result
	}
	runDir, versionEnv, cleanup, envErr := newVersionCheckWorkspace(manager.Root, tool)
	if envErr != nil {
		result.Status = StatusIncompatible
		result.Message = "safe version-check environment is unavailable: " + conciseError(envErr)
		return result
	}
	defer cleanup()
	output, runErr := runner.Run(ctx, binary, tool.VersionArgs, versionEnv, runDir)
	version, ok := versionFromOutput(string(output), tool.VersionMarker)
	if runErr != nil && !isExitStatus(runErr) {
		result.Status = StatusIncompatible
		result.Message = "version check failed: " + conciseError(runErr)
		return result
	}
	if !ok {
		result.Status = StatusIncompatible
		result.Message = "version output did not contain the catalog marker or a version"
		return result
	}
	result.Status = StatusInstalled
	result.Version = version
	if runErr != nil {
		result.Message = "version marker matched despite a non-zero exit status"
		return result
	}
	if !local {
		result.Message = "detected on PATH"
	}
	return result
}

func newVersionCheckWorkspace(root string, tool Tool) (string, []string, func(), error) {
	if root == "" {
		return "", nil, func() {}, nil
	}
	base := filepath.Join(root, ".cache", "penta-tools", "status-run")
	if err := ensureWorkspaceDirectory(root, base); err != nil {
		return "", nil, func() {}, err
	}
	if err := os.Chmod(base, managedDirectoryMode); err != nil {
		return "", nil, func() {}, err
	}
	workDir, err := os.MkdirTemp(base, tool.ID+"-")
	if err != nil {
		return "", nil, func() {}, err
	}
	if err := os.Chmod(workDir, managedDirectoryMode); err != nil {
		_ = os.RemoveAll(workDir)
		return "", nil, func() {}, err
	}
	return workDir, versionEnvironment(workDir), func() { _ = os.RemoveAll(workDir) }, nil
}

func versionEnvironment(home string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"USERPROFILE=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"TMPDIR=" + filepath.Join(home, "tmp"),
	}
}

func isExitStatus(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr)
}

func (manager *Manager) findExecutable(tool Tool, platform Platform, lookup func(string) (string, error)) (string, bool, string) {
	if manager.ManagedDir != "" {
		name := tool.Executable
		if platform.OS == "windows" && filepath.Ext(name) == "" {
			name += ".exe"
		}
		candidate := filepath.Join(manager.ManagedDir, name)
		info, err := os.Lstat(candidate)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", true, "managed binary path is a symlink"
			}
			if !info.Mode().IsRegular() {
				return "", true, "managed binary path is not a regular file"
			}
			if info.Mode().Perm()&0o022 != 0 {
				return "", true, "managed binary is writable by group or others"
			}
			return candidate, true, ""
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", true, "managed binary could not be inspected"
		}
	}
	binary, err := lookup(tool.Executable)
	if err == nil {
		return binary, false, ""
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return "", false, ""
	}
	return "", false, "binary lookup failed: " + conciseError(err)
}

func versionFromOutput(output, marker string) (string, bool) {
	if marker == "" {
		match := versionNumberPattern.FindString(output)
		return match, match != ""
	}
	index := strings.Index(output, marker)
	if index < 0 {
		return "", false
	}
	match := versionNumberPattern.FindString(strings.TrimLeft(output[index+len(marker):], " \t:="))
	if match == "" {
		return "", false
	}
	return match, true
}

func conciseError(err error) string {
	message := strings.TrimSpace(err.Error())
	if len(message) > 256 {
		message = message[:256]
	}
	return message
}
