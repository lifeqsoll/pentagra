package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	InstallTimeout       = 20 * time.Minute
	MinimumInstallSpace  = uint64(256 << 20)
	WorkspaceToolCache   = ".cache/penta-tools"
	GoModuleProxy        = "https://proxy.golang.org"
	GoChecksumDatabase   = "sum.golang.org"
	managedDirectoryMode = 0o700
)

type InstallResult struct {
	ToolID              string    `json:"tool_id"`
	Status              Status    `json:"status"`
	Version             string    `json:"version,omitempty"`
	Path                string    `json:"path,omitempty"`
	SHA256              string    `json:"sha256,omitempty"`
	EstimatedSizeBytes  int64     `json:"estimated_size_bytes"`
	RequiredSpaceBytes  uint64    `json:"required_space_bytes"`
	AvailableSpaceBytes uint64    `json:"available_space_bytes"`
	InstalledAt         time.Time `json:"installed_at,omitempty"`
	Message             string    `json:"message,omitempty"`
}

var toolchainVersionPattern = regexp.MustCompile(`\bgo([0-9]+)\.([0-9]+)(?:\.([0-9]+))?`)

func (manager *Manager) Install(ctx context.Context, id string) (InstallResult, error) {
	result := InstallResult{ToolID: id, Status: StatusFailed}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if manager == nil || manager.Registry == nil {
		return result, fmt.Errorf("tool registry is unavailable")
	}
	tool, ok := manager.Registry.Get(id)
	if !ok {
		return result, fmt.Errorf("unknown tool %q", id)
	}
	result.EstimatedSizeBytes = tool.EstimatedSizeBytes
	if !tool.Supports(manager.platform()) {
		result.Status = StatusUnsupported
		result.Message = "tool is not supported on the current platform"
		return result, fmt.Errorf("%s: %s", id, result.Message)
	}
	if tool.GoSource == nil {
		result.Status = StatusUnsupported
		result.Message = "catalog entry has no managed install source"
		return result, fmt.Errorf("%s: %s", id, result.Message)
	}
	root, managedDir, err := manager.workspacePaths()
	if err != nil {
		return result, err
	}
	binaryName := tool.Executable
	if manager.platform().OS == "windows" && filepath.Ext(binaryName) == "" {
		binaryName += ".exe"
	}
	finalPath := filepath.Join(managedDir, binaryName)
	if info, statErr := os.Lstat(finalPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return result, fmt.Errorf("refusing to install over a non-regular managed path")
		}
		if info.Mode().Perm()&0o022 != 0 {
			return result, fmt.Errorf("refusing to execute a managed binary writable by group or others")
		}
		runDir, versionEnv, cleanup, envErr := newVersionCheckWorkspace(root, tool)
		if envErr != nil {
			return result, fmt.Errorf("prepare isolated version-check environment: %w", envErr)
		}
		output, versionErr := manager.runner().Run(ctx, finalPath, tool.VersionArgs, versionEnv, runDir)
		cleanup()
		if version, matched := versionFromOutput(string(output), tool.VersionMarker); matched && (versionErr == nil || isExitStatus(versionErr)) {
			if sameVersion(version, tool.GoSource.Version) {
				hash, hashErr := fileSHA256(finalPath)
				if hashErr != nil {
					return result, fmt.Errorf("hash existing managed binary: %w", hashErr)
				}
				result.Status = StatusAlreadyPresent
				result.Version = version
				result.Path = finalPath
				result.SHA256 = hash
				result.Message = "pinned version is already installed"
				return result, nil
			}
		} else if ctx.Err() != nil {
			return result, ctx.Err()
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return result, fmt.Errorf("inspect existing managed binary: %w", statErr)
	}
	result.RequiredSpaceBytes = requiredInstallSpace(tool.EstimatedSizeBytes)
	spaceCheck := manager.AvailableSpace
	if spaceCheck == nil {
		spaceCheck = availableDiskSpace
	}
	available, err := spaceCheck(root)
	if err != nil {
		return result, fmt.Errorf("check free disk space: %w", err)
	}
	result.AvailableSpaceBytes = available
	if available < result.RequiredSpaceBytes {
		return result, fmt.Errorf("insufficient free disk space: have %d bytes, need %d", available, result.RequiredSpaceBytes)
	}
	goExecutable, err := manager.goExecutable()
	if err != nil {
		return result, err
	}
	cacheRoot := filepath.Join(root, filepath.FromSlash(WorkspaceToolCache))
	stagingRoot := filepath.Join(cacheRoot, "staging")
	for _, directory := range []string{
		managedDir,
		filepath.Join(cacheRoot, "go-path"),
		filepath.Join(cacheRoot, "go-mod"),
		filepath.Join(cacheRoot, "go-build"),
		filepath.Join(cacheRoot, "tmp"),
		filepath.Join(cacheRoot, "home"),
		stagingRoot,
	} {
		if err := ensureWorkspaceDirectory(root, directory); err != nil {
			return result, fmt.Errorf("prepare workspace directory: %w", err)
		}
	}
	stageDir, err := os.MkdirTemp(stagingRoot, tool.ID+"-")
	if err != nil {
		return result, fmt.Errorf("create private staging directory: %w", err)
	}
	if err := os.Chmod(stageDir, managedDirectoryMode); err != nil {
		_ = os.RemoveAll(stageDir)
		return result, fmt.Errorf("secure staging directory: %w", err)
	}
	defer os.RemoveAll(stageDir)
	goEnv := manager.goEnvironment(root, stageDir)
	goVersionOutput, err := runWithTimeout(ctx, manager.runner(), goExecutable, []string{"version"}, goEnv, root, DefaultCommandTimeout)
	if err != nil {
		return result, fmt.Errorf("check Go toolchain: %w", err)
	}
	actualGo, ok := parseGoVersion(string(goVersionOutput))
	if !ok {
		return result, fmt.Errorf("unable to parse Go toolchain version")
	}
	minimumGo, _ := parseGoVersion("go" + tool.GoSource.MinimumGo)
	if compareGoVersion(actualGo, minimumGo) < 0 {
		result.Status = StatusIncompatible
		return result, fmt.Errorf("tool %s requires Go %s or later; found %s", id, tool.GoSource.MinimumGo, actualGo)
	}
	moduleVersion := tool.GoSource.Module + "@" + tool.GoSource.Version
	_, err = runWithTimeout(ctx, manager.runner(), goExecutable, []string{"install", moduleVersion}, goEnv, root, InstallTimeout)
	if err != nil {
		return result, fmt.Errorf("install pinned Go module: %w", err)
	}
	stagedBinary := filepath.Join(stageDir, binaryName)
	info, err := os.Lstat(stagedBinary)
	if err != nil {
		return result, fmt.Errorf("installed binary was not produced: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return result, fmt.Errorf("installed output is not a regular binary file")
	}
	if err := os.Chmod(stagedBinary, managedDirectoryMode); err != nil {
		return result, fmt.Errorf("secure installed binary: %w", err)
	}
	versionEnv := mergeEnvironment(nil, goEnv, versionEnvironment(stageDir))
	versionOutput, versionErr := runWithTimeout(ctx, manager.runner(), stagedBinary, tool.VersionArgs, versionEnv, stageDir, DefaultCommandTimeout)
	if versionErr != nil && !isExitStatus(versionErr) {
		return result, fmt.Errorf("verify installed binary version: %w", versionErr)
	}
	version, ok := versionFromOutput(string(versionOutput), tool.VersionMarker)
	if !ok {
		return result, fmt.Errorf("installed binary did not return the expected version marker")
	}
	if !sameVersion(version, tool.GoSource.Version) {
		return result, fmt.Errorf("installed binary version %s does not match pinned version %s", version, tool.GoSource.Version)
	}
	hash, err := fileSHA256(stagedBinary)
	if err != nil {
		return result, fmt.Errorf("hash installed binary: %w", err)
	}
	if err := inspectWorkspacePath(root, managedDir); err != nil {
		return result, fmt.Errorf("managed directory changed during installation: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := promoteBinary(stagedBinary, finalPath); err != nil {
		return result, err
	}
	result.Status = StatusInstalled
	result.Message = "installed pinned version"
	result.Version = version
	result.Path = finalPath
	result.SHA256 = hash
	result.InstalledAt = time.Now().UTC()
	return result, nil
}

func (manager *Manager) ToolchainVersion(ctx context.Context) (string, error) {
	if manager == nil {
		return "", fmt.Errorf("tool manager is unavailable")
	}
	goExecutable, err := manager.goExecutable()
	if err != nil {
		return "", err
	}
	output, err := runWithTimeout(ctx, manager.runner(), goExecutable, []string{"version"}, nil, "", DefaultCommandTimeout)
	if err != nil {
		return "", err
	}
	version, ok := parseGoVersion(string(output))
	if !ok {
		return "", fmt.Errorf("unable to parse Go toolchain version")
	}
	return version, nil
}

func (manager *Manager) ManagedDirectoryReadiness() (string, bool, error) {
	if manager == nil {
		return "", false, fmt.Errorf("tool manager is unavailable")
	}
	_, managedDir, err := manager.workspacePaths()
	if err != nil {
		return "", false, err
	}
	info, err := os.Lstat(managedDir)
	if errors.Is(err, os.ErrNotExist) {
		return managedDir, false, nil
	}
	if err != nil {
		return managedDir, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return managedDir, false, fmt.Errorf("managed directory is not a real directory")
	}
	return managedDir, true, nil
}

func (manager *Manager) platform() Platform {
	if manager.Platform.OS == "" || manager.Platform.Arch == "" {
		return CurrentPlatform()
	}
	return manager.Platform
}

func (manager *Manager) runner() Runner {
	if manager.Runner != nil {
		return manager.Runner
	}
	return &ExecRunner{}
}

func (manager *Manager) goExecutable() (string, error) {
	if manager.GoExecutable != "" {
		return manager.GoExecutable, nil
	}
	lookup := manager.Lookup
	if lookup == nil {
		lookup = exec.LookPath
	}
	goExecutable, err := lookup("go")
	if err != nil {
		return "", fmt.Errorf("Go executable was not found on PATH: %w", err)
	}
	return goExecutable, nil
}

func (manager *Manager) workspacePaths() (string, string, error) {
	if strings.TrimSpace(manager.Root) == "" || strings.TrimSpace(manager.ManagedDir) == "" {
		return "", "", fmt.Errorf("workspace root and managed directory are required")
	}
	root, err := filepath.Abs(filepath.Clean(manager.Root))
	if err != nil {
		return "", "", fmt.Errorf("resolve workspace root: %w", err)
	}
	root = filepath.Clean(root)
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return "", "", fmt.Errorf("inspect workspace root: %w", err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return "", "", fmt.Errorf("workspace root must be a real directory")
	}
	if rootInfo.Mode().Perm()&0o022 != 0 {
		return "", "", fmt.Errorf("workspace root must not be writable by group or others")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil || filepath.Clean(resolvedRoot) != root {
		return "", "", fmt.Errorf("workspace root must not resolve through a symlink")
	}
	if err := inspectWorkspaceAncestors(root); err != nil {
		return "", "", fmt.Errorf("unsafe workspace parent: %w", err)
	}
	managedDir := manager.ManagedDir
	if !filepath.IsAbs(managedDir) {
		managedDir = filepath.Join(root, managedDir)
	}
	managedDir, err = filepath.Abs(filepath.Clean(managedDir))
	if err != nil {
		return "", "", fmt.Errorf("resolve managed directory: %w", err)
	}
	if _, err := relativeWithin(root, managedDir); err != nil {
		return "", "", fmt.Errorf("managed directory must be inside the workspace: %w", err)
	}
	if err := inspectWorkspacePath(root, managedDir); err != nil {
		return "", "", fmt.Errorf("unsafe managed directory: %w", err)
	}
	return root, managedDir, nil
}

func inspectWorkspaceAncestors(root string) error {
	for current := filepath.Dir(root); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is not a real directory", current)
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("%s is writable by group or others", current)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}

func ensureWorkspaceDirectory(root, target string) error {
	if _, err := relativeWithin(root, target); err != nil {
		return err
	}
	if err := inspectWorkspacePath(root, target); err != nil {
		return err
	}
	relative, _ := filepath.Rel(root, target)
	current := root
	if relative == "." {
		return nil
	}
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(current, managedDirectoryMode); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			info, err = os.Lstat(current)
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("%s is not a real directory", current)
		}
	}
	return nil
}

func inspectWorkspacePath(root, target string) error {
	relative, err := relativeWithin(root, target)
	if err != nil {
		return err
	}
	current := root
	if relative != "." {
		for _, component := range strings.Split(relative, string(filepath.Separator)) {
			current = filepath.Join(current, component)
			info, err := os.Lstat(current)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%s is a symlink", current)
			}
			if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", current)
			}
			if info.Mode().Perm()&0o022 != 0 {
				return fmt.Errorf("%s is writable by group or others", current)
			}
		}
	}
	return nil
}

