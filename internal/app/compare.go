package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/security"
	"penta/internal/storage"
)

func newCompareCommand() *cobra.Command {
	return newCompareCommandWithStoreOpener(storage.OpenReadOnly)
}

func newCompareCommandWithStoreOpener(openStore func(string) (*storage.Store, error)) *cobra.Command {
	var jsonOutput, markdownOutput, failOnChange bool
	var outputPath string
	command := &cobra.Command{
		Use:   "compare BASE_SCAN_ID CURRENT_SCAN_ID",
		Short: "Compare two saved scan reports",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput && markdownOutput {
				return errors.New("--json and --markdown cannot be used together")
			}
			if openStore == nil {
				return errors.New("scan comparison database reader is unavailable")
			}
			root, err := workspaceRoot()
			if err != nil {
				return fmt.Errorf("resolve workspace: %w", err)
			}
			root, err = filepath.EvalSymlinks(root)
			if err != nil {
				return fmt.Errorf("resolve workspace path: %w", err)
			}
			databasePath := filepath.Join(root, ".local", "share", "penta", "penta.db")
			if err := verifyExistingPathWithin(root, filepath.Dir(databasePath)); err != nil {
				return fmt.Errorf("inspect scan database location: %w", err)
			}
			if info, err := os.Lstat(databasePath); err != nil {
				return fmt.Errorf("inspect scan database: %w", err)
			} else if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				return errors.New("scan database must be a regular non-symlink file")
			}
			store, err := openStore(databasePath)
			if err != nil {
				return fmt.Errorf("open scan database read-only: %w", err)
			}
			defer store.Close()
			base, err := store.GetScanReport(cmd.Context(), args[0])
			if err != nil {
				return fmt.Errorf("read base scan %q: %w", args[0], err)
			}
			baseScan, err := store.GetScan(cmd.Context(), args[0])
			if err != nil {
				return fmt.Errorf("read base scan metadata %q: %w", args[0], err)
			}
			current, err := store.GetScanReport(cmd.Context(), args[1])
			if err != nil {
				return fmt.Errorf("read current scan %q: %w", args[1], err)
			}
			currentScan, err := store.GetScan(cmd.Context(), args[1])
			if err != nil {
				return fmt.Errorf("read current scan metadata %q: %w", args[1], err)
			}
			baseContext, err := savedScanContext(baseScan)
			if err != nil {
				return fmt.Errorf("read base scan plan context: %w", err)
			}
			currentContext, err := savedScanContext(currentScan)
			if err != nil {
				return fmt.Errorf("read current scan plan context: %w", err)
			}
			comparison, err := report.CompareReportsWithContext(args[0], args[1], base, current, baseContext, currentContext)
			if err != nil {
				return fmt.Errorf("compare saved scan reports: %w", err)
			}
			var artifact bytes.Buffer
			if markdownOutput {
				if err := report.WriteComparisonMarkdown(&artifact, comparison); err != nil {
					return fmt.Errorf("encode Markdown scan comparison: %w", err)
				}
			} else if err := writeJSON(&artifact, comparison); err != nil {
				return fmt.Errorf("encode scan comparison: %w", err)
			}
			if outputPath != "" {
				written, err := writeWorkspaceArtifact(outputPath, artifact.Bytes())
				if err != nil {
					return fmt.Errorf("write comparison artifact: %w", err)
				}
				if !jsonOutput {
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Comparison artifact: %s\n", displayTerminalText(written)); err != nil {
						return err
					}
				}
			}
			if jsonOutput {
				err = writeJSON(cmd.OutOrStdout(), comparison)
			} else if markdownOutput && outputPath == "" {
				_, err = cmd.OutOrStdout().Write(artifact.Bytes())
			} else if outputPath == "" {
				err = writeComparisonText(cmd, comparison)
			}
			if err != nil {
				return err
			}
			if failOnChange && (len(comparison.Added)+len(comparison.Removed)+len(comparison.Changed)+len(comparison.NotObserved)+len(comparison.Indeterminate) > 0) {
				return ComparisonChangesError{
					Added: len(comparison.Added), Removed: len(comparison.Removed), Changed: len(comparison.Changed),
					NotObserved: len(comparison.NotObserved), Indeterminate: len(comparison.Indeterminate),
				}
			}
			return nil
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "Print the structured comparison as JSON")
	command.Flags().BoolVar(&markdownOutput, "markdown", false, "Print a Markdown comparison with coverage and comparability warnings")
	command.Flags().StringVarP(&outputPath, "output", "o", "", "Save a private comparison artifact inside the workspace")
	command.Flags().BoolVar(&failOnChange, "fail-on-change", false, "Exit with status 2 for observed changes, not-observed entities, or indeterminate comparisons")
	return command
}

