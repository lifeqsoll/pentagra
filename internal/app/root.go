package app

import (
	"fmt"

	"github.com/spf13/cobra"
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
			return cmd.Help()
		},
	}
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Показать версию PENTA",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), version)
			return err
		},
	})
	return root
}
