package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"penta/internal/audit"
	"penta/internal/config"
	"penta/internal/modules"
	"penta/internal/profiles"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/storage"
	"penta/internal/target"
	toolmanager "penta/internal/tools"
	builtinmodules "penta/modules"
	builtinprofiles "penta/profiles"
	"testing/fstest"
)

func runCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCommand("test")
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return output.String(), err
}

// newScanCommandWithRunner keeps the old built-in profile runner available to
// tests that exercise its lower-level collectors. The registered CLI command
// always uses the orchestrator.
func newScanCommandWithRunner(runner audit.Runner) *cobra.Command {
	var profileID, targetInput, scopeFile string
	pgUser, pgDatabase, pgPasswordEnv := "", "", "PGPASSWORD"
	var localMode, ackAuthorized, jsonOutput bool
	command := &cobra.Command{
		Use:   "scan-test",
		Short: "Run a built-in profile collector test",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if profileID == "" {
				return errors.New("scan requires --profile")
			}
			if scopeFile == "" {
				return errors.New("scan requires --scope with an explicit authorization scope")
			}
			if !ackAuthorized {
				return errors.New("scan requires --ack-authorized to confirm authorization for the listed target")
			}
			if strings.TrimSpace(targetInput) == "" {
				if !localMode {
					return errors.New("scan requires --target; local profiles require --local")
				}
				targetInput = "local"
			}
			parsedTargets, err := target.Parse(targetInput)
			if err != nil {
				return fmt.Errorf("parse target: %w", err)
			}
			if len(parsedTargets) != 1 {
				return errors.New("scan accepts exactly one target")
			}
			authorized, err := readScope(scopeFile)
			if err != nil {
				return err
			}
			if profileID == "postgresql" {
				if !validEnvironmentName(pgPasswordEnv) {
					return errors.New("--pg-password-env must name a valid environment variable")
				}
				if pgUser != "" {
					runner.Postgres.StartupUser = pgUser
				}
				if pgDatabase != "" {
					runner.Postgres.StartupDatabase = pgDatabase
				}
				password := os.Getenv(pgPasswordEnv)
				if pgUser != "" && pgDatabase != "" && password != "" {
					runner.PostgresCredentials = &audit.PostgresCredentials{User: pgUser, Database: pgDatabase, Password: password}
				}
			}
			auditReport, err := runner.Run(cmd.Context(), profileID, parsedTargets[0], authorized, localMode)
			if err != nil {
				return fmt.Errorf("scan: %w", err)
			}
			return report.WriteJSON(cmd.OutOrStdout(), auditReport)
		},
	}
	command.Flags().StringVarP(&profileID, "profile", "p", "", "Audit profile ID")
	command.Flags().StringVarP(&targetInput, "target", "t", "", "Domain, IP address, CIDR, or URL")
	command.Flags().StringVarP(&scopeFile, "scope", "s", "", "Path to the YAML authorization scope file")
	command.Flags().BoolVar(&localMode, "local", false, "Run a local read-only profile")
	command.Flags().StringVar(&pgUser, "pg-user", pgUser, "Explicit PostgreSQL role")
	command.Flags().StringVar(&pgDatabase, "pg-database", pgDatabase, "Explicit PostgreSQL database")
	command.Flags().StringVar(&pgPasswordEnv, "pg-password-env", pgPasswordEnv, "Environment variable containing the PostgreSQL password")
	command.Flags().BoolVar(&ackAuthorized, "ack-authorized", false, "Confirm authorization for every listed target")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Print a JSON report")
	return command
}

func TestRootCommandsAreRegistered(t *testing.T) {
	root := NewRootCommand("test")
	got := make(map[string]bool)
	for _, command := range root.Commands() {
		got[command.Name()] = true
	}
	for _, name := range []string{
		"scan", "detect", "profiles", "modules", "tools", "setup", "doctor", "report",
		"resume", "compare", "config", "scope", "graph", "notes", "ui", "tui", "update", "version",
	} {
		if !got[name] {
			t.Errorf("root command %q is not registered", name)
		}
	}
}

func TestAuthProfileValidateUsesPrivateEnvironmentReferences(t *testing.T) {
	os.Setenv("PENTA_TEST_USER_A_TOKEN", "fixture-secret-user-a")
	os.Setenv("PENTA_TEST_USER_B_TOKEN", "fixture-secret-user-b")
	t.Cleanup(func() {
		os.Unsetenv("PENTA_TEST_USER_A_TOKEN")
		os.Unsetenv("PENTA_TEST_USER_B_TOKEN")
	})
	path := filepath.Join(t.TempDir(), "auth-profile.yaml")
	contents := `version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_TEST_USER_A_TOKEN
  - id: user_b
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_TEST_USER_B_TOKEN
discovery:
  routes: auto
  owned_objects: auto
optional_seeds: []
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "auth-profile", "validate", "--file", path)
	if err != nil {
		t.Fatalf("validate auth profile: %v; output=%q", err, output)
	}
	if !strings.Contains(output, "VALID auth-profile: fixture-accounts") || !strings.Contains(output, "2 actors") {
		t.Fatalf("auth profile validation summary is incomplete: %q", output)
	}
	for _, secret := range []string{"fixture-secret-user-a", "fixture-secret-user-b"} {
		if strings.Contains(output, secret) {
			t.Fatalf("auth profile output exposed a secret: %q", output)
		}
	}
}

func TestAuthProfileValidateSupportsCookieAndSameOriginFormReferences(t *testing.T) {
	t.Setenv("PENTA_TEST_USER_COOKIE", "fixture-cookie-value")
	t.Setenv("PENTA_TEST_FORM_USER", "fixture-user")
	t.Setenv("PENTA_TEST_FORM_PASSWORD", "fixture-password-value")
	path := filepath.Join(t.TempDir(), "auth-profile.yaml")
	contents := `version: 1
id: cookie-and-form-fixture
origin: https://app.example.test
actors:
  - id: cookie_user
    role: user
    auth:
      type: cookie-env
      cookie_env: PENTA_TEST_USER_COOKIE
  - id: form_admin
    role: admin
    auth:
      type: form-env
      login_url: https://app.example.test/login
      username_field: email
      password_field: password
      username_env: PENTA_TEST_FORM_USER
      password_env: PENTA_TEST_FORM_PASSWORD
discovery:
  routes: auto
  owned_objects: auto
optional_seeds: []
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "auth-profile", "validate", "--file", path)
	if err != nil || !strings.Contains(output, "2 actors; 3 secret references") {
		t.Fatalf("cookie/form auth profile validation failed, output=%q err=%v", output, err)
	}
	for _, secret := range []string{"fixture-cookie-value", "fixture-user", "fixture-password-value"} {
		if strings.Contains(output, secret) {
			t.Fatalf("auth profile output exposed a credential: %q", output)
		}
	}
}

func TestAuthProfileValidateRejectsInsecureFileAndEmbeddedSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth-profile.yaml")
	contents := `version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_TEST_USER_A_TOKEN
discovery:
  routes: auto
  owned_objects: auto
optional_seeds: []
`
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := runCommand(t, "auth-profile", "validate", "--file", path); err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("insecure auth profile permissions were accepted, output=%q err=%v", output, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	embedded := strings.Replace(contents, "token_env: PENTA_TEST_USER_A_TOKEN", "token: fixture-secret-value", 1)
	if err := os.WriteFile(path, []byte(embedded), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := runCommand(t, "auth-profile", "validate", "--file", path); err == nil || strings.Contains(err.Error(), "fixture-secret-value") || strings.Contains(output, "fixture-secret-value") {
		t.Fatalf("embedded secret was accepted or echoed, output=%q err=%v", output, err)
	}
}

func TestAuthProfileValidateRejectsSymlinkAndCrossOriginLogin(t *testing.T) {
	directory := t.TempDir()
	privatePath := filepath.Join(directory, "private-auth-profile.yaml")
	contents := `version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_TEST_USER_A_TOKEN
discovery:
  routes: auto
  owned_objects: auto
optional_seeds: []
`
	if err := os.WriteFile(privatePath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(directory, "auth-profile-link.yaml")
	if err := os.Symlink(privatePath, symlinkPath); err != nil {
		t.Skipf("symlink unavailable in test environment: %v", err)
	}
	if output, err := runCommand(t, "auth-profile", "validate", "--file", symlinkPath); err == nil {
		t.Fatalf("auth-profile validator followed a symlink, output=%q", output)
	}

	formProfile := strings.Replace(contents, "type: bearer-env\n      token_env: PENTA_TEST_USER_A_TOKEN", "type: form-env\n      login_url: https://auth.example.test/session\n      username_field: email\n      password_field: password\n      username_env: PENTA_TEST_USER_A_NAME\n      password_env: PENTA_TEST_USER_A_PASSWORD", 1)
	formProfile = strings.Replace(formProfile, "id: fixture-accounts", "id: fixture-form-account", 1)
	if err := os.WriteFile(privatePath, []byte(formProfile), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := runCommand(t, "auth-profile", "validate", "--file", privatePath); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Fatalf("auth-profile accepted cross-origin form login, output=%q err=%v", output, err)
	}
}

func TestAuthProfileValidationDoesNotEchoMissingSecretReferenceText(t *testing.T) {
	const reference = "FIXTURE_SECRET_VALUE"
	os.Unsetenv(reference)
	path := filepath.Join(t.TempDir(), "auth-profile.yaml")
	contents := `version: 1
id: missing-reference-fixture
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: FIXTURE_SECRET_VALUE
discovery:
  routes: auto
  owned_objects: auto
optional_seeds: []
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "auth-profile", "validate", "--file", path)
	if err == nil || strings.Contains(err.Error(), reference) || strings.Contains(output, reference) {
		t.Fatalf("missing credential reference was echoed, output=%q err=%v", output, err)
	}
}

func TestProfilesCommandListsRegistry(t *testing.T) {
	output, err := runCommand(t, "profiles", "list")
	if err != nil {
		t.Fatalf("profiles list: %v", err)
	}
	if !strings.Contains(output, "https-landing") || !strings.Contains(output, "implemented") || !strings.Contains(output, "proxy-infrastructure") {
		t.Fatalf("profiles output should show the runnable initial profile catalog: %q", output)
	}
}

func TestModulesListSeparatesCatalogAdapterAndToolReadiness(t *testing.T) {
	registry, err := toolmanager.LoadFS(toolmanager.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	manager := &toolmanager.Manager{Registry: registry, Lookup: func(string) (string, error) { return "", os.ErrNotExist }}
	command := newModulesCommandWithFactories(
		func(string) (*toolmanager.Manager, error) { return manager, nil },
		func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"dns-inventory": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult { return scanner.ModuleResult{} })}, nil
		},
	)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"list"})
	if err := command.Execute(); err != nil {
		t.Fatalf("modules list: %v; output=%s", err, output.String())
	}
	for _, expected := range []string{"CATALOG", "PLANNER", "TOOLS", "dns-inventory", "implemented", "available", "dnsx=missing"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("modules output missing %q: %s", expected, output.String())
		}
	}
}

func TestDoctorReportsCoreStatus(t *testing.T) {
	t.Setenv("PENTA_ROOT", t.TempDir())
	output, err := runCommand(t, "doctor")
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	for _, part := range []string{"config: OK", "profiles: OK", "modules: OK", "SQLite: OK", "tool catalog: OK", "platform:", "Go toolchain:", "managed directory:"} {
		if !strings.Contains(output, part) {
			t.Errorf("doctor output missing %q: %s", part, output)
		}
	}
}

type appToolRunner struct {
	output []byte
}

type appLocalInventory struct{ calls int }

func (collector *appLocalInventory) Collect(context.Context) (audit.LocalSnapshot, error) {
	collector.calls++
	return audit.LocalSnapshot{Kernel: "test-kernel"}, nil
}

func (runner appToolRunner) Run(_ context.Context, _ string, args []string, _ []string, _ string) ([]byte, error) {
	if len(args) == 1 && args[0] == "version" {
		return []byte("go version go1.27.1 linux/amd64"), nil
	}
	if len(args) == 1 && args[0] == "--version" && len(runner.output) == 0 {
		return []byte("Sample Tool v1.2.3"), nil
	}
	return append([]byte(nil), runner.output...), nil
}

func appToolManager(t *testing.T, runner toolmanager.Runner) *toolmanager.Manager {
	t.Helper()
	platform := toolmanager.CurrentPlatform()
	registry, err := toolmanager.LoadFS(fstest.MapFS{"tools.yaml": {Data: []byte(`tools:
  - id: sample-tool
    name: Sample Tool
    category: web
    description: test utility
    executable: sample
    version_args: [--version]
    version_marker: Sample Tool
    supported_os: [` + platform.OS + `]
    supported_arch: [` + platform.Arch + `]
    presets: [core, full]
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
	root := t.TempDir()
	managedDir := filepath.Join(root, ".local", "tools")
	if err := os.MkdirAll(managedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managedDir, "sample"), []byte("placeholder"), 0o700); err != nil {
		t.Fatal(err)
	}
	goExecutable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &toolmanager.Manager{
		Registry: registry, Root: root, ManagedDir: managedDir, Platform: platform,
		Runner: runner, GoExecutable: goExecutable,
		AvailableSpace: func(string) (uint64, error) { return 2 << 30, nil },
	}
}

func runToolSubcommand(t *testing.T, command *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs(args)
	err := command.Execute()
	return output.String(), err
}

func TestToolsListUsesRegistry(t *testing.T) {
	manager := appToolManager(t, appToolRunner{output: []byte("Sample Tool v1.2.3")})
	command := newToolsCommandWithFactory(func(string) (*toolmanager.Manager, error) { return manager, nil })
	output, err := runToolSubcommand(t, command, "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "sample-tool") || !strings.Contains(output, "managed") {
		t.Fatalf("tool list output did not use registry metadata: %q", output)
	}
}

func TestToolsStatusShowsVersions(t *testing.T) {
	manager := appToolManager(t, appToolRunner{output: []byte("Sample Tool v1.2.3")})
	command := newToolsCommandWithFactory(func(string) (*toolmanager.Manager, error) { return manager, nil })
	output, err := runToolSubcommand(t, command, "status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "installed") || !strings.Contains(output, "v1.2.3") {
		t.Fatalf("tool status omitted verified version: %q", output)
	}
}

func TestInstallRequiresYes(t *testing.T) {
	called := false
	command := newToolsCommandWithFactory(func(string) (*toolmanager.Manager, error) {
		called = true
		return appToolManager(t, appToolRunner{}), nil
	})
	output, err := runToolSubcommand(t, command, "install", "sample-tool")
	if err == nil || !strings.Contains(err.Error(), "--yes") || called {
		t.Fatalf("install without --yes: output=%q err=%v factory_called=%t", output, err, called)
	}
}

func TestSetupRequiresOneSelectionAndYes(t *testing.T) {
	called := false
	factory := func(string) (*toolmanager.Manager, error) {
		called = true
		return appToolManager(t, appToolRunner{}), nil
	}
	command := newSetupCommandWithFactory(factory)
	if output, err := runToolSubcommand(t, command, "--yes"); err == nil || !strings.Contains(err.Error(), "exactly one") || called {
		t.Fatalf("setup without selection: output=%q err=%v factory_called=%t", output, err, called)
	}
	command = newSetupCommandWithFactory(factory)
	if output, err := runToolSubcommand(t, command, "--preset", "core"); err == nil || !strings.Contains(err.Error(), "--yes") || called {
		t.Fatalf("setup without --yes: output=%q err=%v factory_called=%t", output, err, called)
	}
	command = newSetupCommandWithFactory(factory)
	if output, err := runToolSubcommand(t, command, "--preset", "core", "--profile", "web", "--yes"); err == nil || !strings.Contains(err.Error(), "exactly one") || called {
		t.Fatalf("setup with two selections: output=%q err=%v factory_called=%t", output, err, called)
	}
}

func TestSetupRunsAfterExplicitConfirmation(t *testing.T) {
	manager := appToolManager(t, appToolRunner{output: []byte("Sample Tool v1.2.3")})
	command := newSetupCommandWithFactory(func(string) (*toolmanager.Manager, error) { return manager, nil })
	reportPath := filepath.Join(".data", "reports", "setup.json")
	output, err := runToolSubcommand(t, command, "--preset", "core", "--yes", "--report", reportPath, "--json")
	if err != nil {
		t.Fatalf("confirmed setup: %v; output=%s", err, output)
	}
	if !strings.Contains(output, `"already_present"`) {
		t.Fatalf("setup output omitted the verified existing version: %s", output)
	}
	if _, err := os.Stat(filepath.Join(manager.Root, reportPath)); err != nil {
		t.Fatalf("setup report was not written inside the workspace: %v", err)
	}
}

func TestDoctorIncludesToolReadiness(t *testing.T) {
	manager := appToolManager(t, appToolRunner{})
	output, err := runToolSubcommand(t, newDoctorCommandWithFactory(func(string) (*toolmanager.Manager, error) { return manager, nil }))
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"tool catalog: OK", "platform:", "Go toolchain: 1.27.1", "managed directory:", "sample-tool", "installed"} {
		if !strings.Contains(output, part) {
			t.Errorf("doctor output missing %q: %s", part, output)
		}
	}
}

