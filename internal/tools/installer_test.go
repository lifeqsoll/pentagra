package tools

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

type installRunner struct {
	calls         []runnerCall
	goVersion     string
	toolOutput    []byte
	installErr    error
	writeBinary   bool
	cancel        context.CancelFunc
	installErrors map[string]error
}

func (runner *installRunner) Run(_ context.Context, executable string, args, env []string, dir string) ([]byte, error) {
	runner.calls = append(runner.calls, runnerCall{executable: executable, args: append([]string(nil), args...), env: append([]string(nil), env...), dir: dir})
	if len(args) == 1 && args[0] == "version" {
		return []byte(runner.goVersion), nil
	}
	if len(args) == 2 && args[0] == "install" {
		stageDir := envValue(env, "GOBIN")
		modulePath, _, _ := strings.Cut(args[1], "@")
		binaryName := filepath.Base(modulePath)
		if runner.writeBinary && stageDir != "" {
			if err := os.MkdirAll(stageDir, 0o700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(stageDir, binaryName), []byte("compiled "+binaryName+" binary"), 0o700); err != nil {
				return nil, err
			}
		}
		if runner.cancel != nil {
			runner.cancel()
			return nil, context.Canceled
		}
		if err := runner.installErrors[args[1]]; err != nil {
			return nil, err
		}
		return nil, runner.installErr
	}
	return append([]byte(nil), runner.toolOutput...), nil
}

func envValue(env []string, key string) string {
	for _, item := range env {
		name, value, ok := strings.Cut(item, "=")
		if ok && name == key {
			return value
		}
	}
	return ""
}

func installerManager(t *testing.T, runner Runner) (*Manager, string, string) {
	t.Helper()
	root := t.TempDir()
	managedDir := filepath.Join(root, ".local", "share", "penta", "tools")
	platform := CurrentPlatform()
	registry, err := LoadFS(fstest.MapFS{"tool.yaml": {Data: []byte(`tools:
  - id: sample-tool
    name: Sample Tool
    category: web
    description: test utility
    executable: sample
    version_args: [--version]
    version_marker: Sample Tool
    supported_os: [` + platform.OS + `]
    supported_arch: [` + platform.Arch + `]
    presets: [core]
    profiles: [web]
    estimated_size_bytes: 1024
    project_url: https://example.org/sample
    go_source:
      module: example.org/sample/cmd/sample
      version: v1.2.3
      minimum_go: "1.20.0"
`)}})
	if err != nil {
		t.Fatal(err)
	}
	goExecutable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	manager := &Manager{
		Registry: registry, ManagedDir: managedDir, Root: root, Platform: platform,
		Runner: runner, GoExecutable: goExecutable,
		AvailableSpace: func(string) (uint64, error) { return 2 << 30, nil },
	}
	return manager, root, managedDir
}

