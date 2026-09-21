// Package openai defines the OpenAI-compatible wire types the gateway
// exposes. These are the canonical internal representation: providers
// translate to/from their own formats at the edge.
package openai

import (
	"encoding/json"
	"fmt"
)

// Message is one chat turn. Content is restricted to a string in Phase 1;
// array content (multimodal) is rejected as unsupported.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Name    string `json:"name,omitempty"`
}

// Stop accepts either a single string or an array of strings, as OpenAI does.
type Stop []string

func (s *Stop) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*s = nil
		return nil
	}
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*s = Stop{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return fmt.Errorf("stop must be a string or array of strings")
	}
	*s = many
	return nil
}

// ChatRequest is the subset of the Chat Completions request the gateway
// understands. Fields not listed here are captured by the decoder and
// rejected; see Decode.
type ChatRequest struct {
	Model               string         `json:"model"`
	Messages            []Message      `json:"messages"`
	MaxTokens           *int           `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int           `json:"max_completion_tokens,omitempty"`
	Temperature         *float64       `json:"temperature,omitempty"`
	TopP                *float64       `json:"top_p,omitempty"`
	Stop                Stop           `json:"stop,omitempty"`
	User                string         `json:"user,omitempty"`
	Stream              bool           `json:"stream,omitempty"`
	StreamOptions       *StreamOptions `json:"stream_options,omitempty"`
	// N is accepted only when 1 (its default).
	N *int `json:"n,omitempty"`

	// Unsupported holds the names of any other fields present in the request,
	// so the handler can reject them explicitly instead of ignoring them.
	Unsupported []string `json:"-"`
}

// StreamOptions tunes streaming responses.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// IncludeUsage reports whether the client asked for a final usage chunk.
func (r *ChatRequest) IncludeUsage() bool {
	return r.StreamOptions != nil && r.StreamOptions.IncludeUsage
}

// ChunkDelta is the incremental part of a streaming choice. Content is a
// pointer so the role-only first chunk can carry "content":"" as OpenAI
// does while the finish chunk carries an empty delta.
type ChunkDelta struct {
	Role    string  `json:"role,omitempty"`
	Content *string `json:"content,omitempty"`
}

// ChunkChoice is one choice inside a chunk.
type ChunkChoice struct {
	Index        int        `json:"index"`
	Delta        ChunkDelta `json:"delta"`
	FinishReason *string    `json:"finish_reason"`
}

// ChatChunk is one chat.completion.chunk SSE payload. A usage-only chunk
// has an empty Choices slice and non-nil Usage.
type ChatChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []ChunkChoice `json:"choices"`
	Usage   *Usage        `json:"usage,omitempty"`
}

// Choice is one completion in the response.
type Choice struct {
	Index        int     `json:"index"`
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// Usage reports token counts.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatResponse is a non-streaming Chat Completions response.
type ChatResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   Usage    `json:"usage"`
}

// knownFields are the top-level keys ChatRequest understands. Anything else
// in the JSON body is reported in Unsupported.
var knownFields = map[string]bool{
	"model": true, "messages": true, "max_tokens": true, "max_completion_tokens": true,
	"temperature": true, "top_p": true, "stop": true, "user": true, "stream": true, "stream_options": true, "n": true,
}

// DecodeChatRequest parses a request body and records unknown top-level
// fields in Unsupported rather than dropping them.
func DecodeChatRequest(body []byte) (*ChatRequest, error) {
	var req ChatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	for k, v := range raw {
		if !knownFields[k] && string(v) != "null" {
			req.Unsupported = append(req.Unsupported, k)
		}
	}
	return &req, nil
}
