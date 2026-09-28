// Package gateway is the HTTP surface of llmgw: routing by model name,
// request validation, provider dispatch, and mapping every failure to an
// OpenAI-shaped error.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"llmgw/internal/auth"
	"llmgw/internal/breaker"
	"llmgw/internal/cache"
	"llmgw/internal/config"
	"llmgw/internal/middleware"
	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/ratelimit"
	"llmgw/internal/retry"
	"llmgw/internal/sse"
	"llmgw/internal/store"
	"llmgw/internal/usage"
)

const maxBodyBytes = 4 << 20

// Route is one resolved model: an ordered chain of targets plus the
// model-level defaults. Targets[0] is the primary.
type Route struct {
	Targets          []Target
	DefaultMaxTokens int
	Cache            cache.Policy
}

// Target is one upstream that can serve a route.
type Target struct {
	Provider      provider.Provider
	ProviderName  string
	UpstreamModel string
	// CrossModel targets serve a different model than the client asked
	// for; responses from them report UpstreamModel in the model field.
	CrossModel bool
	// Price is what this target charges, for the usage row's cost.
	Price   usage.Price
	breaker *breaker.Breaker
}

// servedModel is the name a response from t carries. Adapters echo
// req.Model, so the gateway hands each attempt a copy of the request
// with the served name filled in (see attemptRequest).
func (t Target) servedModel(requested string) string {
	if t.CrossModel {
		return t.UpstreamModel
	}
	return requested
}

// attemptRequest is the per-attempt copy of the client's request. Each
// attempt marshals its own body from this struct, so nothing downstream
// ever holds a consumed io.Reader.
func attemptRequest(t Target, req *openai.ChatRequest) *openai.ChatRequest {
	cp := *req
	cp.Model = t.servedModel(req.Model)
	return &cp
}

// Deps are the shared collaborators. Keys and Usage are interfaces so
// tests run without a database; Limiter is in-memory and used as is (its
// clock is injectable, which is all tests need).
type Deps struct {
	Keys    auth.Authenticator
	Usage   usage.Recorder
	Limiter *ratelimit.Limiter
	// Sleeper waits out retry backoff; tests inject one that never sleeps.
	Sleeper retry.Sleeper
	// Now is the breakers' and the cache's clock.
	Now func() time.Time
	// Cache is the response cache; nil means no cache is configured and
	// every request is a bypass.
	Cache *cache.Cache
}

// Gateway holds the routing table and shared dependencies.
type Gateway struct {
	routes        map[string]Route
	deps          Deps
	logger        *slog.Logger
	writeTimeout  time.Duration
	defaultLimits ratelimit.Limits
	policy        retry.Policy
	// bench turns on the per-request timing log line (see bench.go).
	bench bool
	// embedding is the semantic tier's model and price, for the usage row.
	embedding struct {
		model string
		price usage.Price
	}
}

// New builds the gateway from validated config plus a provider instance per
// configured provider name. It fails if a model references a provider the
// caller didn't supply; config validation should have caught this already.
func New(cfg *config.Config, providers map[string]provider.Provider, deps Deps, logger *slog.Logger) (*Gateway, error) {
	if deps.Keys == nil || deps.Usage == nil || deps.Limiter == nil || deps.Sleeper == nil || deps.Now == nil {
		return nil, errors.New("gateway: Deps.Keys, Deps.Usage, Deps.Limiter, Deps.Sleeper and Deps.Now are required")
	}
	// One breaker per distinct (provider, upstream model): a target that
	// appears in several chains shares its health across them.
	breakers := map[[2]string]*breaker.Breaker{}
	routes := make(map[string]Route, len(cfg.Models))
	for name, m := range cfg.Models {
		r := Route{DefaultMaxTokens: m.DefaultMaxTokens, Targets: make([]Target, 0, len(m.Targets))}
		for _, t := range m.Targets {
			p, ok := providers[t.Provider]
			if !ok {
				return nil, fmt.Errorf("gateway: model %q: no provider instance for %q", name, t.Provider)
			}
			key := [2]string{t.Provider, t.UpstreamModel}
			b, ok := breakers[key]
			if !ok {
				b = breaker.New(breaker.Options{
					FailureThreshold: cfg.Breaker.FailureThreshold, Cooldown: cfg.Breaker.Cooldown, Now: deps.Now,
					OnTransition: func(from, to breaker.State) {
						level := slog.LevelInfo
						if to == breaker.Open {
							level = slog.LevelWarn
						}
						logger.Log(context.Background(), level, "circuit breaker state change",
							slog.String("provider", key[0]), slog.String("upstream_model", key[1]),
							slog.String("from", from.String()), slog.String("to", to.String()))
					},
				})
				breakers[key] = b
			}
			r.Targets = append(r.Targets, Target{Provider: p, ProviderName: t.Provider, UpstreamModel: t.UpstreamModel, CrossModel: t.CrossModel, Price: t.Pricing.Price(), breaker: b})
		}
		r.Cache = cache.Policy{
			Enabled: m.Cache.Enabled, Threshold: m.Cache.Threshold, TTL: m.Cache.TTL,
			AllowNonzeroTemperature: m.Cache.AllowNonzeroTemperature,
		}
		routes[name] = r
	}
	g := &Gateway{
		routes: routes, deps: deps, logger: logger, writeTimeout: cfg.Server.WriteTimeout, bench: cfg.Server.BenchMetrics,
		defaultLimits: ratelimit.Limits{RPM: cfg.Defaults.RPM, TPM: cfg.Defaults.TPM},
		policy: retry.Policy{
			MaxAttempts: cfg.Retry.MaxAttempts, BaseDelay: cfg.Retry.BaseDelay,
			MaxDelay: cfg.Retry.MaxDelay, RetryAfterCap: cfg.Retry.RetryAfterCap,
		},
	}
	g.embedding.model, g.embedding.price = cfg.Cache.Embedding.Model, cfg.Cache.Embedding.Pricing.Price()
	return g, nil
}

