package openaicompat

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/sse"
	"llmgw/internal/testutil"
)

func data(s string) string { return "data: " + s + "\n\n" }

const chunkEnv = `"id":"chatcmpl-9","object":"chat.completion.chunk","created":1700000000,"model":"gpt-4o-mini-2024-07-18"`

var (
	dRole   = data(`{` + chunkEnv + `,"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`)
	dHello  = data(`{` + chunkEnv + `,"choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}`)
	dWorld  = data(`{` + chunkEnv + `,"choices":[{"index":0,"delta":{"content":" world"},"finish_reason":null}]}`)
	dFinish = data(`{` + chunkEnv + `,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	dUsage  = data(`{` + chunkEnv + `,"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`)
	dDone   = data(`[DONE]`)
	dError  = data(`{"error":{"message":"The server is overloaded","type":"server_error","code":null}}`)
	dErrRL  = data(`{"error":{"message":"slow down","type":"","code":"rate_limit_exceeded"}}`)
	dErrEmp = data(`{"error":{}}`)
)

func newTestStream(input string, includeUsage bool) *stream {
	_, cancel := context.WithCancel(context.Background())
	return &stream{
		body:         io.NopCloser(strings.NewReader(input)),
		reader:       sse.NewReader(strings.NewReader(input)),
		cancel:       cancel,
		model:        "client-model",
		includeUsage: includeUsage,
		idle:         provider.NewIdleTimer(0, cancel),
	}
}

// summary renders a chunk compactly: R=role, C=content, F=finish, U=usage.
func summary(c *openai.ChatChunk) string {
	if len(c.Choices) == 0 {
		if c.Usage == nil {
			return "?"
		}
		return "U(" + strconv.Itoa(c.Usage.PromptTokens) + "+" + strconv.Itoa(c.Usage.CompletionTokens) + ")"
	}
	ch := c.Choices[0]
	switch {
	case ch.FinishReason != nil:
		return "F(" + *ch.FinishReason + ")"
	case ch.Delta.Role != "":
		return "R(" + ch.Delta.Role + ")"
	default:
		return "C(" + *ch.Delta.Content + ")"
	}
}

func TestStreamNext(t *testing.T) {
	cases := []struct {
		name         string
		input        string
		includeUsage bool
		want         []string
		wantUsage    provider.UsageReport
		wantErr      error
		wantStream   string
		wantRetry    bool
	}{
		{
			name:      "usage chunk captured and suppressed",
			input:     dRole + dHello + dWorld + dFinish + dUsage + dDone,
			want:      []string{"R(assistant)", "C(Hello)", "C( world)", "F(stop)"},
			wantUsage: provider.UsageReport{PromptTokens: 5, CompletionTokens: 3, PromptReported: true, CompletionReported: true},
		},
		{
			name:         "usage chunk forwarded when asked",
			input:        dRole + dHello + dFinish + dUsage + dDone,
			includeUsage: true,
			want:         []string{"R(assistant)", "C(Hello)", "F(stop)", "U(5+3)"},
			wantUsage:    provider.UsageReport{PromptTokens: 5, CompletionTokens: 3, PromptReported: true, CompletionReported: true},
		},
		{
			name:    "EOF before [DONE] is truncation",
			input:   dRole + dHello,
			want:    []string{"R(assistant)", "C(Hello)"},
			wantErr: provider.ErrUpstreamMalformed,
		},
		{
			name:    "no usage chunk leaves counts unreported",
			input:   dRole + dHello + dFinish + dDone,
			want:    []string{"R(assistant)", "C(Hello)", "F(stop)"},
			wantErr: nil,
		},
		{
			name:    "malformed chunk",
			input:   dRole + data(`{not json`),
			want:    []string{"R(assistant)"},
			wantErr: provider.ErrUpstreamMalformed,
		},
		{
			name:       "server_error event is retryable",
			input:      dRole + dError,
			want:       []string{"R(assistant)"},
			wantStream: "server_error",
			wantRetry:  true,
		},
		{
			name:       "error with code only",
			input:      dErrRL,
			wantStream: "rate_limit_exceeded",
		},
		{
			name:       "empty error object",
			input:      dErrEmp,
			wantStream: "api_error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStream(tc.input, tc.includeUsage)
			defer s.Close()
			var got []string
			var err error
			for {
				var c *openai.ChatChunk
				c, err = s.Next()
				if err != nil {
					break
				}
				got = append(got, summary(c))
				if c.ID != "chatcmpl-9" || c.Model != "client-model" || c.Object != "chat.completion.chunk" {
					t.Errorf("envelope = %+v", c)
				}
			}
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Errorf("chunks\n got %v\nwant %v", got, tc.want)
			}
			switch {
			case tc.wantStream != "":
				var se *provider.StreamError
				if !errors.As(err, &se) || se.Type != tc.wantStream || se.Retryable != tc.wantRetry {
					t.Fatalf("err = %v, want StreamError %s retryable=%t", err, tc.wantStream, tc.wantRetry)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			default:
				if !errors.Is(err, io.EOF) {
					t.Fatalf("err = %v, want io.EOF", err)
				}
			}
			if s.Usage() != tc.wantUsage {
				t.Errorf("usage = %+v, want %+v", s.Usage(), tc.wantUsage)
			}
			if _, err2 := s.Next(); err2 == nil {
				t.Error("Next after end returned nil error")
			}
		})
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-ctx.Done()
		pw.CloseWithError(context.Canceled)
	}()
	s := &stream{body: pr, reader: sse.NewReader(pr), cancel: cancel, model: "m",
		idle: provider.NewIdleTimer(50*time.Millisecond, cancel)}
	_, err := s.Next()
	if !errors.Is(err, provider.ErrUpstreamTimeout) {
		t.Fatalf("err = %v, want ErrUpstreamTimeout", err)
	}
	s.Close()
}

// TestStreamHTTP drives Stream through a real server: status handling
// before the body, model rewrite, and Close cancelling an open upstream.
func TestStreamHTTP(t *testing.T) {
	testutil.NoLeaks(t)
	t.Run("non-2xx before body", func(t *testing.T) {
		_, srv := newCapture(t, 503, `{"error":{"message":"down","type":"server_error"}}`)
		c := New(srv.URL, "k", time.Second)
		defer c.http.CloseIdleConnections()
		r := baseReq()
		r.Stream = true
		_, err := c.Stream(context.Background(), "m", r)
		var ue *provider.UpstreamError
		if !errors.As(err, &ue) || ue.Status != 503 || !ue.Retryable {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("close cancels upstream", func(t *testing.T) {
		gone := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, dRole)
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
			close(gone)
		}))
		defer srv.Close()
		c := New(srv.URL, "k", time.Second)
		defer c.http.CloseIdleConnections()
		r := baseReq()
		r.Stream = true
		st, err := c.Stream(context.Background(), "up", r)
		if err != nil {
			t.Fatal(err)
		}
		ch, err := st.Next()
		if err != nil || ch.Model != "client-model" || ch.Choices[0].Delta.Role != "assistant" {
			t.Fatalf("first chunk = %+v, %v", ch, err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-gone:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream handler never saw the cancel")
		}
		if _, err := st.Next(); err == nil {
			t.Fatal("Next after Close returned nil error")
		}
	})
}
