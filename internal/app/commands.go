package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"penta/internal/audit"
	"penta/internal/config"
	"penta/internal/modules"
	"penta/internal/profiles"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/storage"
	"penta/internal/target"
	toolmanager "penta/internal/tools"
	builtinmodules "penta/modules"
	builtinprofiles "penta/profiles"
)

const maxInputSize = 16 << 20

func addCommands(root *cobra.Command) {
	root.AddCommand(newToolsCommand())
	root.AddCommand(newSetupCommand())
	root.AddCommand(newProfilesCommand())
	root.AddCommand(newModulesCommand())
	root.AddCommand(newDoctorCommand())
	root.AddCommand(newConfigCommand())
	root.AddCommand(newScopeCommand())
	root.AddCommand(newReportCommand())
	root.AddCommand(newDetectCommand())
	root.AddCommand(newScanCommand())
	root.AddCommand(newResumeCommand())
	for _, item := range []struct {
		name  string
		phase int
	}{
		{name: "compare", phase: 9},
		{name: "update", phase: 9},
	} {
		root.AddCommand(unavailableCommand(item.name, item.phase))
	}
}

func newScanCommand() *cobra.Command {
	runner := audit.NewRunner()
	runner.Local = audit.LinuxCollector{}
	runner.ToolStatus = scanToolStatusProvider{factory: defaultToolManagerFactory}
	return newScanCommandWithDependencies(runner, scanDependencies{})
}

type scanToolStatusProvider struct {
	factory toolManagerFactory
}

func (provider scanToolStatusProvider) StatusForIDs(ctx context.Context, ids []string) ([]toolmanager.ToolStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	factory := provider.factory
	if factory == nil {
		factory = defaultToolManagerFactory
	}
	manager, err := factory("")
	if err != nil {
		return nil, err
	}
	return manager.StatusForIDs(ctx, ids)
}

func newScanCommandWithRunner(runner audit.Runner) *cobra.Command {
	var profileID, targetInput, scopeFile, outputPath string
	pgUser, pgDatabase, pgPasswordEnv := os.Getenv("PGUSER"), os.Getenv("PGDATABASE"), "PGPASSWORD"
	var localMode, ackAuthorized, jsonOutput bool
	command := &cobra.Command{
		Use:   "scan",
		Short: "Выполнить один ограниченный профиль в разрешённой области",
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
			scanRunner := runner
			if profileID == "postgresql" {
				if !validEnvironmentName(pgPasswordEnv) {
					return errors.New("--pg-password-env must name a valid environment variable")
				}
				if pgUser != "" {
					scanRunner.Postgres.StartupUser = pgUser
				}
				if pgDatabase != "" {
					scanRunner.Postgres.StartupDatabase = pgDatabase
				}
				password := os.Getenv(pgPasswordEnv)
				if pgUser != "" && pgDatabase != "" && password != "" {
					scanRunner.PostgresCredentials = &audit.PostgresCredentials{User: pgUser, Database: pgDatabase, Password: password}
				}
			}
			auditReport, err := scanRunner.Run(cmd.Context(), profileID, parsedTargets[0], authorized, localMode)
			if err != nil {
				return fmt.Errorf("scan: %w", err)
			}
			if outputPath != "" {
				outputPath, err = writeAuditReport(outputPath, auditReport)
				if err != nil {
					return err
				}
			}
			if jsonOutput {
				return report.WriteJSON(cmd.OutOrStdout(), auditReport)
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "PENTAGRA PROFILE REPORT\nProfile: %s\nEvidence: %d\nFindings: %d\n", profileID, len(auditReport.Evidence), len(auditReport.Findings)); err != nil {
				return err
			}
			if outputPath != "" {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Report: %s\n", outputPath)
			}
			return err
		},
	}
	command.Flags().StringVarP(&profileID, "profile", "p", "", "Профиль: https-landing, web-application, rest-api, dns-server, postgresql, linux-vps, internal-network, vpn, proxy-infrastructure или proxy-vpn")
	command.Flags().StringVarP(&targetInput, "target", "t", "", "Одна цель: домен, IP или URL; для --local можно опустить")
	command.Flags().StringVarP(&scopeFile, "scope", "s", "", "Путь к YAML-файлу с разрешённой областью аудита")
	command.Flags().BoolVar(&localMode, "local", false, "Запустить локальный read-only профиль для цели local")
	command.Flags().StringVar(&pgUser, "pg-user", pgUser, "Явная роль PostgreSQL для безпарольной StartupMessage и optional read-only аудита (или PGUSER)")
	command.Flags().StringVar(&pgDatabase, "pg-database", pgDatabase, "Явная база PostgreSQL для StartupMessage и read-only аудита (или PGDATABASE)")
	command.Flags().StringVar(&pgPasswordEnv, "pg-password-env", pgPasswordEnv, "Имя переменной окружения с паролем PostgreSQL; значение пароля не передаётся в argv и не попадает в отчёт")
	command.Flags().BoolVar(&ackAuthorized, "ack-authorized", false, "Подтвердить наличие разрешения на проверку цели")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Вывести JSON-отчёт")
	command.Flags().StringVar(&outputPath, "output", "", "Атомарно сохранить приватный JSON-отчёт внутри workspace")
	return command
}