// Handler returns the fully wired http.Handler including middleware.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	// expvar counters (cache hits/misses, Phase 7 reads them). Unauthenticated
	// like /healthz; a real deployment would bind this to an admin listener.
	mux.Handle("GET /debug/vars", expvar.Handler())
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
	// Recover sits inside AccessLog so the access line records the 500 it
	// writes, and inside RequestID so the stack is logged with the same
	// request_id the client was given.
	return middleware.RequestID(middleware.AccessLog(g.logger, middleware.Recover(g.logger, mux)))
}

func (g *Gateway) chatCompletions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	start := time.Now()
	// Every response says what the cache did; requests rejected before the
	// cache step never consulted it.
	w.Header().Set(cache.BypassHeader, string(cache.Bypass))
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
	ev := g.newEvent(ctx, route.Targets[0], req, start)
	// Rate limiting sits here, after auth and before any upstream call. It
	// needs the decoded body (prompt size, effective max_tokens), which is
	// why it is not a middleware. The reservation is taken once, before
	// the attempt loop; retries and failover ride on it.
	res, ok := g.reserve(ctx, w, req, ev, start)
	if !ok {
		return
	}
	// The cache sits after the limiter so a paid embedding call (6b) and
	// the lookup itself are always metered; RPM stays consumed on a hit,
	// TPM is refunded in full because no tokens were generated.
	lookup := g.deps.Cache.Lookup(ctx, ev.APIKeyID, req, route.Cache, r.Header.Get(cache.BypassHeader))
	ev.CacheResult = string(lookup.Tier)
	// The embedding call is billed to the key whatever the outcome.
	ev.EmbeddingTokens = lookup.Embedding.Tokens
	ev.EmbeddingCostNanoUSD = g.embedding.price.Cost(lookup.Embedding.Tokens, 0)
	// The embedding call is a provider round trip, so it counts as upstream
	// time, not as gateway overhead (see bench.go).
	ev.embed = lookup.EmbedLatency
	ev.upstream += lookup.EmbedLatency
	w.Header().Set(cache.BypassHeader, string(lookup.Tier))
	if lookup.Hit() {
		g.serveCacheHit(ctx, w, route, req, lookup, ev, start, res)
		return
	}
	if req.Stream {
		g.streamCompletion(ctx, w, route, req, start, ev, res, lookup)
		return
	}

	var resp *openai.ChatResponse
	out := g.attempt(ctx, route, req, func(ctx context.Context, t Target, areq *openai.ChatRequest) error {
		r, err := t.Provider.ChatCompletion(ctx, t.UpstreamModel, areq)
		if err != nil {
			return err
		}
		resp = r
		return nil
	})
	ev.served(out)
	setAttemptHeaders(w.Header(), out.target, len(out.attempts))
	if out.err != nil {
		g.writeProviderError(ctx, w, out.err)
		g.recordFailure(ctx, ev, out.err, start, res)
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
	content := ""
	if len(resp.Choices) > 0 {
		ev.FinishReason = resp.Choices[0].FinishReason
		content = resp.Choices[0].Message.Content
	}
	ev.CostNanoUSD = out.target.Price.Cost(ev.PromptTokens, ev.CompletionTokens)
	ev.LatencyMS = int(time.Since(start).Milliseconds())
	g.record(ctx, ev, res)
	g.cacheWrite(ctx, route, lookup, out.target, ev, resp, content)
}

