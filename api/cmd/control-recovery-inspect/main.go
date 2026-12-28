// Command control-recovery-inspect is a read-only, operator-side inspection.
// It does not launch a worker or receive tenant connection parameters.
package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/william-lbn/control-plane/api/internal/control"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if !inspect(ctx) {
		// Neither connection errors nor input content are safe to log.
		_, _ = os.Stderr.WriteString("recovery observation unavailable\n")
		os.Exit(1)
	}
}

func inspect(parent context.Context) bool {
	if len(os.Args) != 1 {
		return false
	}
	dsn := os.Getenv("NEON_V2_DATABASE_URL")
	limit, err := time.ParseDuration(os.Getenv("NEON_DSGA_INSPECTION_TIMEOUT"))
	if dsn == "" || err != nil || limit <= 0 {
		return false
	}
	// Respect the site's deadline even when the producer never closes stdin.
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	stopRead := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	defer stopRead()
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, control.RecoveryObservationMaxBytes+1))
	if err != nil || len(raw) > control.RecoveryObservationMaxBytes || len(raw) == 0 || ctx.Err() != nil {
		return false
	}
	report, err := control.ObserveDSGARecovery(ctx, dsn, raw)
	return err == nil && ctx.Err() == nil && json.NewEncoder(os.Stdout).Encode(report) == nil
}
