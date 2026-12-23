package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"penta/internal/config"
	"penta/internal/security"
	toolmanager "penta/internal/tools"
)

type toolManagerFactory func(configPath string) (*toolmanager.Manager, error)

func newToolsCommand() *cobra.Command {
	return newToolsCommandWithFactory(defaultToolManagerFactory)
}

func newToolsCommandWithFactory(factory toolManagerFactory) *cobra.Command {
	var configPath string
	command := &cobra.Command{
		Use:   "tools",
		Short: "Inspect and manage local security tools",
		Args:  cobra.NoArgs,
	}
	command.PersistentFlags().StringVar(&configPath, "config", "", "Path to the YAML configuration file")

	var listJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List tools available in the built-in catalog",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			manager, err := factory(configPath)
			if err != nil {
				return err
			}
			if listJSON {
				return writeJSON(cmd.OutOrStdout(), manager.Registry.List())
			}
			for _, tool := range manager.Registry.List() {
				installMode := "detect-only"
				if tool.ManagedInstallSupported() {
					installMode = "managed"
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%-22s %-14s %-12s %-22s %s\n", tool.ID, tool.Category, installMode, strings.Join(tool.SupportedOS, ","), tool.Name); err != nil {
					return err
				}
			}
			return nil
		},
	}
	list.Flags().BoolVar(&listJSON, "json", false, "Print JSON output")

	var statusJSON bool
	status := &cobra.Command{
		Use:   "status",
		Short: "Check versions of locally available tools",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			manager, err := factory(configPath)
			if err != nil {
				return err
			}
			statuses, err := manager.Status(cmd.Context())
			if err != nil {
				return err
			}
			if statusJSON {
				return writeJSON(cmd.OutOrStdout(), redactToolStatuses(statuses))
			}
			return writeToolStatuses(cmd.OutOrStdout(), statuses)
		},
	}
	status.Flags().BoolVar(&statusJSON, "json", false, "Print JSON output")

	command.AddCommand(list, status, newToolInstallCommand("install", factory, &configPath), newToolInstallCommand("update", factory, &configPath))
	return command
}

func newToolInstallCommand(action string, factory toolManagerFactory, configPath *string) *cobra.Command {
	var confirmed bool
	var jsonOutput bool
	var reportPath string
	command := &cobra.Command{
		Use:   action + " <tool-id>",
		Short: "Install the catalog-pinned tool version into the workspace",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !confirmed {
				return fmt.Errorf("tools %s requires --yes because it may download and build code", action)
			}
			manager, err := factory(*configPath)
			if err != nil {
				return err
			}
			report, err := manager.InstallSelection(cmd.Context(), args)
			if err != nil {
				return err
			}
			return writeSetupResult(cmd, manager, report, reportPath, jsonOutput)
		},
	}
	command.Flags().BoolVar(&confirmed, "yes", false, "Confirm downloading and building the selected tools")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Print a JSON report")
	command.Flags().StringVar(&reportPath, "report", "", "Save a local JSON report inside the workspace")
	return command
}

func newSetupCommand() *cobra.Command {
	return newSetupCommandWithFactory(defaultToolManagerFactory)
}

func newSetupCommandWithFactory(factory toolManagerFactory) *cobra.Command {
	var preset string
	var profile string
	var configPath string
	var confirmed bool
	var jsonOutput bool
	var reportPath string
	command := &cobra.Command{
		Use:   "setup",
		Short: "Install a catalog-pinned PENTAGRA tool set",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if (preset == "") == (profile == "") {
				return errors.New("setup requires exactly one selection: --preset core|full or --profile NAME")
			}
			if preset != "" && preset != "core" && preset != "full" {
				return fmt.Errorf("unsupported setup preset %q; use core or full", preset)
			}
			if !confirmed {
				return errors.New("setup requires --yes because it may download and build code")
			}
			manager, err := factory(configPath)
			if err != nil {
				return err
			}
			selection := preset
			if selection == "" {
				selection = profile
			}
			selected, err := manager.Registry.Select(selection)
			if err != nil {
				return err
			}
			report, err := manager.InstallSelection(cmd.Context(), idsForTools(selected))
			if err != nil {
				return err
			}
			return writeSetupResult(cmd, manager, report, reportPath, jsonOutput)
		},
	}
	command.Flags().StringVar(&preset, "preset", "", "Tool set: core or full")
	command.Flags().StringVar(&profile, "profile", "", "Select tools required by a profile")
	command.Flags().BoolVar(&confirmed, "yes", false, "Confirm downloading and building the selected tools")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Print a JSON report")
	command.Flags().StringVar(&reportPath, "report", "", "Save a local JSON report inside the workspace")
	command.Flags().StringVar(&configPath, "config", "", "Path to the YAML configuration file")
	return command
}

func writeSetupResult(cmd *cobra.Command, manager *toolmanager.Manager, report toolmanager.InstallReport, reportPath string, jsonOutput bool) error {
	if reportPath != "" {
		path, err := manager.WriteInstallReport(report, reportPath)
		if err != nil {
			return err
		}
		reportPath = path
	}
	if jsonOutput {
		if err := writeJSON(cmd.OutOrStdout(), toolmanager.RedactInstallReport(report)); err != nil {
			return err
		}
	} else {
		if err := writeInstallResults(cmd.OutOrStdout(), report.Results); err != nil {
			return err
		}
		if reportPath != "" {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "report: %s\n", displayTerminalText(reportPath)); err != nil {
				return err
			}
		}
	}
	for _, result := range report.Results {
		if result.Status == toolmanager.StatusFailed || result.Status == toolmanager.StatusIncompatible {
			return fmt.Errorf("one or more selected tools could not be installed; review the setup results")
		}
	}
	return nil
}

