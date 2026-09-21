package anthropic

import (
	"fmt"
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
	if len(req.Unsupported) > 0 {
		return nil, &provider.UnsupportedParamError{Param: req.Unsupported[0], Reason: "not supported by this gateway"}
	}
	if req.StreamOptions != nil && !req.Stream {
		return nil, &provider.UnsupportedParamError{Param: "stream_options", Reason: "only allowed when stream is true"}
	}
	if req.N != nil && *req.N != 1 {
		return nil, &provider.UnsupportedParamError{Param: "n", Reason: "only n=1 is supported"}
	}
	if len(req.Messages) == 0 {
		return nil, &provider.UnsupportedParamError{Param: "messages", Reason: "must contain at least one message"}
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
	if out.MaxTokens <= 0 {
		return nil, &provider.UnsupportedParamError{Param: "max_tokens", Reason: "must be greater than 0"}
	}
	if req.User != "" {
		out.Metadata = &Metadata{UserID: req.User}
	}

	// Anthropic takes system text out-of-band; OpenAI allows several system
	// messages anywhere in the list. Hoist them all, in order.
	var system []string
	for i, m := range req.Messages {
		switch m.Role {
		case "system", "developer":
			system = append(system, m.Content)
		case "user", "assistant":
			out.Messages = append(out.Messages, Message{Role: m.Role, Content: m.Content})
		case "tool", "function":
			return nil, &provider.UnsupportedParamError{Param: fmt.Sprintf("messages[%d].role", i), Reason: "tool calling is not supported"}
		default:
			return nil, &provider.UnsupportedParamError{Param: fmt.Sprintf("messages[%d].role", i), Reason: fmt.Sprintf("unknown role %q", m.Role)}
		}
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
