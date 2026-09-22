package cache

import (
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/usage"
)

// Policy is a route's cache configuration.
type Policy struct {
	Enabled                 bool
	Threshold               float64
	TTL                     time.Duration
	AllowNonzeroTemperature bool
}

// BypassHeader is the client's opt-out: "x-llmgw-cache: bypass".
const BypassHeader = "x-llmgw-cache"

// Bypass reasons. They are the expvar keys under bypass.* and appear in
// logs; the client only ever sees "bypass".
const (
	ReasonDisabled = "disabled"
	// ReasonInvalid: the request would be rejected upstream (unsupported
	// field, n != 1, bad role); serving it from the cache would hide that.
	ReasonInvalid     = "invalid_request"
	ReasonHeader      = "header"
	ReasonTemperature = "temperature"
	ReasonOversized   = "oversized"
	ReasonStoreError  = "store_error"
	// ReasonEmbeddingError covers embedding call failures, timeouts and a
	// vector of the wrong dimension.
	ReasonEmbeddingError = "embedding_error"
	ReasonCrossModel     = "cross_model"
	ReasonFinishReason   = "finish_reason"
	ReasonIncomplete     = "incomplete"
	ReasonPartialUsage   = "partial_usage"
	ReasonEmpty          = "empty"
)

// LookupInput is what the lookup-side rules see.
type LookupInput struct {
	Req    *openai.ChatRequest
	Policy Policy
	// Header is the client's x-llmgw-cache request header.
	Header string
	// MaxInputChars is the embedding input limit; longer requests bypass
	// rather than being truncated.
	MaxInputChars int
}

// Eligible applies the lookup-side rules. It returns the bypass reason,
// or "" when the request may be looked up (and, later, written).
func Eligible(in LookupInput) string {
	switch {
	case !in.Policy.Enabled:
		return ReasonDisabled
	case provider.ValidateRequest(in.Req) != nil:
		return ReasonInvalid
	case in.Header == "bypass":
		return ReasonHeader
	case in.Req.Temperature != nil && *in.Req.Temperature > 0 && !in.Policy.AllowNonzeroTemperature:
		return ReasonTemperature
	case InputChars(in.Req) > in.MaxInputChars:
		return ReasonOversized
	}
	return ""
}

// Outcome is what the write-side rules see about how a request ended.
type Outcome struct {
	// CrossModel is true when a fallback serving a different model
	// answered; caching it would keep serving the fallback's answer under
	// the requested name after the primary recovers.
	CrossModel   bool
	Status       usage.Status
	FinishReason string
	// Source is where the token counts came from; an estimated count means
	// the upstream never reported usage and the entry's saved_cost would
	// be a guess.
	Source  usage.Source
	Content string
}

// Writable applies the write-side rules: only a complete, successful,
// fully accounted response from the model the client asked for is stored.
// It returns the reason not to write, or "".
func Writable(o Outcome) string {
	switch {
	case o.CrossModel:
		return ReasonCrossModel
	case o.Status != usage.StatusCompleted:
		return ReasonIncomplete
	case o.FinishReason != "stop":
		return ReasonFinishReason
	case o.Source != usage.SourceProvider:
		return ReasonPartialUsage
	case o.Content == "":
		return ReasonEmpty
	}
	return ""
}
