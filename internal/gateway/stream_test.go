package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"llmgw/internal/mockprovider"
	"llmgw/internal/openai"
	"llmgw/internal/server"
	"llmgw/internal/sse"
	"llmgw/internal/testutil"
)

const streamReq = `{"model":"gpt-test","stream":true,"messages":[{"role":"user","content":"hi there"}]}`
const streamReqUsage = `{"model":"gpt-test","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi there"}]}`

// streamed is what a client saw: the raw events, parsed chunks, and timing.
type streamed struct {
	resp   *http.Response
	events []sse.Event
	chunks []openai.ChatChunk
	first  time.Duration // time to first chunk
	total  time.Duration
	err    error // read error other than EOF
}

func (s streamed) text() string {
	var b strings.Builder
	for _, c := range s.chunks {
		if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
			b.WriteString(*c.Choices[0].Delta.Content)
		}
	}
	return b.String()
}

func (s streamed) done() bool {
	return len(s.events) > 0 && s.events[len(s.events)-1].Data == "[DONE]"
}

func (s streamed) errorEvent() *openai.ErrorDetail {
	for _, e := range s.events {
		var eb openai.ErrorBody
		if json.Unmarshal([]byte(e.Data), &eb) == nil && eb.Error.Message != "" {
			return &eb.Error
		}
	}
	return nil
}

// consume reads the whole stream; stopAfter > 0 aborts after that many
// events by cancelling ctx and closing the body.
func consume(ctx context.Context, t *testing.T, client *http.Client, url, body string, stopAfter int, cancel context.CancelFunc) streamed {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey)
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := streamed{resp: resp}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return out
	}
	r := sse.NewReader(resp.Body)
	for {
		ev, err := r.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				out.err = err
			}
			break
		}
		if out.first == 0 {
			out.first = time.Since(start)
		}
		out.events = append(out.events, ev)
		var c openai.ChatChunk
		if ev.Data != "[DONE]" && json.Unmarshal([]byte(ev.Data), &c) == nil && c.Object == "chat.completion.chunk" {
			out.chunks = append(out.chunks, c)
		}
		if stopAfter > 0 && len(out.events) >= stopAfter {
			cancel()
			break
		}
	}
	out.total = time.Since(start)
	return out
}

func TestStreamHappyPath(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "3"})

	got := consume(context.Background(), t, h.gw.Client(), h.gw.URL, streamReq, 0, nil)
	if got.resp.StatusCode != 200 {
		t.Fatalf("status %d", got.resp.StatusCode)
	}
	for k, v := range map[string]string{"Content-Type": "text/event-stream", "Cache-Control": "no-cache", "X-Accel-Buffering": "no"} {
		if h := got.resp.Header.Get(k); h != v {
			t.Errorf("%s = %q, want %q", k, h, v)
		}
	}
	if got.err != nil || !got.done() {
		t.Fatalf("stream did not end cleanly: err=%v events=%d", got.err, len(got.events))
	}
	// role chunk, 3 content chunks, finish chunk
	if len(got.chunks) != 5 {
		t.Fatalf("want 5 chunks, got %d", len(got.chunks))
	}
	first, last := got.chunks[0].Choices[0], got.chunks[4].Choices[0]
	if first.Delta.Role != "assistant" || first.Delta.Content == nil || *first.Delta.Content != "" {
		t.Errorf("first chunk delta = %+v, want role assistant + empty content", first.Delta)
	}
	if last.FinishReason == nil || *last.FinishReason != "stop" {
		t.Errorf("last chunk finish_reason = %v", last.FinishReason)
	}
	if got.text() != "tok0 tok1 tok2" {
		t.Errorf("text = %q", got.text())
	}
	for i, c := range got.chunks {
		if c.ID != got.chunks[0].ID || c.Model != "gpt-test" || c.Usage != nil {
			t.Errorf("chunk %d envelope = %+v", i, c)
		}
	}
}

