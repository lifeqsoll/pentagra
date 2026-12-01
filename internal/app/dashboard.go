package app

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"penta/internal/dashboard"
)

func newDashboardCommand(view string) *cobra.Command {
	command := &cobra.Command{
		Use:   view,
		Short: "Open the local PENTAGRA " + view + " dashboard",
		Args:  cobra.NoArgs,
	}
	port := 0
	command.Flags().IntVar(&port, "port", 0, "Local dashboard port; 0 selects an available port")
	command.RunE = func(cmd *cobra.Command, _ []string) error {
		if port < 0 || port > 65535 {
			return fmt.Errorf("--port must be between 0 and 65535")
		}
		root, err := workspaceRoot()
		if err != nil {
			return fmt.Errorf("resolve workspace for dashboard: %w", err)
		}
		store, err := openScanStore(scanDependencies{}, root)
		if err != nil {
			return err
		}
		defer store.Close()
		running, err := dashboard.Start(store, "127.0.0.1", port)
		if err != nil {
			return err
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = running.Close(ctx)
		}()
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "PENTAGRA local dashboard is listening on 127.0.0.1.\nOpen this one-time session URL in your browser:\n%s\nPress Ctrl+C to stop the dashboard.\n", running.URL(view)); err != nil {
			return err
		}
		select {
		case err, open := <-running.Done:
			if open && err != nil {
				return fmt.Errorf("serve local dashboard: %w", err)
			}
			return nil
		case <-cmd.Context().Done():
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return running.Close(ctx)
		}
	}
	return command
}
