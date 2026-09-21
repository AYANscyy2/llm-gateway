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

	"llmgw/internal/auth"
	"llmgw/internal/config"
	"llmgw/internal/middleware"
	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/usage"
)

const maxBodyBytes = 4 << 20

// Route is one resolved model: which provider and what to call it upstream.
type Route struct {
	Provider         provider.Provider
	ProviderName     string
	UpstreamModel    string
	DefaultMaxTokens int
}

// Deps are the persistence-backed collaborators. Both are interfaces so
// tests run without a database.
type Deps struct {
	Keys  auth.Authenticator
	Usage usage.Recorder
}

// Gateway holds the routing table and shared dependencies.
type Gateway struct {
	routes       map[string]Route
	deps         Deps
	logger       *slog.Logger
	writeTimeout time.Duration
}

// New builds the gateway from validated config plus a provider instance per
// configured provider name. It fails if a model references a provider the
// caller didn't supply; config validation should have caught this already.
func New(cfg *config.Config, providers map[string]provider.Provider, deps Deps, logger *slog.Logger) (*Gateway, error) {
	if deps.Keys == nil || deps.Usage == nil {
		return nil, errors.New("gateway: Deps.Keys and Deps.Usage are required")
	}
	routes := make(map[string]Route, len(cfg.Models))
	for name, m := range cfg.Models {
		p, ok := providers[m.Provider]
		if !ok {
			return nil, fmt.Errorf("gateway: model %q: no provider instance for %q", name, m.Provider)
		}
		routes[name] = Route{Provider: p, ProviderName: m.Provider, UpstreamModel: m.UpstreamModel, DefaultMaxTokens: m.DefaultMaxTokens}
	}
	return &Gateway{routes: routes, deps: deps, logger: logger, writeTimeout: cfg.Server.WriteTimeout}, nil
}

// Handler returns the fully wired http.Handler including middleware.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	notFound := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openai.WriteError(w, http.StatusNotFound, openai.ErrTypeInvalidRequest,
			fmt.Sprintf("unknown route %s %s", r.Method, r.URL.Path), "", "")
	})
	// Everything under /v1/ is authenticated; /healthz is not.
	api := http.NewServeMux()
	api.HandleFunc("POST /v1/chat/completions", g.chatCompletions)
	api.Handle("/", notFound)
	mux.Handle("/v1/", auth.Middleware(g.deps.Keys, g.logger, api))
	mux.Handle("/", notFound)
	return middleware.RequestID(middleware.AccessLog(g.logger, mux))
}

func (g *Gateway) chatCompletions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	start := time.Now()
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
	ev := g.newEvent(ctx, route, req)
	if req.Stream {
		g.streamCompletion(ctx, w, route, req, start, ev)
		return
	}

	resp, err := route.Provider.ChatCompletion(ctx, route.UpstreamModel, req)
	if err != nil {
		g.writeProviderError(ctx, w, err)
		g.recordFailure(ctx, ev, err, start)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		g.logger.WarnContext(ctx, "write response", slog.String("err", err.Error()))
	}
	ev.Status = usage.StatusCompleted
	ev.Source = usage.SourceProvider
	ev.PromptTokens, ev.CompletionTokens = resp.Usage.PromptTokens, resp.Usage.CompletionTokens
	if len(resp.Choices) > 0 {
		ev.FinishReason = resp.Choices[0].FinishReason
	}
	ev.LatencyMS = int(time.Since(start).Milliseconds())
	g.record(ctx, ev)
}

// newEvent seeds the usage row with what's known before calling upstream.
func (g *Gateway) newEvent(ctx context.Context, route Route, req *openai.ChatRequest) usage.Event {
	ev := usage.Event{
		RequestID:     middleware.RequestIDFrom(ctx),
		Model:         req.Model,
		UpstreamModel: route.UpstreamModel,
		Provider:      route.ProviderName,
		Stream:        req.Stream,
	}
	if k, ok := auth.KeyFrom(ctx); ok {
		ev.APIKeyID = k.ID
	}
	return ev
}

// recordFailure writes the row for a request that reached upstream and
// failed. Requests rejected before upstream (unsupported params) leave no
// row: nothing was consumed.
func (g *Gateway) recordFailure(ctx context.Context, ev usage.Event, err error, start time.Time) {
	var unsupported *provider.UnsupportedParamError
	if errors.As(err, &unsupported) {
		return
	}
	ev.Status = usage.StatusError
	if errors.Is(err, context.Canceled) {
		ev.Status = usage.StatusCancelled
	}
	ev.Source = usage.SourceEstimated
	ev.LatencyMS = int(time.Since(start).Milliseconds())
	g.record(ctx, ev)
}

// record persists ev on a context that survives client disconnect: the
// response is already sent, and a cancelled request still consumed tokens.
// context.WithoutCancel keeps the request's values (request_id for the
// log line) but detaches from its cancellation. Failures are logged and
// never affect the response, which is already on the wire.
func (g *Gateway) record(ctx context.Context, ev usage.Event) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := g.deps.Usage.RecordUsage(rctx, ev); err != nil {
		g.logger.ErrorContext(ctx, "record usage", slog.String("err", err.Error()))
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
