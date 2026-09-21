package anthropic

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/sse"
)

func ev(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

var (
	evStart   = ev("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"up","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}`)
	evBlock   = ev("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	evPing    = ev("ping", `{"type":"ping"}`)
	evHello   = ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`)
	evWorld   = ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}`)
	evBlkStop = ev("content_block_stop", `{"type":"content_block_stop","index":0}`)
	evDelta   = ev("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`)
	evDeltaMx = ev("message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":3}}`)
	evStop    = ev("message_stop", `{"type":"message_stop"}`)
	evError   = ev("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	evThink   = ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`)
	evUnknown = ev("something_new", `{"type":"something_new"}`)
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
		now:          func() time.Time { return time.Unix(1700000000, 0) },
	}
}

// summary renders a chunk compactly: R=role, C=content, F=finish, U=usage.
func summary(c *openai.ChatChunk) string {
	if c.Usage != nil {
		return "U(" + itoa(c.Usage.PromptTokens) + "+" + itoa(c.Usage.CompletionTokens) + "=" + itoa(c.Usage.TotalTokens) + ")"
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

func itoa(n int) string { return strconv.Itoa(n) }

func TestStreamTranslate(t *testing.T) {
	cases := []struct {
		name         string
		input        string
		includeUsage bool
		want         []string
		wantErr      error  // errors.Is target, if the stream should end in error
		wantStream   string // StreamError.Type, if any
	}{
		{
			name:  "happy path",
			input: evStart + evBlock + evPing + evHello + evWorld + evBlkStop + evDelta + evStop,
			want:  []string{"R(assistant)", "C(Hello)", "C( world)", "F(stop)"},
		},
		{
			name:         "include_usage adds usage chunk after finish",
			input:        evStart + evHello + evDelta + evStop,
			includeUsage: true,
			want:         []string{"R(assistant)", "C(Hello)", "F(stop)", "U(5+3=8)"},
		},
		{
			name:  "max_tokens → length",
			input: evStart + evHello + evDeltaMx + evStop,
			want:  []string{"R(assistant)", "C(Hello)", "F(length)"},
		},
		{
			name:  "non-text deltas and unknown events ignored",
			input: evStart + evThink + evUnknown + evHello + evDelta + evStop,
			want:  []string{"R(assistant)", "C(Hello)", "F(stop)"},
		},
		{
			name:       "error event mid-stream",
			input:      evStart + evHello + evError,
			want:       []string{"R(assistant)", "C(Hello)"},
			wantStream: "overloaded_error",
		},
		{
			name:    "EOF before message_stop is truncation",
			input:   evStart + evHello + evDelta,
			want:    []string{"R(assistant)", "C(Hello)", "F(stop)"},
			wantErr: provider.ErrUpstreamMalformed,
		},
		{
			name:    "malformed event json",
			input:   evStart + "event: content_block_delta\ndata: {not json\n\n",
			want:    []string{"R(assistant)"},
			wantErr: provider.ErrUpstreamMalformed,
		},
		{
			name:  "type from event name when data lacks type",
			input: evStart + "event: message_stop\ndata: {}\n\n",
			want:  []string{"R(assistant)"},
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
				if c.ID != "chatcmpl-1" || c.Model != "client-model" || c.Object != "chat.completion.chunk" || c.Created != 1700000000 {
					t.Errorf("envelope = %+v", c)
				}
			}
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Errorf("chunks\n got %v\nwant %v", got, tc.want)
			}
			switch {
			case tc.wantStream != "":
				var se *provider.StreamError
				if !errors.As(err, &se) || se.Type != tc.wantStream {
					t.Fatalf("err = %v, want StreamError %s", err, tc.wantStream)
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
			// After the end, Next keeps returning the terminal state.
			if _, err2 := s.Next(); err2 == nil {
				t.Error("Next after end returned nil error")
			}
		})
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	// Simulate net/http: the body read fails once the context is cancelled.
	go func() {
		<-ctx.Done()
		pw.CloseWithError(context.Canceled)
	}()
	s := &stream{
		body: pr, reader: sse.NewReader(pr), cancel: cancel, model: "m",
		idle: provider.NewIdleTimer(50*time.Millisecond, cancel),
		now:  time.Now,
	}
	_, err := s.Next()
	if !errors.Is(err, provider.ErrUpstreamTimeout) {
		t.Fatalf("err = %v, want ErrUpstreamTimeout", err)
	}
	s.Close()
}
