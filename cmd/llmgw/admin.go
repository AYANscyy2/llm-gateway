package main

import (
	"context"
	"expvar"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"sync"
	"time"

	"llmgw/internal/server"
)

// startAdmin runs the optional admin listener: pprof and expvar, on their
// own address. It returns a stop func that drains it.
//
// The handlers are named explicitly rather than mounted by importing
// net/http/pprof for its side effect. That import registers on the global
// http.DefaultServeMux either way (its init does, and there is no way to
// ask for the handlers without it), but nothing in this process ever serves
// DefaultServeMux, so those routes are unreachable; naming the handlers
// here is what makes the admin mux the only way to reach them, instead of
// the routing being an invisible consequence of an import.
//
// The address is separate from the public listener: heap and CPU profiles
// describe the process, including the shape of traffic other tenants are
// sending, so they are not something an API client may ask for. Compose
// binds it to 127.0.0.1.
//
// It is off unless LLMGW_ADMIN_ADDR is set.
func startAdmin(addr string, logger *slog.Logger) (stop func(), err error) {
	if addr == "" {
		return func() {}, nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	mux.Handle("GET /debug/vars", expvar.Handler())

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen admin %s: %w", addr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// A CPU profile takes 30s by default, so the admin drain is longer
		// than the request drain: cutting a profile short on shutdown would
		// lose the whole sample.
		if err := server.Run(ctx, ln, 35*time.Second, mux, logger.With(slog.String("listener", "admin"))); err != nil {
			logger.Error("admin listener", slog.String("err", err.Error()))
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}, nil
}
