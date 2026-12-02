package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"penta/internal/app"
	"penta/internal/security"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := app.NewRootCommand(version).ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, formatCLIError(err))
		os.Exit(app.ExitCode(err))
	}
}

func formatCLIError(err error) string {
	if err == nil {
		return ""
	}
	return security.EscapeTerminalControls(security.Redact(err.Error()))
}
