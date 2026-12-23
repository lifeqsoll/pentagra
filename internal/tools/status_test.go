package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestVersionFromOutputWithoutMarker(t *testing.T) {
	if version, ok := versionFromOutput("2.0.0\n", ""); !ok || version != "2.0.0" {
		t.Fatalf("versionFromOutput() = %q, %v; want 2.0.0", version, ok)
	}
	if version, ok := versionFromOutput("systemd 255\n", "systemd"); !ok || version != "255" {
		t.Fatalf("integer versionFromOutput() = %q, %v; want 255", version, ok)
	}
}

func TestFirewallSaveToolVersionMarkersMatchCommandOutput(t *testing.T) {
	registry, err := LoadFS(Builtins)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		id     string
		output string
	}{
		{id: "iptables-save", output: "iptables-save v1.8.13 (nf_tables)"},
		{id: "ip6tables-save", output: "ip6tables-save v1.8.13 (nf_tables)"},
	} {
		t.Run(test.id, func(t *testing.T) {
			tool, ok := registry.Get(test.id)
			if !ok {
				t.Fatalf("tool %q is missing from the catalog", test.id)
			}
			if version, ok := versionFromOutput(test.output, tool.VersionMarker); !ok || version != "v1.8.13" {
				t.Fatalf("versionFromOutput(%q, %q) = %q, %v; want v1.8.13", test.output, tool.VersionMarker, version, ok)
			}
		})
	}
}

