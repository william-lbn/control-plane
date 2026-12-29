package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/william-lbn/control-plane/api/internal/control"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Any argument or export environment marker excludes creation, even if
	// the command, receipt or digest is malformed or missing.
	if _, marked := os.LookupEnv("NEON_ORDINARY_EXPORT_SHA256"); marked || len(os.Args) != 1 {
		if err := control.RunOrdinaryPilotExport(ctx, os.Args[1:]); err != nil {
			slog.Error("ordinary read-only export stopped")
			os.Exit(2)
		}
		return
	}
	if err := control.RunComputePilot(ctx); err != nil {
		slog.Error("compute pilot stopped", "error", err)
		os.Exit(1)
	}
}