func TestToolCommandsAreNoLongerPlaceholders(t *testing.T) {
	output, err := runCommand(t, "tools", "list")
	if err != nil || !strings.Contains(output, "httpx") || strings.Contains(output, "Phase 3") {
		t.Fatalf("tools list is still a placeholder: output=%q err=%v", output, err)
	}
	output, err = runCommand(t, "setup")
	if err == nil || strings.Contains(err.Error(), "Phase 3") || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("setup is still a placeholder: output=%q err=%v", output, err)
	}
}

func TestConfigCommandShowsDefaults(t *testing.T) {
	output, err := runCommand(t, "config", "show")
	if err != nil {
		t.Fatalf("config show: %v", err)
	}
	if !strings.Contains(output, "language: ru") || !strings.Contains(output, "bind: 127.0.0.1") || !strings.Contains(output, "timeout: 10s") {
		t.Fatalf("config output does not show safe defaults: %q", output)
	}
}

func TestConfigShowRedactsCredentialShapedManagedDirectory(t *testing.T) {
	const secret = "fixture-config-path-secret"
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	contents := "tools:\n  managed_directory: /tmp/token=" + secret + "\n"
	if err := os.WriteFile(configPath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "config", "show", "--file", configPath)
	if err != nil {
		t.Fatalf("config show: %v; output=%s", err, output)
	}
	if strings.Contains(output, secret) || !strings.Contains(output, "[REDACTED]") {
		t.Fatalf("config show did not redact credential-shaped configured path: %s", output)
	}
}

func TestConfiguredManagedDirectoryRejectsOversizedConfig(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "config.yaml")
	contents := strings.Repeat(" ", int(config.MaxConfigFileSize+1))
	if err := os.WriteFile(configPath, []byte(contents), 0o600); err != nil {
		t.Fatalf("write oversized config fixture: %v", err)
	}
	configured := filepath.Join(root, ".local", "share", "penta", "tools")
	if _, err := configuredManagedDirectory(configPath, root, configured); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("configuredManagedDirectory() error = %v, want oversized config error", err)
	}
}

func TestScopeCheckDeniesOutOfScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scope.yaml")
	contents := `engagement:
  name: test
  authorized: true
targets:
  domains: [allowed.example]
policy:
  passive: true
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "scope", "check", "--file", path, "--host", "outside.example", "--action", "passive")
	if err == nil || !strings.Contains(err.Error(), "scope denied") {
		t.Fatalf("out-of-scope request must be denied, output=%q err=%v", output, err)
	}
}

func TestScopeCheckRequiresScopePermissionAndPerRunPOSTConfirmation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "post-scope.yaml")
	contents := `engagement:
  name: local API fixture
  authorized: true
targets:
  domains: [api.example.test]
policy:
  active_scanning: true
  allow_post: true
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
  allowed_ports: [443]
  allowed_methods: [POST]
  allowed_categories: [web]
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	checkArgs := []string{"scope", "check", "--file", path, "--host", "api.example.test", "--port", "443", "--action", "active", "--category", "web", "--method", "POST"}
	if output, err := runCommand(t, checkArgs...); err == nil || !strings.Contains(err.Error(), "confirmation") {
		t.Fatalf("scope permission alone authorized POST, output=%q err=%v", output, err)
	}
	output, err := runCommand(t, append(checkArgs, "--allow-post")...)
	if err != nil || !strings.Contains(output, "AUTHORIZED") {
		t.Fatalf("explicit per-run POST confirmation was not accepted, output=%q err=%v", output, err)
	}
}

func TestReportCommandExportsArchivedAuditAttempt(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	ctx := context.Background()
	db, err := storage.Open(filepath.Join(root, ".local", "share", "penta", "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scan := storage.ScanRecord{ID: "scan-history-fixture", EngagementID: "eng-history", EngagementName: "History fixture", ProfileID: "linux-vps", ScopeYAML: "fixture", Status: "paused", StartedAt: time.Now().UTC()}
	if err := db.CreateScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	first := report.Report{
		ID: scan.ID, GeneratedAt: scan.StartedAt, Title: "Paused snapshot", ExecutionStatus: report.ExecutionPartial,
		Reproducibility: report.Reproducibility{AttemptNumber: 1},
		Continuation:    &report.AuditContinuation{Reason: report.ContinuationParentDeadline, RemainingTasks: 2},
	}
	if err := db.PersistScanReport(ctx, scan.ID, scan.EngagementID, first); err != nil {
		t.Fatal(err)
	}
	if attempt, err := db.BeginScanAttempt(ctx, scan.ID, "scope-fixture", "config-fixture", report.ReportSchemaVersion); err != nil || attempt != 2 {
		t.Fatalf("begin next audit attempt = %d, %v", attempt, err)
	}
	if out, err := runCommand(t, "report", "--scan-id", scan.ID, "--list-attempts"); err != nil || !strings.Contains(out, "| 1 | paused | archived |") || !strings.Contains(out, "| 2 | running | missing |") {
		t.Fatalf("list before the next report = %q, %v", out, err)
	}
	second := report.Report{ID: scan.ID, GeneratedAt: time.Now().UTC(), Title: "Completed snapshot", ExecutionStatus: report.ExecutionCompleted, Reproducibility: report.Reproducibility{AttemptNumber: 2}}
	if err := db.PersistScanReport(ctx, scan.ID, scan.EngagementID, second); err != nil {
		t.Fatal(err)
	}
	first.Title = "Stale write"
	if err := db.PersistScanReport(ctx, scan.ID, scan.EngagementID, first); err == nil {
		t.Fatal("an older attempt replaced the current report")
	}
	if err := db.UpdateScanStatus(ctx, scan.ID, "completed", time.Now().UTC(), []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	other := scan
	other.ID, other.Status = "scan-history-other", "running"
	if err := db.CreateScan(ctx, other); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"--attempt", "1", "--variant", "technical", "--language", "all"}, []string{"Paused snapshot", "Audit Continuation", "Продолжение аудита"}},
		{[]string{"--format", "json"}, []string{"Completed snapshot", `"attempt_number": 2`}},
	} {
		out, err := runCommand(t, append([]string{"report", "--scan-id", scan.ID}, tc.args...)...)
		if err != nil {
			t.Fatalf("export saved audit: %v", err)
		}
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Errorf("%v omitted %q", tc.args, want)
			}
		}
	}
	if _, err := runCommand(t, "report", "--scan-id", scan.ID, "--attempt", "3"); err == nil || !strings.Contains(err.Error(), "no saved report for attempt 3") {
		t.Fatalf("missing attempt error = %v", err)
	}
	out, err := runCommand(t, "report", "--scan-id", scan.ID, "--list-attempts", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		AttemptNumber int        `json:"attempt_number"`
		Report        string     `json:"report"`
		Status        string     `json:"status"`
		CompletedAt   *time.Time `json:"completed_at"`
	}
	if err := json.Unmarshal([]byte(out), &entries); err != nil || len(entries) != 2 || entries[0].AttemptNumber != 1 || entries[0].Report != "archived" || entries[1].AttemptNumber != 2 || entries[1].Report != "current" || entries[1].Status != "completed" || entries[1].CompletedAt == nil {
		t.Fatalf("list after saving the next report = %q, %v", out, err)
	}
	if _, err := runCommand(t, "report", "--scan-id", scan.ID, "--list-attempts", "--attempt", "1"); err == nil || !strings.Contains(err.Error(), "cannot be used with --attempt") {
		t.Fatalf("conflicting list and attempt error = %v", err)
	}
	if out, err := runCommand(t, "report", "--scan-id", other.ID, "--list-attempts"); err != nil || !strings.Contains(out, "| 1 | running | missing |") || strings.Contains(out, "archived") {
		t.Fatalf("list for the other scan = %q, %v", out, err)
	}
}

func TestReportCommandRequiresInputAndExportsRealReport(t *testing.T) {
	if output, err := runCommand(t, "report"); err == nil || !strings.Contains(err.Error(), "--input") {
		t.Fatalf("report without input should explain --input, output=%q err=%v", output, err)
	}
	input := filepath.Join(t.TempDir(), "report.json")
	createdAt := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	contents := `{"generated_at":"` + createdAt.Format(time.RFC3339) + `","scope":{"targets":["example.org"]},"findings":[]}`
	if err := os.WriteFile(input, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	outputPath := filepath.Join(t.TempDir(), "export.json")
	output, err := runCommand(t, "report", "--input", input, "--format", "json", "--output", outputPath)
	if err != nil {
		t.Fatalf("report export: %v; output=%q", err, output)
	}
	exported, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(exported, &decoded); err != nil {
		t.Fatalf("export is not JSON: %v: %s", err, exported)
	}
	if decoded["schema_version"] != report.ReportSchemaVersion {
		t.Fatalf("legacy report export schema_version = %#v, want %q", decoded["schema_version"], report.ReportSchemaVersion)
	}
	versions, ok := decoded["tool_versions"].(map[string]any)
	if !ok || versions["penta"] != "unknown" {
		t.Fatalf("legacy report export omitted explicit PENTAGRA version status: %#v", decoded["tool_versions"])
	}
	coverage, ok := decoded["coverage"].(map[string]any)
	if !ok || coverage["state"] != string(report.CoverageUnknown) {
		t.Fatalf("legacy report export implied complete coverage: %#v", decoded["coverage"])
	}
	limitations, ok := decoded["limitations"].([]any)
	if !ok || len(limitations) == 0 {
		t.Fatalf("legacy report export omitted coverage limitations: %#v", decoded["limitations"])
	}
	scopeData, ok := decoded["scope"].(map[string]any)
	if !ok || !strings.Contains(string(exported), "example.org") {
		t.Fatalf("export should preserve the supplied scope: %s", exported)
	}
	targets, ok := scopeData["targets"].([]any)
	if !ok || len(targets) != 1 || targets[0] != "example.org" {
		t.Fatalf("export changed the supplied scope: %#v", scopeData)
	}
	if strings.Contains(strings.ToLower(string(exported)), "fabricated") || strings.Contains(strings.ToLower(string(exported)), "synthetic") {
		t.Fatalf("export contains an invented result: %s", exported)
	}
	markdown, err := runCommand(t, "report", "--input", input, "--format", "markdown")
	if err != nil {
		t.Fatalf("legacy report Markdown export: %v", err)
	}
	for _, expected := range []string{"Report schema: " + report.ReportSchemaVersion, "Overall check coverage: **unknown**", "penta: unknown", "absence of findings does not establish that no issues exist"} {
		if !strings.Contains(markdown, expected) {
			t.Errorf("legacy Markdown export omitted %q: %s", expected, markdown)
		}
	}
}

func TestReportCommandSupportsLocalizedClientVariant(t *testing.T) {
	input := filepath.Join(t.TempDir(), "report.json")
	contents := `{"id":"scan-localized","title":"Synthetic client report","generated_at":"2026-11-30T10:00:00Z","scope":{"targets":["app.example.test"]}}`
	if err := os.WriteFile(input, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "report", "--input", input, "--format", "markdown", "--variant", "client", "--language", "ru")
	if err != nil {
		t.Fatalf("localized report export: %v; output=%q", err, output)
	}
	for _, expected := range []string{"# Клиентский отчёт", "Название: Synthetic client report", "## Резюме", "## Покрытие", "неизвестно"} {
		if !strings.Contains(output, expected) {
			t.Errorf("localized CLI report omitted %q: %s", expected, output)
		}
	}
}

func TestReportCommandExportsBilingualTechnicalCoverageWithoutSensitiveValues(t *testing.T) {
	const secret = "OpaqueFixtureSecret987"
	input := filepath.Join(t.TempDir(), "report.json")
	contents := `{
		"id":"scan-report-fixture","generated_at":"2026-11-30T10:00:00Z",
		"scope":{"targets":["app.example.test"],"exclusions":["admin.example.test"]},
		"module_executions":[{"id":"exec-report-fixture","module_id":"http-analysis","status":"partial","reason":"One check was skipped","checks":[
			{"id":"check-complete","name":"Metadata","module_id":"http-analysis","required":true,"status":"completed","configured_budget_ms":1250,"evidence_ids":["evidence-fixture"]},
			{"id":"check-skipped","name":"Additional coverage","module_id":"http-analysis","required":true,"status":"skipped","skip_reason":"Test account unavailable"}
		]}],
		"evidence":[{"id":"evidence-fixture","kind":"secret_observation","content":"` + secret + `","metadata":{"route":"/fixture/` + secret + `"}}],
		"sensitive_evidence":[{"evidence_id":"evidence-fixture","module_id":"http-analysis","experiment":"response-metadata","url":"https://app.example.test/fixture/` + secret + `","field":"test-field","category":"credential","severity":"high","fingerprint_sha256":"` + strings.Repeat("a", 64) + `","recommendation":"Rotate the test credential"}]
	}`
	if err := os.WriteFile(input, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "report", "--input", input, "--format", "markdown", "--variant", "technical", "--language", "all")
	if err != nil {
		t.Fatalf("technical report export: %v", err)
	}
	if strings.Contains(output, secret) || strings.Contains(output, "/fixture/") {
		t.Fatal("technical report included the marked secret or its location path")
	}
	for _, fragment := range []string{"# Technical Report", "# Технический отчёт", "Coverage is partial", "Покрытие неполное", "Budget (ms)", "Лимит времени (мс)"} {
		if !strings.Contains(output, fragment) {
			t.Errorf("technical report omitted %q", fragment)
		}
	}
	for _, fragment := range []string{`admin\.example\.test`, `check\-skipped`, "Test account unavailable", "| 1250 |", strings.Repeat("a", 64)} {
		if strings.Count(output, fragment) < 2 {
			t.Errorf("technical report did not preserve %q in both languages", fragment)
		}
	}
}

func TestReportCommandSanitizesImportedEvidenceBeforeExport(t *testing.T) {
	input := filepath.Join(t.TempDir(), "untrusted-report.json")
	contents := `{"generated_at":"2026-11-30T10:00:00Z","evidence":[{"id":"imported-evidence","kind":"http","source_tool":"fixture","collector_id":"fixture-importer","subject_id":"asset-1","source_type":"self_reported","observation_type":"server_header","observed_value":"Server: nginx; Set-Cookie: sid=fixture-import-session","interpretation":"The service claims nginx","confidence_class":"verified","verification_status":"verified","summary":"Authorization: Bearer fixture-import-token","content":"password=fixture-import-password","metadata":{"session_id":"fixture-import-session-id"}}]}`
	if err := os.WriteFile(input, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}

	jsonOutput, err := runCommand(t, "report", "--input", input, "--format", "json")
	if err != nil {
		t.Fatalf("JSON report import/export: %v; output=%q", err, jsonOutput)
	}
	var exported report.Report
	if err := json.Unmarshal([]byte(jsonOutput), &exported); err != nil {
		t.Fatalf("decode sanitized JSON report: %v; output=%s", err, jsonOutput)
	}
	if len(exported.Evidence) != 1 {
		t.Fatalf("exported evidence count = %d, want 1", len(exported.Evidence))
	}
	evidence := exported.Evidence[0]
	if !evidence.Redaction.Applied || evidence.Redaction.Policy != report.EvidenceRedactionPolicyV1 {
		t.Fatalf("imported evidence redaction metadata = %#v", evidence.Redaction)
	}
	if evidence.ConfidenceClass != report.ConfidenceSelfReported || evidence.VerificationStatus != report.VerificationUnverified {
		t.Fatalf("imported evidence trusted upstream confidence labels: class=%q status=%q", evidence.ConfidenceClass, evidence.VerificationStatus)
	}
	if evidence.Content == "" || evidence.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(evidence.Content))) {
		t.Fatalf("imported evidence digest does not match sanitized content: content=%q digest=%q", evidence.Content, evidence.SHA256)
	}
	for _, secret := range []string{
		"fixture-import-session", "fixture-import-token", "fixture-import-password", "fixture-import-session-id",
	} {
		if strings.Contains(jsonOutput, secret) {
			t.Errorf("sanitized JSON report leaked %q: %s", secret, jsonOutput)
		}
	}

	markdownOutput, err := runCommand(t, "report", "--input", input, "--format", "markdown")
	if err != nil {
		t.Fatalf("Markdown report import/export: %v; output=%q", err, markdownOutput)
	}
	for _, secret := range []string{
		"fixture-import-session", "fixture-import-token", "fixture-import-password", "fixture-import-session-id",
	} {
		if strings.Contains(markdownOutput, secret) {
			t.Errorf("sanitized Markdown report leaked %q: %s", secret, markdownOutput)
		}
	}
	if !strings.Contains(markdownOutput, `credential\-redaction\-v1`) || !strings.Contains(markdownOutput, `self\-reported`) || !strings.Contains(markdownOutput, `imported\_report=true`) {
		t.Fatalf("Markdown export omitted evidence redaction/confidence provenance: %s", markdownOutput)
	}
}

