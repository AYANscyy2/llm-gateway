package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/usage"
)

// tryFunc performs one upstream attempt against t with the per-attempt
// request copy. It returns nil once the attempt has produced something the
// handler can commit to (a response, or a stream past its first content).
type tryFunc func(ctx context.Context, t Target, req *openai.ChatRequest) error

// attemptResult is what the loop learned: which target ended it, every
// attempt in order, and the final error (nil on success).
type attemptResult struct {
	target   Target
	attempts []usage.Attempt
	err      error
}

// attempt walks the route's chain. On each target it calls try up to
// Policy.MaxAttempts times, sleeping between retryable failures; a
// failover-only error moves to the next target at once; a fatal error
// ends the loop. The caller has already taken the rate-limit reservation,
// so nothing here touches the limiter: one client request is one
// reservation no matter how many upstream calls it takes.
//
// `continue targets` is a labeled continue: it jumps to the next
// iteration of the outer loop from inside the inner one, which is how Go
// spells "give up on this target" without a flag variable.
func (g *Gateway) attempt(ctx context.Context, route Route, req *openai.ChatRequest, try tryFunc) attemptResult {
	var res attemptResult
targets:
	for _, t := range route.Targets {
		res.target = t
		for n := 1; ; n++ {
			started := time.Now()
			err := try(ctx, t, attemptRequest(t, req))
			res.attempts = append(res.attempts, newAttempt(t, err, time.Since(started)))
			if err == nil {
				res.err = nil
				return res
			}
			res.err = err
			class := provider.Classify(err)
			switch class {
			case provider.Fatal:
				g.logAttempt(ctx, t, n, err, class, "returning error")
				return res
			case provider.FailoverOnly:
				g.logAttempt(ctx, t, n, err, class, "failing over")
				continue targets
			}
			delay, ok := g.policy.Next(n, retryAfterOf(err))
			if !ok {
				g.logAttempt(ctx, t, n, err, class, "attempts exhausted or Retry-After over cap, failing over")
				continue targets
			}
			if dl, has := ctx.Deadline(); has && delay > time.Until(dl) {
				g.logAttempt(ctx, t, n, err, class, "backoff exceeds client deadline, failing over")
				continue targets
			}
			g.logAttempt(ctx, t, n, err, class, "retrying in "+delay.Round(time.Millisecond).String())
			if err := g.deps.Sleeper.Sleep(ctx, delay); err != nil {
				// Client gone (or draining) mid-backoff: stop now, no
				// further upstream calls.
				res.err = err
				return res
			}
		}
	}
	return res
}

// retryAfterOf extracts the upstream's Retry-After hint, if any.
func retryAfterOf(err error) time.Duration {
	var ue *provider.UpstreamError
	if errors.As(err, &ue) {
		return ue.RetryAfter
	}
	return 0
}

// newAttempt summarises one try for the usage row. Outcome is a
// classification token; upstream message text stays in the logs.
func newAttempt(t Target, err error, took time.Duration) usage.Attempt {
	a := usage.Attempt{Provider: t.ProviderName, UpstreamModel: t.UpstreamModel, LatencyMS: int(took.Milliseconds())}
	var ue *provider.UpstreamError
	var se *provider.StreamError
	var up *provider.UnsupportedParamError
	switch {
	case err == nil:
		a.Outcome, a.Status = "ok", http.StatusOK
	case errors.As(err, &ue):
		a.Outcome, a.Status = fmt.Sprintf("status_%d", ue.Status), ue.Status
	case errors.As(err, &se):
		a.Outcome, a.Status = "stream_error", http.StatusOK
	case errors.As(err, &up):
		a.Outcome = "unsupported_param"
	case errors.Is(err, context.Canceled):
		a.Outcome = "cancelled"
	case errors.Is(err, provider.ErrUpstreamTimeout):
		a.Outcome = "timeout"
	case errors.Is(err, provider.ErrUpstreamUnavailable):
		a.Outcome = "unavailable"
	case errors.Is(err, provider.ErrUpstreamMalformed):
		a.Outcome, a.Status = "malformed", http.StatusOK
	default:
		a.Outcome = "error"
	}
	return a
}

// logAttempt records a failed attempt. Credential rejections are the
// operator's problem and are logged at ERROR so they can't hide among
// ordinary upstream noise.
func (g *Gateway) logAttempt(ctx context.Context, t Target, n int, err error, class provider.Class, next string) {
	attrs := []any{
		slog.String("provider", t.ProviderName),
		slog.String("upstream_model", t.UpstreamModel),
		slog.Int("attempt", n),
		slog.String("class", class.String()),
		slog.String("next", next),
		slog.String("err", err.Error()),
	}
	var ue *provider.UpstreamError
	if errors.As(err, &ue) && (ue.Status == http.StatusUnauthorized || ue.Status == http.StatusForbidden) {
		g.logger.ErrorContext(ctx, "upstream rejected the gateway's credentials; check api_key_env for this provider", attrs...)
		return
	}
	if errors.Is(err, context.Canceled) {
		g.logger.InfoContext(ctx, "attempt cancelled", attrs...)
		return
	}
	g.logger.WarnContext(ctx, "upstream attempt failed", attrs...)
}