func savedScanContext(scan storage.ScanRecord) (report.ScanContext, error) {
	var plan scanner.Plan
	if len(scan.PlanJSON) > 0 {
		if err := json.Unmarshal(scan.PlanJSON, &plan); err != nil {
			return report.ScanContext{}, fmt.Errorf("invalid saved plan")
		}
	}
	tasks := make([]string, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		endpoint := task.Target
		label := endpoint.Host
		if endpoint.Port != 0 {
			label = netJoinHostPort(endpoint.Host, endpoint.Port)
		}
		if endpoint.Scheme != "" {
			label = endpoint.Scheme + "://" + label
		}
		tasks = append(tasks, fmt.Sprintf("%s|%s|%d", task.ModuleID, label, task.Port))
	}
	sort.Strings(tasks)
	return report.ScanContext{
		ProfileID: scan.ProfileID, Preset: scan.Preset, Modules: scan.Modules,
		IncludeModules: plan.IncludeModules, ExcludeModules: plan.ExcludeModules,
		Targets: targetLabels(plan.Targets), Ports: plan.Ports, TaskSelection: tasks,
	}, nil
}

type ComparisonChangesError struct {
	Added         int
	Removed       int
	Changed       int
	NotObserved   int
	Indeterminate int
}

func (err ComparisonChangesError) Error() string {
	return fmt.Sprintf("scan comparison found changes or unresolved results (added=%d removed=%d changed=%d not_observed=%d indeterminate=%d)", err.Added, err.Removed, err.Changed, err.NotObserved, err.Indeterminate)
}

func (ComparisonChangesError) ExitCode() int { return 2 }

// ExitCode returns 2 for a requested comparison threshold failure, 1 for
// other command errors, and 0 when there is no error.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return coded.ExitCode()
	}
	return 1
}

func writeComparisonText(cmd *cobra.Command, comparison report.ScanComparison) error {
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Scan comparison: %s -> %s\nAdded: %d  Removed: %d  Changed: %d  Unchanged: %d  Not observed: %d  Indeterminate: %d\n",
		security.EscapeTerminalControls(comparison.BaseScanID), security.EscapeTerminalControls(comparison.CurrentScanID), len(comparison.Added), len(comparison.Removed), len(comparison.Changed), len(comparison.Unchanged), len(comparison.NotObserved), len(comparison.Indeterminate)); err != nil {
		return err
	}
	for _, warning := range comparison.Warnings {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Warning: %s\n", security.EscapeTerminalControls(warning)); err != nil {
			return err
		}
	}
	for _, group := range []struct {
		label string
		items []report.ComparisonChange
	}{{"Added", comparison.Added}, {"Removed", comparison.Removed}, {"Changed", comparison.Changed}, {"Unchanged", comparison.Unchanged}, {"Not observed", comparison.NotObserved}, {"Indeterminate", comparison.Indeterminate}} {
		for _, item := range group.items {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s: %s\n", group.label, security.EscapeTerminalControls(item.EntityType), security.EscapeTerminalControls(item.ID), security.EscapeTerminalControls(item.Name)); err != nil {
				return err
			}
			if len(item.EvidenceAdded)+len(item.EvidenceRemoved) > 0 {
				added := security.EscapeTerminalControls(strings.Join(item.EvidenceAdded, ", "))
				removed := security.EscapeTerminalControls(strings.Join(item.EvidenceRemoved, ", "))
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  evidence added: %s; removed: %s\n", added, removed); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
