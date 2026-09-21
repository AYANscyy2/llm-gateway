// Command mockprovider serves deterministic fake LLM APIs for tests and
// local development. See internal/mockprovider for the control headers.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"llmgw/internal/middleware"
	"llmgw/internal/mockprovider"
)

func main() {
	logger := slog.New(middleware.NewJSONHandler(os.Stdout))
	addr := os.Getenv("MOCK_ADDR")
	if addr == "" {
		addr = ":9090"
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           mockprovider.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("mockprovider listening", slog.String("addr", addr))

	select {
	case err := <-errc:
		logger.Error("serve failed", slog.String("err", err.Error()))
		os.Exit(1)
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		logger.Error("shutdown", slog.String("err", err.Error()))
	}
}
