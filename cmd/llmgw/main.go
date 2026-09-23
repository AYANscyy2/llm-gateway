// Command llmgw is an OpenAI-compatible LLM gateway.
//
//	llmgw                        serve (default)
//	llmgw serve
//	llmgw keys create --name X [--rpm N] [--tpm N]
//	                             create an API key; prints the plaintext once.
//	                             Omitted limits use config defaults.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"llmgw/internal/cache"
	"llmgw/internal/config"
	"llmgw/internal/gateway"
	"llmgw/internal/middleware"
	"llmgw/internal/provider"
	"llmgw/internal/provider/anthropic"
	"llmgw/internal/provider/openaicompat"
	"llmgw/internal/ratelimit"
	"llmgw/internal/retry"
	"llmgw/internal/server"
	"llmgw/internal/store"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "llmgw:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		return serve()
	case "keys":
		return keys(args)
	default:
		return fmt.Errorf("unknown command %q (want serve | keys)", cmd)
	}
}

func loadConfig() (*config.Config, error) {
	path := os.Getenv("LLMGW_CONFIG")
	if path == "" {
		path = "config.yaml"
	}
	return config.Load(path, os.LookupEnv)
}

func openStore(ctx context.Context, cfg *config.Config) (*store.Store, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	st, err := store.Open(ctx, cfg.Server.DatabaseURL, cfg.Server.DBMaxConns)
	if err != nil {
		return nil, err
	}
	if err := st.Migrate(ctx); err != nil {
		st.Close()
		return nil, err
	}
	return st, nil
}

func serve() error {
	logger := slog.New(middleware.NewJSONHandler(os.Stdout))
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	st, err := openStore(context.Background(), cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	providers := make(map[string]provider.Provider, len(cfg.Providers))
	for name, p := range cfg.Providers {
		switch p.Type {
		case config.ProviderAnthropic:
			providers[name] = anthropic.New(p.BaseURL, p.APIKey, p.RequestTimeout)
		case config.ProviderOpenAI:
			providers[name] = openaicompat.New(p.BaseURL, p.APIKey, p.RequestTimeout)
		default:
			// Unreachable after config validation; kept so a new type can't
			// be half-wired silently.
			return fmt.Errorf("provider %q: no adapter for type %q", name, p.Type)
		}
	}
	limiter := ratelimit.New(ratelimit.Options{})
	rc, err := newCache(context.Background(), cfg, st, providers, logger)
	if err != nil {
		return err
	}
	gw, err := gateway.New(cfg, providers, gateway.Deps{Keys: st, Usage: st, Limiter: limiter, Sleeper: retry.TimerSleeper{}, Now: time.Now, Cache: rc}, logger)
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", cfg.Server.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Server.Addr, err)
	}

	stopAdmin, err := startAdmin(cfg.Server.AdminAddr, logger)
	if err != nil {
		return err
	}
	defer stopAdmin()

	// signal.NotifyContext cancels ctx on SIGINT/SIGTERM; a second signal
	// during drain is not special-cased, the drain timeout bounds it.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// The limiter's janitor and the cache's writer/janitor are owned here:
	// they run until the server has fully stopped (handlers may still
	// reserve, or queue a cache write, during drain) and are waited for,
	// so the process never exits with either mid-sweep or mid-write.
	bgCtx, stopBackground := context.WithCancel(context.Background())
	var background sync.WaitGroup
	background.Add(2)
	go func() {
		defer background.Done()
		limiter.Run(bgCtx)
	}()
	go func() {
		defer background.Done()
		rc.Run(bgCtx)
	}()

	err = server.Run(ctx, ln, cfg.Server.DrainTimeout, gw.Handler(), logger)
	stopBackground()
	background.Wait()
	return err
}

// newCache builds the response cache when any model enables it, after
// checking that the configured embedding dimension matches the column
// the migration created: a mismatch would make every vector write fail
// later, at request time, which is the wrong time to find out.
func newCache(ctx context.Context, cfg *config.Config, st *store.Store, providers map[string]provider.Provider, logger *slog.Logger) (*cache.Cache, error) {
	enabled := false
	for _, m := range cfg.Models {
		enabled = enabled || m.Cache.Enabled
	}
	if !enabled {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	dims, err := st.VectorDims(ctx)
	if err != nil {
		return nil, err
	}
	if dims != cfg.Cache.Embedding.Dims {
		return nil, fmt.Errorf("cache.embedding.dims is %d but cache_entries.embedding is vector(%d); changing the dimension is a migration",
			cfg.Cache.Embedding.Dims, dims)
	}
	// Config validation guarantees the provider exists and is the OpenAI
	// type, whose adapter is the one that implements Embedder.
	emb := cfg.Cache.Embedding
	embedder, ok := providers[emb.Provider].(provider.Embedder)
	if !ok {
		return nil, fmt.Errorf("cache.embedding.provider %q does not support embeddings", emb.Provider)
	}
	metrics := cache.NewMetrics()
	metrics.Publish("llmgw_cache")
	return cache.New(cache.Options{
		Store: st, Now: time.Now, Logger: logger, Metrics: metrics,
		LookupTimeout: cfg.Cache.LookupTimeout, QueueSize: cfg.Cache.WriteQueue,
		JanitorInterval: cfg.Cache.JanitorInterval, MaxInputChars: emb.MaxInputChars,
		Embedder: embedder, EmbeddingModel: emb.Model, Dims: emb.Dims, EmbeddingTimeout: emb.Timeout,
		EFSearch: cfg.Cache.ANN.EFSearch, MaxScanTuples: cfg.Cache.ANN.MaxScanTuples,
	}), nil
}

func keys(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return errors.New("usage: llmgw keys create --name NAME [--rpm N] [--tpm N]")
	}
	fs := flag.NewFlagSet("keys create", flag.ContinueOnError)
	name := fs.String("name", "", "human-readable key name")
	rpm := fs.Int("rpm", 0, "requests per minute (0 = config default)")
	tpm := fs.Int("tpm", 0, "tokens per minute (0 = config default)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("--name is required")
	}
	if *rpm < 0 || *tpm < 0 {
		return errors.New("--rpm and --tpm must be positive")
	}
	var limits store.KeyLimits
	if *rpm > 0 {
		limits.RPM = rpm
	}
	if *tpm > 0 {
		limits.TPM = tpm
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	plaintext, key, err := st.CreateKey(ctx, *name, limits)
	if err != nil {
		return err
	}
	// Plaintext goes to stdout alone so scripts can capture it; the
	// metadata goes to stderr.
	fmt.Fprintf(os.Stderr, "created key id=%d name=%q prefix=%s rpm=%s tpm=%s (shown once)\n",
		key.ID, key.Name, key.Prefix, limitString(key.RPM), limitString(key.TPM))
	fmt.Println(plaintext)
	return nil
}

func limitString(v *int) string {
	if v == nil {
		return "default"
	}
	return fmt.Sprint(*v)
}
