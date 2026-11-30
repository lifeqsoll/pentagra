package app

import (
	"fmt"

	"github.com/spf13/cobra"
	"penta/internal/tui"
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
			return tui.Run(cmd.InOrStdin(), cmd.OutOrStdout())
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