func redactToolStatuses(statuses []toolmanager.ToolStatus) []toolmanager.ToolStatus {
	redacted := make([]toolmanager.ToolStatus, len(statuses))
	copy(redacted, statuses)
	for index := range redacted {
		status := &redacted[index]
		status.ToolID = security.Redact(status.ToolID)
		status.Name = security.Redact(status.Name)
		status.Version = security.Redact(status.Version)
		status.Path = security.Redact(status.Path)
		status.Message = security.Redact(status.Message)
	}
	return redacted
}

func writeToolStatuses(writer io.Writer, statuses []toolmanager.ToolStatus) error {
	for _, status := range statuses {
		version := status.Version
		if version == "" {
			version = "-"
		}
		detail := status.Path
		if status.Message != "" {
			if detail != "" {
				detail += " — " + status.Message
			} else {
				detail = status.Message
			}
		}
		if _, err := fmt.Fprintf(writer, "%-22s %-16s %-16s %s\n", displayTerminalText(status.ToolID), displayTerminalText(string(status.Status)), displayTerminalText(version), displayTerminalText(detail)); err != nil {
			return err
		}
	}
	return nil
}

func writeInstallResults(writer io.Writer, results []toolmanager.InstallResult) error {
	for _, result := range results {
		version := result.Version
		if version == "" {
			version = "-"
		}
		message := result.Message
		if message == "" {
			message = result.Path
		}
		if _, err := fmt.Fprintf(writer, "%-22s %-16s %-16s %s\n", displayTerminalText(result.ToolID), displayTerminalText(string(result.Status)), displayTerminalText(version), displayTerminalText(message)); err != nil {
			return err
		}
	}
	return nil
}

func displayTerminalText(value string) string {
	return security.EscapeTerminalControls(security.Redact(value))
}

func writeJSON(writer io.Writer, value any) error {
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func idsForTools(selected []toolmanager.Tool) []string {
	ids := make([]string, len(selected))
	for index, tool := range selected {
		ids[index] = tool.ID
	}
	return ids
}

func defaultToolManagerFactory(configPath string) (*toolmanager.Manager, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	root, err := workspaceRoot()
	if err != nil {
		return nil, err
	}
	managedDirectory, err := configuredManagedDirectory(configPath, root, cfg.Tools.ManagedDirectory)
	if err != nil {
		return nil, err
	}
	registry, err := toolmanager.LoadFS(toolmanager.Builtins)
	if err != nil {
		return nil, fmt.Errorf("load tool catalog: %w", err)
	}
	return &toolmanager.Manager{
		Registry: registry, Root: root, ManagedDir: managedDirectory,
		Platform: toolmanager.CurrentPlatform(), Runner: &toolmanager.ExecRunner{},
	}, nil
}

func configuredManagedDirectory(configPath, root, configured string) (string, error) {
	configFile := configPath
	if configFile == "" {
		userConfig, err := os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("locate user config directory: %w", err)
		}
		configFile = filepath.Join(userConfig, "penta", "config.yaml")
	}
	data, err := readBoundedFile(configFile, config.MaxConfigFileSize)
	if os.IsNotExist(err) {
		return filepath.Join(root, ".local", "share", "penta", "tools"), nil
	}
	if err != nil {
		return "", fmt.Errorf("read config for managed directory: %w", err)
	}
	var explicit struct {
		Tools struct {
			ManagedDirectory *string `yaml:"managed_directory"`
		} `yaml:"tools"`
	}
	if err := yaml.Unmarshal(data, &explicit); err != nil {
		return "", fmt.Errorf("read configured managed directory: %w", err)
	}
	if explicit.Tools.ManagedDirectory == nil {
		return filepath.Join(root, ".local", "share", "penta", "tools"), nil
	}
	if configured == "" {
		return "", fmt.Errorf("tools.managed_directory must not be empty")
	}
	if !filepath.IsAbs(configured) {
		configured = filepath.Join(root, configured)
	}
	return filepath.Clean(configured), nil
}

func workspaceRoot() (string, error) {
	if root := os.Getenv("PENTA_ROOT"); root != "" {
		return filepath.Abs(root)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if root := findGoModuleRoot(cwd); root != "" {
		return root, nil
	}
	executable, err := os.Executable()
	if err == nil {
		if root := findGoModuleRoot(filepath.Dir(executable)); root != "" {
			return root, nil
		}
	}
	return filepath.Abs(cwd)
}

func toolPlatform() toolmanager.Platform {
	return toolmanager.CurrentPlatform()
}

func findGoModuleRoot(start string) string {
	absolute, err := filepath.Abs(start)
	if err != nil {
		return ""
	}
	for directory := absolute; ; directory = filepath.Dir(directory) {
		if info, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil && !info.IsDir() {
			return directory
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return ""
		}
	}
}
