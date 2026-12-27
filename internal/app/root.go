package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"penta/internal/report"
	"penta/internal/storage"

	"github.com/spf13/cobra"
	"penta/internal/tui"
	"penta/internal/wizard"
)

// NewRootCommand builds the PENTAGRA command tree, invoked as `penta`.
func NewRootCommand(version string) *cobra.Command {
	runHome := func(cmd *cobra.Command, _ []string) error {
		return tui.RunWithHistory(cmd.InOrStdin(), cmd.OutOrStdout(), func(ctx context.Context, targetInput, scopePath string) (tui.DetectionSession, error) {
			store := wizard.DefaultStore()
			savedAnswers, err := store.Load()
			if err != nil {
				return tui.DetectionSession{}, fmt.Errorf("load saved questionnaire answers: %w", err)
			}
			questionnaire, err := wizard.New(nil, savedAnswers, false)
			if err != nil {
				return tui.DetectionSession{}, fmt.Errorf("prepare questionnaire: %w", err)
			}
			result, err := detectWithScope(ctx, targetInput, scopePath)
			if err != nil {
				return tui.DetectionSession{}, err
			}
			var output bytes.Buffer
			if err := writeDetectionText(&output, detectOutput{DetectionResult: result}); err != nil {
				return tui.DetectionSession{}, err
			}
			return tui.DetectionSession{Summary: output.String(), Questionnaire: questionnaire, SaveAnswers: store.Save}, nil
		}, listSavedAudits, readSavedReport, func(ctx context.Context, scanID, scopePath string, opts report.MarkdownOptions) (tui.ReportPreview, error) {
			return resumeSavedAudit(ctx, scanID, scopePath, opts, version)
		})
	}
	root := &cobra.Command{
		Use:           "penta",
		Short:         "PENTAGRA — Pentest Audit & Graph",
		Long:          "PENTAGRA (Pentest Audit & Graph) is a local audit workspace invoked with the short command `penta`. Active checks require an explicitly authorized scope.",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          runHome,
	}
	root.PersistentFlags().BoolP("verbose", "v", false, "Enable verbose output")
	root.PersistentFlags().BoolP("quiet", "q", false, "Reduce non-error output")
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Show the PENTAGRA version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), version)
			return err
		},
	})
	root.AddCommand(newDashboardCommand("ui"))
	root.AddCommand(newDashboardCommand("graph"))
	root.AddCommand(newDashboardCommand("notes"))
	root.AddCommand(&cobra.Command{Use: "tui", Short: "Open the interactive PENTAGRA terminal interface", Args: cobra.NoArgs, RunE: runHome})
	addCommands(root, version)
	return root
}

func resumeSavedAudit(ctx context.Context, scanID, scopePath string, opts report.MarkdownOptions, version string) (tui.ReportPreview, error) {
	command := newResumeCommandWithDependencies(scanDependencies{AppVersion: version})
	command.SetArgs([]string{scanID, "--scope", scopePath, "--ack-authorized", "--json"})
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	if err := command.ExecuteContext(ctx); err != nil {
		return tui.ReportPreview{}, err
	}
	return readSavedReport(ctx, scanID, opts)
}

func listSavedAudits(ctx context.Context, cursor *storage.SavedAuditCursor) (storage.AuditPage, error) {
	db, err := openSavedDatabase(storage.OpenReadOnly)
	if errors.Is(err, os.ErrNotExist) {
		return storage.AuditPage{}, nil
	}
	if err != nil {
		return storage.AuditPage{}, err
	}
	defer db.Close()
	return db.SavedAuditPage(ctx, 100, cursor)
}

func readSavedReport(ctx context.Context, id string, opts report.MarkdownOptions) (tui.ReportPreview, error) {
	db, err := openSavedDatabase(storage.OpenReadOnly)
	if err != nil {
		return tui.ReportPreview{}, err
	}
	defer db.Close()
	doc, latest, err := db.SavedReportSnapshot(ctx, id)
	if err != nil {
		return tui.ReportPreview{}, err
	}
	if doc.ID != "" && doc.ID != id {
		return tui.ReportPreview{}, errors.New("report does not match selected scan")
	}
	if err := ctx.Err(); err != nil {
		return tui.ReportPreview{}, err
	}
	var out bytes.Buffer
	if err := report.WriteMarkdownWithOptions(&out, doc, opts); err != nil {
		return tui.ReportPreview{}, err
	}
	return tui.ReportPreview{Markdown: out.String(), Attempt: max(1, doc.Reproducibility.AttemptNumber), Latest: latest}, ctx.Err()
}
