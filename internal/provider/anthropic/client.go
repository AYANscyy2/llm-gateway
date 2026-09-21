package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
)

const apiVersion = "2023-06-01"

// Client implements provider.Provider against the Anthropic Messages API.
type Client struct {
	baseURL        string
	apiKey         string
	requestTimeout time.Duration
	http           *http.Client
	now            func() time.Time
}

// New builds a client. requestTimeout bounds each ChatCompletion call via
// context, not http.Client.Timeout, so the same transport can later serve
// long-lived streams.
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

// ChatCompletion translates, calls upstream, and translates back.
func (c *Client) ChatCompletion(ctx context.Context, upstreamModel string, req *openai.ChatRequest) (*openai.ChatResponse, error) {
	areq, err := TranslateRequest(upstreamModel, req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(areq)
	if err != nil {
		return nil, fmt.Errorf("anthropic: encode request: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("anthropic: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", c.apiKey)
	httpReq.Header.Set("anthropic-version", apiVersion)

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, classifyTransportError(err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, classifyTransportError(err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, upstreamError(resp.StatusCode, raw)
	}
	var aresp Response
	if err := json.Unmarshal(raw, &aresp); err != nil || aresp.Type != "message" {
		return nil, fmt.Errorf("%w: %v", provider.ErrUpstreamMalformed, err)
	}
	return TranslateResponse(req.Model, c.now(), &aresp), nil
}

func classifyTransportError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %v", provider.ErrUpstreamTimeout, err)
	case errors.Is(err, context.Canceled):
		// Client went away or server is draining; propagate as-is so the
		// gateway can tell it apart from an upstream fault.
		return err
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%w: %v", provider.ErrUpstreamTimeout, err)
	}
	return fmt.Errorf("%w: %v", provider.ErrUpstreamUnavailable, err)
}

func upstreamError(status int, raw []byte) error {
	msg := strings.TrimSpace(string(raw))
	var er ErrorResponse
	if json.Unmarshal(raw, &er) == nil && er.Error.Message != "" {
		msg = er.Error.Type + ": " + er.Error.Message
	}
	if len(msg) > 512 {
		msg = msg[:512]
	}
	retryable := status == http.StatusTooManyRequests || status == 529 || status/100 == 5
	return &provider.UpstreamError{Status: status, Retryable: retryable, Message: msg}
}