func relativeWithin(root, target string) (string, error) {
	relative, err := filepath.Rel(root, target)
	if err != nil || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes workspace")
	}
	return relative, nil
}

func (manager *Manager) goEnvironment(root, stageDir string) []string {
	cacheRoot := filepath.Join(root, filepath.FromSlash(WorkspaceToolCache))
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Join(cacheRoot, "home"),
		"GOPATH=" + filepath.Join(cacheRoot, "go-path"),
		"GOMODCACHE=" + filepath.Join(cacheRoot, "go-mod"),
		"GOCACHE=" + filepath.Join(cacheRoot, "go-build"),
		"GOTMPDIR=" + filepath.Join(cacheRoot, "tmp"),
		"TMPDIR=" + filepath.Join(cacheRoot, "tmp"),
		"TMP=" + filepath.Join(cacheRoot, "tmp"),
		"TEMP=" + filepath.Join(cacheRoot, "tmp"),
		"GOBIN=" + stageDir,
		"GOENV=off",
		"GOTOOLCHAIN=local",
		"GOPROXY=" + GoModuleProxy,
		"GOSUMDB=" + GoChecksumDatabase,
		"GONOSUMDB=",
		"GOPRIVATE=",
		"GOINSECURE=",
		"GONOPROXY=",
		"GOFLAGS=",
		"GOWORK=off",
		"GO111MODULE=on",
		"GIT_CONFIG_NOSYSTEM=1",
	}
}

