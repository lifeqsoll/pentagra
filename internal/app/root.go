package app

import (
	"bytes"
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"penta/internal/tui"
	"penta/internal/wizard"
)

// NewRootCommand builds the PENTA command tree.
func NewRootCommand(version string) *cobra.Command {
	root := &cobra.Command{
		Use:           "penta",
		Short:         "PENTA — среда авторизованного аудита инфраструктуры",
		Long:          "PENTA — локальная модульная среда для авторизованного аудита инфраструктуры. Активные проверки должны быть ограничены подтверждённой областью аудита.",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return tui.RunWithDetector(cmd.InOrStdin(), cmd.OutOrStdout(), func(ctx context.Context, targetInput, scopePath string) (tui.DetectionSession, error) {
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
				return tui.DetectionSession{
					Summary:       output.String(),
					Questionnaire: questionnaire,
					SaveAnswers:   store.Save,
				}, nil
			})
		},
	}
	root.PersistentFlags().BoolP("verbose", "v", false, "Подробный вывод")
	root.PersistentFlags().BoolP("quiet", "q", false, "Минимальный вывод")
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Показать версию PENTA",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), version)
			return err
		},
	})
	addCommands(root)
	return root
}
