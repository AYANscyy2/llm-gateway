package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"llmgw/internal/cache"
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
// Commit point: the first content-bearing chunk from upstream. Until then
// no byte has reached the client, so any failure (connect, status, an
// error event after the role chunk) can still fail over or become a JSON
// error with a real status. After sw.WriteHeader the client has a 200 and
// an open event stream; failures are reported as an in-band error event
// and the stream is closed without [DONE]. There is never a second
// upstream call after commit.
func (g *Gateway) streamCompletion(ctx context.Context, w http.ResponseWriter, route Route, req *openai.ChatRequest, start time.Time, ev event, res *ratelimit.Reservation, lookup cache.Result) {
	var st provider.Stream
	var held []*openai.ChatChunk
	out := g.attempt(ctx, route, req, func(ctx context.Context, t Target, areq *openai.ChatRequest) error {
		sp, ok := t.Provider.(provider.StreamProvider)
		if !ok {
			return &provider.UnsupportedParamError{Param: "stream", Reason: "streaming is not supported for this model"}
		}
		s, err := sp.Stream(ctx, t.UpstreamModel, areq)
		if err != nil {
			return err
		}
		pending, err := pullToFirstContent(s)
		if err != nil {
			s.Close()
			return err
		}
		st, held = s, pending
		return nil
	})
	ev.served(out)
	setAttemptHeaders(w.Header(), out.target, len(out.attempts))
	if out.err != nil {
		g.writeProviderError(ctx, w, out.err)
		g.recordFailure(ctx, ev, out.err, start, res)
		return
	}
	defer st.Close()

	// acct collects what the usage row needs from the loop below. The
	// deferred recordStream runs on every exit, so a client-cancelled
	// stream reconciles its reservation just like a completed one.
	// The full text is kept only when the response could be cached; an
	// ineligible stream is not buffered at all.
	acct := streamAccounting{collect: lookup.Tier == cache.Miss}
	defer func() { g.recordStream(ctx, ev, st, acct, start, res, route, lookup, out.target) }()

	sw := sse.NewWriter(w, g.writeTimeout)
	if err := sw.WriteHeader(http.StatusOK); err != nil {
		g.logger.WarnContext(ctx, "stream: write headers", slog.String("err", err.Error()))
		return
	}
	for _, chunk := range held {
		if !g.sendChunk(ctx, sw, chunk, &acct, start) {
			return
		}
	}

	for {
		pull := time.Now()
		chunk, err := st.Next()
		acct.upstream += time.Since(pull)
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
		if !g.sendChunk(ctx, sw, chunk, &acct, start) {
			return
		}
	}
}

// pullToFirstContent reads from a freshly opened stream until it has
// something worth committing to: a chunk with content, a finish reason,
// or usage. At most one preceding chunk (the role announcement both
// providers send first) is held, so the commit is delayed by exactly the
// events that carry no tokens and nothing is buffered beyond that. A
// stream that ends or fails before then is reported as an error the
// attempt loop can classify.
func pullToFirstContent(s provider.Stream) ([]*openai.ChatChunk, error) {
	var held []*openai.ChatChunk
	for {
		c, err := s.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: stream ended before any content", provider.ErrUpstreamMalformed)
		}
		if err != nil {
			return nil, err
		}
		held = append(held, c)
		if contentBearing(c) || len(held) > 1 {
			return held, nil
		}
	}
}

func contentBearing(c *openai.ChatChunk) bool {
	if c.Usage != nil {
		return true
	}
	for _, ch := range c.Choices {
		if ch.FinishReason != nil || (ch.Delta.Content != nil && *ch.Delta.Content != "") {
			return true
		}
	}
	return false
}

// sendChunk writes one chunk; false means the stream is over (the error
// event has been written or the client is gone) and acct is filled in.
func (g *Gateway) sendChunk(ctx context.Context, sw *sse.Writer, chunk *openai.ChatChunk, acct *streamAccounting, start time.Time) bool {
	b, err := json.Marshal(chunk)
	if err != nil {
		acct.err = err
		g.writeStreamError(ctx, sw, err)
		return false
	}
	if err := sw.Send(string(b)); err != nil {
		// Client-side write failure: the client is gone or stalled past
		// the write deadline. Returning cancels upstream via defer Close.
		g.logger.InfoContext(ctx, "stream: client write failed", slog.String("err", err.Error()))
		acct.err = context.Canceled
		return false
	}
	acct.observe(chunk, start)
	return true
}

// streamAccounting is what the loop learns that the provider's UsageReport
// doesn't cover: when the first chunk went out, how much text was emitted
// (for the estimate fallback), and how the stream ended.
type streamAccounting struct {
	ttft    time.Duration
	emitted int // bytes of content delivered to the client
	// upstream is the time the pull loop spent blocked in Stream.Next,
	// i.e. waiting for the provider. The rest of the loop's wall time is
	// the gateway's own work plus the client write; see bench.go.
	upstream     time.Duration
	finishReason string
	status       usage.Status
	err          error
	// collect keeps the delivered text in content, for the cache write.
	collect bool
	content strings.Builder
}

func (a *streamAccounting) observe(c *openai.ChatChunk, start time.Time) {
	if a.ttft == 0 {
		a.ttft = time.Since(start)
	}
	for _, ch := range c.Choices {
		if ch.Delta.Content != nil {
			a.emitted += len(*ch.Delta.Content)
			if a.collect {
				a.content.WriteString(*ch.Delta.Content)
			}
		}
		if ch.FinishReason != nil {
			a.finishReason = *ch.FinishReason
		}
	}
}

// recordStream builds the usage row for a stream that got past the commit
// point. Provider-reported counts win; anything the upstream never told us
// is estimated from the text we actually delivered and flagged as such.
func (g *Gateway) recordStream(ctx context.Context, ev event, st provider.Stream, acct streamAccounting, start time.Time, res *ratelimit.Reservation, route Route, lookup cache.Result, t Target) {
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
	ev.CostNanoUSD = t.Price.Cost(ev.PromptTokens, ev.CompletionTokens)
	ev.LatencyMS = int(time.Since(start).Milliseconds())
	// The attempt loop already accounted for opening the stream and
	// pulling to the first content chunk; this adds the rest of the pulls.
	ev.upstream += acct.upstream
	ev.ttft = acct.ttft
	if acct.ttft > 0 {
		ms := int(acct.ttft.Milliseconds())
		ev.TTFTMS = &ms
	}
	g.record(ctx, ev, res)
	if !acct.collect {
		return
	}
	// Reassemble the completion the client saw so a later identical
	// request, streaming or not, can be served from it.
	content := acct.content.String()
	resp := &openai.ChatResponse{
		Object: "chat.completion", Model: t.servedModel(ev.Model),
		Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: content}, FinishReason: ev.FinishReason}},
		Usage:   openai.Usage{PromptTokens: ev.PromptTokens, CompletionTokens: ev.CompletionTokens, TotalTokens: ev.PromptTokens + ev.CompletionTokens},
	}
	g.cacheWrite(ctx, route, lookup, t, ev, resp, content)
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