func TestFirewalldToolStatusAcceptsMarkerlessVersionOutput(t *testing.T) {
	registry, err := LoadFS(Builtins)
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{output: []byte("firewall-cmd (firewalld) 1.4.2\n")}
	root := t.TempDir()
	manager := &Manager{
		Registry: registry, Platform: CurrentPlatform(), Runner: runner, Root: root, ManagedDir: filepath.Join(root, ".local", "tools"),
		Lookup: func(string) (string, error) { return "/tools/firewall-cmd", nil },
	}
	statuses, err := manager.StatusForIDs(context.Background(), []string{"firewall-cmd"})
	if err != nil {
		t.Fatalf("StatusForIDs(): %v", err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusInstalled || statuses[0].Version != "1.4.2" {
		t.Fatalf("firewalld status = %#v, want installed version 1.4.2", statuses)
	}
	if len(runner.calls) != 1 || strings.Join(runner.calls[0].args, " ") != "--version" {
		t.Fatalf("firewalld version check calls = %#v, want one --version call", runner.calls)
	}
}

func TestHTTPXVersionMarkerMatchesPinnedCommandOutput(t *testing.T) {
	registry, err := LoadFS(Builtins)
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := registry.Get("httpx")
	if !ok {
		t.Fatal("httpx is missing from the tool catalog")
	}
	if version, ok := versionFromOutput("[INF] Current Version: v1.12.0\n", tool.VersionMarker); !ok || version != "v1.12.0" {
		t.Fatalf("httpx version marker %q parsed %q, %t; want v1.12.0", tool.VersionMarker, version, ok)
	}
}

type runnerCall struct {
	executable string
	args       []string
	env        []string
	dir        string
}

type fakeRunner struct {
	output []byte
	err    error
	calls  []runnerCall
}

func (runner *fakeRunner) Run(_ context.Context, executable string, args, env []string, dir string) ([]byte, error) {
	runner.calls = append(runner.calls, runnerCall{executable: executable, args: append([]string(nil), args...), env: append([]string(nil), env...), dir: dir})
	return append([]byte(nil), runner.output...), runner.err
}

func statusManager(t *testing.T, managedDir string, runner Runner, lookup func(string) (string, error)) *Manager {
	t.Helper()
	registry, err := LoadFS(fstest.MapFS{"tool.yaml": {Data: []byte(`tools:
  - id: sample-tool
    name: Sample Tool
    category: web
    description: test utility
    executable: sample
    version_args: [--version]
    version_marker: Sample Tool
    supported_os: [` + CurrentPlatform().OS + `]
    supported_arch: [` + CurrentPlatform().Arch + `]
    presets: [core]
    profiles: [web]
    estimated_size_bytes: 1024
    project_url: https://example.org/sample
`)}})
	if err != nil {
		t.Fatal(err)
	}
	return &Manager{Registry: registry, ManagedDir: managedDir, Platform: CurrentPlatform(), Runner: runner, Lookup: lookup}
}

func TestToolStatusFindsManagedBinary(t *testing.T) {
	managedDir := t.TempDir()
	managedPath := filepath.Join(managedDir, "sample")
	if err := os.WriteFile(managedPath, []byte("test binary placeholder"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{output: []byte("Sample Tool v1.2.3\n")}
	manager := statusManager(t, managedDir, runner, func(string) (string, error) {
		t.Fatal("system lookup ran despite a managed binary")
		return "", nil
	})
	statuses, err := manager.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusInstalled || statuses[0].Version != "v1.2.3" || statuses[0].Path != managedPath {
		t.Fatalf("status = %#v", statuses)
	}
	if len(runner.calls) != 1 || strings.Join(runner.calls[0].args, " ") != "--version" {
		t.Fatalf("version runner calls = %#v", runner.calls)
	}
}

func TestToolStatusRejectsGroupWritableManagedDirectoryBeforeExecution(t *testing.T) {
	root := t.TempDir()
	managedDir := filepath.Join(root, ".local", "tools")
	if err := os.MkdirAll(managedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(managedDir, 0o770); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(managedDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o020 == 0 {
		t.Skip("filesystem does not preserve group-write mode")
	}
	if err := os.WriteFile(filepath.Join(managedDir, "sample"), []byte("fixture binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{output: []byte("Sample Tool v1.2.3\n")}
	manager := statusManager(t, managedDir, runner, nil)
	manager.Root = root
	_, err = manager.Status(context.Background())
	if len(runner.calls) != 0 {
		t.Fatalf("status executed a binary from a group-writable directory: %#v", runner.calls)
	}
	if err == nil {
		t.Fatal("status accepted a managed directory writable by another user")
	}
}

func TestToolStatusRejectsWritableWorkspaceParentBeforeExecution(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "shared")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o770); err != nil {
		t.Fatal(err)
	}
	parentInfo, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	if parentInfo.Mode().Perm()&0o020 == 0 {
		t.Skip("filesystem does not preserve group-write mode")
	}
	root := filepath.Join(parent, "workspace")
	managedDir := filepath.Join(root, ".local", "tools")
	if err := os.MkdirAll(managedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managedDir, "sample"), []byte("fixture binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{output: []byte("Sample Tool v1.2.3\n")}
	manager := statusManager(t, managedDir, runner, nil)
	manager.Root = root
	_, err = manager.Status(context.Background())
	if len(runner.calls) != 0 {
		t.Fatalf("status executed a binary under a workspace with a group-writable parent: %#v", runner.calls)
	}
	if err == nil {
		t.Fatal("status accepted a workspace whose parent can replace its root directory")
	}
}

func TestToolStatusRejectsGroupWritableManagedBinaryBeforeExecution(t *testing.T) {
	root := t.TempDir()
	managedDir := filepath.Join(root, ".local", "tools")
	if err := os.MkdirAll(managedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	managedPath := filepath.Join(managedDir, "sample")
	if err := os.WriteFile(managedPath, []byte("fixture binary"), 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(managedPath, 0o770); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(managedPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o020 == 0 {
		t.Skip("filesystem does not preserve group-write mode")
	}
	runner := &fakeRunner{output: []byte("Sample Tool v1.2.3\n")}
	manager := statusManager(t, managedDir, runner, nil)
	manager.Root = root
	statuses, err := manager.Status(context.Background())
	if err != nil {
		t.Fatalf("Status(): %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("status executed a group-writable managed binary: %#v", runner.calls)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusIncompatible {
		t.Fatalf("status = %#v, want an incompatible status for the unsafe managed binary", statuses)
	}
}

func TestToolStatusFindsSystemBinary(t *testing.T) {
	systemPath := filepath.Join(t.TempDir(), "sample")
	if err := os.WriteFile(systemPath, []byte("system binary placeholder"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{output: []byte("Sample Tool 2.4.0\n")}
	manager := statusManager(t, t.TempDir(), runner, func(name string) (string, error) {
		if name != "sample" {
			t.Fatalf("lookup name = %q", name)
		}
		return systemPath, nil
	})
	statuses, err := manager.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusInstalled || statuses[0].Version != "2.4.0" || statuses[0].Path != systemPath {
		t.Fatalf("status = %#v", statuses)
	}
}

func TestStatusForIDsChecksOnlyRequestedToolsAndDependencies(t *testing.T) {
	manager, runner, lookups := selectionStatusManager(t)
	statuses, err := manager.StatusForIDs(context.Background(), []string{"panel-tool"})
	if err != nil {
		t.Fatalf("StatusForIDs(): %v", err)
	}
	if len(statuses) != 2 || statuses[0].ToolID != "helper-tool" || statuses[1].ToolID != "panel-tool" {
		t.Fatalf("selected statuses = %#v, want dependency and requested tool in stable ID order", statuses)
	}
	if len(runner.calls) != 2 || filepath.Base(runner.calls[0].executable) != "helper" || filepath.Base(runner.calls[1].executable) != "panel" {
		t.Fatalf("version commands included unselected tools: %#v", runner.calls)
	}
	if len(lookups.names) != 2 || lookups.names[0] != "helper" || lookups.names[1] != "panel" {
		t.Fatalf("executable lookups = %v, want only dependency and selected tool", lookups.names)
	}
}

func TestStatusForIDsRejectsUnknownBeforeRunningCommands(t *testing.T) {
	manager, runner, lookups := selectionStatusManager(t)
	if _, err := manager.StatusForIDs(context.Background(), []string{"missing-tool"}); err == nil {
		t.Fatal("StatusForIDs() accepted an unknown tool ID")
	}
	if len(runner.calls) != 0 || len(lookups.names) != 0 {
		t.Fatalf("unknown ID triggered a command or lookup: commands=%#v lookups=%v", runner.calls, lookups.names)
	}
}

type selectionRunner struct {
	calls []runnerCall
}

func (runner *selectionRunner) Run(_ context.Context, executable string, args, env []string, dir string) ([]byte, error) {
	runner.calls = append(runner.calls, runnerCall{executable: executable, args: append([]string(nil), args...), env: append([]string(nil), env...), dir: dir})
	return []byte(filepath.Base(executable) + " version 1.2.3"), nil
}

type statusLookupLog struct{ names []string }

func selectionStatusManager(t *testing.T) (*Manager, *selectionRunner, *statusLookupLog) {
	t.Helper()
	platform := CurrentPlatform()
	registry, err := LoadFS(fstest.MapFS{"tools.yaml": {Data: []byte(`tools:
  - id: helper-tool
    name: Helper
    category: web
    description: helper
    executable: helper
    version_args: [--version]
    version_marker: helper
    supported_os: [` + platform.OS + `]
    supported_arch: [` + platform.Arch + `]
    dependencies: []
    presets: [core]
    profiles: [proxy]
    estimated_size_bytes: 1024
    project_url: https://example.org/helper
  - id: panel-tool
    name: Panel
    category: proxy_vpn
    description: panel
    executable: panel
    version_args: [version]
    version_marker: panel
    supported_os: [` + platform.OS + `]
    supported_arch: [` + platform.Arch + `]
    dependencies: [helper-tool]
    presets: [core]
    profiles: [proxy]
    estimated_size_bytes: 1024
    project_url: https://example.org/panel
  - id: unrelated-tool
    name: Unrelated
    category: web
    description: unrelated
    executable: unrelated
    version_args: [--version]
    version_marker: unrelated
    supported_os: [` + platform.OS + `]
    supported_arch: [` + platform.Arch + `]
    dependencies: []
    presets: [core]
    profiles: [web]
    estimated_size_bytes: 1024
    project_url: https://example.org/unrelated
`)}})
	if err != nil {
		t.Fatal(err)
	}
	runner := &selectionRunner{}
	lookups := &statusLookupLog{}
	manager := &Manager{
		Registry: registry, Platform: platform, Runner: runner,
		Lookup: func(name string) (string, error) {
			lookups.names = append(lookups.names, name)
			return filepath.Join("/tools", name), nil
		},
	}
	return manager, runner, lookups
}

func TestToolStatusUsesWorkspaceLocalHome(t *testing.T) {
	root := t.TempDir()
	managedDir := filepath.Join(root, ".local", "tools")
	if err := os.MkdirAll(managedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managedDir, "sample"), []byte("placeholder"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{output: []byte("Sample Tool v1.2.3")}
	manager := statusManager(t, managedDir, runner, nil)
	manager.Root = root
	if _, err := manager.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("version runner calls = %#v", runner.calls)
	}
	home := envValue(runner.calls[0].env, "HOME")
	if home == "" || !withinRoot(root, home) {
		t.Fatalf("version check home is not workspace-local: %q", home)
	}
	if runner.calls[0].dir == "" || !withinRoot(root, runner.calls[0].dir) {
		t.Fatalf("version check working directory is not workspace-local: %q", runner.calls[0].dir)
	}
	if _, err := os.Lstat(runner.calls[0].dir); !os.IsNotExist(err) {
		t.Fatalf("temporary version-check directory was not removed: %q err=%v", runner.calls[0].dir, err)
	}
}

func TestToolStatusRejectsMismatchedVersionOutput(t *testing.T) {
	managedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(managedDir, "sample"), []byte("placeholder"), 0o700); err != nil {
		t.Fatal(err)
	}
	manager := statusManager(t, managedDir, &fakeRunner{output: []byte("Not the expected utility 99.1\n")}, nil)
	statuses, err := manager.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusIncompatible {
		t.Fatalf("mismatched tool was accepted: %#v", statuses)
	}
}

func TestToolStatusAcceptsMatchingVersionFromNonzeroExit(t *testing.T) {
	runner := &ExecRunner{Timeout: time.Second, Environment: []string{"PENTA_STATUS_HELPER=version-error"}}
	manager := statusManager(t, "", runner, func(string) (string, error) { return os.Executable() })
	tool := manager.Registry.byID["sample-tool"]
	tool.VersionArgs = []string{"-test.run=TestRunnerProcessHelper"}
	manager.Registry.byID["sample-tool"] = tool
	statuses, err := manager.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusInstalled || statuses[0].Version != "v1.2.3" {
		t.Fatalf("matching version on non-zero exit was rejected: %#v", statuses)
	}
}

func TestToolStatusBoundsVersionCommand(t *testing.T) {
	started := time.Now()
	runner := &ExecRunner{Timeout: 80 * time.Millisecond}
	manager := statusManager(t, t.TempDir(), runner, func(string) (string, error) {
		return os.Executable()
	})
	manager.Registry.byID["sample-tool"] = Tool{
		ID: "sample-tool", Name: "Sample Tool", Category: "web", Description: "test utility",
		Executable: "sample", VersionArgs: []string{"-test.run=TestRunnerProcessHelper"}, VersionMarker: "Sample Tool",
		SupportedOS: []string{CurrentPlatform().OS}, SupportedArch: []string{CurrentPlatform().Arch},
		Presets: []string{"core"}, Profiles: []string{"web"}, EstimatedSizeBytes: 1,
		ProjectURL: "https://example.org/sample",
	}
	runner.Environment = []string{"PENTA_STATUS_HELPER=sleep"}
	statuses, err := manager.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > time.Second {
		t.Fatalf("version command exceeded its bound: %s", time.Since(started))
	}
	if len(statuses) != 1 || statuses[0].Status != StatusIncompatible {
		t.Fatalf("timed out version command status = %#v", statuses)
	}
}

func TestRunnerCapsOutput(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runner := &ExecRunner{Timeout: time.Second}
	output, err := runner.Run(context.Background(), executable, []string{"-test.run=TestRunnerProcessHelper"}, []string{"PENTA_STATUS_HELPER=large"}, t.TempDir())
	if !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("Run error = %v, want ErrOutputLimit", err)
	}
	if len(output) > MaxCommandOutputBytes {
		t.Fatalf("runner retained %d bytes, limit is %d", len(output), MaxCommandOutputBytes)
	}
}

func TestRunnerDoesNotInheritProcessEnvironment(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PENTA_STATUS_SECRET", "must-not-reach-child")
	runner := &ExecRunner{Timeout: 5 * time.Second}
	output, err := runner.Run(context.Background(), executable, []string{"-test.run=TestRunnerProcessHelper"}, []string{"PENTA_STATUS_HELPER=secret"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(output), "must-not-reach-child") {
		t.Fatalf("child inherited an unrelated parent variable: %q", output)
	}
}

func TestRunnerProcessHelper(t *testing.T) {
	switch os.Getenv("PENTA_STATUS_HELPER") {
	case "sleep":
		time.Sleep(2 * time.Second)
	case "large":
		_, _ = fmt.Fprint(os.Stdout, strings.Repeat("x", MaxCommandOutputBytes*2))
	case "version":
		_, _ = fmt.Fprint(os.Stdout, "Sample Tool v1.2.3\n")
	case "version-error":
		_, _ = fmt.Fprint(os.Stdout, "Sample Tool v1.2.3\n")
		os.Exit(1)
	case "secret":
		_, _ = fmt.Fprint(os.Stdout, os.Getenv("PENTA_STATUS_SECRET"))
	}
}
