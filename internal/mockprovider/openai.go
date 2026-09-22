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

// --- OpenAI wire shapes (only what the mock needs) ---

type openaiRequest struct {
	Model         string       `json:"model"`
	MaxTokens     int          `json:"max_tokens"`
	Messages      []openaiTurn `json:"messages"`
	Stream        bool         `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type openaiTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openaiUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func openaiError(w http.ResponseWriter, status int, typ, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "param": nil, "code": code},
	})
}

// openaiChatCompletions speaks POST /v1/chat/completions with the same
// X-Mock-* controls as the Anthropic endpoint.
func (m *Mock) openaiChatCompletions(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		openaiError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "missing bearer token")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		openaiError(w, http.StatusBadRequest, "invalid_request_error", "", "read body: "+err.Error())
		return
	}
	var req openaiRequest
	if err := json.Unmarshal(body, &req); err != nil {
		openaiError(w, http.StatusBadRequest, "invalid_request_error", "", "invalid json: "+err.Error())
		return
	}
	if len(req.Messages) == 0 {
		openaiError(w, http.StatusBadRequest, "invalid_request_error", "", "messages: at least one message is required")
		return
	}
	m.step(r, req.Model)
	c, err := parseControls(r)
	if err != nil {
		openaiError(w, http.StatusBadRequest, "invalid_request_error", "invalid_control", err.Error())
		return
	}
	if !m.waitLatency(r, c.latency) {
		return
	}
	if c.drop != "" {
		drop(w, c.drop, "text/event-stream")
	}
	if c.status != 0 {
		typ, code := "server_error", ""
		switch c.status {
		case http.StatusTooManyRequests:
			typ, code = "rate_limit_error", "rate_limit_exceeded"
		case http.StatusBadRequest:
			typ, code = "invalid_request_error", "invalid_value"
		case http.StatusUnauthorized, http.StatusForbidden:
			typ, code = "invalid_request_error", "invalid_api_key"
		}
		if c.retryAfter != "" {
			w.Header().Set("Retry-After", c.retryAfter)
		}
		openaiError(w, c.status, typ, code, fmt.Sprintf("forced status %d", c.status))
		return
	}

	words := make([]string, c.outputTokens)
	for i := range words {
		words[i] = fmt.Sprintf("tok%d", i)
	}
	prompt := openaiInputTokens(req)
	if req.Stream {
		m.streamOpenAI(w, r, c, req, words, prompt)
		return
	}
	resp := map[string]any{
		"id":      "chatcmpl-mock-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   req.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": strings.Join(words, " ")},
			"finish_reason": openaiFinishReason(c.stopReason),
		}},
		"usage": openaiUsage{PromptTokens: prompt, CompletionTokens: c.outputTokens, TotalTokens: prompt + c.outputTokens},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// openaiFinishReason maps the shared stop-reason control onto OpenAI's
// vocabulary so one header drives both endpoints.
func openaiFinishReason(stop string) string {
	if stop == "max_tokens" {
		return "length"
	}
	return "stop"
}

func openaiInputTokens(req openaiRequest) int {
	n := 0
	for _, m := range req.Messages {
		n += len(strings.Fields(m.Content))
	}
	return n
}

// streamOpenAI emits chat.completion.chunk events: role, one delta per
// word, a finish chunk, a usage chunk when requested, then [DONE].
// failAfter N emits {"error":...} after N deltas and closes.
func (m *Mock) streamOpenAI(w http.ResponseWriter, r *http.Request, c controls, req openaiRequest, words []string, prompt int) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	id := "chatcmpl-mock-stream"
	created := time.Now().Unix()
	send := func(v any) bool {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}
	fail := func(msg string) {
		send(map[string]any{"error": map[string]any{"message": msg, "type": "server_error", "code": nil}})
	}

	if !send(chunk(map[string]any{"role": "assistant", "content": ""}, nil)) {
		return
	}
	for i, word := range words {
		if c.failAfter >= 0 && i == c.failAfter {
			fail(fmt.Sprintf("forced failure after %d chunks", i))
			return
		}
		delay := c.chunkDelay
		if i == 0 {
			delay = c.ttft
		}
		if !m.waitLatency(r, delay) {
			return
		}
		text := word
		if i > 0 {
			text = " " + word
		}
		if !send(chunk(map[string]any{"content": text}, nil)) {
			m.cancelled(r)
			return
		}
	}
	if c.failAfter >= 0 && c.failAfter >= len(words) {
		fail("forced failure before finish")
		return
	}
	if !send(chunk(map[string]any{}, openaiFinishReason(c.stopReason))) {
		return
	}
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		if !send(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model,
			"choices": []any{},
			"usage":   openaiUsage{PromptTokens: prompt, CompletionTokens: len(words), TotalTokens: prompt + len(words)},
		}) {
			return
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	_ = rc.Flush()
}