func validEnvironmentName(name string) bool {
	if name == "" || !(name[0] == '_' || name[0] >= 'A' && name[0] <= 'Z' || name[0] >= 'a' && name[0] <= 'z') {
		return false
	}
	for _, char := range name[1:] {
		if !(char == '_' || char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z' || char >= '0' && char <= '9') {
			return false
		}
	}
	return true
}

func unavailableCommand(name string, phase int) *cobra.Command {
	return &cobra.Command{
		Use:                name + " [flags]",
		Short:              fmt.Sprintf("Недоступно до реализации Phase %d", phase),
		DisableFlagParsing: true,
		Args:               cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return fmt.Errorf("%s is not available yet (Phase %d)", cmd.Name(), phase)
		},
	}
}

func writeAuditReport(requestedPath string, auditReport report.Report) (string, error) {
	root, err := workspaceRoot()
	if err != nil {
		return "", fmt.Errorf("resolve workspace root: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve workspace root: %w", err)
	}
	destination := requestedPath
	if !filepath.IsAbs(destination) {
		destination = filepath.Join(root, destination)
	}
	destination, err = filepath.Abs(destination)
	if err != nil {
		return "", fmt.Errorf("resolve report output path: %w", err)
	}
	if !pathWithin(root, filepath.Clean(destination)) || filepath.Clean(destination) == filepath.Clean(root) {
		return "", fmt.Errorf("report output must be a file inside the workspace")
	}
	parent := filepath.Dir(destination)
	if err := verifyExistingPathWithin(root, parent); err != nil {
		return "", err
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", fmt.Errorf("create report output directory: %w", err)
	}
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", fmt.Errorf("resolve report output directory: %w", err)
	}
	if !pathWithin(root, resolvedParent) {
		return "", fmt.Errorf("report output must stay inside the workspace")
	}
	destination = filepath.Join(resolvedParent, filepath.Base(destination))

	var encoded bytes.Buffer
	if err := report.WriteJSON(&encoded, auditReport); err != nil {
		return "", err
	}
	temporary, err := os.CreateTemp(resolvedParent, ".penta-report-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temporary report: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("set report permissions: %w", err)
	}
	if _, err := temporary.Write(encoded.Bytes()); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("write temporary report: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("sync temporary report: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("close temporary report: %w", err)
	}
	if err := os.Link(temporaryName, destination); err != nil {
		return "", fmt.Errorf("create report without overwriting an existing file: %w", err)
	}
	if err := os.Remove(temporaryName); err != nil {
		return "", fmt.Errorf("remove temporary report link: %w", err)
	}
	if directory, err := os.Open(resolvedParent); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return destination, nil
}

func verifyExistingPathWithin(root, destination string) error {
	if !pathWithin(root, destination) {
		return fmt.Errorf("report output must stay inside the workspace")
	}
	relative, err := filepath.Rel(root, destination)
	if err != nil {
		return fmt.Errorf("resolve report output directory: %w", err)
	}
	current := root
	for _, part := range strings.Split(relative, string(os.PathSeparator)) {
		if part == "." || part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if os.IsNotExist(statErr) {
			return nil
		}
		if statErr != nil {
			return fmt.Errorf("inspect report output path: %w", statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			current, err = filepath.EvalSymlinks(current)
			if err != nil {
				return fmt.Errorf("resolve report output symlink: %w", err)
			}
			if !pathWithin(root, current) {
				return fmt.Errorf("report output must stay inside the workspace")
			}
		} else if !info.IsDir() {
			return fmt.Errorf("report output path component is not a directory")
		}
	}
	return nil
}

func pathWithin(root, candidate string) bool {
	relative, err := filepath.Rel(root, candidate)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator)) && !filepath.IsAbs(relative)
}

func newProfilesCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "profiles",
		Short: "Список встроенных профилей аудита",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && args[0] != "list" {
				return fmt.Errorf("unknown profiles action %q; supported: list", args[0])
			}
			registry, err := profiles.LoadFS(builtinprofiles.Builtins)
			if err != nil {
				return fmt.Errorf("load profiles: %w", err)
			}
			for _, profile := range registry.List() {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%-24s %-12s %s\n", profile.ID, profile.Status, profile.Name); err != nil {
					return err
				}
			}
			return nil
		},
	}
	return command
}

func newModulesCommand() *cobra.Command {
	return newModulesCommandWithFactories(defaultToolManagerFactory, func(root string) (map[string]scanner.Adapter, error) {
		return buildScanAdapters(scanDependencies{}, root)
	})
}

func newModulesCommandWithFactories(factory toolManagerFactory, adapterFactory func(string) (map[string]scanner.Adapter, error)) *cobra.Command {
	var configPath string
	command := &cobra.Command{
		Use:   "modules",
		Short: "List catalog, adapter, and required-tool readiness",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && args[0] != "list" {
				return fmt.Errorf("unknown modules action %q; supported: list", args[0])
			}
			registry, err := modules.LoadFS(builtinmodules.Builtins)
			if err != nil {
				return fmt.Errorf("load modules: %w", err)
			}
			root, err := workspaceRoot()
			if err != nil {
				return fmt.Errorf("resolve workspace: %w", err)
			}
			adapterBuilder := adapterFactory
			if adapterBuilder == nil {
				adapterBuilder = func(root string) (map[string]scanner.Adapter, error) {
					return buildScanAdapters(scanDependencies{}, root)
				}
			}
			adapters, err := adapterBuilder(root)
			if err != nil {
				return fmt.Errorf("initialize planner adapters: %w", err)
			}
			var requiredIDs []string
			for _, module := range registry.List() {
				requiredIDs = append(requiredIDs, module.RequiredTools...)
			}
			requiredIDs = uniqueStrings(requiredIDs)
			toolStatuses := make(map[string]toolmanager.ToolStatus, len(requiredIDs))
			if len(requiredIDs) > 0 {
				if factory == nil {
					factory = defaultToolManagerFactory
				}
				manager, err := factory(configPath)
				if err != nil {
					return fmt.Errorf("initialize Tool Manager: %w", err)
				}
				statuses, err := manager.StatusForIDs(cmd.Context(), requiredIDs)
				if err != nil {
					return fmt.Errorf("check required tool status: %w", err)
				}
				for _, status := range statuses {
					toolStatuses[status.ToolID] = status
				}
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "MODULE                   CATALOG        PLANNER     REQUIRED TOOLS                 DESCRIPTION"); err != nil {
				return err
			}
			for _, module := range registry.List() {
				plannerStatus := "missing"
				if adapters[module.ID] != nil {
					plannerStatus = "available"
				}
				tools := formatRequiredToolStatuses(module.RequiredTools, toolStatuses)
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%-24s %-14s %-11s %-29s %s\n", module.ID, module.Status, plannerStatus, tools, module.Description); err != nil {
					return err
				}
			}
			return nil
		},
	}
	command.Flags().StringVar(&configPath, "config", "", "Path to YAML configuration")
	return command
}

func formatRequiredToolStatuses(ids []string, statuses map[string]toolmanager.ToolStatus) string {
	if len(ids) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		status, ok := statuses[id]
		if !ok {
			parts = append(parts, id+"=unknown")
			continue
		}
		value := id + "=" + string(status.Status)
		if status.Version != "" {
			value += "(" + status.Version + ")"
		}
		parts = append(parts, value)
	}
	return strings.Join(parts, ",")
}

