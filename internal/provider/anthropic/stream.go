package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/sse"
)

// Stream implements provider.StreamProvider. It returns after the upstream
// status line is in hand: a non-2xx is returned as an ordinary error so the
// gateway can still answer with a JSON error and a real status code.
func (c *Client) Stream(ctx context.Context, upstreamModel string, req *openai.ChatRequest) (provider.Stream, error) {
	areq, err := TranslateRequest(upstreamModel, req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(areq)
	if err != nil {
		return nil, fmt.Errorf("anthropic: encode request: %w", err)
	}

	// The stream's lifetime is bound to this derived context. Cancelling it
	// (Close, idle timeout) makes any blocked resp.Body.Read return, which is
	// the only way to interrupt a read on a net/http body.
	ctx, cancel := context.WithCancel(ctx)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("anthropic: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("x-api-key", c.apiKey)
	httpReq.Header.Set("anthropic-version", apiVersion)

	// No overall deadline here: a stream may legitimately run for minutes.
	// Transport.ResponseHeaderTimeout bounds time-to-headers and the idle
	// timer below bounds time between events.
	resp, err := c.http.Do(httpReq)
	if err != nil {
		cancel()
		return nil, classifyTransportError(err)
	}
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		cancel()
		return nil, upstreamError(resp.StatusCode, raw)
	}

	s := &stream{
		body:         resp.Body,
		reader:       sse.NewReader(resp.Body),
		cancel:       cancel,
		model:        req.Model,
		includeUsage: req.IncludeUsage(),
		idle:         c.requestTimeout,
		now:          c.now,
	}
	s.armIdle()
	return s, nil
}

// stream translates Anthropic events into OpenAI chunks, pulled one at a
// time by the caller. It holds no buffered chunks beyond the ones a single
// upstream event expands to (message_delta → finish chunk + usage chunk).
type stream struct {
	body   io.ReadCloser
	reader *sse.Reader
	cancel context.CancelFunc

	model        string
	includeUsage bool
	idle         time.Duration
	idleTimer    *time.Timer
	idleFired    atomic.Bool
	now          func() time.Time

	id      string
	created int64
	usage   provider.UsageReport
	pending []*openai.ChatChunk
	done    bool
	closed  bool
}

// armIdle (re)starts the between-events timer. If it fires, the context is
// cancelled and the next Read fails; Next reports that as a timeout. The
// timer callback runs on a runtime-managed goroutine and only calls cancel,
// so there is nothing to leak.
func (s *stream) armIdle() {
	if s.idle <= 0 {
		return
	}
	if s.idleTimer == nil {
		s.idleTimer = time.AfterFunc(s.idle, func() {
			s.idleFired.Store(true)
			s.cancel()
		})
		return
	}
	s.idleTimer.Reset(s.idle)
}

func (s *stream) Next() (*openai.ChatChunk, error) {
	if len(s.pending) > 0 {
		ch := s.pending[0]
		s.pending = s.pending[1:]
		return ch, nil
	}
	if s.done {
		return nil, io.EOF
	}
	for {
		ev, err := s.reader.Next()
		if err != nil {
			return nil, s.readError(err)
		}
		s.armIdle()
		chunk, err := s.translate(ev)
		if err != nil {
			return nil, err
		}
		if chunk != nil {
			return chunk, nil
		}
		if s.done {
			return nil, io.EOF
		}
	}
}

func (s *stream) readError(err error) error {
	switch {
	case errors.Is(err, io.EOF):
		return fmt.Errorf("%w: stream ended before message_stop", provider.ErrUpstreamMalformed)
	case s.idleFired.Load():
		// Our own idle timer cancelled the context: a timeout, not a caller
		// cancellation.
		return fmt.Errorf("%w: no event for %s", provider.ErrUpstreamTimeout, s.idle)
	case errors.Is(err, context.Canceled):
		return context.Canceled
	default:
		return fmt.Errorf("%w: %v", provider.ErrUpstreamUnavailable, err)
	}
}

// translate maps one upstream event to zero or one chunk, queuing extras
// in pending. Returning (nil, nil) means "nothing for the client".
func (s *stream) translate(ev sse.Event) (*openai.ChatChunk, error) {
	var e streamEvent
	if err := json.Unmarshal([]byte(ev.Data), &e); err != nil {
		return nil, fmt.Errorf("%w: event %q: %v", provider.ErrUpstreamMalformed, ev.Name, err)
	}
	typ := e.Type
	if typ == "" {
		typ = ev.Name
	}
	switch typ {
	case "message_start":
		if e.Message == nil {
			return nil, fmt.Errorf("%w: message_start without message", provider.ErrUpstreamMalformed)
		}
		s.id = "chatcmpl-" + strings.TrimPrefix(e.Message.ID, "msg_")
		s.created = s.now().Unix()
		s.usage.PromptTokens = e.Message.Usage.InputTokens
		s.usage.PromptReported = true
		empty := ""
		return s.chunk(openai.ChunkChoice{Delta: openai.ChunkDelta{Role: "assistant", Content: &empty}}), nil

	case "content_block_delta":
		if e.Delta == nil || e.Delta.Type != "text_delta" {
			return nil, nil
		}
		text := e.Delta.Text
		return s.chunk(openai.ChunkChoice{Delta: openai.ChunkDelta{Content: &text}}), nil

	case "message_delta":
		if e.Usage != nil {
			s.usage.CompletionTokens = e.Usage.OutputTokens
			s.usage.CompletionReported = true
		}
		reason := "stop"
		if e.Delta != nil {
			reason = finishReason(e.Delta.StopReason)
		}
		fin := s.chunk(openai.ChunkChoice{FinishReason: &reason})
		if s.includeUsage {
			s.pending = append(s.pending, &openai.ChatChunk{
				ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model,
				Choices: []openai.ChunkChoice{},
				Usage: &openai.Usage{
					PromptTokens:     s.usage.PromptTokens,
					CompletionTokens: s.usage.CompletionTokens,
					TotalTokens:      s.usage.PromptTokens + s.usage.CompletionTokens,
				},
			})
		}
		return fin, nil

	case "message_stop":
		s.done = true
		return nil, nil

	case "error":
		if e.Error == nil {
			return nil, &provider.StreamError{Type: "api_error", Message: "unknown upstream error"}
		}
		retryable := e.Error.Type == "overloaded_error" || e.Error.Type == "rate_limit_error" || e.Error.Type == "api_error"
		return nil, &provider.StreamError{Type: e.Error.Type, Message: e.Error.Message, Retryable: retryable}

	default:
		// ping, content_block_start, content_block_stop, and anything new.
		return nil, nil
	}
}

func (s *stream) chunk(choice openai.ChunkChoice) *openai.ChatChunk {
	choice.Index = 0
	return &openai.ChatChunk{
		ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model,
		Choices: []openai.ChunkChoice{choice},
	}
}

func (s *stream) Usage() provider.UsageReport { return s.usage }

// Close cancels the upstream context and closes the body. Cancelling first
// means a body blocked in Read wakes up instead of Close waiting on it.
func (s *stream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	s.cancel()
	return s.body.Close()
}
