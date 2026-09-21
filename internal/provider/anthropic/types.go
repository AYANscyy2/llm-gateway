// Package anthropic adapts the gateway's OpenAI-shaped requests to the
// Anthropic Messages API and back.
package anthropic

// Request is the Messages API request body (non-streaming subset).
type Request struct {
	Model         string    `json:"model"`
	MaxTokens     int       `json:"max_tokens"`
	System        string    `json:"system,omitempty"`
	Messages      []Message `json:"messages"`
	StopSequences []string  `json:"stop_sequences,omitempty"`
	Temperature   *float64  `json:"temperature,omitempty"`
	TopP          *float64  `json:"top_p,omitempty"`
	Metadata      *Metadata `json:"metadata,omitempty"`
	Stream        bool      `json:"stream,omitempty"`
}

// Message is one conversational turn. Content is a plain string here; the
// API also accepts content-block arrays, which Phase 1 doesn't emit.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Metadata carries the end-user identifier.
type Metadata struct {
	UserID string `json:"user_id,omitempty"`
}

// Response is the Messages API response body.
type Response struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Model        string         `json:"model"`
	Content      []ContentBlock `json:"content"`
	StopReason   string         `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        Usage          `json:"usage"`
}

// ContentBlock is one element of Response.Content. Only "text" is
// meaningful in Phase 1; other types are ignored during translation.
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Usage is the token accounting block.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// ErrorResponse is the error envelope: {"type":"error","error":{...}}.
type ErrorResponse struct {
	Type  string      `json:"type"`
	Error ErrorDetail `json:"error"`
}

// ErrorDetail is the inner error object.
type ErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}
