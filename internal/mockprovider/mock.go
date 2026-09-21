// Package mockprovider is a deterministic stand-in for upstream LLM APIs.
// Behavior is controlled per request via X-Mock-* headers (or the same
// names as query params) so tests can drive every branch without timing
// luck. It speaks the Anthropic Messages API (/v1/messages) and the OpenAI
// Chat Completions API (/v1/chat/completions), streaming and not.
package mockprovider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Control headers. Query params of the same name (lowercased, dashes kept)
// are accepted as a fallback for curl convenience.
const (
	HeaderStatus       = "X-Mock-Status"        // force this HTTP status with a provider-shaped error body
	HeaderLatency      = "X-Mock-Latency"       // sleep this long (time.ParseDuration) before responding
	HeaderOutputTokens = "X-Mock-Output-Tokens" // number of words to emit; also reported as output_tokens
	HeaderStopReason   = "X-Mock-Stop-Reason"   // end_turn (default) | max_tokens | stop_sequence

	HeaderTTFT       = "X-Mock-TTFT"        // streaming: delay before the first content delta
	HeaderChunkDelay = "X-Mock-Chunk-Delay" // streaming: delay between content deltas
	HeaderFailAfter  = "X-Mock-Fail-After"  // streaming: emit an error event after this many content deltas
)

// Options configure a mock instance. All fields are optional.
type Options struct {
	// OnCancel is called when a request's context is cancelled while the
	// mock is still working on it (mid-sleep or mid-stream). Tests use it to
	// prove that client disconnects and gateway shutdown reach upstream.
	OnCancel func(r *http.Request)
}

// Mock is a configured mock provider.
type Mock struct {
	opts Options
}

// New builds a mock with the given options.
func New(opts Options) *Mock { return &Mock{opts: opts} }

// Handler returns a mock with default options. It's exported so the
// gateway's integration tests can host it in-process with httptest.
func Handler() http.Handler { return New(Options{}).Handler() }

// Handler returns the mock's http.Handler.
func (m *Mock) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/messages", m.anthropicMessages)
	mux.HandleFunc("POST /v1/chat/completions", m.openaiChatCompletions)
	return mux
}

// waitLatency sleeps d unless the client goes away first, in which case
// it reports the cancellation and returns false. Honoring cancellation
// keeps a gateway timeout test from leaving the handler asleep past the
// test's end.
func (m *Mock) waitLatency(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	select {
	case <-time.After(d):
		return true
	case <-r.Context().Done():
		m.cancelled(r)
		return false
	}
}

func (m *Mock) cancelled(r *http.Request) {
	if m.opts.OnCancel != nil {
		m.opts.OnCancel(r)
	}
}

type controls struct {
	status       int
	latency      time.Duration
	outputTokens int
	stopReason   string
	ttft         time.Duration
	chunkDelay   time.Duration
	failAfter    int // -1 = never
}

func parseControls(r *http.Request) (controls, error) {
	get := func(h string) string {
		if v := r.Header.Get(h); v != "" {
			return v
		}
		return r.URL.Query().Get(strings.ToLower(h))
	}
	c := controls{outputTokens: 8, stopReason: "end_turn", failAfter: -1}
	if v := get(HeaderStatus); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 100 || n > 599 {
			return c, fmt.Errorf("%s: invalid status %q", HeaderStatus, v)
		}
		c.status = n
	}
	if v := get(HeaderLatency); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return c, fmt.Errorf("%s: invalid duration %q", HeaderLatency, v)
		}
		c.latency = d
	}
	if v := get(HeaderOutputTokens); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return c, fmt.Errorf("%s: invalid count %q", HeaderOutputTokens, v)
		}
		c.outputTokens = n
	}
	for _, d := range []struct {
		h   string
		dst *time.Duration
	}{{HeaderTTFT, &c.ttft}, {HeaderChunkDelay, &c.chunkDelay}} {
		if v := get(d.h); v != "" {
			dur, err := time.ParseDuration(v)
			if err != nil || dur < 0 {
				return c, fmt.Errorf("%s: invalid duration %q", d.h, v)
			}
			*d.dst = dur
		}
	}
	if v := get(HeaderFailAfter); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return c, fmt.Errorf("%s: invalid count %q", HeaderFailAfter, v)
		}
		c.failAfter = n
	}
	if v := get(HeaderStopReason); v != "" {
		switch v {
		case "end_turn", "max_tokens", "stop_sequence":
			c.stopReason = v
		default:
			return c, fmt.Errorf("%s: invalid value %q", HeaderStopReason, v)
		}
	}
	return c, nil
}

// --- Anthropic wire shapes (only what the mock needs) ---

type anthropicRequest struct {
	Model     string          `json:"model"`
	MaxTokens int             `json:"max_tokens"`
	System    string          `json:"system,omitempty"`
	Messages  []anthropicTurn `json:"messages"`
	Stream    bool            `json:"stream"`
}

type anthropicTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicResponse struct {
	ID           string           `json:"id"`
	Type         string           `json:"type"`
	Role         string           `json:"role"`
	Model        string           `json:"model"`
	Content      []anthropicBlock `json:"content"`
	StopReason   string           `json:"stop_reason"`
	StopSequence *string          `json:"stop_sequence"`
	Usage        anthropicUsage   `json:"usage"`
}

type anthropicBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

func anthropicError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": typ, "message": msg},
	})
}

func (m *Mock) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	c, err := parseControls(r)
	if err != nil {
		anthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if r.Header.Get("x-api-key") == "" {
		anthropicError(w, http.StatusUnauthorized, "authentication_error", "missing x-api-key")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		anthropicError(w, http.StatusBadRequest, "invalid_request_error", "read body: "+err.Error())
		return
	}
	var req anthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		anthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid json: "+err.Error())
		return
	}
	if req.MaxTokens <= 0 {
		anthropicError(w, http.StatusBadRequest, "invalid_request_error", "max_tokens: must be greater than 0")
		return
	}
	if len(req.Messages) == 0 {
		anthropicError(w, http.StatusBadRequest, "invalid_request_error", "messages: at least one message is required")
		return
	}

	if !m.waitLatency(r, c.latency) {
		return
	}

	if c.status != 0 {
		typ := "api_error"
		switch c.status {
		case http.StatusTooManyRequests:
			typ = "rate_limit_error"
		case http.StatusServiceUnavailable, 529:
			typ = "overloaded_error"
		case http.StatusBadRequest:
			typ = "invalid_request_error"
		}
		anthropicError(w, c.status, typ, fmt.Sprintf("forced status %d", c.status))
		return
	}

	// Deterministic output: N words, so token count == word count.
	words := make([]string, c.outputTokens)
	for i := range words {
		words[i] = fmt.Sprintf("tok%d", i)
	}
	if req.Stream {
		m.streamAnthropic(w, r, c, req, words)
		return
	}
	resp := anthropicResponse{
		ID:         "msg_mock_" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Type:       "message",
		Role:       "assistant",
		Model:      req.Model,
		Content:    []anthropicBlock{{Type: "text", Text: strings.Join(words, " ")}},
		StopReason: c.stopReason,
		Usage: anthropicUsage{
			InputTokens:  inputTokens(req),
			OutputTokens: c.outputTokens,
		},
	}
	if c.stopReason == "stop_sequence" {
		s := "STOP"
		resp.StopSequence = &s
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// inputTokens is a crude word count over system + messages. It only needs to
// be deterministic and monotonic in prompt size.
func inputTokens(req anthropicRequest) int {
	n := len(strings.Fields(req.System))
	for _, m := range req.Messages {
		n += len(strings.Fields(m.Content))
	}
	return n
}
