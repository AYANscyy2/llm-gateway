// Package usage defines the per-request accounting record and the interface
// the gateway writes it through. The store implements Recorder; tests use
// fakes.
package usage

import "context"

// Status is the outcome of a request from the client's point of view.
type Status string

const (
	StatusCompleted Status = "completed"
	StatusError     Status = "error"
	StatusCancelled Status = "cancelled"
	// StatusRateLimited marks a request the gateway's own limiter rejected;
	// no provider was called and both token counts are zero.
	StatusRateLimited Status = "rate_limited"
	// StatusCacheHit marks a request served from the response cache; no
	// provider was called, both token counts are zero, and SavedCostNanoUSD
	// is what the upstream call would have cost.
	StatusCacheHit Status = "cache_hit"
)

// Source says where the token counts came from.
type Source string

const (
	SourceProvider  Source = "provider"
	SourceEstimated Source = "estimated"
)

// Event is one usage row.
type Event struct {
	RequestID        string
	APIKeyID         int64
	Model            string
	UpstreamModel    string
	Provider         string
	Stream           bool
	Status           Status
	FinishReason     string
	PromptTokens     int
	CompletionTokens int
	Source           Source
	LatencyMS        int
	TTFTMS           *int
	// Attempts is every upstream try in order; the last one is the one
	// that produced the response (or the final error). Provider and
	// UpstreamModel above always describe that last attempt. Empty when
	// no upstream was called.
	Attempts []Attempt
	// CacheResult is the x-llmgw-cache header value ("exact-hit",
	// "semantic-hit", "miss", "bypass"); empty when the request never
	// reached the cache step.
	CacheResult string
	// CacheSimilarity is set on semantic hits only.
	CacheSimilarity *float64
	// CostNanoUSD is what the serving upstream charged for this row's
	// tokens at its configured price; zero when nothing was priced.
	CostNanoUSD int64
	// SavedCostNanoUSD is, on a cache hit, the cost of the original call.
	SavedCostNanoUSD int64
	// EmbeddingTokens and EmbeddingCostNanoUSD account for the embedding
	// call made on behalf of this request, if any.
	EmbeddingTokens      int
	EmbeddingCostNanoUSD int64
}

// Attempt is one upstream call. Outcome is a short classification token
// ("ok", "status_503", "timeout", ...), never upstream message text.
type Attempt struct {
	Provider      string `json:"provider"`
	UpstreamModel string `json:"upstream_model"`
	Outcome       string `json:"outcome"`
	Status        int    `json:"status,omitempty"`
	LatencyMS     int    `json:"latency_ms"`
}

// Recorder persists events.
type Recorder interface {
	RecordUsage(ctx context.Context, ev Event) error
}

// Estimate approximates tokens from text when the provider reported none:
// ~4 characters per token, rounded up. It exists only so a cut-off stream
// is billed *something*, and every use is flagged SourceEstimated.
func Estimate(text string) int {
	return EstimateBytes(len(text))
}

// EstimateBytes is Estimate for callers that only kept a byte count.
func EstimateBytes(n int) int {
	return (n + 3) / 4
}

// Price is a list price in integer nano-USD per token (1e-9 USD), so that
// cost arithmetic is exact: no float accumulation, no NUMERIC scanning.
// $2.50 per million input tokens is InputNanoUSD = 2500.
type Price struct {
	InputNanoUSD  int64
	OutputNanoUSD int64
}

// Cost prices a token count.
func (p Price) Cost(prompt, completion int) int64 {
	return p.InputNanoUSD*int64(prompt) + p.OutputNanoUSD*int64(completion)
}