func TestReportCommandDoesNotTrustImportedVerificationProvenance(t *testing.T) {
	input := filepath.Join(t.TempDir(), "untrusted-verification-report.json")
	contents := `{"generated_at":"2026-12-03T10:00:00Z","evidence":[{"id":"imported-verification","kind":"protocol_probe","source_tool":"external","collector_id":"penta-redis-probe","subject_id":"service-1","source_type":"verification","observation_type":"redis_ping_result","observed_value":"PONG","interpretation":"Redis returned PONG to PING","confidence_class":"verified","verification_status":"verified"}]}`
	if err := os.WriteFile(input, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "report", "--input", input, "--format", "json")
	if err != nil {
		t.Fatalf("import/export report: %v; output=%s", err, output)
	}
	var decoded struct {
		Evidence []map[string]any `json:"evidence"`
	}
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatalf("decode exported report: %v", err)
	}
	if len(decoded.Evidence) != 1 {
		t.Fatalf("evidence count = %d, want 1", len(decoded.Evidence))
	}
	evidence := decoded.Evidence[0]
	if evidence["imported"] != true {
		t.Fatalf("imported evidence lacks its untrusted-source marker: %#v", evidence)
	}
	if evidence["confidence_class"] == string(report.ConfidenceVerified) || evidence["verification_status"] == string(report.VerificationVerified) {
		t.Fatalf("imported caller-supplied verifier provenance was treated as verified: %#v", evidence)
	}
}

func TestReportCommandEscapesTerminalControlsOnStdout(t *testing.T) {
	input := filepath.Join(t.TempDir(), "report.json")
	contents := `{"generated_at":"2026-11-30T10:00:00Z","evidence":[{"id":"evidence-terminal","kind":"test","source_tool":"synthetic","summary":"synthetic fixture"}],"findings":[{"id":"finding-terminal","title":"unsafe\u001b[2J","severity":"low","description":"synthetic report fixture","evidence_id":"evidence-terminal"}]}`
	if err := os.WriteFile(input, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "report", "--input", input)
	if err != nil {
		t.Fatalf("report export: %v; output=%q", err, output)
	}
	if strings.ContainsRune(output, '\x1b') || !strings.Contains(output, `unsafe\u001B\[2J`) {
		t.Fatalf("Markdown stdout did not visibly escape terminal controls: %q", output)
	}
}

func TestScanRequiresScopeAndAcknowledgmentBeforeCollection(t *testing.T) {
	if output, err := runCommand(t, "scan", "-p", "https-landing", "-t", "127.0.0.1"); err == nil || !strings.Contains(err.Error(), "--scope") {
		t.Fatalf("scan without scope should fail before collection, output=%q err=%v", output, err)
	}
	if output, err := runCommand(t, "scan", "-p", "https-landing", "-t", "127.0.0.1", "--scope", "missing.yaml"); err == nil || !strings.Contains(err.Error(), "--ack-authorized") {
		t.Fatalf("scan without acknowledgment should fail before reading scope or collecting, output=%q err=%v", output, err)
	}
}

func TestScanAndResumeExposePerRunPOSTConfirmation(t *testing.T) {
	if output, err := runCommand(t, "scan", "--profile", "web-application", "--target", "app.example.test", "--allow-post"); err == nil || !strings.Contains(err.Error(), "--scope") {
		t.Fatalf("scan did not recognize POST consent before rejecting missing scope, output=%q err=%v", output, err)
	}
	if output, err := runCommand(t, "resume", "fixture-scan", "--allow-post"); err == nil || !strings.Contains(err.Error(), "--scope") {
		t.Fatalf("resume did not require current scope after recognizing fresh POST consent, output=%q err=%v", output, err)
	}
}

func TestOrchestratedScanDryRunPrintsPlanWithoutOpeningDatabase(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writePassiveScope(t, []string{"127.0.0.1"})
	command := newScanCommandWithDependencies(scanDependencies{})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "dns-server", "--target", "127.0.0.1", "--modules", "dns-inventory", "--preset", "passive", "--threads", "1", "--rate", "1", "--scope", scopePath, "--ack-authorized", "--dry-run", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("dry-run scan: %v; output=%s", err, output.String())
	}
	var plan scanner.Plan
	if err := json.Unmarshal(output.Bytes(), &plan); err != nil {
		t.Fatalf("decode dry-run plan: %v; output=%s", err, output.String())
	}
	if plan.ProfileID != "dns-server" || plan.MaxRate != 1 || plan.MaxConcurrency != 1 || len(plan.Tasks) != 1 || plan.Tasks[0].ModuleID != "dns-inventory" || plan.Tasks[0].Rate > 1 || plan.Tasks[0].Concurrency > 1 {
		t.Fatalf("dry-run should show the resolved module plan: %s", output.String())
	}
	if _, err := os.Stat(filepath.Join(root, ".local", "share", "penta", "penta.db")); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create a database, stat error=%v", err)
	}
}

func TestScanDryRunSeparatesScopeGrantsFromSelectedTargets(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := filepath.Join(root, "review-scope.yaml")
	contents := `engagement:
  name: Scope preview fixture
  authorized: true
  expires_at: "2099-01-02T03:00:00Z"
targets:
  domains: [Example.test, "*.Example.test", other.example.test]
  ips: [127.0.0.1]
  cidrs: [192.0.2.0/24]
exclusions:
  domains: [private.example.test]
  ports: [8443]
policy:
  active_scanning: true
  subdomain_discovery: true
  max_rate: 5
  max_concurrency: 2
  max_hosts: 4
  allowed_ports: [443, 8443]
  allowed_methods: [HEAD, GET]
  allowed_categories: [http]
`
	if err := os.WriteFile(scopePath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	command := newScanCommandWithDependencies(scanDependencies{Adapters: func(string) (map[string]scanner.Adapter, error) {
		t.Fatal("dry run tried to load execution adapters")
		return nil, nil
	}})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetArgs([]string{"--profile", "blackbox-full", "--target", "https://example.test", "--modules", "http-analysis", "--ports", "443,8443", "--rate", "2", "--threads", "1", "--scope", scopePath, "--ack-authorized", "--dry-run"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var preview struct {
		scanner.Plan
		ScopePreview struct {
			DeclaredAuthorized bool     `json:"declared_authorized"`
			ExactDomains       []string `json:"exact_domains"`
			WildcardDomains    []string `json:"wildcard_domains"`
			IPs                []string `json:"ips"`
			CIDRs              []string `json:"cidrs"`
			ExpiresAt          string   `json:"expires_at"`
		} `json:"scope_preview"`
		RunBudget             time.Duration `json:"run_budget_ns"`
		AdaptiveWorkUnplanned bool          `json:"adaptive_work_unplanned"`
	}
	if err := json.Unmarshal(output.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	grants := preview.ScopePreview
	if !grants.DeclaredAuthorized || strings.Join(grants.ExactDomains, ",") != "example.test,other.example.test" || strings.Join(grants.WildcardDomains, ",") != "*.example.test" || strings.Join(grants.IPs, ",") != "127.0.0.1" || strings.Join(grants.CIDRs, ",") != "192.0.2.0/24" || grants.ExpiresAt != "2099-01-02T03:00:00Z" {
		t.Fatalf("unexpected authorization grants: %#v", grants)
	}
	if len(preview.Targets) != 1 || preview.Targets[0].Host != "example.test" || preview.RunBudget != 90*time.Minute || !preview.AdaptiveWorkUnplanned || !strings.HasPrefix(preview.ScopeReference, "sha256:") {
		t.Fatalf("unexpected preview selection, budget or reference: %#v", preview)
	}
	if preview.ScopeRestrictions == nil || !preview.ScopeRestrictions.SubdomainDiscovery || preview.ScopeRestrictions.MaxRate != 5 || preview.ScopeRestrictions.MaxConcurrency != 2 || strings.Join(preview.ScopeRestrictions.AllowedMethods, ",") != "HEAD,GET" || preview.MaxRate != 2 || preview.MaxConcurrency != 1 || strings.Join(preview.ScopeExclusions, ",") != "domain:private.example.test,port:8443" {
		t.Fatalf("scope restrictions and selected limits differ from the fixture: %#v", preview)
	}
	if len(preview.Tasks) != 2 || preview.Tasks[0].Port != 443 || preview.Tasks[0].Method != "HEAD" || preview.Tasks[0].InitialStatus != "" || preview.Tasks[1].Port != 8443 || preview.Tasks[1].InitialStatus != report.ExecutionDeniedScope {
		t.Fatalf("dry run changed selected tasks or lost the port denial: %#v", preview.Tasks)
	}
	if strings.Contains(output.String(), scopePath) {
		t.Fatal("dry run exposed the local scope path")
	}
}

func TestOrchestratedScanDryRunRecordsCurrentPOSTConsent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := filepath.Join(root, "post-scope.yaml")
	contents := `engagement:
  name: local API fixture
  authorized: true
targets:
  domains: [app.example.test]
policy:
  active_scanning: true
  allow_post: true
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
  allowed_ports: [443]
  allowed_methods: [HEAD, POST]
  allowed_categories: [http]
`
	if err := os.WriteFile(scopePath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	command := newScanCommandWithDependencies(scanDependencies{})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "web-application", "--target", "https://app.example.test", "--modules", "http-analysis", "--scope", scopePath, "--ack-authorized", "--allow-post", "--dry-run", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("dry-run with explicit POST confirmation: %v; output=%s", err, output.String())
	}
	var plan scanner.Plan
	if err := json.Unmarshal(output.Bytes(), &plan); err != nil {
		t.Fatalf("decode dry-run plan: %v; output=%s", err, output.String())
	}
	if !plan.PostConsentGranted || plan.ScopeRestrictions == nil || !plan.ScopeRestrictions.PostConsent || !plan.ScopeRestrictions.AllowPost {
		t.Fatalf("dry-run did not record per-run POST confirmation: %s", output.String())
	}
}

func TestScanDryRunCanSelectRouteDiscoveryWithoutNetworkOrStorage(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := filepath.Join(root, "route-discovery-scope.yaml")
	contents := `engagement:
  name: local route discovery fixture
  authorized: true
targets:
  domains: [app.example.test]
policy:
  passive: true
  active_scanning: true
  max_rate: 2
  max_concurrency: 1
  max_hosts: 1
  allowed_ports: [443]
  allowed_methods: [DNS_QUERY, TLS_HANDSHAKE, HEAD, NUCLEI_HTTP_SAFE, GET]
  allowed_categories: [dns, tls, http, vulnerability]
`
	if err := os.WriteFile(scopePath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	command := newScanCommandWithDependencies(scanDependencies{})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "rest-api", "--target", "https://app.example.test", "--modules", "web-route-discovery", "--ports", "443", "--scope", scopePath, "--ack-authorized", "--dry-run", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("route discovery dry-run: %v; output=%s", err, output.String())
	}
	var plan scanner.Plan
	if err := json.Unmarshal(output.Bytes(), &plan); err != nil {
		t.Fatalf("decode route discovery plan: %v; output=%s", err, output.String())
	}
	found := false
	for _, task := range plan.Tasks {
		if task.ModuleID == "web-route-discovery" {
			found = task.Method == "GET" && task.Category == "http" && task.Port == 443 && task.InitialStatus == ""
		}
	}
	if !found {
		t.Fatalf("dry-run did not produce an authorized route-discovery GET: %#v", plan.Tasks)
	}
	if _, err := os.Stat(filepath.Join(root, ".local", "share", "penta", "penta.db")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created scan storage, stat error=%v", err)
	}
}

func TestScanCLIPlansExplicitDKIMAndOptInAXFROptions(t *testing.T) {
	t.Run("DKIM selector", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("PENTA_ROOT", root)
		scopePath := writePlannerRoutingScope(t)
		command := newScanCommandWithDependencies(scanDependencies{})
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetArgs([]string{"--profile", "mail-security", "--target", "mail.example.test", "--modules", "email-dns-audit", "--dkim-selector", "selector2026", "--scope", scopePath, "--ack-authorized", "--dry-run", "--json"})
		if err := command.Execute(); err != nil {
			t.Fatalf("DKIM dry-run: %v; output=%s", err, output.String())
		}
		var plan scanner.Plan
		if err := json.Unmarshal(output.Bytes(), &plan); err != nil {
			t.Fatal(err)
		}
		if len(plan.Tasks) != 1 || plan.Tasks[0].ModuleID != "email-dns-audit" || len(plan.Tasks[0].DKIMSelectors) != 1 || plan.Tasks[0].DKIMSelectors[0] != "selector2026" {
			t.Fatalf("explicit DKIM selector was not saved on the task: %#v", plan.Tasks)
		}
	})

	t.Run("AXFR requires a selected module and separately scoped zone", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("PENTA_ROOT", root)
		scopePath := filepath.Join(t.TempDir(), "axfr-scope.yaml")
		scopeText := `engagement:
  name: AXFR planner test
  authorized: true
targets:
  domains: [example.test, ns.example.test]
  ips: [192.0.2.53]
policy:
  passive: true
  active_scanning: true
  max_rate: 1
  max_concurrency: 1
  max_hosts: 2
  allowed_ports: [53]
  allowed_methods: [DNS_AXFR]
  allowed_categories: [dns]
`
		if err := os.WriteFile(scopePath, []byte(scopeText), 0o600); err != nil {
			t.Fatal(err)
		}
		command := newScanCommandWithDependencies(scanDependencies{})
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetArgs([]string{"--profile", "dns-server", "--target", "ns.example.test", "--modules", "dns-zone-transfer", "--ports", "53", "--axfr-zone", "example.test", "--scope", scopePath, "--ack-authorized", "--dry-run", "--json"})
		if err := command.Execute(); err != nil {
			t.Fatalf("AXFR dry-run: %v; output=%s", err, output.String())
		}
		var plan scanner.Plan
		if err := json.Unmarshal(output.Bytes(), &plan); err != nil {
			t.Fatal(err)
		}
		if len(plan.Tasks) != 1 || plan.Tasks[0].ModuleID != "dns-zone-transfer" || plan.Tasks[0].AXFRZone != "example.test" || plan.Tasks[0].Port != 53 || plan.Tasks[0].InitialStatus != "" {
			t.Fatalf("explicit AXFR plan is not scoped and bounded: %#v", plan.Tasks)
		}
	})
}

func TestOrchestratedProfilesUseAdaptersByDefault(t *testing.T) {
	tests := []struct {
		profile string
		target  string
		modules []string
	}{
		{profile: "mail-security", target: "mail.example.test", modules: []string{"dns-inventory", "dnssec-audit", "email-dns-audit", "mail-starttls-audit"}},
		{profile: "passive-attack-surface", target: "mail.example.test", modules: []string{"dns-inventory", "passive-subdomain-discovery"}},
		{profile: "network-service-audit", target: "127.0.0.1", modules: []string{"network-service-audit"}},
		{profile: "mysql", target: "127.0.0.1:3306", modules: []string{"dns-inventory", "mysql-capability"}},
		{profile: "mongodb", target: "127.0.0.1:27017", modules: []string{"dns-inventory", "mongodb-capability"}},
		{profile: "search-api", target: "127.0.0.1:9200", modules: []string{"search-api-audit"}},
		{profile: "docker-api", target: "127.0.0.1:2375", modules: []string{"docker-api-audit"}},
		{profile: "kubernetes-api", target: "127.0.0.1:6443", modules: []string{"kubernetes-api-audit"}},
	}
	for _, test := range tests {
		t.Run(test.profile, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PENTA_ROOT", root)
			scopePath := writePlannerRoutingScope(t)
			calls := 0
			adapters := make(map[string]scanner.Adapter, len(test.modules))
			for _, moduleID := range test.modules {
				adapters[moduleID] = scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
					calls++
					return scanner.ModuleResult{Status: report.ExecutionCompleted}
				})
			}
			dependencies := scanDependencies{
				Adapters:  func(string) (map[string]scanner.Adapter, error) { return adapters, nil },
				OpenStore: storage.Open,
			}
			command := newScanCommandWithDependencies(dependencies)
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetErr(&output)
			command.SetArgs([]string{"--profile", test.profile, "--target", test.target, "--scope", scopePath, "--ack-authorized", "--json"})
			if err := command.Execute(); err != nil {
				cause := ""
				var failure *report.ExecutionFailure
				if errors.As(err, &failure) && failure.Cause != nil {
					cause = failure.Cause.Error()
				}
				t.Fatalf("profile should use orchestrator adapters by default: %v; cause=%q; output=%s", err, cause, output.String())
			}
			if calls == 0 {
				t.Fatal("profile completed without dispatching any registered adapter")
			}
		})
	}
}

