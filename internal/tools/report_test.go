package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func multiToolManager(t *testing.T, runner Runner, secondOS string) (*Manager, string) {
	t.Helper()
	root := t.TempDir()
	platform := CurrentPlatform()
	data := `tools:
  - id: first-tool
    name: First Tool
    category: web
    description: test utility
    executable: first
    version_args: [--version]
    version_marker: Sample Tool
    supported_os: [` + platform.OS + `]
    supported_arch: [` + platform.Arch + `]
    presets: [core, full]
    profiles: [web]
    estimated_size_bytes: 1024
    project_url: https://example.org/first
    go_source:
      module: example.org/sample/cmd/first
      version: v1.2.3
      minimum_go: "1.20.0"
  - id: second-tool
    name: Second Tool
    category: web
    description: test utility
    executable: second
    version_args: [--version]
    version_marker: Sample Tool
    supported_os: [` + secondOS + `]
    supported_arch: [amd64]
    presets: [full]
    profiles: [web]
    estimated_size_bytes: 1024
    project_url: https://example.org/second
    go_source:
      module: example.org/sample/cmd/second
      version: v1.2.3
      minimum_go: "1.20.0"
`
	registry, err := LoadFS(fstest.MapFS{"tools.yaml": {Data: []byte(data)}})
	if err != nil {
		t.Fatal(err)
	}
	goExecutable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Manager{
		Registry: registry, Root: root, ManagedDir: filepath.Join(root, ".local", "tools"),
		Platform: platform, Runner: runner, GoExecutable: goExecutable,
		AvailableSpace: func(string) (uint64, error) { return 2 << 30, nil },
	}, root
}

func TestCorePresetInstallsSupportedTools(t *testing.T) {
	runner := &installRunner{goVersion: "go version go1.27.1 linux/amd64", toolOutput: []byte("Sample Tool v1.2.3"), writeBinary: true}
	manager, _ := multiToolManager(t, runner, CurrentPlatform().OS)
	selected, err := manager.Registry.Select("core")
	if err != nil {
		t.Fatal(err)
	}
	report, err := manager.InstallSelection(context.Background(), ids(selected))
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Results) != 1 || report.Results[0].ToolID != "first-tool" || report.Results[0].Status != StatusInstalled {
		t.Fatalf("core setup results = %#v", report.Results)
	}
}

func TestFullPresetReportsUnsupportedTools(t *testing.T) {
	unsupportedOS := "windows"
	if CurrentPlatform().OS == unsupportedOS {
		unsupportedOS = "linux"
	}
	runner := &installRunner{goVersion: "go version go1.27.1 linux/amd64", writeBinary: true}
	manager, _ := multiToolManager(t, runner, unsupportedOS)
	selected, err := manager.Registry.Select("full")
	if err != nil {
		t.Fatal(err)
	}
	report, err := manager.InstallSelection(context.Background(), ids(selected))
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Results) != 2 || report.Results[1].Status != StatusUnsupported {
		t.Fatalf("full setup did not report unsupported tool: %#v", report.Results)
	}
}

func TestSetupContinuesAfterOptionalFailure(t *testing.T) {
	runner := &installRunner{
		goVersion: "go version go1.27.1 linux/amd64", toolOutput: []byte("Sample Tool v1.2.3"),
		writeBinary: true, installErrors: map[string]error{"example.org/sample/cmd/first@v1.2.3": errors.New("build failed")},
	}
	manager, _ := multiToolManager(t, runner, CurrentPlatform().OS)
	selected, err := manager.Registry.Select("full")
	if err != nil {
		t.Fatal(err)
	}
	report, err := manager.InstallSelection(context.Background(), ids(selected))
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Results) != 2 || report.Results[0].Status != StatusFailed || report.Results[1].Status != StatusInstalled {
		t.Fatalf("setup did not continue after an optional failure: %#v", report.Results)
	}
}

func TestInstallReportIsPrivateAndDeterministic(t *testing.T) {
	manager, root := multiToolManager(t, &installRunner{}, CurrentPlatform().OS)
	created := time.Date(2026, 11, 30, 12, 34, 56, 123, time.UTC)
	report := InstallReport{
		CreatedAt: created,
		Results: []InstallResult{
			{ToolID: "first-tool", Status: StatusInstalled, Version: "v1.2.3", Path: filepath.Join(root, ".local", "tools", "first"), SHA256: strings.Repeat("a", 64)},
		},
	}
	firstPath, err := manager.WriteInstallReport(report, filepath.Join(".data", "reports", "first.json"))
	if err != nil {
		t.Fatal(err)
	}
	secondPath, err := manager.WriteInstallReport(report, filepath.Join(".data", "reports", "second.json"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(secondPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("same report serialized differently:\n%s\n%s", first, second)
	}
	info, err := os.Stat(firstPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("report mode = %o, want 600", info.Mode().Perm())
	}
	directoryInfo, err := os.Stat(filepath.Dir(firstPath))
	if err != nil {
		t.Fatal(err)
	}
	if directoryInfo.Mode().Perm() != 0o700 {
		t.Fatalf("report directory mode = %o, want 700", directoryInfo.Mode().Perm())
	}
	if _, err := manager.WriteInstallReport(report, filepath.Join(root, "..", "outside.json")); err == nil {
		t.Fatal("report path outside the workspace was accepted")
	}
}

func TestInstallReportRedactsCredentialShapedPathsAndMessages(t *testing.T) {
	manager, root := multiToolManager(t, &installRunner{}, CurrentPlatform().OS)
	const secret = "fixture-install-report-secret"
	manager.Root = filepath.Join(root, "token="+secret)
	manager.ManagedDir = filepath.Join(manager.Root, ".local", "tools")
	if err := os.MkdirAll(manager.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	report := InstallReport{
		Root: manager.Root,
		Results: []InstallResult{{
			ToolID: "first-tool", Status: StatusFailed,
			Path:    filepath.Join(manager.Root, "token="+secret, "first"),
			Message: "install failed for token=" + secret,
		}},
	}
	path, err := manager.WriteInstallReport(report, filepath.Join(".data", "reports", "redacted.json"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), secret) {
		t.Fatalf("install report JSON leaked credential-shaped path or message: %s", data)
	}
	var decoded InstallReport
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("install report JSON is invalid: %v; output=%s", err, data)
	}
	if !strings.Contains(decoded.Root, "[REDACTED]") || !strings.Contains(decoded.Results[0].Path, "[REDACTED]") || !strings.Contains(decoded.Results[0].Message, "[REDACTED]") {
		t.Fatalf("install report fields were not redacted: %#v", decoded)
	}
}
