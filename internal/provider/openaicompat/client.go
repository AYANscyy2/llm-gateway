// Package openaicompat adapts the gateway to any upstream that speaks the
// OpenAI Chat Completions wire format: OpenAI itself, vLLM, the mock. The
// gateway's canonical types are already that shape, so translation is a
// model rename plus validation; the work here is error classification and
// stream handling.
package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
)

// Client implements provider.Provider and provider.StreamProvider.
type Client struct {
	baseURL        string
	apiKey         string
	requestTimeout time.Duration
	http           *http.Client
	now            func() time.Time
}

// New builds a client. requestTimeout bounds a non-streaming call via
// context and, through Transport.ResponseHeaderTimeout, time-to-headers
// on streams; http.Client.Timeout is deliberately unset so long streams
// are never cut by it.
func New(baseURL, apiKey string, requestTimeout time.Duration) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = requestTimeout
	transport.MaxIdleConnsPerHost = 32
	return &Client{
		baseURL:        strings.TrimRight(baseURL, "/"),
		apiKey:         apiKey,
		requestTimeout: requestTimeout,
		http:           &http.Client{Transport: transport},
		now:            time.Now,
	}
}

// ChatCompletion forwards the request under the upstream model name and
// returns the response under the name the client asked for.
func (c *Client) ChatCompletion(ctx context.Context, upstreamModel string, req *openai.ChatRequest) (*openai.ChatResponse, error) {
	body, err := encodeRequest(upstreamModel, req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()

	resp, err := c.do(ctx, body, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, provider.ClassifyTransportError(err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, upstreamError(resp, raw, c.now())
	}
	var out openai.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%w: %v", provider.ErrUpstreamMalformed, err)
	}
	if out.Object != "chat.completion" || len(out.Choices) == 0 {
		return nil, fmt.Errorf("%w: object %q with %d choices", provider.ErrUpstreamMalformed, out.Object, len(out.Choices))
	}
	out.Model = req.Model
	return &out, nil
}

// do sends body to /chat/completions. The caller owns ctx's lifetime.
func (c *Client) do(ctx context.Context, body []byte, stream bool) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("openaicompat: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, provider.ClassifyTransportError(err)
	}
	return resp, nil
}

// encodeRequest validates req under the same rules as the Anthropic
// adapter, then marshals a copy with the upstream model name. Streams
// always ask for a usage chunk; the stream drops it if the client didn't
// want one, so token counts come from the provider either way.
func encodeRequest(upstreamModel string, req *openai.ChatRequest) ([]byte, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	wire := *req
	wire.Model = upstreamModel
	if wire.Stream {
		wire.StreamOptions = &openai.StreamOptions{IncludeUsage: true}
	}
	body, err := json.Marshal(&wire)
	if err != nil {
		return nil, fmt.Errorf("openaicompat: encode request: %w", err)
	}
	return body, nil
}

// validate rejects what the gateway can't honor. Unknown fields were never
// decoded into the struct, so forwarding would silently drop them (see
// DECISIONS #2); tool roles would lose their tool_call_id the same way.
func validate(req *openai.ChatRequest) error {
	if len(req.Unsupported) > 0 {
		return &provider.UnsupportedParamError{Param: req.Unsupported[0], Reason: "not supported by this gateway"}
	}
	if req.StreamOptions != nil && !req.Stream {
		return &provider.UnsupportedParamError{Param: "stream_options", Reason: "only allowed when stream is true"}
	}
	if req.N != nil && *req.N != 1 {
		return &provider.UnsupportedParamError{Param: "n", Reason: "only n=1 is supported"}
	}
	if len(req.Messages) == 0 {
		return &provider.UnsupportedParamError{Param: "messages", Reason: "must contain at least one message"}
	}
	for _, mt := range []struct {
		name string
		v    *int
	}{{"max_tokens", req.MaxTokens}, {"max_completion_tokens", req.MaxCompletionTokens}} {
		if mt.v != nil && *mt.v <= 0 {
			return &provider.UnsupportedParamError{Param: mt.name, Reason: "must be greater than 0"}
		}
	}
	for i, m := range req.Messages {
		switch m.Role {
		case "system", "developer", "user", "assistant":
		case "tool", "function":
			return &provider.UnsupportedParamError{Param: fmt.Sprintf("messages[%d].role", i), Reason: "tool calling is not supported"}
		default:
			return &provider.UnsupportedParamError{Param: fmt.Sprintf("messages[%d].role", i), Reason: fmt.Sprintf("unknown role %q", m.Role)}
		}
	}
	return nil
}

// errorBody is the OpenAI error envelope.
type errorBody struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

func upstreamError(resp *http.Response, raw []byte, now time.Time) error {
	status := resp.StatusCode
	msg := strings.TrimSpace(string(raw))
	var eb errorBody
	if json.Unmarshal(raw, &eb) == nil && eb.Error.Message != "" {
		msg = eb.Error.Type + ": " + eb.Error.Message
	}
	if len(msg) > 512 {
		msg = msg[:512]
	}
	retryable := status == http.StatusTooManyRequests || status/100 == 5
	return &provider.UpstreamError{Status: status, Retryable: retryable, Message: msg, RetryAfter: provider.ParseRetryAfter(resp.Header, now)}
}
