// Package mockprovider is a deterministic stand-in for upstream LLM APIs.
// Behavior is controlled per request via X-Mock-* headers (or the same
// names as query params) so tests can drive every branch without timing
// luck. Phase 1 speaks the Anthropic Messages API, non-streaming only.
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
)

// Handler returns the mock's http.Handler. It's exported so the gateway's
// integration tests can host it in-process with httptest.
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/messages", anthropicMessages)
	return mux
}

type controls struct {
	status       int
	latency      time.Duration
	outputTokens int
	stopReason   string
}

func parseControls(r *http.Request) (controls, error) {
	get := func(h string) string {
		if v := r.Header.Get(h); v != "" {
			return v
		}
		return r.URL.Query().Get(strings.ToLower(h))
	}
	c := controls{outputTokens: 8, stopReason: "end_turn"}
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

func anthropicMessages(w http.ResponseWriter, r *http.Request) {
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

	if c.latency > 0 {
		// Honor client cancellation so a gateway timeout test doesn't leave
		// the mock handler sleeping past the test's end.
		select {
		case <-time.After(c.latency):
		case <-r.Context().Done():
			return
		}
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