func TestEveryImplementedProfileUsesOrchestratorByDefault(t *testing.T) {
	t.Setenv("PGUSER", "")
	t.Setenv("PGDATABASE", "")
	t.Setenv("PGPASSWORD", "")
	profileRegistry, err := profiles.LoadFS(builtinprofiles.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	moduleRegistry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	adapterIDs := make(map[string]scanner.Adapter)
	for _, module := range moduleRegistry.List() {
		adapterIDs[module.ID] = scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
			return scanner.ModuleResult{Status: report.ExecutionCompleted}
		})
	}
	for _, profile := range profileRegistry.List() {
		if profile.Status != profiles.StatusImplemented {
			continue
		}
		t.Run(profile.ID, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PENTA_ROOT", root)
			scopePath := writeCompletePlannerScope(t)
			var calls atomic.Int32
			adapters := make(map[string]scanner.Adapter, len(adapterIDs))
			for moduleID := range adapterIDs {
				adapters[moduleID] = scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
					calls.Add(1)
					return scanner.ModuleResult{Status: report.ExecutionCompleted}
				})
			}
			dependencies := scanDependencies{
				Adapters:  func(string) (map[string]scanner.Adapter, error) { return adapters, nil },
				OpenStore: storage.Open,
			}
			command := newScanCommandWithDependencies(dependencies)
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetErr(&output)
			args := []string{"-p", profile.ID, "-s", scopePath, "--ack-authorized", "--json"}
			if isLocalProfile(profile.ID) {
				args = append(args, "--local")
			} else {
				args = append(args, "-t", defaultProfileTestTarget(profile.ID))
			}
			command.SetArgs(args)
			if err := command.Execute(); err != nil {
				t.Fatalf("default profile scan: %v; output=%s", err, output.String())
			}
			if calls.Load() == 0 {
				t.Fatal("profile was handled outside the planner adapter path")
			}
			if _, err := os.Stat(filepath.Join(root, ".local", "share", "penta", "penta.db")); err != nil {
				t.Fatalf("default scan did not create the orchestrator database: %v", err)
			}
		})
	}
}

func TestCommandHelpAndFlagDescriptionsUseEnglish(t *testing.T) {
	root := NewRootCommand("test")
	var inspect func(*cobra.Command)
	inspect = func(command *cobra.Command) {
		t.Helper()
		for label, value := range map[string]string{"short": command.Short, "long": command.Long, "example": command.Example} {
			for _, character := range value {
				if unicode.Is(unicode.Cyrillic, character) {
					t.Errorf("command %q %s contains non-English help text %q", command.CommandPath(), label, value)
					break
				}
			}
		}
		command.Flags().VisitAll(func(flag *pflag.Flag) {
			for _, character := range flag.Usage {
				if unicode.Is(unicode.Cyrillic, character) {
					t.Errorf("command %q flag --%s contains non-English help text %q", command.CommandPath(), flag.Name, flag.Usage)
					break
				}
			}
		})
		for _, child := range command.Commands() {
			inspect(child)
		}
	}
	inspect(root)
}

func isLocalProfile(profileID string) bool {
	switch profileID {
	case "internal-network", "linux-vps", "vpn", "proxy-infrastructure":
		return true
	default:
		return false
	}
}

func defaultProfileTestTarget(profileID string) string {
	switch profileID {
	case "https-landing", "web-application", "rest-api":
		return "https://127.0.0.1:443"
	case "mail-security":
		return "mail.example.test:25"
	case "postgresql":
		return "127.0.0.1:5432"
	case "mysql":
		return "127.0.0.1:3306"
	case "mongodb":
		return "127.0.0.1:27017"
	case "search-api":
		return "http://127.0.0.1:9200"
	case "docker-api":
		return "http://127.0.0.1:2375"
	case "kubernetes-api":
		return "https://127.0.0.1:6443"
	case "proxy-vpn":
		return "http://127.0.0.1:80"
	case "dns-server", "passive-attack-surface":
		return "example.test"
	default:
		return "127.0.0.1"
	}
}

