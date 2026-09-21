// Package server owns the http.Server lifecycle: serve until the context is
// cancelled, then drain in-flight requests for a bounded time, then cut
// whatever is left.
package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Run serves h on ln until ctx is cancelled, then shuts down gracefully.
//
// Shutdown has two stages. First, http.Server.Shutdown stops accepting and
// waits up to drain for active handlers to finish on their own. If they
// don't, the base context every request derives from is cancelled, which
// propagates to in-flight upstream calls, and the server is closed hard.
// Run returns nil on a clean stop, or the Serve error if the listener failed.
func Run(ctx context.Context, ln net.Listener, drain time.Duration, h http.Handler, logger *slog.Logger) error {
	// baseCtx is the parent of every request context. Holding its cancel
	// func gives us a kill switch for in-flight requests after the drain
	// deadline; the handlers never see this indirection.
	baseCtx, cancelInflight := context.WithCancel(context.Background())
	defer cancelInflight()

	// WriteTimeout is deliberately unset: it is one fixed deadline measured
	// from the end of the request headers, so it would kill any stream that
	// outlives it. Streaming handlers set a rolling per-write deadline via
	// http.ResponseController instead (see sse.Writer).
	srv := &http.Server{
		Handler:           h,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Serve runs in its own goroutine; errc is buffered so that goroutine
	// can exit even if nobody is receiving yet.
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	logger.Info("listening", slog.String("addr", ln.Addr().String()))

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down", slog.Duration("drain_timeout", drain))
	drainCtx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	err := srv.Shutdown(drainCtx)
	if errors.Is(err, context.DeadlineExceeded) {
		logger.Warn("drain timeout exceeded; cancelling in-flight requests")
		cancelInflight()
		_ = srv.Close()
	} else if err != nil {
		logger.Error("shutdown", slog.String("err", err.Error()))
	}
	// Serve returns http.ErrServerClosed once Shutdown/Close has run.
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
