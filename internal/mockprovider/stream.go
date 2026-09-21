package mockprovider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// streamAnthropic emits the Anthropic Messages SSE sequence:
// message_start, content_block_start, ping, content_block_delta × N,
// content_block_stop, message_delta, message_stop. Each word is one
// delta. Timing controls: TTFT before the first delta, chunkDelay between
// deltas. failAfter N emits an error event after N deltas and closes.
func (m *Mock) streamAnthropic(w http.ResponseWriter, r *http.Request, c controls, req anthropicRequest, words []string) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	send := func(name string, v any) bool {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	// wait sleeps d unless the client goes away first.
	wait := func(d time.Duration) bool {
		if d <= 0 {
			return r.Context().Err() == nil
		}
		select {
		case <-time.After(d):
			return true
		case <-r.Context().Done():
			return false
		}
	}

	msgID := "msg_mock_stream"
	if !send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": msgID, "type": "message", "role": "assistant", "model": req.Model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": inputTokens(req), "output_tokens": 1},
		},
	}) {
		return
	}
	if !send("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]string{"type": "text", "text": ""},
	}) {
		return
	}
	if !send("ping", map[string]string{"type": "ping"}) {
		return
	}

	for i, word := range words {
		if c.failAfter >= 0 && i == c.failAfter {
			send("error", map[string]any{
				"type":  "error",
				"error": map[string]string{"type": "overloaded_error", "message": fmt.Sprintf("forced failure after %d chunks", i)},
			})
			return
		}
		delay := c.chunkDelay
		if i == 0 {
			delay = c.ttft
		}
		if !wait(delay) {
			m.cancelled(r)
			return
		}
		text := word
		if i > 0 {
			text = " " + word
		}
		if !send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]string{"type": "text_delta", "text": text},
		}) {
			m.cancelled(r)
			return
		}
	}
	if c.failAfter >= 0 && c.failAfter >= len(words) {
		send("error", map[string]any{
			"type":  "error",
			"error": map[string]string{"type": "overloaded_error", "message": "forced failure before message_delta"},
		})
		return
	}

	if !send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}) {
		return
	}
	var stopSeq *string
	if c.stopReason == "stop_sequence" {
		s := "STOP"
		stopSeq = &s
	}
	if !send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": c.stopReason, "stop_sequence": stopSeq},
		"usage": map[string]int{"output_tokens": len(words)},
	}) {
		return
	}
	send("message_stop", map[string]string{"type": "message_stop"})
}
