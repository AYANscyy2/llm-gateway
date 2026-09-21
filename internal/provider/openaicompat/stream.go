package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/sse"
)

// Stream implements provider.StreamProvider with the same contract as the
// Anthropic adapter: it returns once the upstream status is known, and a
// non-2xx is an ordinary error.
func (c *Client) Stream(ctx context.Context, upstreamModel string, req *openai.ChatRequest) (provider.Stream, error) {
	body, err := encodeRequest(upstreamModel, req)
	if err != nil {
		return nil, err
	}
	// Cancelling this derived context is the only way to interrupt a
	// blocked resp.Body.Read; Close and the idle timer both use it.
	ctx, cancel := context.WithCancel(ctx)
	resp, err := c.do(ctx, body, true)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		cancel()
		return nil, upstreamError(resp, raw, c.now())
	}
	return &stream{
		body:         resp.Body,
		reader:       sse.NewReader(resp.Body),
		cancel:       cancel,
		model:        req.Model,
		includeUsage: req.IncludeUsage(),
		idle:         provider.NewIdleTimer(c.requestTimeout, cancel),
	}, nil
}

// stream pulls chunks one at a time. Chunks are already OpenAI-shaped;
// the only rewrites are the model name and the usage chunk, which the
// adapter always requested and forwards only if the client asked.
type stream struct {
	body   io.ReadCloser
	reader *sse.Reader
	cancel context.CancelFunc
	idle   *provider.IdleTimer

	model        string
	includeUsage bool

	usage  provider.UsageReport
	done   bool
	closed bool
}

// streamPayload is one data: line: a chunk or an in-band error.
type streamPayload struct {
	openai.ChatChunk
	Error *json.RawMessage `json:"error"`
}

func (s *stream) Next() (*openai.ChatChunk, error) {
	if s.done {
		return nil, io.EOF
	}
	for {
		ev, err := s.reader.Next()
		if err != nil {
			return nil, s.readError(err)
		}
		s.idle.Touch()
		if ev.Data == "[DONE]" {
			s.done = true
			return nil, io.EOF
		}
		var p streamPayload
		if err := json.Unmarshal([]byte(ev.Data), &p); err != nil {
			return nil, fmt.Errorf("%w: chunk: %v", provider.ErrUpstreamMalformed, err)
		}
		if p.Error != nil {
			return nil, streamError(*p.Error)
		}
		chunk := p.ChatChunk
		chunk.Model = s.model
		if chunk.Usage != nil {
			s.usage = provider.UsageReport{
				PromptTokens: chunk.Usage.PromptTokens, CompletionTokens: chunk.Usage.CompletionTokens,
				PromptReported: true, CompletionReported: true,
			}
			if len(chunk.Choices) == 0 {
				// The usage-only chunk we asked for on the client's behalf.
				if !s.includeUsage {
					continue
				}
				chunk.Choices = []openai.ChunkChoice{}
			}
		}
		return &chunk, nil
	}
}

func (s *stream) readError(err error) error {
	switch {
	case errors.Is(err, io.EOF):
		return fmt.Errorf("%w: stream ended before [DONE]", provider.ErrUpstreamMalformed)
	case s.idle.Fired():
		return fmt.Errorf("%w: no event for %s", provider.ErrUpstreamTimeout, s.idle.Duration())
	case errors.Is(err, context.Canceled):
		return context.Canceled
	default:
		return fmt.Errorf("%w: %v", provider.ErrUpstreamUnavailable, err)
	}
}

// streamError maps an in-band {"error":{...}} event. OpenAI-compatible
// servers use it for overload and rate limits after the 200 is out.
func streamError(raw json.RawMessage) error {
	var e struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &e); err != nil || (e.Type == "" && e.Message == "") {
		return &provider.StreamError{Type: "api_error", Message: "unknown upstream error"}
	}
	typ := e.Type
	if typ == "" {
		typ = e.Code
	}
	retryable := typ == "server_error" || typ == "rate_limit_error" || typ == "api_error" || typ == "overloaded_error"
	return &provider.StreamError{Type: typ, Message: e.Message, Retryable: retryable}
}

func (s *stream) Usage() provider.UsageReport { return s.usage }

// Close cancels the upstream context first so a blocked Read wakes up,
// then closes the body.
func (s *stream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.idle.Stop()
	s.cancel()
	return s.body.Close()
}
