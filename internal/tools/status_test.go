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
	runner := &ExecRunner{Timeout: time.Second}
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
