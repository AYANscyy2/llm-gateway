package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/testutil"
)

const okResponse = `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"gpt-4o-mini-2024-07-18",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`

func intp(n int) *int { return &n }

func baseReq() *openai.ChatRequest {
	return &openai.ChatRequest{
		Model:     "client-model",
		Messages:  []openai.Message{{Role: "user", Content: "hello"}},
		MaxTokens: intp(16),
	}
}

// hang never answers. It drains the body first: net/http only watches
// for a client disconnect (which cancels r.Context()) once the body has
// been consumed.
func hang(_ http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
}

// capture records what the adapter sent and answers with a canned response.
type capture struct {
	mu      sync.Mutex
	headers http.Header
	body    map[string]any
	status  int
	resp    string
	hdrs    map[string]string
}

func newCapture(t *testing.T, status int, resp string) (*capture, *httptest.Server) {
	t.Helper()
	c := &capture{status: status, resp: resp}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.headers = r.Header.Clone()
		c.body = map[string]any{}
		_ = json.Unmarshal(raw, &c.body)
		c.mu.Unlock()
		for k, v := range c.hdrs {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(c.status)
		_, _ = io.WriteString(w, c.resp)
	}))
	t.Cleanup(srv.Close)
	return c, srv
}

func TestChatCompletionPassthrough(t *testing.T) {
	testutil.NoLeaks(t)
	cap, srv := newCapture(t, 200, okResponse)
	c := New(srv.URL, "sk-test", time.Second)
	defer c.http.CloseIdleConnections()

	req := baseReq()
	req.Temperature = new(float64)
	*req.Temperature = 0.5
	resp, err := c.ChatCompletion(context.Background(), "gpt-4o-mini", req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Model != "client-model" {
		t.Errorf("model = %q, want client-model (never the upstream snapshot)", resp.Model)
	}
	if resp.ID != "chatcmpl-1" || resp.Choices[0].Message.Content != "hi" || resp.Usage.TotalTokens != 4 {
		t.Errorf("response = %+v", resp)
	}
	if got := cap.headers.Get("Authorization"); got != "Bearer sk-test" {
		t.Errorf("Authorization = %q", got)
	}
	if cap.body["model"] != "gpt-4o-mini" || cap.body["temperature"] != 0.5 || cap.body["max_tokens"] != float64(16) {
		t.Errorf("wire body = %v", cap.body)
	}
	for _, absent := range []string{"stream", "stream_options", "n", "Unsupported"} {
		if _, ok := cap.body[absent]; ok {
			t.Errorf("wire body must not contain %q: %v", absent, cap.body)
		}
	}
}

func TestChatCompletionUpstreamErrors(t *testing.T) {
	cases := []struct {
		status     int
		retryable  bool
		retryAfter string
		wantRA     time.Duration
	}{
		{400, false, "", 0}, {401, false, "", 0}, {403, false, "", 0}, {404, false, "", 0},
		{413, false, "", 0}, {422, false, "", 0},
		{429, true, "3", 3 * time.Second}, {429, true, "", 0},
		{500, true, "", 0}, {502, true, "", 0}, {503, true, "1", time.Second}, {504, true, "", 0},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status)+"/"+tc.retryAfter, func(t *testing.T) {
			cap, srv := newCapture(t, tc.status, `{"error":{"message":"nope","type":"some_error","code":"x"}}`)
			if tc.retryAfter != "" {
				cap.hdrs = map[string]string{"Retry-After": tc.retryAfter}
			}
			c := New(srv.URL, "k", time.Second)
			defer c.http.CloseIdleConnections()
			_, err := c.ChatCompletion(context.Background(), "m", baseReq())
			var ue *provider.UpstreamError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %v, want UpstreamError", err)
			}
			if ue.Status != tc.status || ue.Retryable != tc.retryable || ue.RetryAfter != tc.wantRA {
				t.Errorf("got %+v, want status %d retryable %t retryAfter %v", ue, tc.status, tc.retryable, tc.wantRA)
			}
			if !strings.Contains(ue.Message, "some_error: nope") {
				t.Errorf("message = %q", ue.Message)
			}
		})
	}
}

