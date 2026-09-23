package anthropic

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"llmgw/internal/openai"
)

// Translation runs once per attempt on the request side and once per event
// on the stream side, so it is worth knowing what it costs relative to the
// ~25ms an upstream takes even in a benchmark.
func benchRequest() *openai.ChatRequest {
	maxTokens := 512
	temp := 0.7
	return &openai.ChatRequest{
		Model:       "claude-sonnet-5",
		MaxTokens:   &maxTokens,
		Temperature: &temp,
		Messages: []openai.Message{
			{Role: "system", Content: "You are a concise assistant."},
			{Role: "user", Content: strings.Repeat("explain this passage carefully. ", 16)},
			{Role: "assistant", Content: "Sure."},
			{Role: "user", Content: strings.Repeat("and now summarise it. ", 8)},
		},
	}
}

func BenchmarkTranslateRequest(b *testing.B) {
	req := benchRequest()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := TranslateRequest("claude-sonnet-5", req); err != nil {
			b.Fatal(err)
		}
	}
}

// The marshalled body is what actually goes on the wire each attempt; a
// translation that is cheap but allocates a slow-to-marshal shape would not
// show up above.
func BenchmarkTranslateAndMarshal(b *testing.B) {
	req := benchRequest()
	b.ReportAllocs()
	for b.Loop() {
		out, err := TranslateRequest("claude-sonnet-5", req)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := json.Marshal(out); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTranslateResponse(b *testing.B) {
	resp := &Response{
		ID: "msg_123", Model: "claude-sonnet-5", StopReason: "end_turn",
		Content: []ContentBlock{{Type: "text", Text: strings.Repeat("a generated sentence. ", 32)}},
		Usage:   Usage{InputTokens: 420, OutputTokens: 256},
	}
	now := time.Now()
	b.ReportAllocs()
	for b.Loop() {
		_ = TranslateResponse("claude-sonnet-5", now, resp)
	}
}
