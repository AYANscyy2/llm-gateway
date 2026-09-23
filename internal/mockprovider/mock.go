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
	"sync"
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

	HeaderRetryAfter = "X-Mock-Retry-After" // with X-Mock-Status: value for the Retry-After response header
	HeaderDrop       = "X-Mock-Drop"        // before-headers | after-headers: close the connection there
)

// Drop modes for HeaderDrop.
const (
	DropBeforeHeaders = "before-headers"
	DropAfterHeaders  = "after-headers"
)

// Options configure a mock instance. All fields are optional.
type Options struct {
	// OnCancel is called when a request's context is cancelled while the
	// mock is still working on it (mid-sleep or mid-stream). Tests use it to
	// prove that client disconnects and gateway shutdown reach upstream.
	OnCancel func(r *http.Request)
}

// Mock is a configured mock provider. Scripts and call counts are keyed by
// upstream model name, the one request attribute a gateway forwards, so a
// test (or the smoke script, via /mock/scripts) can say "fail the next two
// calls for model X, then succeed" without touching gateway headers.
type Mock struct {
	opts    Options
	mu      sync.Mutex
	scripts map[string][]map[string]string
	calls   map[string]int
	// defaults are control headers applied to every call for a model that
	// has no script step pending. Scripts are finite and consumed one per
	// call, which suits a test asserting a sequence; a benchmark needs
	// "every call for this model takes 25ms" to hold for minutes, and the
	// gateway never forwards a client's headers upstream, so there is no
	// other way for a load generator to set it.
	defaults map[string]map[string]string
}

// New builds a mock with the given options.
func New(opts Options) *Mock {
	return &Mock{opts: opts, scripts: map[string][]map[string]string{}, calls: map[string]int{}, defaults: map[string]map[string]string{}}
}

// SetDefaults installs control headers for every future call naming model.
// An empty (or nil) map clears them. It replaces any previous defaults.
func (m *Mock) SetDefaults(model string, hdrs map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(hdrs) == 0 {
		delete(m.defaults, model)
		return
	}
	cp := make(map[string]string, len(hdrs))
	for k, v := range hdrs {
		cp[k] = v
	}
	m.defaults[model] = cp
}

// Script queues control-header sets for the next len(steps) requests
// naming model, in order; later requests use their own headers. An empty
// step means "succeed with defaults". It replaces any pending script.
func (m *Mock) Script(model string, steps ...map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scripts[model] = append([]map[string]string(nil), steps...)
}

// Calls reports how many requests named model since the mock started.
func (m *Mock) Calls(model string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[model]
}

// step counts the call and applies control headers to r: the next script
// step if one is pending, otherwise the model's defaults. A script step
// wins outright rather than merging, so a test that scripts a 503 gets a
// 503 and not a 503 blended with a benchmark's latency. Must run before
// parseControls.
func (m *Mock) step(r *http.Request, model string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls[model]++
	steps := m.scripts[model]
	if len(steps) == 0 {
		for k, v := range m.defaults[model] {
			r.Header.Set(k, v)
		}
		return
	}
	for k, v := range steps[0] {
		r.Header.Set(k, v)
	}
	m.scripts[model] = steps[1:]
}

// scriptRequest is the body of POST /mock/scripts.
type scriptRequest struct {
	Model string              `json:"model"`
	Steps []map[string]string `json:"steps"`
}

func (m *Mock) adminScripts(w http.ResponseWriter, r *http.Request) {
	var sr scriptRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&sr); err != nil || sr.Model == "" {
		http.Error(w, "want {\"model\": ..., \"steps\": [{header: value}, ...]}", http.StatusBadRequest)
		return
	}
	m.Script(sr.Model, sr.Steps...)
	w.WriteHeader(http.StatusNoContent)
}

// defaultsRequest is the body of POST /mock/defaults.
type defaultsRequest struct {
	Model   string            `json:"model"`
	Headers map[string]string `json:"headers"`
}

func (m *Mock) adminDefaults(w http.ResponseWriter, r *http.Request) {
	var dr defaultsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&dr); err != nil || dr.Model == "" {
		http.Error(w, "want {\"model\": ..., \"headers\": {header: value}}", http.StatusBadRequest)
		return
	}
	m.SetDefaults(dr.Model, dr.Headers)
	w.WriteHeader(http.StatusNoContent)
}

func (m *Mock) adminCalls(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"calls": m.Calls(r.URL.Query().Get("model"))})
}

// drop closes the client connection at the requested point by panicking
// with http.ErrAbortHandler, which net/http treats as "abort silently":
// the connection is closed, nothing further is written, no log line.
// before-headers: the client sees a connection reset with no response.
// after-headers: the client has a 200 and an empty, truncated body.
func drop(w http.ResponseWriter, mode, contentType string) {
	if mode == DropAfterHeaders {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
	}
	panic(http.ErrAbortHandler)
}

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
	mux.HandleFunc("POST /v1/embeddings", m.openaiEmbeddings)
	mux.HandleFunc("POST /mock/scripts", m.adminScripts)
	mux.HandleFunc("POST /mock/defaults", m.adminDefaults)
	mux.HandleFunc("GET /mock/calls", m.adminCalls)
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
	retryAfter   string
	drop         string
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
	if v := get(HeaderRetryAfter); v != "" {
		if _, err := strconv.Atoi(v); err != nil {
			return c, fmt.Errorf("%s: invalid seconds %q", HeaderRetryAfter, v)
		}
		c.retryAfter = v
	}
	if v := get(HeaderDrop); v != "" {
		switch v {
		case DropBeforeHeaders, DropAfterHeaders:
			c.drop = v
		default:
			return c, fmt.Errorf("%s: invalid value %q", HeaderDrop, v)
		}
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
	m.step(r, req.Model)
	c, err := parseControls(r)
	if err != nil {
		anthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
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
	if c.drop != "" {
		drop(w, c.drop, "text/event-stream")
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
		if c.retryAfter != "" {
			w.Header().Set("Retry-After", c.retryAfter)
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
