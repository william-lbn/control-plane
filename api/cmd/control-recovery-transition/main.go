// Command control-recovery-transition binds installation-side Owner recovery
// to the control-plane endpoint operation. Run only under the trusted job identity.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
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
	if !transition(ctx) {
		// Neither connection errors nor input content are safe to log.
		_, _ = os.Stderr.WriteString("inspect original recovery operation\n")
		os.Exit(1)
	}
}

func transition(parent context.Context) bool {
	if len(os.Args) != 2 {
		return false
	}
	dsn := os.Getenv("NEON_V2_DATABASE_URL")
	limit, err := time.ParseDuration(os.Getenv("NEON_DSGA_RECOVERY_TIMEOUT"))
	if dsn == "" || err != nil || limit <= 0 {
		return false
	}
	// Respect the site's deadline even when the producer never closes stdin.
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	stopRead := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	defer stopRead()
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, control.RecoveryTransitionMaxBytes+1))
	if err != nil || len(raw) > control.RecoveryTransitionMaxBytes || len(raw) == 0 || ctx.Err() != nil {
		return false
	}
	status, err := control.RunArchivedRecovery(ctx, dsn, os.Args[1], os.Getenv("NEON_DSGA_RECOVERY_ACTOR_ID"),
		os.Getenv("NEON_DSGA_RECOVERY_ARCHIVE"), raw)
	report := struct {
		Status string `json:"status"`
		Input  string `json:"input_sha256"`
	}{status, fmt.Sprintf("%x", sha256.Sum256(raw))}
	return err == nil && ctx.Err() == nil && json.NewEncoder(os.Stdout).Encode(report) == nil
}
