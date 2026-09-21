// Package gateway is the HTTP surface of llmgw: routing by model name,
// request validation, provider dispatch, and mapping every failure to an
// OpenAI-shaped error.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"llmgw/internal/config"
	"llmgw/internal/middleware"
	"llmgw/internal/openai"
	"llmgw/internal/provider"
)

const maxBodyBytes = 4 << 20

// Route is one resolved model: which provider and what to call it upstream.
type Route struct {
	Provider         provider.Provider
	UpstreamModel    string
	DefaultMaxTokens int
}

// Gateway holds the routing table and shared dependencies.
type Gateway struct {
	routes       map[string]Route
	logger       *slog.Logger
	writeTimeout time.Duration
}

// New builds the gateway from validated config plus a provider instance per
// configured provider name. It fails if a model references a provider the
// caller didn't supply; config validation should have caught this already.
func New(cfg *config.Config, providers map[string]provider.Provider, logger *slog.Logger) (*Gateway, error) {
	routes := make(map[string]Route, len(cfg.Models))
	for name, m := range cfg.Models {
		p, ok := providers[m.Provider]
		if !ok {
			return nil, fmt.Errorf("gateway: model %q: no provider instance for %q", name, m.Provider)
		}
		routes[name] = Route{Provider: p, UpstreamModel: m.UpstreamModel, DefaultMaxTokens: m.DefaultMaxTokens}
	}
	return &Gateway{routes: routes, logger: logger, writeTimeout: cfg.Server.WriteTimeout}, nil
}

// Handler returns the fully wired http.Handler including middleware.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/chat/completions", g.chatCompletions)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		openai.WriteError(w, http.StatusNotFound, openai.ErrTypeInvalidRequest,
			fmt.Sprintf("unknown route %s %s", r.Method, r.URL.Path), "", "")
	})
	return middleware.RequestID(middleware.AccessLog(g.logger, mux))
}

func (g *Gateway) chatCompletions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		openai.WriteError(w, http.StatusBadRequest, openai.ErrTypeInvalidRequest, "could not read request body: "+err.Error(), "", "")
		return
	}
	req, err := openai.DecodeChatRequest(body)
	if err != nil {
		openai.WriteError(w, http.StatusBadRequest, openai.ErrTypeInvalidRequest, "invalid JSON: "+err.Error(), "", "")
		return
	}
	if req.Model == "" {
		openai.WriteError(w, http.StatusBadRequest, openai.ErrTypeInvalidRequest, "you must provide a model parameter", "model", "")
		return
	}
	route, ok := g.routes[req.Model]
	if !ok {
		openai.WriteError(w, http.StatusNotFound, openai.ErrTypeNotFound,
			fmt.Sprintf("The model `%s` does not exist or you do not have access to it.", req.Model), "model", "model_not_found")
		return
	}
	if req.MaxTokens == nil && req.MaxCompletionTokens == nil {
		d := route.DefaultMaxTokens
		req.MaxTokens = &d
	}
	if req.Stream {
		g.streamCompletion(ctx, w, route, req)
		return
	}

	resp, err := route.Provider.ChatCompletion(ctx, route.UpstreamModel, req)
	if err != nil {
		g.writeProviderError(ctx, w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		g.logger.WarnContext(ctx, "write response", slog.String("err", err.Error()))
	}
}

// writeProviderError is the single place provider failures become client
// responses (before any body has been written).
func (g *Gateway) writeProviderError(ctx context.Context, w http.ResponseWriter, err error) {
	status, detail := g.mapProviderError(ctx, err)
	param, code := "", ""
	if detail.Param != nil {
		param = *detail.Param
	}
	if detail.Code != nil {
		code = *detail.Code
	}
	openai.WriteError(w, status, detail.Type, detail.Message, param, code)
}

// mapProviderError classifies err into an HTTP status and OpenAI error
// detail, logging upstream specifics that must not reach the client.
func (g *Gateway) mapProviderError(ctx context.Context, err error) (int, openai.ErrorDetail) {
	detail := func(typ, msg, param, code string) openai.ErrorDetail {
		d := openai.ErrorDetail{Type: typ, Message: msg}
		if param != "" {
			d.Param = &param
		}
		if code != "" {
			d.Code = &code
		}
		return d
	}

	var unsupported *provider.UnsupportedParamError
	var upstream *provider.UpstreamError
	var streamErr *provider.StreamError
	switch {
	case errors.As(err, &unsupported):
		return http.StatusBadRequest, detail(openai.ErrTypeInvalidRequest, unsupported.Error(), unsupported.Param, "unsupported_parameter")
	case errors.Is(err, context.Canceled):
		// Client disconnected or server draining: nobody is listening, but
		// answer sanely in case the connection is still open.
		g.logger.InfoContext(ctx, "request cancelled", slog.String("err", err.Error()))
		return 499, detail(openai.ErrTypeAPI, "request cancelled", "", "request_cancelled")
	}

	g.logger.ErrorContext(ctx, "upstream error",
		slog.String("err", err.Error()),
		slog.Bool("retryable", provider.IsRetryable(err)),
	)
	switch {
	case errors.As(err, &upstream):
		switch {
		case upstream.Status == http.StatusTooManyRequests:
			return http.StatusTooManyRequests, detail(openai.ErrTypeRateLimit, "upstream rate limit exceeded, retry later", "", "rate_limit_exceeded")
		case upstream.Status == http.StatusUnauthorized, upstream.Status == http.StatusForbidden:
			// Our credential, not the client's: never surface as 401.
			return http.StatusInternalServerError, detail(openai.ErrTypeAPI, "gateway is misconfigured for this provider", "", "upstream_auth_error")
		case upstream.Status == http.StatusBadRequest:
			// A 400 from upstream means our translation produced something
			// it rejected; that's a gateway bug, not a client error.
			return http.StatusBadGateway, detail(openai.ErrTypeAPI, "upstream rejected the translated request", "", "upstream_bad_request")
		default:
			return http.StatusBadGateway, detail(openai.ErrTypeAPI, "upstream provider error", "", "upstream_error")
		}
	case errors.As(err, &streamErr):
		if streamErr.Type == "rate_limit_error" {
			return http.StatusTooManyRequests, detail(openai.ErrTypeRateLimit, "upstream rate limit exceeded, retry later", "", "rate_limit_exceeded")
		}
		return http.StatusBadGateway, detail(openai.ErrTypeAPI, "upstream provider error during stream", "", "upstream_stream_error")
	case errors.Is(err, provider.ErrUpstreamTimeout):
		return http.StatusGatewayTimeout, detail(openai.ErrTypeTimeout, "upstream provider timed out", "", "upstream_timeout")
	case errors.Is(err, provider.ErrUpstreamUnavailable):
		return http.StatusBadGateway, detail(openai.ErrTypeAPI, "upstream provider unavailable", "", "upstream_unavailable")
	default:
		return http.StatusBadGateway, detail(openai.ErrTypeAPI, "upstream provider error", "", "upstream_error")
	}
}
