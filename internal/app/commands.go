package app

import (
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
	"penta/internal/config"
	"penta/internal/modules"
	"penta/internal/profiles"
	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/storage"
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
	for _, item := range []struct {
		name  string
		phase int
	}{
		{name: "scan", phase: 6},
		{name: "resume", phase: 6},
		{name: "graph", phase: 7},
		{name: "notes", phase: 7},
		{name: "ui", phase: 7},
		{name: "compare", phase: 9},
		{name: "update", phase: 9},
	} {
		root.AddCommand(unavailableCommand(item.name, item.phase))
	}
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
	return &cobra.Command{
		Use:   "modules",
		Short: "Список встроенных модулей и их статусов",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && args[0] != "list" {
				return fmt.Errorf("unknown modules action %q; supported: list", args[0])
			}
			registry, err := modules.LoadFS(builtinmodules.Builtins)
			if err != nil {
				return fmt.Errorf("load modules: %w", err)
			}
			for _, module := range registry.List() {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%-24s %-14s %-8s %s\n", module.ID, module.Status, module.Activity, module.Description); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func newDoctorCommand() *cobra.Command {
	return newDoctorCommandWithFactory(defaultToolManagerFactory)
}

func newDoctorCommandWithFactory(factory toolManagerFactory) *cobra.Command {
	var configFile string
	command := &cobra.Command{
		Use:   "doctor",
		Short: "Проверить готовность PENTA и локальные инструменты",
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
