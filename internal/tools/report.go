package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"penta/internal/security"
)

type InstallReport struct {
	CreatedAt time.Time       `json:"created_at"`
	Root      string          `json:"workspace_root"`
	Results   []InstallResult `json:"results"`
}

func (manager *Manager) InstallSelection(ctx context.Context, ids []string) (InstallReport, error) {
	report := InstallReport{CreatedAt: time.Now().UTC()}
	if manager == nil || manager.Registry == nil {
		return report, fmt.Errorf("tool registry is unavailable")
	}
	root, _, err := manager.workspacePaths()
	if err != nil {
		return report, err
	}
	report.Root = root
	selected, err := manager.Registry.Resolve(ids)
	if err != nil {
		return report, err
	}
	for _, tool := range selected {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		result, installErr := manager.Install(ctx, tool.ID)
		if result.ToolID == "" {
			result.ToolID = tool.ID
		}
		if installErr != nil {
			if result.Status == "" {
				result.Status = StatusFailed
			}
			if result.Message == "" {
				result.Message = installErr.Error()
			}
		}
		report.Results = append(report.Results, result)
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
	}
	return report, nil
}

func (manager *Manager) WriteInstallReport(report InstallReport, destination string) (string, error) {
	if manager == nil || manager.Registry == nil {
		return "", fmt.Errorf("tool registry is unavailable")
	}
	root, _, err := manager.workspacePaths()
	if err != nil {
		return "", err
	}
	if report.Root != "" && filepath.Clean(report.Root) != root {
		return "", fmt.Errorf("report workspace root does not match the current workspace")
	}
	report.Root = root
	if report.CreatedAt.IsZero() {
		report.CreatedAt = time.Now().UTC()
	}
	report = RedactInstallReport(report)
	if destination == "" {
		destination = filepath.Join(".data", "reports", "tool-manager", "install-"+report.CreatedAt.UTC().Format("20060102T150405.000000000Z")+".json")
	}
	if !filepath.IsAbs(destination) {
		destination = filepath.Join(root, destination)
	}
	destination, err = filepath.Abs(filepath.Clean(destination))
	if err != nil {
		return "", fmt.Errorf("resolve report path: %w", err)
	}
	if _, err := relativeWithin(root, destination); err != nil {
		return "", fmt.Errorf("report path must be inside the workspace: %w", err)
	}
	parent := filepath.Dir(destination)
	if err := ensureWorkspaceDirectory(root, parent); err != nil {
		return "", fmt.Errorf("prepare report directory: %w", err)
	}
	if parent != root {
		if err := os.Chmod(parent, managedDirectoryMode); err != nil {
			return "", fmt.Errorf("secure report directory: %w", err)
		}
	}
	if info, err := os.Lstat(destination); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", fmt.Errorf("refusing to replace a non-regular report path")
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect report path: %w", err)
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode installation report: %w", err)
	}
	data = append(data, '\n')
	temporary, err := os.CreateTemp(parent, ".penta-report-*")
	if err != nil {
		return "", fmt.Errorf("create private report file: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("secure report file: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("write installation report: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("sync installation report: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("close installation report: %w", err)
	}
	if err := os.Rename(temporaryPath, destination); err != nil {
		return "", fmt.Errorf("atomically write installation report: %w", err)
	}
	return destination, nil
}

// RedactInstallReport returns a copy with credential-shaped values removed
// from fields that may be displayed or persisted.
func RedactInstallReport(report InstallReport) InstallReport {
	report.Root = security.Redact(report.Root)
	results := make([]InstallResult, len(report.Results))
	copy(results, report.Results)
	for index := range results {
		result := &results[index]
		result.ToolID = security.Redact(result.ToolID)
		result.Version = security.Redact(result.Version)
		result.Path = security.Redact(result.Path)
		result.SHA256 = security.Redact(result.SHA256)
		result.Message = security.Redact(result.Message)
	}
	report.Results = results
	return report
}
