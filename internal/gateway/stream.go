package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/ratelimit"
	"llmgw/internal/sse"
	"llmgw/internal/usage"
)

// streamCompletion serves stream:true. It runs synchronously in the handler
// goroutine as a pull loop: read one upstream event, write one client
// event, flush, repeat. No producer goroutine and no channel, so
// backpressure and cancellation both come for free from the two blocking
// I/O calls sharing r.Context().
//
// Commit point: everything before sw.WriteHeader can still become a normal
// JSON error with a real status. After it, the client has a 200 and an
// open event stream; failures are reported as an in-band error event and
// the stream is closed without [DONE].
func (g *Gateway) streamCompletion(ctx context.Context, w http.ResponseWriter, target Target, req *openai.ChatRequest, start time.Time, ev usage.Event, res *ratelimit.Reservation) {
	sp, ok := target.Provider.(provider.StreamProvider)
	if !ok {
		res.Reconcile(0)
		openai.WriteError(w, http.StatusBadRequest, openai.ErrTypeInvalidRequest,
			"streaming is not supported for this model", "stream", "unsupported_parameter")
		return
	}

	st, err := sp.Stream(ctx, target.UpstreamModel, attemptRequest(target, req))
	if err != nil {
		g.writeProviderError(ctx, w, err)
		g.recordFailure(ctx, ev, err, start, res)
		return
	}
	defer st.Close()

	// acct collects what the usage row needs from the loop below. The
	// deferred recordStream runs on every exit, so a client-cancelled
	// stream reconciles its reservation just like a completed one.
	acct := streamAccounting{}
	defer func() { g.recordStream(ctx, ev, st, acct, start, res) }()

	sw := sse.NewWriter(w, g.writeTimeout)
	if err := sw.WriteHeader(http.StatusOK); err != nil {
		g.logger.WarnContext(ctx, "stream: write headers", slog.String("err", err.Error()))
		return
	}

	for {
		chunk, err := st.Next()
		if errors.Is(err, io.EOF) {
			if err := sw.Done(); err != nil {
				g.logger.WarnContext(ctx, "stream: write [DONE]", slog.String("err", err.Error()))
			}
			acct.status = usage.StatusCompleted
			return
		}
		if err != nil {
			acct.err = err
			g.writeStreamError(ctx, sw, err)
			return
		}
		b, err := json.Marshal(chunk)
		if err != nil {
			acct.err = err
			g.writeStreamError(ctx, sw, err)
			return
		}
		if err := sw.Send(string(b)); err != nil {
			// Client-side write failure: the client is gone or stalled past
			// the write deadline. Returning cancels upstream via defer Close.
			g.logger.InfoContext(ctx, "stream: client write failed", slog.String("err", err.Error()))
			acct.err = context.Canceled
			return
		}
		acct.observe(chunk, start)
	}
}

// streamAccounting is what the loop learns that the provider's UsageReport
// doesn't cover: when the first chunk went out, how much text was emitted
// (for the estimate fallback), and how the stream ended.
type streamAccounting struct {
	ttft         time.Duration
	emitted      int // bytes of content delivered to the client
	finishReason string
	status       usage.Status
	err          error
}

func (a *streamAccounting) observe(c *openai.ChatChunk, start time.Time) {
	if a.ttft == 0 {
		a.ttft = time.Since(start)
	}
	for _, ch := range c.Choices {
		if ch.Delta.Content != nil {
			a.emitted += len(*ch.Delta.Content)
		}
		if ch.FinishReason != nil {
			a.finishReason = *ch.FinishReason
		}
	}
}

// recordStream builds the usage row for a stream that got past the commit
// point. Provider-reported counts win; anything the upstream never told us
// is estimated from the text we actually delivered and flagged as such.
func (g *Gateway) recordStream(ctx context.Context, ev usage.Event, st provider.Stream, acct streamAccounting, start time.Time, res *ratelimit.Reservation) {
	var unsupported *provider.UnsupportedParamError
	if errors.As(acct.err, &unsupported) {
		res.Reconcile(0)
		return
	}
	switch {
	case acct.status == usage.StatusCompleted:
		ev.Status = usage.StatusCompleted
	case errors.Is(acct.err, context.Canceled):
		ev.Status = usage.StatusCancelled
	default:
		ev.Status = usage.StatusError
	}
	rep := st.Usage()
	ev.PromptTokens, ev.CompletionTokens = rep.PromptTokens, rep.CompletionTokens
	ev.Source = usage.SourceProvider
	if !rep.CompletionReported {
		ev.CompletionTokens = usage.EstimateBytes(acct.emitted)
		ev.Source = usage.SourceEstimated
	}
	if !rep.PromptReported {
		ev.Source = usage.SourceEstimated
	}
	ev.FinishReason = acct.finishReason
	ev.LatencyMS = int(time.Since(start).Milliseconds())
	if acct.ttft > 0 {
		ms := int(acct.ttft.Milliseconds())
		ev.TTFTMS = &ms
	}
	g.record(ctx, ev, res)
}

// writeStreamError emits an OpenAI-shaped error as an SSE event. The HTTP
// status is already 200, so the mapped status is carried in the log only.
func (g *Gateway) writeStreamError(ctx context.Context, sw *sse.Writer, err error) {
	status, detail := g.mapProviderError(ctx, err)
	// If ctx is already cancelled the client is gone (or we are draining);
	// the Send below is best-effort and its failure is expected.
	g.logger.InfoContext(ctx, "stream: terminated with error", slog.Int("mapped_status", status))
	b, _ := json.Marshal(openai.ErrorBody{Error: detail})
	if werr := sw.Send(string(b)); werr != nil {
		g.logger.InfoContext(ctx, "stream: error event not delivered", slog.String("err", werr.Error()))
	}
}
