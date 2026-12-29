package app

import (
	"bytes"
	"context"
	"database/sql"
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
	"penta/internal/authprofile"
	"penta/internal/config"
	"penta/internal/modules"
	"penta/internal/profiles"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/storage"
	toolmanager "penta/internal/tools"
	builtinmodules "penta/modules"
	builtinprofiles "penta/profiles"
)

const maxInputSize = 16 << 20

func addCommands(root *cobra.Command, appVersion string) {
	root.AddCommand(newToolsCommand())
	root.AddCommand(newSetupCommand())
	root.AddCommand(newProfilesCommand())
	root.AddCommand(newModulesCommand())
	root.AddCommand(newDoctorCommand())
	root.AddCommand(newConfigCommand())
	root.AddCommand(newScopeCommand())
	root.AddCommand(newAuthProfileCommand())
	root.AddCommand(newReportCommand())
	root.AddCommand(newCompareCommand())
	root.AddCommand(newDetectCommand())
	root.AddCommand(newScanCommandWithDependencies(scanDependencies{AppVersion: appVersion}))
	root.AddCommand(newResumeCommandWithDependencies(scanDependencies{AppVersion: appVersion}))
	root.AddCommand(unavailableCommand("update"))
}

func newScanCommand() *cobra.Command {
	return newScanCommandWithDependencies(scanDependencies{})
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

func unavailableCommand(name string) *cobra.Command {
	return &cobra.Command{
		Use:                name + " [flags]",
		Short:              "Unavailable",
		DisableFlagParsing: true,
		Args:               cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return fmt.Errorf("%s is unavailable", cmd.Name())
		},
	}
}

func writeAuditReport(requestedPath string, auditReport report.Report) (string, error) {
	var encoded bytes.Buffer
	if err := report.WriteJSON(&encoded, auditReport); err != nil {
		return "", err
	}
	return writeWorkspaceArtifact(requestedPath, encoded.Bytes())
}

func writeWorkspaceArtifact(requestedPath string, encoded []byte) (string, error) {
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
		return "", fmt.Errorf("resolve artifact output path: %w", err)
	}
	if !pathWithin(root, filepath.Clean(destination)) || filepath.Clean(destination) == filepath.Clean(root) {
		return "", fmt.Errorf("artifact output must be a file inside the workspace")
	}
	parent := filepath.Dir(destination)
	if err := verifyExistingPathWithin(root, parent); err != nil {
		return "", err
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", fmt.Errorf("create artifact output directory: %w", err)
	}
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", fmt.Errorf("resolve artifact output directory: %w", err)
	}
	if !pathWithin(root, resolvedParent) {
		return "", fmt.Errorf("artifact output must stay inside the workspace")
	}
	destination = filepath.Join(resolvedParent, filepath.Base(destination))

	temporary, err := os.CreateTemp(resolvedParent, ".penta-artifact-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temporary artifact: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("set artifact permissions: %w", err)
	}
	if _, err := temporary.Write(encoded); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("write temporary artifact: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("sync temporary artifact: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("close temporary artifact: %w", err)
	}
	if err := os.Link(temporaryName, destination); err != nil {
		return "", fmt.Errorf("create artifact without overwriting an existing file: %w", err)
	}
	if err := os.Remove(temporaryName); err != nil {
		return "", fmt.Errorf("remove temporary artifact link: %w", err)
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
		Short: "List built-in audit profiles",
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
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "platform: %s/%s\n", displayTerminalText(platform.OS), displayTerminalText(platform.Arch)); err != nil {
				return err
			}
			goVersion, goErr := manager.ToolchainVersion(cmd.Context())
			if goErr != nil {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Go toolchain: unavailable (%s)\n", displayTerminalText(goErr.Error())); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Go toolchain: %s\n", displayTerminalText(goVersion)); err != nil {
				return err
			}
			managedPath, exists, readinessErr := manager.ManagedDirectoryReadiness()
			if readinessErr != nil {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "managed directory: invalid (%s)\n", displayTerminalText(readinessErr.Error())); err != nil {
					return err
				}
			} else if exists {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "managed directory: ready (%s)\n", displayTerminalText(managedPath)); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "managed directory: ready to create (%s)\n", displayTerminalText(managedPath)); err != nil {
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
	command.Flags().StringVar(&configFile, "config", "", "Path to the YAML configuration file")
	return command
}

