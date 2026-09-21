package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/sse"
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
func (g *Gateway) streamCompletion(ctx context.Context, w http.ResponseWriter, route Route, req *openai.ChatRequest) {
	sp, ok := route.Provider.(provider.StreamProvider)
	if !ok {
		openai.WriteError(w, http.StatusBadRequest, openai.ErrTypeInvalidRequest,
			"streaming is not supported for this model", "stream", "unsupported_parameter")
		return
	}

	st, err := sp.Stream(ctx, route.UpstreamModel, req)
	if err != nil {
		g.writeProviderError(ctx, w, err)
		return
	}
	defer st.Close()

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
			return
		}
		if err != nil {
			g.writeStreamError(ctx, sw, err)
			return
		}
		b, err := json.Marshal(chunk)
		if err != nil {
			g.writeStreamError(ctx, sw, err)
			return
		}
		if err := sw.Send(string(b)); err != nil {
			// Client-side write failure: the client is gone or stalled past
			// the write deadline. Returning cancels upstream via defer Close.
			g.logger.InfoContext(ctx, "stream: client write failed", slog.String("err", err.Error()))
			return
		}
	}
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