func newDoctorCommand() *cobra.Command {
	return newDoctorCommandWithFactory(defaultToolManagerFactory)
}

func newDoctorCommandWithFactory(factory toolManagerFactory) *cobra.Command {
	var configFile string
	command := &cobra.Command{
		Use:   "doctor",
		Short: "Check PENTAGRA readiness and local tools",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := config.Load(configFile)
			if err != nil {
				return fmt.Errorf("config: %w", err)
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "config: OK (validated)"); err != nil {
				return err
			}
			profileRegistry, err := profiles.LoadFS(builtinprofiles.Builtins)
			if err != nil {
				return fmt.Errorf("profiles: unavailable: %w", err)
			}
			if len(profileRegistry.List()) == 0 {
				return errors.New("profiles: built-in registry is empty")
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "profiles: OK (%d metadata entries)\n", len(profileRegistry.List())); err != nil {
				return err
			}
			moduleRegistry, err := modules.LoadFS(builtinmodules.Builtins)
			if err != nil {
				return fmt.Errorf("modules: %w", err)
			}
			moduleList := moduleRegistry.List()
			moduleIDs := make([]string, 0, len(moduleList))
			for _, module := range moduleList {
				moduleIDs = append(moduleIDs, module.ID)
			}
			if _, err := moduleRegistry.Resolve(moduleIDs); err != nil {
				return fmt.Errorf("modules: resolve metadata: %w", err)
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "modules: OK (%d metadata entries)\n", len(moduleList)); err != nil {
				return err
			}
			store, err := storage.Open(":memory:")
			if err != nil {
				return fmt.Errorf("SQLite: %w", err)
			}
			if err := store.Close(); err != nil {
				return fmt.Errorf("close SQLite check: %w", err)
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "SQLite: OK (in-memory migration check)"); err != nil {
				return err
			}
			manager, err := factory(configFile)
			if err != nil {
				return fmt.Errorf("tool manager: %w", err)
			}
			toolCount := len(manager.Registry.List())
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "tool catalog: OK (%d entries)\n", toolCount); err != nil {
				return err
			}
			platform := manager.Platform
			if platform.OS == "" || platform.Arch == "" {
				platform = toolPlatform()
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "platform: %s/%s\n", platform.OS, platform.Arch); err != nil {
				return err
			}
			goVersion, goErr := manager.ToolchainVersion(cmd.Context())
			if goErr != nil {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Go toolchain: unavailable (%s)\n", goErr); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Go toolchain: %s\n", goVersion); err != nil {
				return err
			}
			managedPath, exists, readinessErr := manager.ManagedDirectoryReadiness()
			if readinessErr != nil {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "managed directory: invalid (%s)\n", readinessErr); err != nil {
					return err
				}
			} else if exists {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "managed directory: ready (%s)\n", managedPath); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "managed directory: ready to create (%s)\n", managedPath); err != nil {
				return err
			}
			statuses, err := manager.Status(cmd.Context())
			if err != nil {
				return fmt.Errorf("check tool statuses: %w", err)
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "tool status:"); err != nil {
				return err
			}
			return writeToolStatuses(cmd.OutOrStdout(), statuses)
		},
	}
	command.Flags().StringVar(&configFile, "config", "", "Путь к YAML-конфигурации")
	return command
}

