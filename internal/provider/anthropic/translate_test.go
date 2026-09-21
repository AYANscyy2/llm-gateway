package anthropic

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
)

func ip(i int) *int         { return &i }
func fp(f float64) *float64 { return &f }

func user(s string) openai.Message   { return openai.Message{Role: "user", Content: s} }
func system(s string) openai.Message { return openai.Message{Role: "system", Content: s} }

func TestTranslateRequest(t *testing.T) {
	cases := []struct {
		name string
		in   openai.ChatRequest
		want *Request
		// wantParam is the offending parameter when an UnsupportedParamError is expected.
		wantParam string
	}{
		{
			name: "system hoisted, roles preserved",
			in:   openai.ChatRequest{MaxTokens: ip(10), Messages: []openai.Message{system("be brief"), user("hi"), {Role: "assistant", Content: "hello"}, user("bye")}},
			want: &Request{Model: "up", MaxTokens: 10, System: "be brief", Messages: []Message{{"user", "hi"}, {"assistant", "hello"}, {"user", "bye"}}},
		},
		{
			name: "multiple system messages joined in order",
			in:   openai.ChatRequest{MaxTokens: ip(10), Messages: []openai.Message{system("a"), user("x"), system("b")}},
			want: &Request{Model: "up", MaxTokens: 10, System: "a\n\nb", Messages: []Message{{"user", "x"}}},
		},
		{
			name: "developer role treated as system",
			in:   openai.ChatRequest{MaxTokens: ip(10), Messages: []openai.Message{{Role: "developer", Content: "d"}, user("x")}},
			want: &Request{Model: "up", MaxTokens: 10, System: "d", Messages: []Message{{"user", "x"}}},
		},
		{
			name: "max_completion_tokens wins over max_tokens",
			in:   openai.ChatRequest{MaxTokens: ip(10), MaxCompletionTokens: ip(20), Messages: []openai.Message{user("x")}},
			want: &Request{Model: "up", MaxTokens: 20, Messages: []Message{{"user", "x"}}},
		},
		{
			name: "stop, temperature, top_p, user mapped",
			in:   openai.ChatRequest{MaxTokens: ip(10), Stop: openai.Stop{"A", "B"}, Temperature: fp(0.2), TopP: fp(0.9), User: "u1", Messages: []openai.Message{user("x")}},
			want: &Request{Model: "up", MaxTokens: 10, StopSequences: []string{"A", "B"}, Temperature: fp(0.2), TopP: fp(0.9), Metadata: &Metadata{UserID: "u1"}, Messages: []Message{{"user", "x"}}},
		},
		{
			name: "n=1 accepted",
			in:   openai.ChatRequest{MaxTokens: ip(10), N: ip(1), Messages: []openai.Message{user("x")}},
			want: &Request{Model: "up", MaxTokens: 10, Messages: []Message{{"user", "x"}}},
		},
		{name: "missing max_tokens", in: openai.ChatRequest{Messages: []openai.Message{user("x")}}, wantParam: "max_tokens"},
		{name: "zero max_tokens", in: openai.ChatRequest{MaxTokens: ip(0), Messages: []openai.Message{user("x")}}, wantParam: "max_tokens"},
		{name: "n>1", in: openai.ChatRequest{MaxTokens: ip(10), N: ip(2), Messages: []openai.Message{user("x")}}, wantParam: "n"},
		{
			name: "stream flag passed through",
			in:   openai.ChatRequest{MaxTokens: ip(10), Stream: true, StreamOptions: &openai.StreamOptions{IncludeUsage: true}, Messages: []openai.Message{user("x")}},
			want: &Request{Model: "up", MaxTokens: 10, Stream: true, Messages: []Message{{"user", "x"}}},
		},
		{name: "stream_options without stream", in: openai.ChatRequest{MaxTokens: ip(10), StreamOptions: &openai.StreamOptions{}, Messages: []openai.Message{user("x")}}, wantParam: "stream_options"},
		{name: "unknown field", in: openai.ChatRequest{MaxTokens: ip(10), Unsupported: []string{"tools"}, Messages: []openai.Message{user("x")}}, wantParam: "tools"},
		{name: "tool role", in: openai.ChatRequest{MaxTokens: ip(10), Messages: []openai.Message{user("x"), {Role: "tool", Content: "r"}}}, wantParam: "messages[1].role"},
		{name: "unknown role", in: openai.ChatRequest{MaxTokens: ip(10), Messages: []openai.Message{{Role: "robot", Content: "r"}}}, wantParam: "messages[0].role"},
		{name: "empty messages", in: openai.ChatRequest{MaxTokens: ip(10)}, wantParam: "messages"},
		{name: "only system messages", in: openai.ChatRequest{MaxTokens: ip(10), Messages: []openai.Message{system("s")}}, wantParam: "messages"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := TranslateRequest("up", &tc.in)
			if tc.wantParam != "" {
				var ue *provider.UnsupportedParamError
				if !errors.As(err, &ue) {
					t.Fatalf("want UnsupportedParamError for %q, got %v", tc.wantParam, err)
				}
				if ue.Param != tc.wantParam {
					t.Fatalf("param = %q, want %q", ue.Param, tc.wantParam)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestTranslateResponse(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cases := []struct {
		name       string
		stop       string
		content    []ContentBlock
		wantFinish string
		wantText   string
	}{
		{"end_turn", "end_turn", []ContentBlock{{Type: "text", Text: "hi"}}, "stop", "hi"},
		{"max_tokens", "max_tokens", []ContentBlock{{Type: "text", Text: "hi"}}, "length", "hi"},
		{"stop_sequence", "stop_sequence", []ContentBlock{{Type: "text", Text: "hi"}}, "stop", "hi"},
		{"unknown passthrough", "pause_turn", []ContentBlock{{Type: "text", Text: "hi"}}, "pause_turn", "hi"},
		{"multiple text blocks concatenated, non-text ignored", "end_turn",
			[]ContentBlock{{Type: "text", Text: "a"}, {Type: "thinking"}, {Type: "text", Text: "b"}}, "stop", "ab"},
		{"empty content", "end_turn", nil, "stop", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TranslateResponse("client-model", now, &Response{
				ID: "msg_123", Type: "message", Model: "up", Content: tc.content, StopReason: tc.stop,
				Usage: Usage{InputTokens: 7, OutputTokens: 3},
			})
			want := &openai.ChatResponse{
				ID: "chatcmpl-123", Object: "chat.completion", Created: 1700000000, Model: "client-model",
				Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: tc.wantText}, FinishReason: tc.wantFinish}},
				Usage:   openai.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got  %+v\nwant %+v", got, want)
			}
		})
	}
}
