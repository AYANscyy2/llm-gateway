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
