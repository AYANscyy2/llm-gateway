// Command llmgw is an OpenAI-compatible LLM gateway.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"llmgw/internal/config"
	"llmgw/internal/gateway"
	"llmgw/internal/middleware"
	"llmgw/internal/provider"
	"llmgw/internal/provider/anthropic"
	"llmgw/internal/server"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "llmgw:", err)
		os.Exit(1)
	}
}

func run() error {
	logger := slog.New(middleware.NewLogHandler(slog.NewJSONHandler(os.Stdout, nil)))

	path := os.Getenv("LLMGW_CONFIG")
	if path == "" {
		path = "config.yaml"
	}
	cfg, err := config.Load(path, os.LookupEnv)
	if err != nil {
		return err
	}

	providers := make(map[string]provider.Provider, len(cfg.Providers))
	for name, p := range cfg.Providers {
		switch p.Type {
		case config.ProviderAnthropic:
			providers[name] = anthropic.New(p.BaseURL, p.APIKey, p.RequestTimeout)
		default:
			// Unreachable after config validation; kept so a new type can't
			// be half-wired silently.
			return fmt.Errorf("provider %q: no adapter for type %q", name, p.Type)
		}
	}
	gw, err := gateway.New(cfg, providers, logger)
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", cfg.Server.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Server.Addr, err)
	}

	// signal.NotifyContext cancels ctx on SIGINT/SIGTERM; a second signal
	// during drain is not special-cased, the drain timeout bounds it.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return server.Run(ctx, ln, cfg.Server.DrainTimeout, gw.Handler(), logger)
}