func writeCompletePlannerScope(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scope.yaml")
	contents := `engagement:
  name: planner default routing test
  authorized: true
targets:
  domains: [example.test, mail.example.test]
  ips: [127.0.0.1]
policy:
  passive: true
  active_scanning: true
  authenticated_audit: true
  max_rate: 1000
  max_concurrency: 64
  max_hosts: 32
  allowed_ports: [22, 25, 80, 110, 143, 443, 465, 2375, 3306, 5432, 587, 6443, 9200, 993, 995, 27017]
  allowed_methods: [DNS_QUERY, SUBDOMAIN_DISCOVERY, EMAIL_DNS, MAIL_STARTTLS_METADATA, TLS_HANDSHAKE, HEAD, NUCLEI_HTTP_SAFE, NETWORK_SERVICE_AUDIT, PG_SSL_REQUEST, PG_AUTH_READONLY, MYSQL_CAPABILITY, MONGODB_CAPABILITY, SEARCH_API_GET, DOCKER_API_GET, KUBERNETES_API_GET, LOCAL_READ]
  allowed_categories: [dns, email, http, tls, vulnerability, network, mysql, mongodb, postgresql, search, docker_api, kubernetes_api, local_inventory]
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMissingPlannerAdapterFailsBeforeOpeningOrCreatingScanDatabase(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writePassiveScope(t, []string{"127.0.0.1"})
	openCalls := 0
	command := newScanCommandWithDependencies(scanDependencies{
		Adapters:  func(string) (map[string]scanner.Adapter, error) { return map[string]scanner.Adapter{}, nil },
		OpenStore: func(string) (*storage.Store, error) { openCalls++; return nil, errors.New("unexpected store open") },
	})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "dns-server", "--target", "127.0.0.1", "--modules", "dns-inventory", "--preset", "passive", "--scope", scopePath, "--ack-authorized"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), "dns-inventory") {
		t.Fatalf("scan error = %v, want missing dns-inventory adapter; output=%s", err, output.String())
	}
	if openCalls != 0 {
		t.Fatalf("SQLite store opened %d times before adapter preflight", openCalls)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".local", "share", "penta", "penta.db")); !os.IsNotExist(statErr) {
		t.Fatalf("scan database exists after adapter preflight failure: stat error=%v", statErr)
	}
}

func TestOrchestratedLocalModeCreatesLocalTargetWithoutNetworkInput(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writeLocalPlannerScope(t, "127.0.0.1")
	var collected []scanner.Task
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{
				"linux-inventory": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
					collected = append(collected, task)
					return scanner.ModuleResult{Status: report.ExecutionCompleted}
				}),
			}, nil
		},
		OpenStore: storage.Open,
	}
	command := newScanCommandWithDependencies(dependencies)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "linux-vps", "--modules", "linux-inventory", "--local", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("orchestrated local scan: %v; output=%s", err, output.String())
	}
	if len(collected) != 1 || collected[0].Target.Kind != target.KindLocal || collected[0].Target.Host != "local" {
		t.Fatalf("adapter received local tasks %#v, want one local target", collected)
	}
	encoded, err := json.Marshal(collected[0])
	if err != nil {
		t.Fatalf("marshal adapter task: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatalf("unmarshal adapter task: %v", err)
	}
	if fields["profile_id"] != "linux-vps" {
		t.Fatalf("adapter task profile_id = %v, want linux-vps", fields["profile_id"])
	}
}

func TestLocalFlagRoutesDefaultProfileThroughPlanner(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writeLocalPlannerScope(t, "127.0.0.1")
	var collected []scanner.Task
	var collectedMu sync.Mutex
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			adapter := scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
				collectedMu.Lock()
				collected = append(collected, task)
				collectedMu.Unlock()
				return scanner.ModuleResult{Status: report.ExecutionCompleted}
			})
			return map[string]scanner.Adapter{"linux-inventory": adapter, "network-inventory": adapter, "container-inventory": adapter, "kubernetes-inventory": adapter}, nil
		},
		OpenStore: storage.Open,
	}
	command := newScanCommandWithDependencies(dependencies)
	command.SetArgs([]string{"--profile", "linux-vps", "--local", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("default local profile planner run: %v", err)
	}
	collectedMu.Lock()
	collectedTasks := append([]scanner.Task(nil), collected...)
	collectedMu.Unlock()
	if len(collectedTasks) != 4 {
		t.Fatalf("default local profile dispatched %d tasks, want Linux, network, container, and Kubernetes modules: %#v", len(collectedTasks), collectedTasks)
	}
	for _, task := range collectedTasks {
		if task.Target.Kind != target.KindLocal || task.Target.Host != "local" {
			t.Errorf("adapter received non-local target: %#v", task.Target)
		}
	}
}

func TestOrchestratedLocalModeRejectsRemoteTargetBeforeAdapter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writeLocalPlannerScope(t, "127.0.0.1")
	calls := 0
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"linux-inventory": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
				calls++
				return scanner.ModuleResult{Status: report.ExecutionCompleted}
			})}, nil
		},
		OpenStore: storage.Open,
	}
	command := newScanCommandWithDependencies(dependencies)
	command.SetArgs([]string{"--profile", "linux-vps", "--modules", "linux-inventory", "--local", "--target", "example.org", "--scope", scopePath, "--ack-authorized"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "--local") {
		t.Fatalf("local mode with a remote target error = %v, want an explicit local-target error", err)
	}
	if calls != 0 {
		t.Fatalf("adapter ran %d times for an invalid local target", calls)
	}
}

func TestOrchestratedLocalModeRejectsRemoteOnlyProfileBeforeAdapter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writeLocalPlannerScope(t, "127.0.0.1")
	calls := 0
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"email-dns-audit": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
				calls++
				return scanner.ModuleResult{Status: report.ExecutionCompleted}
			})}, nil
		},
		OpenStore: storage.Open,
	}
	command := newScanCommandWithDependencies(dependencies)
	command.SetArgs([]string{"--profile", "mail-security", "--modules", "email-dns-audit", "--local", "--scope", scopePath, "--ack-authorized"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "does not support --local") {
		t.Fatalf("local mode with a remote profile error = %v, want unsupported-profile error", err)
	}
	if calls != 0 {
		t.Fatalf("adapter ran %d times for an unsupported local profile", calls)
	}
}

func TestOrchestratedLocalTargetRequiresLocalFlag(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writeLocalPlannerScope(t, "127.0.0.1")
	calls := 0
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"linux-inventory": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
				calls++
				return scanner.ModuleResult{Status: report.ExecutionCompleted}
			})}, nil
		},
		OpenStore: storage.Open,
	}
	command := newScanCommandWithDependencies(dependencies)
	command.SetArgs([]string{"--profile", "linux-vps", "--modules", "linux-inventory", "--target", "local", "--scope", scopePath, "--ack-authorized"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "local planner targets require --local") {
		t.Fatalf("local target without local flag error = %v, want explicit-mode error", err)
	}
	if calls != 0 {
		t.Fatalf("adapter ran %d times without explicit local mode", calls)
	}
}

func TestOrchestratedLocalScopeDenialSkipsAdapter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writeLocalPlannerScope(t, "127.0.0.2")
	calls := 0
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"linux-inventory": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
				calls++
				return scanner.ModuleResult{Status: report.ExecutionCompleted}
			})}, nil
		},
		OpenStore: storage.Open,
	}
	command := newScanCommandWithDependencies(dependencies)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "linux-vps", "--modules", "linux-inventory", "--local", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("scope-denied local scan should report task status: %v; output=%s", err, output.String())
	}
	if calls != 0 || !strings.Contains(output.String(), string(report.ExecutionDeniedScope)) {
		t.Fatalf("local scope denial calls/output = %d/%s", calls, output.String())
	}
}

func TestScanDatabaseCannotEscapeWorkspaceThroughSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, ".local")); err != nil {
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM) {
			t.Skipf("symlinks are unsupported on this filesystem: %v", err)
		}
		t.Fatalf("create workspace symlink fixture: %v", err)
	}
	if _, err := openScanStore(scanDependencies{}, root); err == nil {
		t.Fatal("scan database accepted a workspace symlink to an outside directory")
	}
	if _, err := os.Stat(filepath.Join(outside, "share", "penta", "penta.db")); !os.IsNotExist(err) {
		t.Fatalf("database was created outside the workspace, stat error=%v", err)
	}
}

func TestOrchestratedScanTargetFileKeepsOutOfScopeTargetsDenied(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writePassiveScope(t, []string{"127.0.0.1"})
	targetFile := filepath.Join(t.TempDir(), "targets.txt")
	if err := os.WriteFile(targetFile, []byte("127.0.0.1\nexample.org\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := newScanCommandWithDependencies(scanDependencies{})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "dns-server", "--target-file", targetFile, "--modules", "dns-inventory", "--preset", "passive", "--scope", scopePath, "--ack-authorized", "--dry-run", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("dry-run scan: %v; output=%s", err, output.String())
	}
	if !strings.Contains(output.String(), "example.org") || !strings.Contains(output.String(), "denied_scope") {
		t.Fatalf("out-of-scope target should remain visible with a denial: %s", output.String())
	}
}

func TestOrchestratedScanPersistsAndResumeRetriesIncompleteTaskIdempotently(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writePassiveScope(t, []string{"127.0.0.1"})
	scopeContents, err := os.ReadFile(scopePath)
	if err != nil {
		t.Fatal(err)
	}
	engagementName := "PENTAGRA loopback test lab — аудит"
	scopeContents = []byte(strings.Replace(string(scopeContents), "orchestration integration", engagementName, 1))
	if err := os.WriteFile(scopePath, scopeContents, 0o600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	deps := scanDependencies{Adapters: func(string) (map[string]scanner.Adapter, error) {
		return map[string]scanner.Adapter{"dns-inventory": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
			if calls.Add(1) == 1 {
				return scanner.ModuleResult{Status: report.ExecutionPartial, Reason: "fixture preserves partial observations",
					Evidence: []report.Evidence{{ID: "ev-dns", Kind: "dns_answer", SourceTool: "dnsx", Content: "127.0.0.1"}},
					Assets:   []report.Asset{{ID: "asset-host", Type: "host", Name: "localhost", Address: "127.0.0.1", Source: "dns-inventory", Confidence: 1, EvidenceIDs: []string{"ev-dns"}}},
				}
			}
			return scanner.ModuleResult{Status: report.ExecutionCompleted}
		})}, nil
	}}
	command := newScanCommandWithDependencies(deps)
	var firstOutput bytes.Buffer
	command.SetOut(&firstOutput)
	command.SetErr(&firstOutput)
	command.SetArgs([]string{"--profile", "dns-server", "--target", "127.0.0.1", "--modules", "dns-inventory", "--preset", "passive", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("scan: %v; output=%s", err, firstOutput.String())
	}
	var initial report.Report
	if err := json.Unmarshal(firstOutput.Bytes(), &initial); err != nil {
		t.Fatalf("decode initial report: %v; output=%s", err, firstOutput.String())
	}
	if initial.ID == "" || len(initial.ModuleExecutions) != 1 || initial.ModuleExecutions[0].Status != report.ExecutionPartial || len(initial.Assets) != 1 || len(initial.Evidence) != 1 {
		t.Fatalf("initial scan should persist partial task state and observations: %#v", initial)
	}
	if initial.Scope.Engagement != engagementName {
		t.Fatalf("initial report engagement = %q, want scope engagement %q", initial.Scope.Engagement, engagementName)
	}
	if initial.ToolVersions["penta"] != "unknown" || initial.ToolVersions["module/dns-inventory"] != "0.1.0" || initial.Reproducibility.EngagementID == "" || initial.Reproducibility.AttemptNumber != 1 || !strings.HasPrefix(initial.Reproducibility.ScopeReference, "sha256:") || len(initial.Reproducibility.ConfigurationDigest) != 64 || initial.Reproducibility.ModuleVersions["dns-inventory"] != "0.1.0" {
		t.Fatalf("initial report omitted safe reproducibility metadata: versions=%#v metadata=%#v", initial.ToolVersions, initial.Reproducibility)
	}
	legacyStore, err := storage.Open(filepath.Join(root, ".local", "share", "penta", "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	savedScan, err := legacyStore.GetScan(context.Background(), initial.ID)
	if err != nil {
		t.Fatal(err)
	}
	var legacyPlan scanner.Plan
	if err := json.Unmarshal(savedScan.PlanJSON, &legacyPlan); err != nil {
		t.Fatal(err)
	}
	legacyPlan.EngagementName = ""
	legacyPlan.EngagementID = ""
	legacyPlan.ScopeReference = ""
	legacyPlan.ModuleVersions = nil
	for index := range legacyPlan.Tasks {
		legacyPlan.Tasks[index].ModuleVersion = ""
	}
	legacyPlanJSON, err := json.Marshal(legacyPlan)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacyStore.UpdateScanPlan(context.Background(), initial.ID, legacyPlanJSON); err != nil {
		t.Fatal(err)
	}
	if err := legacyStore.Close(); err != nil {
		t.Fatal(err)
	}
	resume := newResumeCommandWithDependencies(deps)
	var resumedOutput bytes.Buffer
	resume.SetOut(&resumedOutput)
	resume.SetErr(&resumedOutput)
	resume.SetArgs([]string{initial.ID, "--scope", scopePath, "--ack-authorized", "--json"})
	if err := resume.Execute(); err != nil {
		t.Fatalf("resume: %v; output=%s", err, resumedOutput.String())
	}
	var resumed report.Report
	if err := json.Unmarshal(resumedOutput.Bytes(), &resumed); err != nil {
		t.Fatalf("decode resumed report: %v; output=%s", err, resumedOutput.String())
	}
	if calls.Load() != 2 || len(resumed.Assets) != 1 || len(resumed.Evidence) != 1 || len(resumed.ModuleExecutions) != 1 || resumed.ModuleExecutions[0].Status != report.ExecutionCompleted {
		t.Fatalf("resume should retry only the incomplete task and persist one deduplicated report: calls=%d report=%#v", calls.Load(), resumed)
	}
	if resumed.Scope.Engagement != engagementName {
		t.Fatalf("resumed report engagement = %q, want persisted engagement %q", resumed.Scope.Engagement, engagementName)
	}
	if resumed.Reproducibility.EngagementID != initial.Reproducibility.EngagementID || resumed.Reproducibility.AttemptNumber != 2 || resumed.Reproducibility.ScopeReference != initial.Reproducibility.ScopeReference || resumed.Reproducibility.ConfigurationDigest != initial.Reproducibility.ConfigurationDigest || resumed.ToolVersions["module/dns-inventory"] != "0.1.0" {
		t.Fatalf("resume changed or lost reproducibility metadata: initial=%#v resumed=%#v", initial.Reproducibility, resumed.Reproducibility)
	}
	var markdown bytes.Buffer
	if err := report.WriteMarkdown(&markdown, resumed); err != nil {
		t.Fatalf("render resumed report: %v", err)
	}
	if !strings.Contains(markdown.String(), "Engagement: "+engagementName) {
		t.Fatalf("Markdown report did not preserve the engagement name: %s", markdown.String())
	}
	store, err := storage.Open(filepath.Join(root, ".local", "share", "penta", "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saved, err := store.GetScanReport(context.Background(), initial.ID)
	if err != nil || len(saved.Assets) != 1 || len(saved.Evidence) != 1 {
		t.Fatalf("saved report after resume = %#v, err=%v", saved, err)
	}
	if saved.Scope.Engagement != engagementName {
		t.Fatalf("persisted report engagement = %q, want %q", saved.Scope.Engagement, engagementName)
	}
	savedTasks, err := store.GetScanTasks(context.Background(), initial.ID)
	if err != nil || len(savedTasks) != 1 {
		t.Fatalf("saved resumed task history = %#v, %v", savedTasks, err)
	}
	var durableTaskResult scanner.TaskResult
	if err := json.Unmarshal(savedTasks[0].ResultJSON, &durableTaskResult); err != nil || len(durableTaskResult.Evidence) != 1 || len(durableTaskResult.Assets) != 1 {
		t.Fatalf("current checkpoint lost prior partial observations after retry: %#v, %v", durableTaskResult, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = storage.Open(filepath.Join(root, ".local", "share", "penta", "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := store.ListScanAttempts(context.Background(), initial.ID)
	if err != nil || len(attempts) != 2 || attempts[0].Status != "partial" || attempts[1].Status != "completed" {
		t.Fatalf("persisted resume attempt history = %#v, %v", attempts, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	resumeAgain := newResumeCommandWithDependencies(deps)
	var repeatedOutput bytes.Buffer
	resumeAgain.SetOut(&repeatedOutput)
	resumeAgain.SetErr(&repeatedOutput)
	resumeAgain.SetArgs([]string{initial.ID, "--scope", scopePath, "--ack-authorized", "--json"})
	if err := resumeAgain.Execute(); err != nil {
		t.Fatalf("repeat completed resume: %v; output=%s", err, repeatedOutput.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("completed task was rescheduled on a repeated resume: calls=%d", calls.Load())
	}
	store, err = storage.Open(filepath.Join(root, ".local", "share", "penta", "penta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	savedAfterRepeat, err := store.GetScanReport(context.Background(), initial.ID)
	if err != nil || savedAfterRepeat.Reproducibility.AttemptNumber != 3 {
		t.Fatalf("repeated completed resume did not persist attempt number: %#v, %v", savedAfterRepeat.Reproducibility, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	legacyDB, err := sql.Open("sqlite", filepath.Join(root, ".local", "share", "penta", "penta.db"))
	if err != nil {
		t.Fatalf("open synthetic schema fixture: %v", err)
	}
	legacyDB.SetMaxOpenConns(1)
	if _, err := legacyDB.ExecContext(context.Background(), `UPDATE scan_attempts SET schema_version='1' WHERE scan_id=? AND attempt_number=3`, initial.ID); err != nil {
		_ = legacyDB.Close()
		t.Fatalf("mark prior attempt with an incompatible report schema: %v", err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatalf("close synthetic schema fixture: %v", err)
	}
	resumeAfterSchemaChange := newResumeCommandWithDependencies(deps)
	var schemaChangeOutput bytes.Buffer
	resumeAfterSchemaChange.SetOut(&schemaChangeOutput)
	resumeAfterSchemaChange.SetErr(&schemaChangeOutput)
	resumeAfterSchemaChange.SetArgs([]string{initial.ID, "--scope", scopePath, "--ack-authorized", "--json"})
	if err := resumeAfterSchemaChange.Execute(); err != nil {
		t.Fatalf("resume after report-schema change: %v; output=%s", err, schemaChangeOutput.String())
	}
	var afterSchemaChange report.Report
	if err := json.Unmarshal(schemaChangeOutput.Bytes(), &afterSchemaChange); err != nil {
		t.Fatalf("decode report after schema change: %v; output=%s", err, schemaChangeOutput.String())
	}
	if calls.Load() != 3 || afterSchemaChange.Reproducibility.AttemptNumber != 4 {
		t.Fatalf("incompatible checkpoint was reused: calls=%d attempt=%d", calls.Load(), afterSchemaChange.Reproducibility.AttemptNumber)
	}
	if !strings.Contains(strings.Join(afterSchemaChange.Warnings, "\n"), "report schema changed") {
		t.Fatalf("schema incompatibility warning missing: %#v", afterSchemaChange.Warnings)
	}
}

func TestBuildScanReportDoesNotSubstituteProfileForMissingEngagement(t *testing.T) {
	result := buildScanReport("scan-with-legacy-metadata", "dns-server", scanner.Plan{}, nil)
	if result.Scope.Engagement != "" {
		t.Fatalf("report engagement = %q, want absent metadata instead of profile fallback", result.Scope.Engagement)
	}
}

func TestBuildScanReportKeepsEngagementSeparateFromProfiles(t *testing.T) {
	const engagement = "PENTAGRA loopback test lab — аудит"
	for _, profile := range []string{"dns-server", "web-application", "linux-vps"} {
		t.Run(profile, func(t *testing.T) {
			result := buildScanReport("scan-profile-fixture", profile, scanner.Plan{EngagementName: engagement}, nil)
			if result.Scope.Engagement != engagement {
				t.Fatalf("report engagement for profile %q = %q, want %q", profile, result.Scope.Engagement, engagement)
			}
		})
	}
}

func TestBuildScanReportPreservesExternalProcessMetadata(t *testing.T) {
	started := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	completed := started.Add(time.Second)
	process := report.ProcessExecution{ToolID: "nmap", ToolName: "Nmap", ToolVersion: "7.95", Status: report.ExecutionCompleted, ProcessStartedAt: &started, OutputAvailable: true, ParsingStatus: "valid"}
	plan := scanner.Plan{EngagementID: "eng-lab", ScopeReference: "sha256:" + strings.Repeat("b", 64), Tasks: []scanner.Task{{ID: "task-process", ModuleID: "network-service-audit"}, {ID: "task-unused", ModuleID: "http-analysis"}}}
	result := buildScanReport("scan-process-metadata", "linux-vps", plan, map[string]scanner.TaskResult{
		"task-process": {TaskID: "task-process", ModuleID: "network-service-audit", ModuleVersion: "0.1.0", Status: report.ExecutionCompleted, StartedAt: started, CompletedAt: completed, ParsingDuration: 125 * time.Microsecond, NormalizationDuration: 250 * time.Microsecond, ProcessExecutions: []report.ProcessExecution{process}},
		"task-unused":  {TaskID: "task-unused", ModuleID: "http-analysis", ModuleVersion: "0.1.0", Status: report.ExecutionSkippedMissingTool, Reason: "required tool is not installed", ProcessExecutions: []report.ProcessExecution{{ToolID: "httpx", ToolName: "httpx", ToolVersion: "unknown", VersionDetectionStatus: report.VersionDetectionUnknown, Availability: report.ToolAvailabilityUnavailable, UsageStatus: report.ToolUsageNotUsed, Status: report.ExecutionSkippedMissingTool, TerminationReason: "tool is not installed according to Tool Manager"}}},
	})
	if len(result.ModuleExecutions) != 2 || len(result.ModuleExecutions[0].Processes) != 1 || result.ModuleExecutions[0].Processes[0].ToolVersion != "7.95" {
		t.Fatalf("scan report lost process metadata: %#v", result.ModuleExecutions)
	}
	if result.ModuleExecutions[0].ParsingDurationNS != 125_000 || result.ModuleExecutions[0].NormalizationDurationNS != 250_000 {
		t.Fatalf("scan report lost parser/normalizer timing: %#v", result.ModuleExecutions[0])
	}
	if err := report.WriteJSON(&bytes.Buffer{}, result); err != nil {
		t.Fatalf("process metadata made report invalid: %v", err)
	}
	if result.ToolVersions["nmap"] != "7.95" || result.ToolVersions["httpx"] != "" || result.ToolVersions["penta"] != "unknown" || result.ToolVersions["module/network-service-audit"] != "0.1.0" {
		t.Fatalf("tool/version snapshot did not distinguish used tools and module metadata: %#v", result.ToolVersions)
	}
	if len(result.Tools) != 2 || result.Tools[0].ToolID != "httpx" || result.Tools[0].UsageStatus != report.ToolUsageNotUsed || result.Tools[1].ToolID != "nmap" || result.Tools[1].UsageStatus != report.ToolUsageUsed {
		t.Fatalf("tool inventory does not distinguish availability from actual use: %#v", result.Tools)
	}
	if result.Reproducibility.EngagementID != "eng-lab" || result.Reproducibility.ScopeReference != plan.ScopeReference || result.Reproducibility.ProfileReference != "linux-vps" || len(result.Reproducibility.ConfigurationDigest) != 64 || result.Reproducibility.ModuleVersions["network-service-audit"] != "0.1.0" || result.Reproducibility.ExecutionStartedAt == nil || result.Reproducibility.ExecutionCompletedAt == nil {
		t.Fatalf("report omitted reproducibility metadata: %#v", result.Reproducibility)
	}
	differentIDs := plan
	differentIDs.Tasks = append([]scanner.Task(nil), plan.Tasks...)
	for index := range differentIDs.Tasks {
		differentIDs.Tasks[index].ID = fmt.Sprintf("different-random-id-%d", index)
	}
	if scanConfigurationDigest(plan) != scanConfigurationDigest(differentIDs) {
		t.Fatal("configuration digest depends on random task IDs")
	}
	withWarning := plan
	withWarning.Warnings = []string{"informational checkpoint warning"}
	if scanConfigurationDigest(plan) != scanConfigurationDigest(withWarning) {
		t.Fatal("presentation warning changed the effective execution configuration digest")
	}
}

func TestBuildScanReportRestoresTaskCoverageForLegacyCheckpoints(t *testing.T) {
	plan := scanner.Plan{Tasks: []scanner.Task{
		{ID: "task-completed", ModuleID: "dns-inventory", Timeout: time.Second},
		{ID: "task-timed-out", ModuleID: "tls-audit", Timeout: time.Second},
	}}
	result := buildScanReport("scan-legacy-task-checkpoints", "web", plan, map[string]scanner.TaskResult{
		"task-completed": {TaskID: "task-completed", ModuleID: "dns-inventory", Status: report.ExecutionCompleted},
		"task-timed-out": {TaskID: "task-timed-out", ModuleID: "tls-audit", Status: report.ExecutionFailedTimeout, Reason: "task deadline expired"},
	})
	if result.ExecutionStatus != report.ExecutionPartial || result.Coverage == nil || result.Coverage.State != report.CoveragePartial || result.Coverage.RequiredChecks != 2 || result.Coverage.CompletedRequiredChecks != 1 || result.Coverage.TimedOutChecks != 1 {
		t.Fatalf("legacy checkpoints did not receive accurate coverage: %#v", result.Coverage)
	}
	if len(result.ModuleExecutions) != 2 || len(result.ModuleExecutions[0].Checks) != 1 || len(result.ModuleExecutions[1].Checks) != 1 || result.ModuleExecutions[1].Checks[0].Status != report.CheckTimedOut {
		t.Fatalf("legacy task outcomes were not represented as checks: %#v", result.ModuleExecutions)
	}
	if err := report.WriteJSON(&bytes.Buffer{}, result); err != nil {
		t.Fatalf("WriteJSON() rejected restored task coverage: %v", err)
	}
}

func TestReportIncludesOnlyActuallyUsedToolVersions(t *testing.T) {
	started := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	result := buildScanReport("scan-tool-version-fixture", "network-service-audit", scanner.Plan{}, map[string]scanner.TaskResult{
		"task-used": {TaskID: "task-used", ModuleID: "network-service-audit", ModuleVersion: "0.1.0", Status: report.ExecutionCompleted, ProcessExecutions: []report.ProcessExecution{{
			ToolID: "nmap", ToolName: "Nmap", ToolVersion: "7.95", VersionDetectionStatus: report.VersionDetectionDetected,
			Availability: report.ToolAvailabilityAvailable, UsageStatus: report.ToolUsageUsed, Status: report.ExecutionCompleted, ProcessStartedAt: &started,
		}}},
		"task-installed-unused": {TaskID: "task-installed-unused", ModuleID: "tls-audit", ModuleVersion: "0.1.0", Status: report.ExecutionCompleted, ToolSnapshots: []report.ToolSnapshot{{
			ToolID: "openssl", DisplayName: "OpenSSL", DetectedVersion: "3.0.1", VersionDetectionStatus: report.VersionDetectionDetected,
			Availability: report.ToolAvailabilityAvailable, UsageStatus: report.ToolUsageNotUsed,
		}}},
	}, "test-build-1.2.3")
	if result.ToolVersions["penta"] != "test-build-1.2.3" || result.ToolVersions["report_schema"] != report.ReportSchemaVersion || result.ToolVersions["configuration_schema"] != "unknown" || result.ToolVersions["normalization_schema"] != "unknown" {
		t.Fatalf("application and schema snapshot = %#v", result.ToolVersions)
	}
	if result.ToolVersions["nmap"] != "7.95" || result.ToolVersions["openssl"] != "" || result.ToolVersions["module/network-service-audit"] != "0.1.0" {
		t.Fatalf("used tool and module versions = %#v", result.ToolVersions)
	}
	if len(result.Tools) != 2 || result.Tools[0].ToolID != "nmap" || result.Tools[0].UsageStatus != report.ToolUsageUsed || result.Tools[1].ToolID != "openssl" || result.Tools[1].UsageStatus != report.ToolUsageNotUsed {
		t.Fatalf("tool inventory = %#v", result.Tools)
	}
	if err := report.WriteJSON(&bytes.Buffer{}, result); err != nil {
		t.Fatalf("WriteJSON() rejected tool/version snapshot: %v", err)
	}
}

func TestResumeRejectsCheckpointWithoutAttemptMetadata(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writePassiveScope(t, []string{"127.0.0.1"})
	deps := scanDependencies{Adapters: func(string) (map[string]scanner.Adapter, error) {
		return map[string]scanner.Adapter{"dns-inventory": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
			return scanner.ModuleResult{Status: report.ExecutionCompleted}
		})}, nil
	}}
	scan := newScanCommandWithDependencies(deps)
	var scanOutput bytes.Buffer
	scan.SetOut(&scanOutput)
	scan.SetErr(&scanOutput)
	scan.SetArgs([]string{"--profile", "dns-server", "--target", "127.0.0.1", "--modules", "dns-inventory", "--preset", "passive", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := scan.Execute(); err != nil {
		t.Fatalf("scan: %v; output=%s", err, scanOutput.String())
	}
	var initial report.Report
	if err := json.Unmarshal(scanOutput.Bytes(), &initial); err != nil || initial.ID == "" {
		t.Fatalf("decode initial report: id=%q error=%v output=%s", initial.ID, err, scanOutput.String())
	}
	databasePath := filepath.Join(root, ".local", "share", "penta", "penta.db")
	fixtureDB, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	if _, err := fixtureDB.ExecContext(context.Background(), `DELETE FROM scan_attempts WHERE scan_id=?`, initial.ID); err != nil {
		t.Fatalf("remove attempt metadata from synthetic corrupt checkpoint: %v", err)
	}
	var remainingAttempts int
	if err := fixtureDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM scan_attempts WHERE scan_id=?`, initial.ID).Scan(&remainingAttempts); err != nil || remainingAttempts != 0 {
		t.Fatalf("synthetic checkpoint still has %d attempt records: %v", remainingAttempts, err)
	}
	if err := fixtureDB.Close(); err != nil {
		t.Fatalf("close synthetic database fixture: %v", err)
	}
	resume := newResumeCommandWithDependencies(deps)
	var resumeOutput bytes.Buffer
	resume.SetOut(&resumeOutput)
	resume.SetErr(&resumeOutput)
	resume.SetArgs([]string{initial.ID, "--scope", scopePath, "--ack-authorized", "--json"})
	var executeErr error
	var panicValue any
	func() {
		defer func() { panicValue = recover() }()
		executeErr = resume.Execute()
	}()
	if panicValue != nil {
		t.Fatalf("resume panicked on checkpoint without attempt metadata: %v", panicValue)
	}
	if executeErr == nil || !strings.Contains(executeErr.Error(), "attempt metadata") {
		t.Fatalf("resume error = %v, want a controlled missing-attempt-metadata error; output=%s", executeErr, resumeOutput.String())
	}
}

