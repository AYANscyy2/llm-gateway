package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// streamStats is what one streaming response tells us about latency.
type streamStats struct {
	// TTFT is the delay until the first chunk carrying content. The role
	// announcement that both providers send first carries no token, so
	// counting it would flatter the gateway.
	TTFT time.Duration
	// Gaps are the inter-arrival times between successive content chunks.
	Gaps []time.Duration
	// TTLB is the time until [DONE] (or the end of the body).
	TTLB    time.Duration
	Chunks  int
	Content int
	// StreamErr is set when the stream carried an in-band error event,
	// which the gateway sends instead of [DONE] once it has committed.
	StreamErr string
	Done      bool
}

// chunk is the fragment of the OpenAI chunk shape the harness needs.
type chunk struct {
	Choices []struct {
		Delta struct {
			Content *string `json:"content"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Error json.RawMessage `json:"error"`
}

// consumeStream reads an SSE body, timing each event as it arrives. start
// is the request's intended send time, so TTFT and TTLB are measured on the
// same clock as the non-streaming latency (see the coordinated omission
// note in openloop.go).
//
// The body is read with a bufio.Scanner over the raw response body rather
// than buffered whole: the point of this measurement is when each chunk
// arrives, which is lost the moment anything buffers.
func consumeStream(body io.Reader, start time.Time) (streamStats, error) {
	var st streamStats
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var lastContent time.Time
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue // event:/id:/comment/blank separators
		}
		now := time.Now()
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			st.Done = true
			st.TTLB = now.Sub(start)
			break
		}
		var c chunk
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			return st, fmt.Errorf("malformed chunk %q: %w", truncate(payload, 120), err)
		}
		if len(c.Error) > 0 {
			st.StreamErr = truncate(string(c.Error), 200)
			st.TTLB = now.Sub(start)
			break
		}
		st.Chunks++
		content := 0
		for _, ch := range c.Choices {
			if ch.Delta.Content != nil {
				content += len(*ch.Delta.Content)
			}
		}
		if content == 0 {
			continue
		}
		st.Content += content
		if st.TTFT == 0 {
			st.TTFT = now.Sub(start)
		} else {
			st.Gaps = append(st.Gaps, now.Sub(lastContent))
		}
		lastContent = now
	}
	if err := sc.Err(); err != nil {
		return st, fmt.Errorf("read stream: %w", err)
	}
	if st.TTLB == 0 {
		st.TTLB = time.Since(start)
	}
	if st.StreamErr != "" {
		return st, fmt.Errorf("stream error event: %s", st.StreamErr)
	}
	if !st.Done {
		// Neither [DONE] nor an error event: the connection was cut. The
		// gateway documents this as a third, distinct outcome (DECISIONS #7).
		return st, errors.New("stream ended without [DONE] or an error event")
	}
	return st, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