func newConfigCommand() *cobra.Command {
	var file string
	command := &cobra.Command{
		Use:   "config",
		Short: "Show the local configuration",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && args[0] != "show" {
				return fmt.Errorf("unknown config action %q; supported: show", args[0])
			}
			cfg, err := config.Load(file)
			if err != nil {
				return err
			}
			cfg.Tools.ManagedDirectory = security.Redact(cfg.Tools.ManagedDirectory)
			data, err := yaml.Marshal(cfg)
			if err != nil {
				return fmt.Errorf("encode config: %w", err)
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	}
	command.Flags().StringVar(&file, "file", "", "Path to the YAML configuration file")
	return command
}

func newScopeCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "scope",
		Short: "Check an action against an authorization scope",
		Args:  cobra.ExactArgs(1),
	}
	check := &cobra.Command{
		Use:   "check",
		Short: "Check one action without making a network request",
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
			allowPost, _ := cmd.Flags().GetBool("allow-post")
			if file == "" || strings.TrimSpace(host) == "" {
				return errors.New("scope check requires --file and --host")
			}
			action := scope.Action(actionText)
			if action != scope.ActionPassive && action != scope.ActionActive && action != scope.ActionAuthenticated && action != scope.ActionConfigRead {
				return fmt.Errorf("unsupported scope action %q", actionText)
			}
			scopeData, err := readBoundedFile(file, scope.MaxScopeDocumentSize)
			if err != nil {
				return fmt.Errorf("read scope: %w", err)
			}
			parsed, err := scope.Parse(strings.NewReader(string(scopeData)))
			if err != nil {
				return err
			}
			err = parsed.Authorize(scope.Request{
				Host: host, Port: port, Action: action, Category: category, Method: method,
				ConfirmPost: allowPost,
				Rate:        rate, Concurrency: concurrency, HostsRequested: hosts, At: time.Now(),
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "AUTHORIZED: %s (%s)\n", host, action)
			return err
		},
	}
	check.Flags().String("file", "", "Path to the YAML scope file")
	check.Flags().String("host", "", "Host name or IP address to check")
	check.Flags().Int("port", 0, "Port required by the action")
	check.Flags().String("action", string(scope.ActionPassive), "Action type: passive, active, authenticated, or config_read")
	check.Flags().String("category", "", "Action category")
	check.Flags().String("method", "", "Action method")
	check.Flags().Bool("allow-post", false, "Confirm this POST action for the current check")
	check.Flags().Int("rate", 1, "Requested request rate")
	check.Flags().Int("concurrency", 1, "Requested concurrency")
	check.Flags().Int("hosts", 1, "Number of requested hosts")
	command.AddCommand(check)
	return command
}

func newAuthProfileCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "auth-profile",
		Short: "Validate local test-account profile references",
		Args:  cobra.NoArgs,
	}
	validate := &cobra.Command{
		Use:   "validate",
		Short: "Validate a private auth-profile and its local credential references",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			file, _ := cmd.Flags().GetString("file")
			if strings.TrimSpace(file) == "" {
				return errors.New("auth-profile validate requires --file")
			}
			profile, err := authprofile.Load(file)
			if err != nil {
				return err
			}
			if err := profile.ValidateSecretReferences(os.LookupEnv); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "VALID auth-profile: %s (%d actors; %d secret references)\n", security.Redact(profile.ID), len(profile.Actors), profile.SecretReferenceCount())
			return err
		},
	}
	validate.Flags().String("file", "", "Path to a private YAML auth-profile")
	command.AddCommand(validate)
	return command
}

