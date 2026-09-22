package anthropic

import (
	"strings"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
)

// TranslateRequest converts an OpenAI chat request into an Anthropic
// Messages request. It is strict: anything it can't express upstream is an
// *provider.UnsupportedParamError, never silently dropped. The caller must
// have already applied a max_tokens default; Anthropic requires it.
func TranslateRequest(upstreamModel string, req *openai.ChatRequest) (*Request, error) {
	if err := provider.ValidateRequest(req); err != nil {
		return nil, err
	}

	out := &Request{
		Model:         upstreamModel,
		StopSequences: req.Stop,
		Temperature:   req.Temperature,
		TopP:          req.TopP,
		Stream:        req.Stream,
	}
	// max_completion_tokens is the newer OpenAI name; it wins if both are set.
	switch {
	case req.MaxCompletionTokens != nil:
		out.MaxTokens = *req.MaxCompletionTokens
	case req.MaxTokens != nil:
		out.MaxTokens = *req.MaxTokens
	default:
		return nil, &provider.UnsupportedParamError{Param: "max_tokens", Reason: "is required"}
	}
	if req.User != "" {
		out.Metadata = &Metadata{UserID: req.User}
	}

	// Anthropic takes system text out-of-band; OpenAI allows several system
	// messages anywhere in the list. Hoist them all, in order. Roles were
	// validated above, so anything not system is user or assistant.
	var system []string
	for _, m := range req.Messages {
		if m.Role == "system" || m.Role == "developer" {
			system = append(system, m.Content)
			continue
		}
		out.Messages = append(out.Messages, Message{Role: m.Role, Content: m.Content})
	}
	out.System = strings.Join(system, "\n\n")
	if len(out.Messages) == 0 {
		return nil, &provider.UnsupportedParamError{Param: "messages", Reason: "must contain at least one user or assistant message"}
	}
	return out, nil
}

// finishReason maps Anthropic stop_reason to OpenAI finish_reason.
func finishReason(stop string) string {
	switch stop {
	case "end_turn", "stop_sequence":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		// Unknown reasons are surfaced rather than guessed so a new upstream
		// value shows up in client output and logs.
		return stop
	}
}

// TranslateResponse converts an Anthropic response into the OpenAI shape.
// requestedModel is echoed back so the client sees the name it asked for,
// not the upstream alias.
func TranslateResponse(requestedModel string, now time.Time, resp *Response) *openai.ChatResponse {
	var text strings.Builder
	for _, b := range resp.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	return &openai.ChatResponse{
		ID:      "chatcmpl-" + strings.TrimPrefix(resp.ID, "msg_"),
		Object:  "chat.completion",
		Created: now.Unix(),
		Model:   requestedModel,
		Choices: []openai.Choice{{
			Index:        0,
			Message:      openai.Message{Role: "assistant", Content: text.String()},
			FinishReason: finishReason(resp.StopReason),
		}},
		Usage: openai.Usage{
			PromptTokens:     resp.Usage.InputTokens,
			CompletionTokens: resp.Usage.OutputTokens,
			TotalTokens:      resp.Usage.InputTokens + resp.Usage.OutputTokens,
		},
	}
}