func newConfigCommand() *cobra.Command {
	var file string
	command := &cobra.Command{
		Use:   "config",
		Short: "Показать локальную конфигурацию",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && args[0] != "show" {
				return fmt.Errorf("unknown config action %q; supported: show", args[0])
			}
			cfg, err := config.Load(file)
			if err != nil {
				return err
			}
			data, err := yaml.Marshal(cfg)
			if err != nil {
				return fmt.Errorf("encode config: %w", err)
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	}
	command.Flags().StringVar(&file, "file", "", "Путь к YAML-конфигурации")
	return command
}

func newScopeCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "scope",
		Short: "Проверить разрешение действия по файлу scope",
		Args:  cobra.ExactArgs(1),
	}
	check := &cobra.Command{
		Use:   "check",
		Short: "Проверить одно действие без сетевого обращения",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			file, _ := cmd.Flags().GetString("file")
			host, _ := cmd.Flags().GetString("host")
			port, _ := cmd.Flags().GetInt("port")
			actionText, _ := cmd.Flags().GetString("action")
			category, _ := cmd.Flags().GetString("category")
			method, _ := cmd.Flags().GetString("method")
			rate, _ := cmd.Flags().GetInt("rate")
			concurrency, _ := cmd.Flags().GetInt("concurrency")
			hosts, _ := cmd.Flags().GetInt("hosts")
			if file == "" || strings.TrimSpace(host) == "" {
				return errors.New("scope check requires --file and --host")
			}
			action := scope.Action(actionText)
			if action != scope.ActionPassive && action != scope.ActionActive && action != scope.ActionAuthenticated && action != scope.ActionConfigRead {
				return fmt.Errorf("unsupported scope action %q", actionText)
			}
			scopeData, err := readBoundedFile(file, 1<<20)
			if err != nil {
				return fmt.Errorf("read scope: %w", err)
			}
			parsed, err := scope.Parse(strings.NewReader(string(scopeData)))
			if err != nil {
				return err
			}
			err = parsed.Authorize(scope.Request{
				Host: host, Port: port, Action: action, Category: category, Method: method,
				Rate: rate, Concurrency: concurrency, HostsRequested: hosts, At: time.Now(),
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "AUTHORIZED: %s (%s)\n", host, action)
			return err
		},
	}
	check.Flags().String("file", "", "Путь к YAML-файлу scope")
	check.Flags().String("host", "", "Хост или IP для проверки")
	check.Flags().Int("port", 0, "Порт действия")
	check.Flags().String("action", string(scope.ActionPassive), "Тип действия: passive, active, authenticated, config_read")
	check.Flags().String("category", "", "Категория действия")
	check.Flags().String("method", "", "Метод действия")
	check.Flags().Int("rate", 1, "Запрашиваемая частота")
	check.Flags().Int("concurrency", 1, "Запрашиваемая параллельность")
	check.Flags().Int("hosts", 1, "Количество хостов")
	command.AddCommand(check)
	return command
}

func newReportCommand() *cobra.Command {
	var input, outputPath, format string
	command := &cobra.Command{
		Use:   "report",
		Short: "Проверить и экспортировать существующий JSON-отчёт",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if input == "" {
				return errors.New("report requires --input with an existing JSON report")
			}
			data, err := readBoundedFile(input, maxInputSize)
			if err != nil {
				return fmt.Errorf("read report input: %w", err)
			}
			decoder := json.NewDecoder(strings.NewReader(string(data)))
			decoder.DisallowUnknownFields()
			var auditReport report.Report
			if err := decoder.Decode(&auditReport); err != nil {
				return fmt.Errorf("decode report: %w", err)
			}
			var extra any
			if err := decoder.Decode(&extra); err != io.EOF {
				if err == nil {
					return errors.New("report input must contain exactly one JSON document")
				}
				return fmt.Errorf("decode report trailing data: %w", err)
			}
			var writer io.Writer = cmd.OutOrStdout()
			var file *os.File
			if outputPath != "" {
				absolute, err := filepath.Abs(outputPath)
				if err != nil {
					return fmt.Errorf("resolve report output path: %w", err)
				}
				file, err = os.OpenFile(absolute, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
				if err != nil {
					return fmt.Errorf("create report output: %w", err)
				}
				writer = file
			}
			var writeErr error
			switch strings.ToLower(format) {
			case "json":
				writeErr = report.WriteJSON(writer, auditReport)
			case "markdown", "md":
				writeErr = report.WriteMarkdown(writer, auditReport)
			default:
				writeErr = fmt.Errorf("unsupported report format %q; use markdown or json", format)
			}
			if file != nil {
				closeErr := file.Close()
				if writeErr == nil {
					writeErr = closeErr
				}
				if writeErr != nil {
					_ = os.Remove(file.Name())
				}
			}
			if writeErr != nil {
				return fmt.Errorf("export report: %w", writeErr)
			}
			return nil
		},
	}
	command.Flags().StringVar(&input, "input", "", "Путь к существующему JSON-отчёту")
	command.Flags().StringVarP(&outputPath, "output", "o", "", "Новый путь вывода; существующие файлы не перезаписываются")
	command.Flags().StringVar(&format, "format", "markdown", "Формат: markdown или json")
	return command
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return data, nil
}