func newReportCommand() *cobra.Command {
	var input, scanID, outputPath, format, variant, language string
	var attempt int
	var listAttempts bool
	command := &cobra.Command{
		Use:   "report",
		Short: "List audit attempts or export a report",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if (input == "") == (scanID == "") {
				return errors.New("report requires exactly one of --input or --scan-id")
			}
			if listAttempts {
				if scanID == "" || cmd.Flags().Changed("attempt") || outputPath != "" || variant != "" || language != "" {
					return errors.New("--list-attempts requires --scan-id and cannot be used with --attempt, --output, --variant, or --language")
				}
				return writeAuditAttemptList(cmd, scanID, strings.ToLower(format))
			}
			if cmd.Flags().Changed("attempt") && (scanID == "" || attempt < 1) {
				return errors.New("--attempt requires --scan-id and a positive attempt number")
			}
			var auditReport report.Report
			var err error
			if scanID == "" {
				auditReport, err = readImportedReport(input)
			} else {
				auditReport, err = readReportFromArchive(cmd.Context(), scanID, attempt)
			}
			if err != nil {
				return err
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
				if strings.TrimSpace(variant) != "" || strings.TrimSpace(language) != "" {
					writeErr = errors.New("--variant and --language apply only to Markdown reports")
				} else {
					writeErr = report.WriteJSON(writer, auditReport)
				}
			case "markdown", "md":
				if strings.TrimSpace(variant) == "" && strings.TrimSpace(language) == "" {
					writeErr = report.WriteMarkdown(writer, auditReport)
				} else {
					writeErr = report.WriteMarkdownWithOptions(writer, auditReport, report.MarkdownOptions{
						Variant: report.ReportVariant(strings.ToLower(strings.TrimSpace(variant))), Language: report.ReportLanguage(strings.ToLower(strings.TrimSpace(language))),
					})
				}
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
	command.Flags().StringVar(&input, "input", "", "Path to the existing JSON report")
	command.Flags().StringVar(&scanID, "scan-id", "", "Read a saved report by scan ID")
	command.Flags().IntVar(&attempt, "attempt", 0, "Attempt number to export (default: latest saved report)")
	command.Flags().BoolVar(&listAttempts, "list-attempts", false, "List attempts and report availability for the selected scan")
	command.Flags().StringVarP(&outputPath, "output", "o", "", "Output path; existing files are never overwritten")
	command.Flags().StringVar(&format, "format", "markdown", "Output format: markdown or json")
	command.Flags().StringVar(&variant, "variant", "", "Markdown report variant: client, technical, or both")
	command.Flags().StringVar(&language, "language", "", "Markdown report language: ru, en, or all")
	return command
}

func writeAuditAttemptList(cmd *cobra.Command, scanID, format string) error {
	if format != "json" && format != "markdown" && format != "md" {
		return fmt.Errorf("unsupported attempt list format %q; use markdown or json", format)
	}
	store, err := openSavedDatabase(storage.OpenReadOnly)
	if err != nil {
		return err
	}
	defer store.Close()
	entries, err := store.ListAttemptReports(cmd.Context(), scanID)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("no saved attempts for that scan")
	}
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if format == "json" {
		return writeJSON(out, entries)
	}
	if _, err := fmt.Fprintln(out, "| Attempt | Status | Report | Started (UTC) | Finished (UTC) |\n|---:|---|---|---|---|"); err != nil {
		return err
	}
	for _, entry := range entries {
		completed := "—"
		if entry.CompletedAt != nil {
			completed = entry.CompletedAt.UTC().Format(time.RFC3339)
		}
		if _, err := fmt.Fprintf(out, "| %d | %s | %s | %s | %s |\n", entry.AttemptNumber, entry.Status, entry.Report, entry.StartedAt.UTC().Format(time.RFC3339), completed); err != nil {
			return err
		}
	}
	return nil
}

func readImportedReport(input string) (report.Report, error) {
	data, err := readBoundedFile(input, maxInputSize)
	if err != nil {
		return report.Report{}, fmt.Errorf("read report input: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var doc report.Report
	if err := decoder.Decode(&doc); err != nil {
		return report.Report{}, fmt.Errorf("decode report: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return report.Report{}, errors.New("report input must contain exactly one JSON document")
		}
		return report.Report{}, fmt.Errorf("decode report trailing data: %w", err)
	}
	return report.MarkImported(doc), nil
}

func readReportFromArchive(ctx context.Context, scanID string, attempt int) (report.Report, error) {
	store, err := openSavedDatabase(storage.OpenReadOnly)
	if err != nil {
		return report.Report{}, err
	}
	defer store.Close()
	if attempt == 0 {
		doc, err := store.GetScanReportWithFreshness(ctx, scanID)
		if errors.Is(err, sql.ErrNoRows) {
			return report.Report{}, errors.New("no saved report for that scan")
		}
		return doc, err
	}
	doc, err := store.GetScanAttemptReport(ctx, scanID, attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return report.Report{}, fmt.Errorf("no saved report for attempt %d", attempt)
	}
	return doc, err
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