func TestChatCompletionMalformed(t *testing.T) {
	for name, body := range map[string]string{
		"not json":   "<html>",
		"no choices": `{"id":"x","object":"chat.completion","choices":[]}`,
		"wrong obj":  `{"id":"x","object":"text_completion","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, srv := newCapture(t, 200, body)
			c := New(srv.URL, "k", time.Second)
			defer c.http.CloseIdleConnections()
			_, err := c.ChatCompletion(context.Background(), "m", baseReq())
			if !errors.Is(err, provider.ErrUpstreamMalformed) {
				t.Fatalf("err = %v, want ErrUpstreamMalformed", err)
			}
		})
	}
}

func TestChatCompletionTransport(t *testing.T) {
	testutil.NoLeaks(t)
	t.Run("header timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(hang))
		defer srv.Close()
		c := New(srv.URL, "k", 50*time.Millisecond)
		defer c.http.CloseIdleConnections()
		_, err := c.ChatCompletion(context.Background(), "m", baseReq())
		if !errors.Is(err, provider.ErrUpstreamTimeout) {
			t.Fatalf("err = %v, want ErrUpstreamTimeout", err)
		}
	})
	t.Run("connection refused", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		c := New(url, "k", time.Second)
		_, err := c.ChatCompletion(context.Background(), "m", baseReq())
		if !errors.Is(err, provider.ErrUpstreamUnavailable) {
			t.Fatalf("err = %v, want ErrUpstreamUnavailable", err)
		}
	})
	t.Run("caller cancel is not wrapped", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(hang))
		defer srv.Close()
		c := New(srv.URL, "k", time.Second)
		defer c.http.CloseIdleConnections()
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(20 * time.Millisecond); cancel() }()
		_, err := c.ChatCompletion(ctx, "m", baseReq())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		var ue *provider.UpstreamError
		if errors.As(err, &ue) || errors.Is(err, provider.ErrUpstreamUnavailable) {
			t.Fatalf("cancel misclassified as upstream fault: %v", err)
		}
	})
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name  string
		mut   func(r *openai.ChatRequest)
		param string
	}{
		{"unknown field", func(r *openai.ChatRequest) { r.Unsupported = []string{"tools"} }, "tools"},
		{"stream_options without stream", func(r *openai.ChatRequest) { r.StreamOptions = &openai.StreamOptions{} }, "stream_options"},
		{"n=2", func(r *openai.ChatRequest) { r.N = intp(2) }, "n"},
		{"no messages", func(r *openai.ChatRequest) { r.Messages = nil }, "messages"},
		{"max_tokens 0", func(r *openai.ChatRequest) { r.MaxTokens = intp(0) }, "max_tokens"},
		{"max_completion_tokens negative", func(r *openai.ChatRequest) { r.MaxCompletionTokens = intp(-1) }, "max_completion_tokens"},
		{"tool role", func(r *openai.ChatRequest) {
			r.Messages = append(r.Messages, openai.Message{Role: "tool", Content: "x"})
		}, "messages[1].role"},
		{"unknown role", func(r *openai.ChatRequest) { r.Messages[0].Role = "robot" }, "messages[0].role"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := baseReq()
			tc.mut(r)
			_, err := encodeRequest("m", r)
			var ue *provider.UnsupportedParamError
			if !errors.As(err, &ue) || ue.Param != tc.param {
				t.Fatalf("err = %v, want UnsupportedParamError on %q", err, tc.param)
			}
		})
	}
	// n=1 and the developer role are fine.
	r := baseReq()
	r.N = intp(1)
	r.Messages = append([]openai.Message{{Role: "developer", Content: "be terse"}}, r.Messages...)
	if _, err := encodeRequest("m", r); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
}

func TestEncodeStreamForcesUsage(t *testing.T) {
	r := baseReq()
	r.Stream = true
	body, err := encodeRequest("up", r)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(body, &got)
	so, _ := got["stream_options"].(map[string]any)
	if got["stream"] != true || so["include_usage"] != true || got["model"] != "up" {
		t.Errorf("wire body = %s", body)
	}
	if r.StreamOptions != nil {
		t.Error("caller's request was mutated")
	}
}