func TestStreamIncludeUsage(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "2"})

	got := consume(context.Background(), t, h.gw.Client(), h.gw.URL, streamReqUsage, 0, nil)
	if !got.done() {
		t.Fatalf("no [DONE]: %+v", got.events)
	}
	last := got.chunks[len(got.chunks)-1]
	if last.Usage == nil || len(last.Choices) != 0 {
		t.Fatalf("last chunk should be usage-only, got %+v", last)
	}
	if *last.Usage != (openai.Usage{PromptTokens: 2, CompletionTokens: 2, TotalTokens: 4}) {
		t.Errorf("usage = %+v", *last.Usage)
	}
}

func TestStreamFinishReasonLength(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "1", mockprovider.HeaderStopReason: "max_tokens"})
	got := consume(context.Background(), t, h.gw.Client(), h.gw.URL, streamReq, 0, nil)
	last := got.chunks[len(got.chunks)-1].Choices[0]
	if last.FinishReason == nil || *last.FinishReason != "length" {
		t.Errorf("finish_reason = %v, want length", last.FinishReason)
	}
}

func TestStreamTTFTNoBuffering(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 5*time.Second)
	h.setMock(map[string]string{
		mockprovider.HeaderOutputTokens: "20",
		mockprovider.HeaderTTFT:         "50ms",
		mockprovider.HeaderChunkDelay:   "100ms",
	})
	got := consume(context.Background(), t, h.gw.Client(), h.gw.URL, streamReq, 0, nil)
	if !got.done() || len(got.chunks) != 22 {
		t.Fatalf("chunks=%d done=%v err=%v", len(got.chunks), got.done(), got.err)
	}
	// The role chunk arrives with message_start, before TTFT even elapses.
	// A buffering gateway would deliver it only after all 20 × 100ms.
	if got.first > 600*time.Millisecond {
		t.Errorf("first chunk after %v, want well under 600ms (buffering?)", got.first)
	}
	if got.total < 1900*time.Millisecond {
		t.Errorf("total %v, want ≥ 1.9s (mock timing not honored)", got.total)
	}
}

func TestStreamErrorBeforeHeaders(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)
	cases := []struct {
		name       string
		mock       map[string]string
		wantStatus int
		wantCode   string
	}{
		{"429", map[string]string{mockprovider.HeaderStatus: "429"}, 429, "rate_limit_exceeded"},
		{"503", map[string]string{mockprovider.HeaderStatus: "503"}, 502, "upstream_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.setMock(tc.mock)
			resp, raw := h.post(t, streamReq, nil)
			if resp.StatusCode != tc.wantStatus || resp.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("status %d content-type %q: %s", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
			}
			var e openai.ErrorBody
			if json.Unmarshal(raw, &e) != nil || e.Error.Code == nil || *e.Error.Code != tc.wantCode {
				t.Fatalf("body = %s", raw)
			}
		})
	}
}

func TestStreamErrorAfterHeaders(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "10", mockprovider.HeaderFailAfter: "3"})

	got := consume(context.Background(), t, h.gw.Client(), h.gw.URL, streamReq, 0, nil)
	if got.resp.StatusCode != 200 {
		t.Fatalf("status %d", got.resp.StatusCode)
	}
	if got.text() != "tok0 tok1 tok2" {
		t.Errorf("text before failure = %q", got.text())
	}
	if got.done() {
		t.Error("[DONE] must not follow an error event")
	}
	ee := got.errorEvent()
	if ee == nil || ee.Code == nil || *ee.Code != "upstream_stream_error" || ee.Type != openai.ErrTypeAPI {
		t.Fatalf("error event = %+v", ee)
	}
	if got.events[len(got.events)-1].Data == "" || got.errorEvent() == nil {
		t.Error("error event should be the last thing on the stream")
	}
}

