package control

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// DeadlineExceeded also matches HTTP client timeouts. It does not identify
// which deadline fired. Never log request metadata or the underlying error.
func dsgaObserverReadClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "transport_timeout"
	}
	return "non_timeout"
}

func logDSGAObserverRead(method, path, phase string, status int, started time.Time, err error) {
	writeDSGAObserverRead(slog.Default(), method, path, phase, status, time.Since(started), err)
}

func writeDSGAObserverRead(logger *slog.Logger, method, path, phase string, status int, elapsed time.Duration, err error) {
	if method != http.MethodGet {
		return
	}
	var resource string
	switch path {
	case "/dsg/v1/resource/state":
		resource = "state"
	case "/dsg/v1/resource/process":
		resource = "process"
	default:
		return
	}
	switch phase {
	case "round_trip", "headers", "body", "upstream_status":
	default:
		return
	}
	logger.Warn("DSGA observer read failed", "resource", resource, "phase", phase,
		"class", dsgaObserverReadClass(err), "upstream_status", status, "elapsed_ms", elapsed.Milliseconds())
}