func TestGoInstallerUsesWorkspaceLocalPathsAndArgumentVector(t *testing.T) {
	runner := &installRunner{goVersion: "go version go1.27.1 linux/amd64", toolOutput: []byte("Sample Tool v1.2.3"), writeBinary: true}
	manager, root, managedDir := installerManager(t, runner)
	result, err := manager.Install(context.Background(), "sample-tool")
	if err != nil {
		t.Fatal(err)
	}
	if result.Path != filepath.Join(managedDir, "sample") {
		t.Fatalf("installed path = %q", result.Path)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("runner call count = %d, want toolchain, install, verification", len(runner.calls))
	}
	installCall := runner.calls[1]
	if got := strings.Join(installCall.args, " "); got != "install example.org/sample/cmd/sample@v1.2.3" {
		t.Fatalf("install argument vector = %#v", installCall.args)
	}
	if installCall.dir != root {
		t.Fatalf("install working directory = %q, want %q", installCall.dir, root)
	}
	for _, key := range []string{"GOPATH", "GOMODCACHE", "GOCACHE", "GOTMPDIR", "GOBIN"} {
		value := envValue(installCall.env, key)
		if value == "" || !withinRoot(root, value) {
			t.Errorf("%s is not workspace-local: %q", key, value)
		}
	}
	for key, want := range map[string]string{"GOENV": "off", "GOTOOLCHAIN": "local", "GOPROXY": GoModuleProxy, "GOSUMDB": GoChecksumDatabase} {
		if got := envValue(installCall.env, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	for _, key := range []string{"TMPDIR", "TMP", "TEMP", "HOME"} {
		if value := envValue(installCall.env, key); value == "" || !withinRoot(root, value) {
			t.Errorf("%s is not workspace-local: %q", key, value)
		}
	}
	if installCall.executable != manager.GoExecutable {
		t.Fatalf("installer executable = %q, want %q", installCall.executable, manager.GoExecutable)
	}
}

func TestInstallChecksFreeSpaceBeforeRunner(t *testing.T) {
	runner := &installRunner{goVersion: "go version go1.27.1 linux/amd64", writeBinary: true}
	manager, _, _ := installerManager(t, runner)
	manager.AvailableSpace = func(string) (uint64, error) { return 1, nil }
	if _, err := manager.Install(context.Background(), "sample-tool"); err == nil {
		t.Fatal("install proceeded with insufficient disk space")
	}
	if len(runner.calls) != 0 {
		t.Fatalf("runner was invoked before disk-space preflight: %#v", runner.calls)
	}
}

func TestInstallRejectsOlderGoToolchain(t *testing.T) {
	runner := &installRunner{goVersion: "go version go1.19.0 linux/amd64", writeBinary: true}
	manager, _, _ := installerManager(t, runner)
	if _, err := manager.Install(context.Background(), "sample-tool"); err == nil {
		t.Fatal("older Go toolchain was accepted")
	}
	if len(runner.calls) != 1 || runner.calls[0].args[0] != "version" {
		t.Fatalf("older toolchain started an install: %#v", runner.calls)
	}
}

func TestInstallRejectsSymlinkedManagedPath(t *testing.T) {
	runner := &installRunner{goVersion: "go version go1.27.1 linux/amd64", writeBinary: true}
	manager, root, _ := installerManager(t, runner)
	external := t.TempDir()
	link := filepath.Join(root, "linked-tools")
	if err := os.Symlink(external, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	manager.ManagedDir = link
	if _, err := manager.Install(context.Background(), "sample-tool"); err == nil {
		t.Fatal("symlinked managed directory was accepted")
	}
	if len(runner.calls) != 0 {
		t.Fatalf("runner was invoked for symlinked managed path: %#v", runner.calls)
	}
	entries, err := os.ReadDir(external)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("external target was modified: %#v", entries)
	}
}

func TestInstallCleansStageOnFailure(t *testing.T) {
	runner := &installRunner{goVersion: "go version go1.27.1 linux/amd64", installErr: fmt.Errorf("build failed"), writeBinary: true}
	manager, root, _ := installerManager(t, runner)
	if _, err := manager.Install(context.Background(), "sample-tool"); err == nil {
		t.Fatal("failed build was reported as successful")
	}
	stageRoot := filepath.Join(root, ".cache", "penta-tools", "staging")
	entries, err := os.ReadDir(stageRoot)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging files were not cleaned: %#v", entries)
	}
}

func TestInstallCleansStageOnCancellation(t *testing.T) {
	runner := &installRunner{goVersion: "go version go1.27.1 linux/amd64", writeBinary: true}
	manager, root, managedDir := installerManager(t, runner)
	ctx, cancel := context.WithCancel(context.Background())
	runner.cancel = cancel
	if _, err := manager.Install(ctx, "sample-tool"); err == nil {
		t.Fatal("canceled install was reported as successful")
	}
	stageRoot := filepath.Join(root, ".cache", "penta-tools", "staging")
	entries, err := os.ReadDir(stageRoot)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging files remained after cancellation: %#v", entries)
	}
	if _, err := os.Lstat(filepath.Join(managedDir, "sample")); !os.IsNotExist(err) {
		t.Fatalf("canceled install left a managed binary: %v", err)
	}
}

func TestInstallRecordsBinarySHA256(t *testing.T) {
	runner := &installRunner{goVersion: "go version go1.27.1 linux/amd64", toolOutput: []byte("Sample Tool v1.2.3"), writeBinary: true}
	manager, _, managedDir := installerManager(t, runner)
	result, err := manager.Install(context.Background(), "sample-tool")
	if err != nil {
		t.Fatal(err)
	}
	installed, err := os.ReadFile(filepath.Join(managedDir, "sample"))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(installed))
	if result.SHA256 != want {
		t.Fatalf("SHA-256 = %q, want %q", result.SHA256, want)
	}
}

func TestInstallReportsAlreadyPresentPinnedBinary(t *testing.T) {
	runner := &installRunner{goVersion: "go version go1.27.1 linux/amd64", toolOutput: []byte("Sample Tool v1.2.3"), writeBinary: true}
	manager, _, managedDir := installerManager(t, runner)
	if err := os.MkdirAll(managedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managedDir, "sample"), []byte("existing binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	result, err := manager.Install(context.Background(), "sample-tool")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StatusAlreadyPresent || len(runner.calls) != 1 {
		t.Fatalf("existing pinned binary result=%#v calls=%#v", result, runner.calls)
	}
}

func TestInstallRejectsGroupWritableExistingManagedBinaryBeforeExecution(t *testing.T) {
	runner := &installRunner{toolOutput: []byte("Sample Tool v1.2.3"), goVersion: "go version go1.27.1 linux/amd64"}
	manager, _, managedDir := installerManager(t, runner)
	if err := os.MkdirAll(managedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(managedDir, 0o755); err != nil {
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
	_, err = manager.Install(context.Background(), "sample-tool")
	if len(runner.calls) != 0 {
		t.Fatalf("installer executed an existing group-writable binary: %#v", runner.calls)
	}
	if err == nil {
		t.Fatal("installer accepted an existing managed binary writable by another user")
	}
}

func TestWorkspacePathsAllowStickyWritableParent(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "sticky")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o1777); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSticky == 0 {
		t.Skip("filesystem does not preserve the sticky bit")
	}
	root := filepath.Join(parent, "workspace")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{Root: root, ManagedDir: filepath.Join(root, ".local", "tools")}
	if _, _, err := manager.workspacePaths(); err != nil {
		t.Fatalf("workspacePaths() rejected a root beneath a sticky parent: %v", err)
	}
}

func withinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