// cacheWrite queues the response for the cache when the lookup was a miss
// and the outcome passes the write-side rules. It runs after record() so
// the usage row is never delayed by the enqueue, and it never blocks.
func (g *Gateway) cacheWrite(ctx context.Context, route Route, lookup cache.Result, t Target, ev event, resp *openai.ChatResponse, content string) {
	if lookup.Tier != cache.Miss {
		return
	}
	reason := cache.Writable(cache.Outcome{
		CrossModel: t.CrossModel, Status: ev.Status, FinishReason: ev.FinishReason, Source: ev.Source, Content: content,
	})
	if reason != "" {
		g.logger.DebugContext(ctx, "response not cached", slog.String("reason", reason))
		return
	}
	now := g.deps.Now()
	e := cache.Entry{
		KeyID: ev.APIKeyID, Model: resp.Model, ParamsHash: lookup.Key.ParamsHash, RequestHash: lookup.Key.RequestHash,
		Response: resp, Usage: resp.Usage, CreatedAt: now, ExpiresAt: now.Add(route.Cache.TTL),
	}
	// The vector the lookup computed is the one stored: a miss embeds once.
	if lookup.Embedding.Vector != nil {
		e.EmbeddingModel, e.Embedding = g.embedding.model, lookup.Embedding.Vector
	}
	g.deps.Cache.Put(ctx, e)
}

// serveCacheHit answers from the cache on either path. The usage row is
// a cache_hit with zero tokens and the original call's cost as saved;
// the TPM reservation is refunded in full by record() via the zero count.
func (g *Gateway) serveCacheHit(ctx context.Context, w http.ResponseWriter, route Route, req *openai.ChatRequest, lookup cache.Result, ev event, start time.Time, res *ratelimit.Reservation) {
	now := g.deps.Now()
	h := w.Header()
	h.Set("x-llmgw-provider", "cache")
	h.Set("x-llmgw-attempts", "0")
	if lookup.Tier == cache.SemanticHit {
		h.Set("x-llmgw-cache-similarity", strconv.FormatFloat(lookup.Similarity, 'f', 4, 64))
		ev.CacheSimilarity = &lookup.Similarity
	}
	ev.Provider, ev.UpstreamModel = "cache", ""
	ev.Status = usage.StatusCacheHit
	ev.Source = usage.SourceProvider
	ev.FinishReason = "stop"
	if len(lookup.Entry.Response.Choices) > 0 {
		ev.FinishReason = lookup.Entry.Response.Choices[0].FinishReason
	}
	ev.SavedCostNanoUSD = route.Targets[0].Price.Cost(lookup.Entry.Usage.PromptTokens, lookup.Entry.Usage.CompletionTokens)
	defer func() {
		ev.LatencyMS = int(time.Since(start).Milliseconds())
		g.record(ctx, ev, res)
	}()

	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(cache.Response(lookup.Entry, now)); err != nil {
			g.logger.WarnContext(ctx, "write cached response", slog.String("err", err.Error()))
		}
		return
	}
	sw := sse.NewWriter(w, g.writeTimeout)
	if err := sw.WriteHeader(http.StatusOK); err != nil {
		g.logger.WarnContext(ctx, "stream: write headers", slog.String("err", err.Error()))
		return
	}
	for _, chunk := range cache.Chunks(lookup.Entry, req.IncludeUsage(), now) {
		b, err := json.Marshal(chunk)
		if err != nil {
			g.writeStreamError(ctx, sw, err)
			return
		}
		if err := sw.Send(string(b)); err != nil {
			g.logger.InfoContext(ctx, "stream: client write failed", slog.String("err", err.Error()))
			ev.Status = usage.StatusCancelled
			return
		}
	}
	if err := sw.Done(); err != nil {
		g.logger.WarnContext(ctx, "stream: write [DONE]", slog.String("err", err.Error()))
	}
	ms := int(time.Since(start).Milliseconds())
	ev.TTFTMS = &ms
	ev.ttft = time.Since(start)
}

// setAttemptHeaders exposes which upstream served the request and how
// many attempts it took, on every response including errors. The stream
// path sets them just before the SSE commit point.
func setAttemptHeaders(h http.Header, t Target, attempts int) {
	h.Set("x-llmgw-provider", t.ProviderName)
	h.Set("x-llmgw-attempts", strconv.Itoa(attempts))
}

