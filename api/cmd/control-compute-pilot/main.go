package main

import (
	"context"
	"github.com/william-lbn/control-plane/api/internal/control"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if len(os.Args) != 1 {
		slog.Error("compute pilot accepts the mounted private contract only")
		os.Exit(2)
	}
	if err := control.RunComputePilot(ctx); err != nil {
		slog.Error("compute pilot stopped", "error", err)
		os.Exit(1)
	}
}