func TestResumeReauthorizesAgainstCurrentScopeBeforeRetry(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	savedScopePath := writePassiveScope(t, []string{"127.0.0.1"})
	currentScopePath := writePassiveScope(t, []string{"127.0.0.2"})
	var calls atomic.Int32
	deps := scanDependencies{Adapters: func(string) (map[string]scanner.Adapter, error) {
		return map[string]scanner.Adapter{"dns-inventory": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
			calls.Add(1)
			return scanner.ModuleResult{Status: report.ExecutionCompleted,
				Evidence: []report.Evidence{{ID: "evidence-prior-scope", Kind: "fixture", Summary: "prior authorized observation"}},
				Assets:   []report.Asset{{ID: "asset-prior-scope", Type: "host", Name: "previously authorized host", EvidenceIDs: []string{"evidence-prior-scope"}}},
			}
		})}, nil
	}}
	scanCommand := newScanCommandWithDependencies(deps)
	var scanOutput bytes.Buffer
	scanCommand.SetOut(&scanOutput)
	scanCommand.SetErr(&scanOutput)
	scanCommand.SetArgs([]string{"--profile", "dns-server", "--target", "127.0.0.1", "--modules", "dns-inventory", "--preset", "passive", "--scope", savedScopePath, "--ack-authorized", "--json"})
	if err := scanCommand.Execute(); err != nil {
		t.Fatalf("initial scan: %v; output=%s", err, scanOutput.String())
	}
	var initial report.Report
	if err := json.Unmarshal(scanOutput.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if len(initial.Assets) != 1 || len(initial.Evidence) != 1 {
		t.Fatalf("initial authorized result fixture was not persisted: assets=%#v evidence=%#v", initial.Assets, initial.Evidence)
	}
	resume := newResumeCommandWithDependencies(deps)
	var resumeOutput bytes.Buffer
	resume.SetOut(&resumeOutput)
	resume.SetErr(&resumeOutput)
	resume.SetArgs([]string{initial.ID, "--scope", currentScopePath, "--ack-authorized", "--json"})
	if err := resume.Execute(); err != nil {
		t.Fatalf("resume with changed scope: %v; output=%s", err, resumeOutput.String())
	}
	var resumed report.Report
	if err := json.Unmarshal(resumeOutput.Bytes(), &resumed); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || len(resumed.ModuleExecutions) != 1 || resumed.ModuleExecutions[0].Status != report.ExecutionDeniedScope || len(resumed.Assets) != 0 || len(resumed.Evidence) != 0 {
		t.Fatalf("resume must deny the removed target and exclude prior-scope observations from the current report: calls=%d executions=%#v assets=%#v evidence=%#v", calls.Load(), resumed.ModuleExecutions, resumed.Assets, resumed.Evidence)
	}
	if resumed.Scope.Grants == nil || resumed.Scope.ResumeScope == nil || resumed.Scope.ResumeScope.Grants == nil || strings.Join(resumed.Scope.Grants.IPs, ",") != "127.0.0.1" || strings.Join(resumed.Scope.ResumeScope.Grants.IPs, ",") != "127.0.0.2" {
		t.Fatalf("report omitted the distinct original and resumed grants: %#v", resumed.Scope)
	}
	archive, err := readReportFromArchive(context.Background(), initial.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if archive.Scope.Grants == nil || archive.Scope.ResumeScope != nil || strings.Join(archive.Scope.Grants.IPs, ",") != "127.0.0.1" {
		t.Fatalf("resuming changed the original authorization in the archived report: %#v", archive.Scope)
	}
}

func TestResumeDoesNotRetainRemovedImplicitPortAuthorization(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	writeNetworkScope := func(name string, port int) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		contents := fmt.Sprintf("engagement:\n  name: resume port scope test\n  authorized: true\ntargets:\n  ips: [127.0.0.1]\npolicy:\n  active_scanning: true\n  max_rate: 1\n  max_concurrency: 1\n  max_hosts: 1\n  allowed_ports: [%d]\n  allowed_methods: [NETWORK_SERVICE_AUDIT]\n  allowed_categories: [network]\n", port)
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	savedScopePath := writeNetworkScope("saved.yaml", 8080)
	currentScopePath := writeNetworkScope("current.yaml", 80)
	var calls atomic.Int32
	var retriedPort atomic.Int32
	deps := scanDependencies{
		OpenStore: storage.Open,
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"network-service-audit": scannerAdapterFunc(func(_ context.Context, task scanner.Task) scanner.ModuleResult {
				if calls.Add(1) == 1 {
					return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "leave task pending for resume"}
				}
				retriedPort.Store(int32(task.Port))
				return scanner.ModuleResult{Status: report.ExecutionCompleted}
			})}, nil
		},
	}
	scanCommand := newScanCommandWithDependencies(deps)
	var scanOutput bytes.Buffer
	scanCommand.SetOut(&scanOutput)
	scanCommand.SetErr(&scanOutput)
	scanCommand.SetArgs([]string{"--profile", "network-service-audit", "--target", "127.0.0.1", "--modules", "network-service-audit", "--scope", savedScopePath, "--ack-authorized", "--json"})
	if err := scanCommand.Execute(); err != nil {
		t.Fatalf("initial scan: %v; output=%s", err, scanOutput.String())
	}
	var initial report.Report
	if err := json.Unmarshal(scanOutput.Bytes(), &initial); err != nil {
		t.Fatalf("decode initial report: %v; output=%s", err, scanOutput.String())
	}
	resume := newResumeCommandWithDependencies(deps)
	var resumeOutput bytes.Buffer
	resume.SetOut(&resumeOutput)
	resume.SetErr(&resumeOutput)
	resume.SetArgs([]string{initial.ID, "--scope", currentScopePath, "--ack-authorized", "--json"})
	if err := resume.Execute(); err != nil {
		t.Fatalf("resume with removed port grant: %v; output=%s", err, resumeOutput.String())
	}
	if got := retriedPort.Load(); got != 0 {
		t.Fatalf("resume probed port %d that is absent from the current scope", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("adapter calls = %d, want only the initial pending task; current scope must deny the retry", got)
	}
	var resumed report.Report
	if err := json.Unmarshal(resumeOutput.Bytes(), &resumed); err != nil {
		t.Fatalf("decode resumed report: %v; output=%s", err, resumeOutput.String())
	}
	if len(resumed.ModuleExecutions) != 1 || resumed.ModuleExecutions[0].Status != report.ExecutionDeniedScope {
		t.Fatalf("resumed execution = %#v, want a scope denial", resumed.ModuleExecutions)
	}
}

func TestResumeRenewsTaskDeniedOnlyByExpiredSavedScope(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	writeScope := func(name, expiry string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		contents := fmt.Sprintf("engagement:\n  name: resume renewal test\n  authorized: true\n  expires_at: %s\ntargets:\n  ips: [127.0.0.1]\npolicy:\n  active_scanning: true\n  max_rate: 1\n  max_concurrency: 1\n  max_hosts: 1\n  allowed_ports: [8080]\n  allowed_methods: [NETWORK_SERVICE_AUDIT]\n  allowed_categories: [network]\n", expiry)
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	savedScopePath := writeScope("saved.yaml", "2030-01-01T00:00:00Z")
	currentScopePath := writeScope("current.yaml", "2031-01-01T00:00:00Z")
	var calls atomic.Int32
	deps := scanDependencies{
		OpenStore: storage.Open,
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"network-service-audit": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
				if calls.Add(1) == 1 {
					return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "leave task pending for resume"}
				}
				return scanner.ModuleResult{Status: report.ExecutionCompleted}
			})}, nil
		},
	}
	scanCommand := newScanCommandWithDependencies(deps)
	var scanOutput bytes.Buffer
	scanCommand.SetOut(&scanOutput)
	scanCommand.SetErr(&scanOutput)
	scanCommand.SetArgs([]string{"--profile", "network-service-audit", "--target", "127.0.0.1", "--modules", "network-service-audit", "--scope", savedScopePath, "--ack-authorized", "--json"})
	if err := scanCommand.Execute(); err != nil {
		t.Fatalf("initial scan: %v; output=%s", err, scanOutput.String())
	}
	var initial report.Report
	if err := json.Unmarshal(scanOutput.Bytes(), &initial); err != nil {
		t.Fatalf("decode initial report: %v; output=%s", err, scanOutput.String())
	}
	storePath := filepath.Join(root, ".local", "share", "penta", "penta.db")
	db, err := sql.Open("sqlite", storePath)
	if err != nil {
		t.Fatalf("open scan database: %v", err)
	}
	defer db.Close()
	savedScopeYAML, err := os.ReadFile(savedScopePath)
	if err != nil {
		t.Fatalf("read saved scope fixture: %v", err)
	}
	expiredScope := strings.ReplaceAll(string(savedScopeYAML), "2030-01-01T00:00:00Z", "2020-01-01T00:00:00Z")
	if _, err := db.Exec(`UPDATE scopes SET scope_yaml=? WHERE id=(SELECT scope_id FROM scans WHERE id=?)`, expiredScope, initial.ID); err != nil {
		t.Fatalf("expire the persisted scope fixture: %v", err)
	}

	resume := newResumeCommandWithDependencies(deps)
	var resumeOutput bytes.Buffer
	resume.SetOut(&resumeOutput)
	resume.SetErr(&resumeOutput)
	resume.SetArgs([]string{initial.ID, "--scope", currentScopePath, "--ack-authorized", "--json"})
	if err := resume.Execute(); err != nil {
		t.Fatalf("resume with renewed current scope: %v; output=%s", err, resumeOutput.String())
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("adapter calls = %d, want the expired saved task to run under the renewed scope", got)
	}
	var resumed report.Report
	if err := json.Unmarshal(resumeOutput.Bytes(), &resumed); err != nil {
		t.Fatalf("decode resumed report: %v; output=%s", err, resumeOutput.String())
	}
	if len(resumed.ModuleExecutions) != 1 || resumed.ModuleExecutions[0].Status != report.ExecutionCompleted {
		t.Fatalf("resumed execution = %#v, want completed after current scope renewal", resumed.ModuleExecutions)
	}
	_, currentScopeYAML, err := readScopeDocument(currentScopePath)
	if err != nil {
		t.Fatalf("read current scope fixture: %v", err)
	}
	if resumed.Reproducibility.AttemptNumber != 2 || resumed.Reproducibility.ScopeReference != scopeReference(currentScopeYAML) {
		t.Fatalf("resume attempt did not snapshot the current scope: %#v", resumed.Reproducibility)
	}
}