// reserve admits the request on the key's RPM and TPM buckets. The token
// reservation is the prompt estimate plus max_tokens, since the output is
// unknown until the request ends; record() reconciles it against the real
// count. On rejection it writes the response (429, or 400 when the request
// could never fit) and returns ok=false. x-ratelimit-* headers are set on
// every outcome.
func (g *Gateway) reserve(ctx context.Context, w http.ResponseWriter, req *openai.ChatRequest, ev event, start time.Time) (*ratelimit.Reservation, bool) {
	key, _ := auth.KeyFrom(ctx)
	limits := g.limitsFor(key)
	want := reservationFor(req)
	res, err := g.deps.Limiter.Reserve(key.ID, limits, want)
	var limited *ratelimit.LimitedError
	var oversized *ratelimit.OversizedError
	switch {
	case errors.As(err, &oversized):
		openai.WriteError(w, http.StatusBadRequest, openai.ErrTypeInvalidRequest,
			fmt.Sprintf("this request would need about %d tokens, more than the key's limit of %d tokens per minute; reduce max_tokens or the prompt",
				oversized.Tokens, oversized.Capacity), "max_tokens", "tokens_exceed_rate_limit")
		return nil, false
	case errors.As(err, &limited):
		setRateLimitHeaders(w.Header(), limited.State)
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(limited.RetryAfter)))
		limit, remaining := limits.RPM, limited.State.RemainingRequests
		if limited.Dimension == "tokens" {
			limit, remaining = limits.TPM, limited.State.RemainingTokens
		}
		openai.WriteError(w, http.StatusTooManyRequests, openai.ErrTypeRateLimit,
			fmt.Sprintf("Rate limit reached for %s on %s per minute: limit %d, remaining %d, requested %d. Please try again in %s.",
				req.Model, limited.Dimension, limit, remaining, limited.Requested, limited.RetryAfter.Round(time.Millisecond)),
			"", "rate_limit_exceeded")
		ev.Status = usage.StatusRateLimited
		ev.Source = usage.SourceEstimated
		ev.LatencyMS = int(time.Since(start).Milliseconds())
		g.record(ctx, ev, nil)
		return nil, false
	case err != nil:
		// Only ErrInvalidLimits, which config and schema validation rule
		// out; treat it as a gateway bug rather than blame the client.
		g.logger.ErrorContext(ctx, "rate limiter rejected limits", slog.String("err", err.Error()))
		openai.WriteError(w, http.StatusInternalServerError, openai.ErrTypeAPI, "rate limiter misconfigured", "", "rate_limiter_error")
		return nil, false
	}
	setRateLimitHeaders(w.Header(), res.State)
	return res, true
}

// limitsFor applies the config defaults to a key's NULL limits.
func (g *Gateway) limitsFor(k store.Key) ratelimit.Limits {
	lim := g.defaultLimits
	if k.RPM != nil {
		lim.RPM = *k.RPM
	}
	if k.TPM != nil {
		lim.TPM = *k.TPM
	}
	return lim
}

// reservationFor estimates a request's token cost upfront: the prompt at
// ~4 chars/token plus the completion ceiling, which the handler has
// already defaulted.
func reservationFor(req *openai.ChatRequest) int {
	chars := 0
	for _, m := range req.Messages {
		chars += len(m.Content)
	}
	n := usage.EstimateBytes(chars)
	switch {
	case req.MaxCompletionTokens != nil:
		n += *req.MaxCompletionTokens
	case req.MaxTokens != nil:
		n += *req.MaxTokens
	}
	return n
}

func setRateLimitHeaders(h http.Header, st ratelimit.State) {
	h.Set("x-ratelimit-limit-requests", strconv.Itoa(st.Limits.RPM))
	h.Set("x-ratelimit-limit-tokens", strconv.Itoa(st.Limits.TPM))
	h.Set("x-ratelimit-remaining-requests", strconv.Itoa(st.RemainingRequests))
	h.Set("x-ratelimit-remaining-tokens", strconv.Itoa(st.RemainingTokens))
	// OpenAI formats reset times as Go durations ("6m0s", "1.5s"), which
	// is also what Duration.String produces.
	h.Set("x-ratelimit-reset-requests", st.ResetRequests.Round(time.Millisecond).String())
	h.Set("x-ratelimit-reset-tokens", st.ResetTokens.Round(time.Millisecond).String())
}