func TestStreamTruncatedUpstream(t *testing.T) {
	testutil.NoLeaks(t)
	// An upstream that closes without message_stop.
	mock := newRawMock(t, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_x\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n")
	gw := newGatewayFor(t, mock.URL, 2*time.Second)
	got := consume(context.Background(), t, gw.Client(), gw.URL, streamReq, 0, nil)
	if got.text() != "partial" || got.done() || got.errorEvent() == nil {
		t.Fatalf("text=%q done=%v err=%v events=%+v", got.text(), got.done(), got.errorEvent(), got.events)
	}
}

func TestStreamClientDisconnectCancelsUpstream(t *testing.T) {
	testutil.NoLeaks(t)
	cancelled := make(chan struct{}, 1)
	h := newHarnessWithMock(t, "k", 5*time.Second, mockprovider.Options{
		OnCancel: func(*http.Request) {
			select {
			case cancelled <- struct{}{}:
			default:
			}
		},
	})
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "100", mockprovider.HeaderChunkDelay: "50ms"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := consume(ctx, t, h.gw.Client(), h.gw.URL, streamReq, 3, cancel)
	if len(got.events) != 3 {
		t.Fatalf("expected to stop after 3 events, got %d", len(got.events))
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not observe cancellation after client disconnect")
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 200*time.Millisecond) // request_timeout doubles as idle timeout for streams
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "3", mockprovider.HeaderChunkDelay: "2s"})
	got := consume(context.Background(), t, h.gw.Client(), h.gw.URL, streamReq, 0, nil)
	ee := got.errorEvent()
	if ee == nil || ee.Type != openai.ErrTypeTimeout {
		t.Fatalf("expected timeout error event, got events=%+v", got.events)
	}
	if got.total > 1500*time.Millisecond {
		t.Errorf("took %v; idle timeout not enforced", got.total)
	}
}

// --- graceful shutdown through the real server.Run ---

func runServer(t *testing.T, h http.Handler, drain time.Duration) (url string, stop context.CancelFunc, done chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan error, 1)
	go func() { done <- server.Run(ctx, ln, drain, h, slog.New(slog.DiscardHandler)) }()
	return "http://" + ln.Addr().String(), cancel, done
}

func TestShutdownLetsStreamFinishWithinDrain(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 5*time.Second)
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "5", mockprovider.HeaderChunkDelay: "100ms"})
	url, stop, done := runServer(t, h.gw.Config.Handler, 5*time.Second)

	resultc := make(chan streamed, 1)
	go func() { resultc <- consume(context.Background(), t, http.DefaultClient, url, streamReq, 0, nil) }()
	time.Sleep(150 * time.Millisecond) // stream is in flight
	stop()

	got := <-resultc
	if !got.done() || got.text() != "tok0 tok1 tok2 tok3 tok4" {
		t.Fatalf("stream should complete during drain: done=%v text=%q err=%v", got.done(), got.text(), got.err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
}

func TestShutdownPastDrainCancelsUpstream(t *testing.T) {
	testutil.NoLeaks(t)
	cancelled := make(chan struct{}, 1)
	h := newHarnessWithMock(t, "k", 10*time.Second, mockprovider.Options{
		OnCancel: func(*http.Request) {
			select {
			case cancelled <- struct{}{}:
			default:
			}
		},
	})
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "100", mockprovider.HeaderChunkDelay: "100ms"})
	url, stop, done := runServer(t, h.gw.Config.Handler, 200*time.Millisecond)

	resultc := make(chan streamed, 1)
	go func() { resultc <- consume(context.Background(), t, http.DefaultClient, url, streamReq, 0, nil) }()
	time.Sleep(250 * time.Millisecond)
	t0 := time.Now()
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if el := time.Since(t0); el > 2*time.Second {
		t.Errorf("shutdown took %v, want ≈ drain (200ms)", el)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream not cancelled after drain deadline")
	}
	got := <-resultc
	if got.done() {
		t.Error("client must not see [DONE] on a cut stream")
	}
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
}