func TestResumeAcceptsLegacySavedTaskIDAndTargetLabel(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writeProfileScope(t, 8443, "http", "HEAD")
	var calls atomic.Int32
	deps := scanDependencies{
		OpenStore: storage.Open,
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"http-analysis": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
				if calls.Add(1) == 1 {
					return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "leave legacy task pending"}
				}
				return scanner.ModuleResult{Status: report.ExecutionCompleted}
			})}, nil
		},
	}
	scanCommand := newScanCommandWithDependencies(deps)
	var scanOutput bytes.Buffer
	scanCommand.SetOut(&scanOutput)
	scanCommand.SetErr(&scanOutput)
	scanCommand.SetArgs([]string{"--profile", "web-application", "--target", "https://127.0.0.1:8443", "--modules", "http-analysis", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := scanCommand.Execute(); err != nil {
		t.Fatalf("initial scan: %v; output=%s", err, scanOutput.String())
	}
	var initial report.Report
	if err := json.Unmarshal(scanOutput.Bytes(), &initial); err != nil {
		t.Fatalf("decode initial report: %v; output=%s", err, scanOutput.String())
	}
	databasePath := filepath.Join(root, ".local", "share", "penta", "penta.db")
	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatalf("open scan database: %v", err)
	}
	defer db.Close()
	var planJSON string
	if err := db.QueryRow(`SELECT plan_json FROM scans WHERE id=?`, initial.ID).Scan(&planJSON); err != nil {
		t.Fatalf("read saved plan: %v", err)
	}
	var plan scanner.Plan
	if err := json.Unmarshal([]byte(planJSON), &plan); err != nil || len(plan.Tasks) != 1 {
		t.Fatalf("decode saved plan: tasks=%d err=%v", len(plan.Tasks), err)
	}
	task := plan.Tasks[0]
	legacyKey := fmt.Sprintf("%s|%s|%s|%s|%d", task.ModuleID, task.Target.Kind, task.Target.Host, task.Target.Scheme, task.Port)
	legacyDigest := sha256.Sum256([]byte(legacyKey))
	legacyID := initial.ID + "-" + task.ModuleID + "-" + hex.EncodeToString(legacyDigest[:6])
	plan.Tasks[0].ID = legacyID
	legacyPlanJSON, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("encode legacy plan: %v", err)
	}
	legacyTargets, _ := json.Marshal([]string{"127.0.0.1:8443"})
	if _, err := db.Exec(`UPDATE scans SET plan_json=?, targets_json=? WHERE id=?`, legacyPlanJSON, string(legacyTargets), initial.ID); err != nil {
		t.Fatalf("write legacy scan metadata: %v", err)
	}
	var resultJSON string
	if err := db.QueryRow(`SELECT result FROM tasks WHERE scan_id=?`, initial.ID).Scan(&resultJSON); err != nil {
		t.Fatalf("read saved task result: %v", err)
	}
	var payload struct {
		Target string          `json:"target"`
		Port   int             `json:"port"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(resultJSON), &payload); err != nil {
		t.Fatalf("decode task result: %v", err)
	}
	var taskResult scanner.TaskResult
	if err := json.Unmarshal(payload.Result, &taskResult); err != nil {
		t.Fatalf("decode task checkpoint: %v", err)
	}
	taskResult.TaskID = legacyID
	payload.Result, err = json.Marshal(taskResult)
	if err != nil {
		t.Fatalf("encode legacy task checkpoint: %v", err)
	}
	legacyResultJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("encode legacy task result: %v", err)
	}
	if _, err := db.Exec(`UPDATE tasks SET id=?, result=? WHERE scan_id=?`, legacyID, string(legacyResultJSON), initial.ID); err != nil {
		t.Fatalf("write legacy task checkpoint: %v", err)
	}
	if _, err := db.Exec(`UPDATE scan_reports SET report_json=? WHERE scan_id=?`, strings.ReplaceAll(string(scanOutput.Bytes()), "https://127.0.0.1:8443", "127.0.0.1:8443"), initial.ID); err != nil {
		t.Fatalf("write legacy report target label: %v", err)
	}

	resume := newResumeCommandWithDependencies(deps)
	var resumeOutput bytes.Buffer
	resume.SetOut(&resumeOutput)
	resume.SetErr(&resumeOutput)
	resume.SetArgs([]string{initial.ID, "--scope", scopePath, "--ack-authorized", "--json"})
	if err := resume.Execute(); err != nil {
		t.Fatalf("resume legacy scan: %v; output=%s", err, resumeOutput.String())
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("adapter calls = %d, want the legacy pending checkpoint to resume", got)
	}
}

func TestOrchestratedScanPersistsCancellation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writePassiveScope(t, []string{"127.0.0.1"})
	started := make(chan struct{})
	deps := scanDependencies{Adapters: func(string) (map[string]scanner.Adapter, error) {
		return map[string]scanner.Adapter{"dns-inventory": scannerAdapterFunc(func(ctx context.Context, _ scanner.Task) scanner.ModuleResult {
			close(started)
			<-ctx.Done()
			return scanner.ModuleResult{Status: report.ExecutionCompleted}
		})}, nil
	}}
	command := newScanCommandWithDependencies(deps)
	ctx, cancel := context.WithCancel(context.Background())
	command.SetContext(ctx)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "dns-server", "--target", "127.0.0.1", "--modules", "dns-inventory", "--preset", "passive", "--scope", scopePath, "--ack-authorized", "--json"})
	done := make(chan error, 1)
	go func() { done <- command.Execute() }()
	<-started
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("cancelled scan should persist partial state: %v; output=%s", err, output.String())
	}
	var saved report.Report
	if err := json.Unmarshal(output.Bytes(), &saved); err != nil {
		t.Fatalf("decode cancellation report: %v; output=%s", err, output.String())
	}
	if len(saved.ModuleExecutions) != 1 || saved.ModuleExecutions[0].Status != report.ExecutionCancelled || !strings.Contains(saved.ModuleExecutions[0].Reason, "cancelled") {
		t.Fatalf("cancelled task must retain its cancellation status and reason: %#v", saved.ModuleExecutions)
	}
	if saved.ExecutionStatus != report.ExecutionCancelled || saved.Coverage == nil || saved.Coverage.State != report.CoverageNone || saved.Coverage.CancelledChecks != 1 || len(saved.ModuleExecutions[0].Checks) != 1 || saved.ModuleExecutions[0].Checks[0].Status != report.CheckCancelled {
		t.Fatalf("cancelled task coverage was not recorded: %#v", saved)
	}
	storePath := filepath.Join(root, ".local", "share", "penta", "penta.db")
	store, err := storage.Open(storePath)
	if err != nil {
		t.Fatalf("open cancelled scan database: %v", err)
	}
	persisted, err := store.GetScanReport(context.Background(), saved.ID)
	_ = store.Close()
	if err != nil || persisted.Coverage == nil || persisted.Coverage.State != report.CoverageNone || len(persisted.ModuleExecutions) != 1 || len(persisted.ModuleExecutions[0].Checks) != 1 || persisted.ModuleExecutions[0].Checks[0].Status != report.CheckCancelled {
		t.Fatalf("cancelled report was not durably finalized: coverage=%#v modules=%#v error=%v", persisted.Coverage, persisted.ModuleExecutions, err)
	}
}

func TestOrchestratedScanPersistsToolSkipReason(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writePassiveScope(t, []string{"127.0.0.1"})
	deps := scanDependencies{Adapters: func(string) (map[string]scanner.Adapter, error) {
		return map[string]scanner.Adapter{"dns-inventory": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
			return scanner.ModuleResult{Status: report.ExecutionSkippedMissingTool, Reason: "dnsx is not installed"}
		})}, nil
	}}
	command := newScanCommandWithDependencies(deps)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "dns-server", "--target", "127.0.0.1", "--modules", "dns-inventory", "--preset", "passive", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("scan with missing tool: %v; output=%s", err, output.String())
	}
	var saved report.Report
	if err := json.Unmarshal(output.Bytes(), &saved); err != nil {
		t.Fatalf("decode missing-tool report: %v; output=%s", err, output.String())
	}
	if len(saved.ModuleExecutions) != 1 || saved.ModuleExecutions[0].Status != report.ExecutionSkippedMissingTool || !strings.Contains(saved.ModuleExecutions[0].Reason, "not installed") {
		t.Fatalf("missing-tool result should retain explicit status and reason: %#v", saved.ModuleExecutions)
	}
}

type scannerAdapterFunc func(context.Context, scanner.Task) scanner.ModuleResult

func (fn scannerAdapterFunc) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	return fn(ctx, task)
}

func writePassiveScope(t *testing.T, ips []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scope.yaml")
	var targets strings.Builder
	for _, ip := range ips {
		fmt.Fprintf(&targets, "    - %s\n", ip)
	}
	contents := fmt.Sprintf("engagement:\n  name: orchestration integration\n  authorized: true\ntargets:\n  ips:\n%spolicy:\n  passive: true\n  max_rate: 2\n  max_concurrency: 2\n  max_hosts: 4\n", targets.String())
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestScanRunsBoundedWebProfileOnLoopback(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodHead {
			t.Errorf("profile request method = %q, want HEAD", r.Method)
		}
		w.Header().Set("Server", "loopback-profile-test")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	port := testServerPort(t, server.URL)
	scopePath := writeProfileScope(t, port, "http", "HEAD")
	command := newScanCommandWithRunner(audit.NewRunner())
	var outputBuffer bytes.Buffer
	command.SetOut(&outputBuffer)
	command.SetErr(&outputBuffer)
	command.SetArgs([]string{"-p", "web-application", "-t", server.URL, "--scope", scopePath, "--ack-authorized", "--json"})
	err := command.Execute()
	output := outputBuffer.String()
	if err != nil {
		t.Fatalf("loopback scan: %v; output=%s", err, output)
	}
	if requests.Load() != 1 {
		t.Fatalf("HTTP request count = %d, want exactly one HEAD", requests.Load())
	}
	var decoded struct {
		Evidence    []json.RawMessage `json:"evidence"`
		Findings    []json.RawMessage `json:"findings"`
		Methodology []string          `json:"methodology"`
	}
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatalf("decode scan report: %v: %s", err, output)
	}
	if len(decoded.Evidence) == 0 || len(decoded.Findings) != 0 || !strings.Contains(strings.Join(decoded.Methodology, " "), "HTTP HEAD") {
		t.Fatalf("scan report should contain evidence and no invented findings: %#v", decoded)
	}
}

func TestScanRunsProxyVPNPanelDetectionOnLoopback(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodHead {
			t.Errorf("profile request method = %q, want HEAD", r.Method)
		}
		w.Header().Set("X-Powered-By", "Remnawave")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	port := testServerPort(t, server.URL)
	scopePath := writeProfileScope(t, port, "http", "HEAD")
	command := newScanCommandWithRunner(audit.NewRunner())
	var outputBuffer bytes.Buffer
	command.SetOut(&outputBuffer)
	command.SetErr(&outputBuffer)
	command.SetArgs([]string{"-p", "proxy-vpn", "-t", server.URL, "--scope", scopePath, "--ack-authorized", "--json"})
	err := command.Execute()
	output := outputBuffer.String()
	if err != nil {
		t.Fatalf("loopback Proxy/VPN scan: %v; output=%s", err, output)
	}
	if requests.Load() != 1 {
		t.Fatalf("HTTP request count = %d, want exactly one HEAD", requests.Load())
	}
	var decoded struct {
		Title    string `json:"title"`
		Evidence []struct {
			Kind    string `json:"kind"`
			Content string `json:"content"`
		} `json:"evidence"`
		Findings []json.RawMessage `json:"findings"`
	}
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatalf("decode Proxy/VPN report: %v: %s", err, output)
	}
	if decoded.Title != "Proxy & VPN Intelligence Report" || len(decoded.Findings) != 0 {
		t.Fatalf("unexpected Proxy/VPN report title/findings: %q, %s", decoded.Title, output)
	}
	var candidateFound bool
	for _, evidence := range decoded.Evidence {
		if evidence.Kind != "proxyvpn_panel_candidates" {
			continue
		}
		candidateFound = strings.Contains(evidence.Content, `"product_id":"remnawave"`) && strings.Contains(evidence.Content, `"confidence_class":"self-reported"`) && strings.Contains(evidence.Content, `"verification_status":"unverified"`)
	}
	if !candidateFound {
		t.Fatalf("loopback response header was not mapped to a low-confidence panel candidate: %s", output)
	}
}

func TestScanRunsPostgresSSLRequestOnLoopback(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer connection.Close()
		request := make([]byte, 8)
		if _, readErr := io.ReadFull(connection, request); readErr != nil {
			serverErr <- readErr
			return
		}
		if !bytes.Equal(request, []byte{0, 0, 0, 8, 4, 210, 22, 47}) {
			serverErr <- fmt.Errorf("unexpected PostgreSQL startup data: %v", request)
			return
		}
		_, writeErr := connection.Write([]byte{'S'})
		serverErr <- writeErr
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	scopePath := writeProfileScope(t, port, "postgresql", "PG_SSL_REQUEST")
	output, err := runCommand(t, "scan", "-p", "postgresql", "-t", fmt.Sprintf("127.0.0.1:%d", port), "--scope", scopePath, "--ack-authorized", "--json")
	if err != nil {
		var failure *report.ExecutionFailure
		if errors.As(err, &failure) && failure.Cause != nil {
			t.Fatalf("loopback PostgreSQL scan: %v; persistence cause (%T): %v; output=%s", err, failure.Cause, failure.Cause, output)
		}
		t.Fatalf("loopback PostgreSQL scan: %v; output=%s", err, output)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, `tls_capability`) || !strings.Contains(output, `supported`) || strings.Contains(output, `"findings"`) {
		t.Fatalf("PostgreSQL report does not show observed capability evidence: %s", output)
	}
}

func TestScanPostgresStartupUsesExplicitIdentityAndNeverSendsPassword(t *testing.T) {
	t.Setenv("PGUSER", "")
	t.Setenv("PGDATABASE", "")
	t.Setenv("PGPASSWORD", "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		acceptSSLRequest := func() (net.Conn, error) {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return nil, acceptErr
			}
			sslRequest := make([]byte, 8)
			if _, readErr := io.ReadFull(connection, sslRequest); readErr != nil {
				connection.Close()
				return nil, readErr
			}
			if !bytes.Equal(sslRequest, []byte{0, 0, 0, 8, 4, 210, 22, 47}) {
				connection.Close()
				return nil, fmt.Errorf("unexpected SSL request: %v", sslRequest)
			}
			if _, writeErr := connection.Write([]byte{'N'}); writeErr != nil {
				connection.Close()
				return nil, writeErr
			}
			return connection, nil
		}
		firstConnection, firstErr := acceptSSLRequest()
		if firstErr != nil {
			serverErr <- firstErr
			return
		}
		_ = firstConnection.Close()
		connection, err := acceptSSLRequest()
		if err != nil {
			serverErr <- err
			return
		}
		defer connection.Close()
		var header [4]byte
		if _, readErr := io.ReadFull(connection, header[:]); readErr != nil {
			serverErr <- readErr
			return
		}
		length := binary.BigEndian.Uint32(header[:])
		if length < 8 || length > 512 {
			serverErr <- fmt.Errorf("invalid startup packet size %d", length)
			return
		}
		startup := make([]byte, length-4)
		if _, readErr := io.ReadFull(connection, startup); readErr != nil {
			serverErr <- readErr
			return
		}
		for _, expected := range []string{"user\x00audit_reader\x00", "database\x00inventory\x00"} {
			if !bytes.Contains(startup, []byte(expected)) {
				serverErr <- fmt.Errorf("startup packet missing %q: %q", expected, startup)
				return
			}
		}
		if bytes.Contains(bytes.ToLower(startup), []byte("password")) {
			serverErr <- fmt.Errorf("startup packet contains password field: %q", startup)
			return
		}
		payload := append([]byte("S"), []byte("FATAL\x00")...)
		payload = append(payload, []byte("C28000\x00")...)
		payload = append(payload, []byte("Mno pg_hba.conf entry for host 127.0.0.1 user audit_reader database inventory\x00")...)
		payload = append(payload, 0)
		frame := make([]byte, 5+len(payload))
		frame[0] = 'E'
		binary.BigEndian.PutUint32(frame[1:5], uint32(4+len(payload)))
		copy(frame[5:], payload)
		_, writeErr := connection.Write(frame)
		serverErr <- writeErr
	}()

	port := listener.Addr().(*net.TCPAddr).Port
	scopePath := writePostgresScope(t, port, []string{"PG_SSL_REQUEST", "PG_STARTUP_PROBE"}, false)
	command := newScanCommandWithRunner(audit.Runner{Postgres: audit.PostgresProbe{Pacer: auditNoWaitPacer{}}})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"-p", "postgresql", "-t", fmt.Sprintf("127.0.0.1:%d", port), "-s", scopePath, "--ack-authorized", "--pg-user", "audit_reader", "--pg-database", "inventory", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("PostgreSQL startup scan: %v; output=%s", err, output.String())
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"hunter2", "audit_reader\"", "inventory\"", "203.0.113.4"} {
		if strings.Contains(output.String(), forbidden) {
			t.Fatalf("report exposed secret or raw FATAL data %q: %s", forbidden, output.String())
		}
	}
	if !strings.Contains(output.String(), "no pg_hba.conf entry for the requested connection") {
		t.Fatalf("report omitted sanitized startup evidence: %s", output.String())
	}
}

type auditNoWaitPacer struct{}

func (auditNoWaitPacer) Wait(context.Context) error { return nil }

func writePostgresScope(t *testing.T, port int, methods []string, authenticated bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "postgres-scope.yaml")
	methodList := strings.Join(methods, ", ")
	contents := fmt.Sprintf(`engagement:
  name: postgres loopback test
  authorized: true
targets:
  ips: [127.0.0.1]
policy:
  active_scanning: true
  passive: true
  authenticated_audit: %t
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
  allowed_ports: [%d]
  allowed_methods: [%s]
  allowed_categories: [postgresql]
`, authenticated, port, methodList)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestScanLocalProfileRequiresExplicitLocalScope(t *testing.T) {
	scopePath := filepath.Join(t.TempDir(), "scope.yaml")
	contents := `engagement:
  name: local inventory test
  authorized: true
targets:
  ips: [127.0.0.1]
policy:
  active_scanning: true
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
  allowed_categories: [local_inventory]
`
	if err := os.WriteFile(scopePath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	collector := &appLocalInventory{}
	command := newScanCommandWithRunner(audit.Runner{Local: collector})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"-p", "linux-vps", "--local", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("local profile scan: %v; output=%s", err, output.String())
	}
	if collector.calls != 1 || !strings.Contains(output.String(), "local_inventory") {
		t.Fatalf("local collector calls/report = %d/%s", collector.calls, output.String())
	}
	collector.calls = 0
	command = newScanCommandWithRunner(audit.Runner{Local: collector})
	command.SetArgs([]string{"-p", "linux-vps", "--scope", scopePath, "--ack-authorized"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "--local") {
		t.Fatalf("local profile without explicit mode error = %v", err)
	}
	if collector.calls != 0 {
		t.Fatalf("local collector called %d times without --local", collector.calls)
	}
}

func TestWriteAuditReportIsPrivateAtomicAndWorkspaceBound(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	input := report.Report{GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"loopback"}}}
	path, err := writeAuditReport("reports/profile.json", input)
	if err != nil {
		t.Fatalf("writeAuditReport(): %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("report permissions = %o, want 600", info.Mode().Perm())
	}
	if _, err := writeAuditReport("reports/profile.json", input); err == nil {
		t.Fatal("writeAuditReport overwrote an existing report")
	}
	if _, err := writeAuditReport(filepath.Join(t.TempDir(), "outside.json"), input); err == nil {
		t.Fatal("writeAuditReport accepted an output path outside the workspace")
	}
	externalDir := t.TempDir()
	if err := os.Symlink(externalDir, filepath.Join(root, "escape")); err != nil {
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM) {
			t.Logf("symlink containment check unavailable on this filesystem: %v", err)
		} else {
			t.Fatalf("create workspace symlink fixture: %v", err)
		}
	} else {
		if _, err := writeAuditReport("escape/created/report.json", input); err == nil {
			t.Fatal("writeAuditReport accepted a symlink path outside the workspace")
		}
		if _, err := os.Stat(filepath.Join(externalDir, "created")); !os.IsNotExist(err) {
			t.Fatalf("outside directory was created before path validation: err=%v", err)
		}
	}
}

func TestDetectRequiresScopeAndAcknowledgment(t *testing.T) {
	if output, err := runCommand(t, "detect", "-t", "127.0.0.1"); err == nil || !strings.Contains(err.Error(), "--scope") {
		t.Fatalf("detect without scope should fail before any probe, output=%q err=%v", output, err)
	}
	scopePath := writeDetectScope(t, 443)
	if output, err := runCommand(t, "detect", "-t", "127.0.0.1", "--scope", scopePath); err == nil || !strings.Contains(err.Error(), "--ack-authorized") {
		t.Fatalf("detect without acknowledgment should fail before any probe, output=%q err=%v", output, err)
	}
}

func TestDetectRunsAgainstLoopbackOnly(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodHead {
			t.Errorf("request method = %q, want HEAD", r.Method)
		}
		w.Header().Set("Server", "loopback-test")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	port := testServerPort(t, server.URL)
	scopePath := writeDetectScope(t, port)
	answersPath := filepath.Join(t.TempDir(), "answers.json")
	output, err := runCommand(t, "detect", "-t", fmt.Sprintf("127.0.0.1:%d", port), "--scope", scopePath, "--ack-authorized", "--non-interactive", "--json", "--answers-file", answersPath)
	if err != nil {
		t.Fatalf("loopback detect: %v; output=%s", err, output)
	}
	if requests.Load() != 1 {
		t.Fatalf("loopback request count = %d, want one HEAD request", requests.Load())
	}
	if !strings.Contains(output, `"evidence"`) || !strings.Contains(output, `"unknown"`) {
		t.Fatalf("JSON output missing evidence or unknown fields: %s", output)
	}
}

func TestDetectJSONHasEvidenceAndUnknowns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	port := testServerPort(t, server.URL)
	scopePath := writeDetectScope(t, port)
	output, err := runCommand(t, "detect", "-t", fmt.Sprintf("127.0.0.1:%d", port), "--scope", scopePath, "--ack-authorized", "--non-interactive", "--json", "--answers-file", filepath.Join(t.TempDir(), "answers.json"))
	if err != nil {
		t.Fatalf("loopback detect: %v; output=%s", err, output)
	}
	var decoded struct {
		Evidence []json.RawMessage `json:"evidence"`
		Unknown  []string          `json:"unknown"`
		Targets  []json.RawMessage `json:"targets"`
	}
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatalf("decode detect JSON: %v: %s", err, output)
	}
	if len(decoded.Evidence) == 0 || len(decoded.Targets) != 1 {
		t.Fatalf("JSON omitted observed evidence/target: %#v", decoded)
	}
	if !containsAppString(decoded.Unknown, "vpn") || !containsAppString(decoded.Unknown, "database") {
		t.Fatalf("JSON should preserve infrastructure unknowns: %#v", decoded.Unknown)
	}
}

func TestRootDetectIsNoLongerPlaceholder(t *testing.T) {
	output, err := runCommand(t, "detect")
	if err == nil || !strings.Contains(err.Error(), "requires --target") || strings.Contains(err.Error(), "not available yet") {
		t.Fatalf("detect should validate real command inputs, output=%q err=%v", output, err)
	}
}

func TestUnavailableCommandsRemainExplicit(t *testing.T) {
	output, err := runCommand(t, "resume")
	if err == nil || !strings.Contains(err.Error(), "accepts 1 arg") || strings.Contains(err.Error(), "not available yet") {
		t.Fatalf("resume should be a real command requiring a scan ID, output=%q err=%v", output, err)
	}
	output, err = runCommand(t, "compare")
	if err == nil || !strings.Contains(err.Error(), "accepts 2 arg") {
		t.Errorf("compare should require two scan IDs, output=%q err=%v", output, err)
	}
	output, err = runCommand(t, "update")
	if err == nil || !strings.Contains(err.Error(), "unavailable") || strings.Contains(err.Error(), "Phase") {
		t.Errorf("update should report its plain unavailable status, output=%q err=%v", output, err)
	}
}

func writeDetectScope(t *testing.T, port int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scope.yaml")
	contents := fmt.Sprintf(`engagement:
  name: loopback integration
  authorized: true
targets:
  ips: [127.0.0.1]
policy:
  active_scanning: true
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
  allowed_ports: [%d]
  allowed_methods: [HEAD]
  allowed_categories: [http]
`, port)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeProfileScope(t *testing.T, port int, category, method string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scope.yaml")
	contents := fmt.Sprintf(`engagement:
  name: loopback profile integration
  authorized: true
targets:
  ips: [127.0.0.1]
policy:
  active_scanning: true
  passive: true
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
  allowed_ports: [%d]
  allowed_methods: [%s]
  allowed_categories: [%s]
`, port, method, category)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writePlannerRoutingScope(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scope.yaml")
	contents := `engagement:
  name: planner profile routing test
  authorized: true
targets:
  domains: [mail.example.test]
  ips: [127.0.0.1]
policy:
  passive: true
  active_scanning: true
  max_rate: 1
  max_concurrency: 1
  max_hosts: 4
  allowed_ports: [25, 465, 587, 110, 995, 143, 993, 80, 443, 2375, 3306, 6443, 9200, 27017]
  allowed_methods: [DNS_QUERY, EMAIL_DNS, MAIL_STARTTLS_METADATA, SUBDOMAIN_DISCOVERY, NETWORK_SERVICE_AUDIT, MYSQL_CAPABILITY, MONGODB_CAPABILITY, SEARCH_API_GET, DOCKER_API_GET, KUBERNETES_API_GET]
  allowed_categories: [dns, email, network, mysql, mongodb, search, docker_api, kubernetes_api]
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeLocalPlannerScope(t *testing.T, ip string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scope.yaml")
	contents := `engagement:
  name: planner local inventory test
  authorized: true
targets:
  ips: [%s]
policy:
  active_scanning: true
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
  allowed_categories: [local_inventory]
`
	contents = fmt.Sprintf(contents, ip)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testServerPort(t *testing.T, serverURL string) int {
	t.Helper()
	_, portText, err := net.SplitHostPort(strings.TrimPrefix(serverURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func containsAppString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func TestCompletedResumePreservesEffectivePlanForComparison(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writePassiveScope(t, []string{"127.0.0.1"})
	deps := scanDependencies{
		OpenStore: storage.Open,
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"dns-inventory": scannerAdapterFunc(func(context.Context, scanner.Task) scanner.ModuleResult {
				return scanner.ModuleResult{Status: report.ExecutionCompleted}
			})}, nil
		},
	}
	scanCommand := newScanCommandWithDependencies(deps)
	var scanOutput bytes.Buffer
	scanCommand.SetOut(&scanOutput)
	scanCommand.SetErr(&scanOutput)
	scanCommand.SetArgs([]string{"--profile", "dns-server", "--target", "127.0.0.1", "--modules", "dns-inventory", "--preset", "passive", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := scanCommand.Execute(); err != nil {
		t.Fatalf("initial scan: %v; output=%s", err, scanOutput.String())
	}
	var initial report.Report
	if err := json.Unmarshal(scanOutput.Bytes(), &initial); err != nil {
		t.Fatalf("decode initial report: %v", err)
	}
	databasePath := filepath.Join(root, ".local", "share", "penta", "penta.db")
	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatalf("open scan database: %v", err)
	}
	defer db.Close()
	var savedPlanJSON string
	if err := db.QueryRow(`SELECT plan_json FROM scans WHERE id=?`, initial.ID).Scan(&savedPlanJSON); err != nil {
		t.Fatalf("load initial scan plan: %v", err)
	}
	var originalPlan scanner.Plan
	if err := json.Unmarshal([]byte(savedPlanJSON), &originalPlan); err != nil {
		t.Fatalf("decode initial scan plan: %v", err)
	}
	if len(originalPlan.Tasks) == 0 {
		t.Fatal("initial scan plan has no task to preserve")
	}

	resume := newResumeCommandWithDependencies(deps)
	var resumeOutput bytes.Buffer
	resume.SetOut(&resumeOutput)
	resume.SetErr(&resumeOutput)
	resume.SetArgs([]string{initial.ID, "--scope", scopePath, "--ack-authorized", "--json"})
	if err := resume.Execute(); err != nil {
		t.Fatalf("resume completed scan: %v; output=%s", err, resumeOutput.String())
	}
	if err := db.QueryRow(`SELECT plan_json FROM scans WHERE id=?`, initial.ID).Scan(&savedPlanJSON); err != nil {
		t.Fatalf("load resumed scan plan: %v", err)
	}
	var resumedPlan scanner.Plan
	if err := json.Unmarshal([]byte(savedPlanJSON), &resumedPlan); err != nil {
		t.Fatalf("decode resumed scan plan: %v", err)
	}
	if len(resumedPlan.Tasks) != len(originalPlan.Tasks) {
		t.Fatalf("saved task selection after completed resume has %d task(s), want %d for stable comparison", len(resumedPlan.Tasks), len(originalPlan.Tasks))
	}
}

func TestProgressReportCheckpointsBoundFullSnapshotWrites(t *testing.T) {
	for _, total := range []int{1, 10, 31, 32, 100, 1000, 25000} {
		checkpoints := 0
		for completed := 1; completed <= total; completed++ {
			if shouldPersistProgressReport(completed, total) {
				checkpoints++
			}
		}
		if checkpoints > maxProgressReportSnapshots {
			t.Errorf("%d tasks trigger %d full report snapshots; want at most %d", total, checkpoints, maxProgressReportSnapshots)
		}
		if total > 0 && !shouldPersistProgressReport(total, total) {
			t.Errorf("final result %d/%d does not trigger a report snapshot", total, total)
		}
	}
}