// retryAfterSeconds rounds up to whole seconds, never below 1: the header
// is integer seconds and "0" would invite an immediate retry that fails.
func retryAfterSeconds(d time.Duration) int {
	s := int((d + time.Second - 1) / time.Second)
	return max(s, 1)
}

// event wraps usage.Event so the handler can stamp the attempt loop's
// result on it in one place. The unexported fields are timings at
// nanosecond resolution: the usage row stores milliseconds, which is far
// too coarse to measure the gateway's own overhead.
type event struct {
	usage.Event
	started  time.Time
	upstream time.Duration
	backoff  time.Duration
	embed    time.Duration
	ttft     time.Duration
}

// served records which target ended the loop, the full attempt log, and
// the time the loop spent waiting on upstream.
func (e *event) served(out attemptResult) {
	e.Provider, e.UpstreamModel, e.Attempts = out.target.ProviderName, out.target.UpstreamModel, out.attempts
	e.upstream += out.upstream
	e.backoff += out.backoff
}

// newEvent seeds the usage row with what's known before calling upstream.
func (g *Gateway) newEvent(ctx context.Context, t Target, req *openai.ChatRequest, start time.Time) event {
	ev := event{started: start}
	ev.Event = usage.Event{
		RequestID:     middleware.RequestIDFrom(ctx),
		Model:         req.Model,
		UpstreamModel: t.UpstreamModel,
		Provider:      t.ProviderName,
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
func (g *Gateway) recordFailure(ctx context.Context, ev event, err error, start time.Time, res *ratelimit.Reservation) {
	var unsupported *provider.UnsupportedParamError
	if errors.As(err, &unsupported) {
		res.Reconcile(0)
		return
	}
	ev.Status = usage.StatusError
	if errors.Is(err, context.Canceled) {
		ev.Status = usage.StatusCancelled
	}
	ev.Source = usage.SourceEstimated
	ev.LatencyMS = int(time.Since(start).Milliseconds())
	g.record(ctx, ev, res)
}

// record settles the rate-limit reservation against the tokens the row
// reports (provider-counted or estimated, both count) and then persists
// ev on a context that survives client disconnect: the response is
// already sent, and a cancelled request still consumed tokens.
// context.WithoutCancel keeps the request's values (request_id for the
// log line) but detaches from its cancellation. Failures are logged and
// never affect the response, which is already on the wire.
func (g *Gateway) record(ctx context.Context, ev event, res *ratelimit.Reservation) {
	if res != nil {
		res.Reconcile(ev.PromptTokens + ev.CompletionTokens)
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	wrote := time.Now()
	if err := g.deps.Usage.RecordUsage(rctx, ev.Event); err != nil {
		g.logger.ErrorContext(ctx, "record usage", slog.String("err", err.Error()))
	}
	g.benchLog(ctx, ev, time.Since(wrote))
}

// writeProviderError is the single place provider failures become client
// responses (before any body has been written).
func (g *Gateway) writeProviderError(ctx context.Context, w http.ResponseWriter, err error) {
	status, detail := g.mapProviderError(ctx, err)
	// A final upstream 429 with a hint is passed on, capped at what the
	// gateway itself would have waited, so the client gets an actionable
	// number rather than the raw upstream figure.
	var ue *provider.UpstreamError
	var open *noTargetError
	switch {
	case status == http.StatusTooManyRequests && errors.As(err, &ue) && ue.RetryAfter > 0:
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(min(ue.RetryAfter, g.policy.RetryAfterCap))))
	case errors.As(err, &open):
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(open.retryAfter)))
	}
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
	case errors.Is(err, errNoTargetAvailable):
		g.logger.WarnContext(ctx, "all targets have open circuit breakers")
		return http.StatusServiceUnavailable, detail(openai.ErrTypeAPI, "all upstream providers for this model are temporarily unavailable, retry later", "", "all_upstreams_unavailable")
	}

	g.logger.ErrorContext(ctx, "upstream error",
		slog.String("err", err.Error()),
		slog.Bool("retryable", provider.IsRetryable(err)),
	)
	switch {
	case errors.As(err, &upstream):
		switch upstream.Status {
		case http.StatusTooManyRequests:
			return http.StatusTooManyRequests, detail(openai.ErrTypeRateLimit, "upstream rate limit exceeded, retry later", "", "rate_limit_exceeded")
		case http.StatusUnauthorized, http.StatusForbidden:
			// Our credential, not the client's: never surface as 401.
			return http.StatusInternalServerError, detail(openai.ErrTypeAPI, "gateway is misconfigured for this provider", "", "upstream_auth_error")
		case http.StatusBadRequest:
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