func runWithTimeout(ctx context.Context, runner Runner, executable string, args, env []string, dir string, timeout time.Duration) ([]byte, error) {
	if execRunner, ok := runner.(*ExecRunner); ok {
		configured := *execRunner
		configured.Timeout = timeout
		return configured.Run(ctx, executable, args, env, dir)
	}
	return runner.Run(ctx, executable, args, env, dir)
}

func requiredInstallSpace(estimated int64) uint64 {
	required := uint64(estimated) * 3
	if required < MinimumInstallSpace {
		return MinimumInstallSpace
	}
	return required
}

func parseGoVersion(output string) (string, bool) {
	parts := toolchainVersionPattern.FindStringSubmatch(output)
	if len(parts) != 4 {
		return "", false
	}
	patch := parts[3]
	if patch == "" {
		patch = "0"
	}
	return parts[1] + "." + parts[2] + "." + patch, true
}

func compareGoVersion(left, right string) int {
	leftParts := versionParts(left)
	rightParts := versionParts(right)
	for index := 0; index < 3; index++ {
		if leftParts[index] < rightParts[index] {
			return -1
		}
		if leftParts[index] > rightParts[index] {
			return 1
		}
	}
	return 0
}

func versionParts(version string) [3]int {
	var result [3]int
	parts := strings.Split(version, ".")
	for index := 0; index < len(parts) && index < len(result); index++ {
		result[index], _ = strconv.Atoi(parts[index])
	}
	return result
}

func sameVersion(outputVersion, pinnedVersion string) bool {
	return strings.TrimPrefix(outputVersion, "v") == strings.TrimPrefix(pinnedVersion, "v")
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func promoteBinary(stagedBinary, finalPath string) error {
	if info, err := os.Lstat(finalPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to replace a non-regular managed path")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect existing managed binary: %w", err)
	}
	if err := os.Rename(stagedBinary, finalPath); err != nil {
		return fmt.Errorf("atomically promote installed binary: %w", err)
	}
	return nil
}

func availableDiskSpace(path string) (uint64, error) {
	return platformAvailableDiskSpace(path)
}
