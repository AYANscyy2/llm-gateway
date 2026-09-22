// Package provider defines the interface every upstream adapter implements
// and the error types the gateway uses to map failures to client responses.
package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"llmgw/internal/openai"
)

// Provider is a single upstream that can complete a chat request. It takes
// and returns the gateway's canonical OpenAI-shaped types; translation to
// the upstream's wire format is the implementation's job.
type Provider interface {
	ChatCompletion(ctx context.Context, upstreamModel string, req *openai.ChatRequest) (*openai.ChatResponse, error)
}

// StreamProvider is implemented by upstreams that can stream a response.
type StreamProvider interface {
	// Stream opens the upstream request and returns once the upstream has
	// committed to a 2xx status. Errors before that point are ordinary
	// provider errors and can still become a normal HTTP error response.
	Stream(ctx context.Context, upstreamModel string, req *openai.ChatRequest) (Stream, error)
}

// Stream yields translated chunks one at a time. Next returns io.EOF after
// the upstream signalled a clean end of message; any other error means the
// stream was cut short. Close releases the upstream connection and must be
// called exactly once; it is safe to call after an error.
type Stream interface {
	Next() (*openai.ChatChunk, error)
	// Usage reports what the upstream has said so far about token counts.
	// Valid after any error or EOF; the Reported flags say whether each
	// number came from the provider or is still unknown (zero).
	Usage() UsageReport
	Close() error
}

// UsageReport is a stream's token accounting as reported by the upstream.
type UsageReport struct {
	PromptTokens       int
	CompletionTokens   int
	PromptReported     bool
	CompletionReported bool
}

// StreamError is an error event the upstream sent mid-stream, after its
// HTTP status was already 2xx.
type StreamError struct {
	Type      string
	Message   string
	Retryable bool
}

func (e *StreamError) Error() string {
	return fmt.Sprintf("upstream stream error (%s, retryable=%t): %s", e.Type, e.Retryable, e.Message)
}

// UnsupportedParamError is returned when a request uses a parameter the
// provider (or this phase) cannot honor. The gateway maps it to 400.
type UnsupportedParamError struct {
	Param  string
	Reason string
}

func (e *UnsupportedParamError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("parameter %q is not supported: %s", e.Param, e.Reason)
	}
	return fmt.Sprintf("parameter %q is not supported", e.Param)
}

// UpstreamError is returned when the upstream answered with a non-2xx
// status. Retryable is decided by the adapter (429, 5xx, overloaded).
type UpstreamError struct {
	Status    int
	Retryable bool
	// RetryAfter is the upstream's Retry-After hint, 0 when absent.
	RetryAfter time.Duration
	// Message is the upstream's own error text, safe to log but not
	// necessarily safe to forward verbatim.
	Message string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("upstream status %d (retryable=%t): %s", e.Status, e.Retryable, e.Message)
}

// Sentinel errors for failures that happen before any upstream status exists.
var (
	// ErrUpstreamTimeout: the per-request deadline expired. Retryable.
	ErrUpstreamTimeout = errors.New("upstream timeout")
	// ErrUpstreamUnavailable: connection refused/reset, DNS failure. Retryable.
	ErrUpstreamUnavailable = errors.New("upstream unavailable")
	// ErrUpstreamMalformed: upstream returned 2xx with a body we can't parse. Not retryable.
	ErrUpstreamMalformed = errors.New("upstream returned malformed response")
)

// IsRetryable reports whether err represents a transient upstream failure.
// Phase 1 doesn't retry; the classification is surfaced in logs and used
// by later phases.
func IsRetryable(err error) bool {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ue.Retryable
	}
	var se *StreamError
	if errors.As(err, &se) {
		return se.Retryable
	}
	return errors.Is(err, ErrUpstreamTimeout) || errors.Is(err, ErrUpstreamUnavailable)
}

// Embedding is one vector plus what the upstream charged for it.
type Embedding struct {
	Vector []float32
	Tokens int
}

// Embedder turns text into a vector. Errors are classified exactly like
// chat errors (UpstreamError, the transport sentinels), though the cache
// never retries them: an embedding failure bypasses the cache.
type Embedder interface {
	Embed(ctx context.Context, model string, input string, dims int) (Embedding, error)
}

// ValidateRequest applies the rules every adapter enforces before
// translating: unknown fields, n, stream_options, roles and token
// ceilings. Adapters add their own on top. The cache runs it before a
// lookup so a request that upstream would reject with 400 is never
// answered from the cache instead (its tools or n=2 are not part of the
// cache key, precisely because they are never accepted).
func ValidateRequest(req *openai.ChatRequest) error {
	if len(req.Unsupported) > 0 {
		return &UnsupportedParamError{Param: req.Unsupported[0], Reason: "not supported by this gateway"}
	}
	if req.StreamOptions != nil && !req.Stream {
		return &UnsupportedParamError{Param: "stream_options", Reason: "only allowed when stream is true"}
	}
	if req.N != nil && *req.N != 1 {
		return &UnsupportedParamError{Param: "n", Reason: "only n=1 is supported"}
	}
	if len(req.Messages) == 0 {
		return &UnsupportedParamError{Param: "messages", Reason: "must contain at least one message"}
	}
	for _, mt := range []struct {
		name string
		v    *int
	}{{"max_tokens", req.MaxTokens}, {"max_completion_tokens", req.MaxCompletionTokens}} {
		if mt.v != nil && *mt.v <= 0 {
			return &UnsupportedParamError{Param: mt.name, Reason: "must be greater than 0"}
		}
	}
	for i, m := range req.Messages {
		switch m.Role {
		case "system", "developer", "user", "assistant":
		case "tool", "function":
			return &UnsupportedParamError{Param: fmt.Sprintf("messages[%d].role", i), Reason: "tool calling is not supported"}
		default:
			return &UnsupportedParamError{Param: fmt.Sprintf("messages[%d].role", i), Reason: fmt.Sprintf("unknown role %q", m.Role)}
		}
	}
	return nil
}
