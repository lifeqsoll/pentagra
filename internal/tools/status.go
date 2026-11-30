package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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

var versionNumberPattern = regexp.MustCompile(`v?[0-9]+(?:\.[0-9]+){1,3}(?:[-+][0-9A-Za-z.-]+)?`)

func (manager *Manager) Status(ctx context.Context) ([]ToolStatus, error) {
	if manager == nil || manager.Registry == nil {
		return nil, fmt.Errorf("tool registry is unavailable")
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
	results := make([]ToolStatus, 0, len(manager.Registry.ids))
	for _, tool := range manager.Registry.List() {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		result := ToolStatus{ToolID: tool.ID, Name: tool.Name}
		if !tool.Supports(platform) {
			result.Status = StatusUnsupported
			result.Message = fmt.Sprintf("not supported on %s/%s", platform.OS, platform.Arch)
			results = append(results, result)
			continue
		}
		binary, local, problem := manager.findExecutable(tool, lookup)
		if problem != "" {
			result.Status = StatusIncompatible
			result.Message = problem
			results = append(results, result)
			continue
		}
		if binary == "" {
			result.Status = StatusMissing
			result.Message = "not found in the managed directory or PATH"
			results = append(results, result)
			continue
		}
		result.Path = binary
		if len(tool.VersionArgs) == 0 || strings.TrimSpace(tool.VersionMarker) == "" {
			result.Status = StatusIncompatible
			result.Message = "no safe version check is defined in the catalog"
			results = append(results, result)
			continue
		}
		output, err := runner.Run(ctx, binary, tool.VersionArgs, nil, "")
		if err != nil {
			result.Status = StatusIncompatible
			result.Message = "version check failed: " + conciseError(err)
			results = append(results, result)
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				if ctx.Err() != nil {
					return results, ctx.Err()
				}
			}
			continue
		}
		version, ok := versionFromOutput(string(output), tool.VersionMarker)
		if !ok {
			result.Status = StatusIncompatible
			result.Message = "version output did not contain the catalog marker or a version"
			results = append(results, result)
			continue
		}
		result.Status = StatusInstalled
		result.Version = version
		if !local {
			result.Message = "detected on PATH"
		}
		results = append(results, result)
	}
	return results, nil
}

func (manager *Manager) findExecutable(tool Tool, lookup func(string) (string, error)) (string, bool, string) {
	if manager.ManagedDir != "" {
		name := tool.Executable
		if manager.Platform.OS == "windows" && filepath.Ext(name) == "" {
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
