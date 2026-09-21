package gateway_test

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"llmgw/internal/mockprovider"
	"llmgw/internal/testutil"
	"llmgw/internal/usage"
)

func TestUsageNonStream(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)

	cases := []struct {
		name       string
		body       string
		mock       map[string]string
		wantRows   int
		wantStatus usage.Status
		wantSource usage.Source
		wantTokens [2]int
		wantFinish string
	}{
		{name: "success", body: okReq, wantRows: 1, wantStatus: usage.StatusCompleted, wantSource: usage.SourceProvider, wantTokens: [2]int{4, 8}, wantFinish: "stop"},
		{name: "upstream 429", body: okReq, mock: map[string]string{mockprovider.HeaderStatus: "429"}, wantRows: 1, wantStatus: usage.StatusError, wantSource: usage.SourceEstimated},
		{name: "unknown model: no row", body: `{"model":"nope","messages":[{"role":"user","content":"x"}]}`},
		{name: "unsupported param: no row", body: `{"model":"gpt-test","tools":[{}],"messages":[{"role":"user","content":"x"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.rec.reset()
			h.setMock(tc.mock)
			h.post(t, tc.body, map[string]string{"X-Request-ID": "rid-" + tc.name})
			if tc.wantRows == 0 {
				time.Sleep(20 * time.Millisecond)
				if n := h.rec.count(); n != 0 {
					t.Fatalf("want no usage row, got %d", n)
				}
				return
			}
			ev := h.rec.last(t)
			if ev.RequestID != "rid-"+tc.name || ev.APIKeyID != 7 || ev.Model != "gpt-test" || ev.UpstreamModel != "claude-mock" || ev.Provider != "mock" || ev.Stream {
				t.Errorf("identity fields = %+v", ev)
			}
			if ev.Status != tc.wantStatus || ev.Source != tc.wantSource || ev.FinishReason != tc.wantFinish {
				t.Errorf("status=%s source=%s finish=%q, want %s %s %q", ev.Status, ev.Source, ev.FinishReason, tc.wantStatus, tc.wantSource, tc.wantFinish)
			}
			if [2]int{ev.PromptTokens, ev.CompletionTokens} != tc.wantTokens {
				t.Errorf("tokens = %d/%d, want %v", ev.PromptTokens, ev.CompletionTokens, tc.wantTokens)
			}
			if ev.TTFTMS != nil {
				t.Errorf("non-stream ttft should be nil, got %d", *ev.TTFTMS)
			}
		})
	}
}

func TestUsageStream(t *testing.T) {
	testutil.NoLeaks(t)
	cancelled := make(chan struct{}, 1)
	h := newHarnessWithMock(t, "k", 2*time.Second, mockprovider.Options{
		OnCancel: func(*http.Request) {
			select {
			case cancelled <- struct{}{}:
			default:
			}
		},
	})

	cases := []struct {
		name       string
		body       string
		mock       map[string]string
		stopAfter  int
		wantStatus usage.Status
		wantSource usage.Source
		wantTokens [2]int
		wantFinish string
	}{
		{
			name: "complete", body: streamReq, mock: map[string]string{mockprovider.HeaderOutputTokens: "3"},
			wantStatus: usage.StatusCompleted, wantSource: usage.SourceProvider, wantTokens: [2]int{2, 3}, wantFinish: "stop",
		},
		{
			name: "fail after 3: completion estimated", body: streamReq,
			mock:       map[string]string{mockprovider.HeaderOutputTokens: "10", mockprovider.HeaderFailAfter: "3"},
			wantStatus: usage.StatusError, wantSource: usage.SourceEstimated,
			wantTokens: [2]int{2, usage.Estimate("tok0 tok1 tok2")}, // prompt from message_start, completion from 14 bytes → 4
		},
		{
			name: "client disconnect: cancelled, estimated", body: streamReq,
			mock:       map[string]string{mockprovider.HeaderOutputTokens: "50", mockprovider.HeaderChunkDelay: "30ms"},
			stopAfter:  3, // role chunk + 2 content chunks = "tok0 tok1" = 9 bytes → 3
			wantStatus: usage.StatusCancelled, wantSource: usage.SourceEstimated, wantTokens: [2]int{2, 3},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.rec.reset()
			h.setMock(tc.mock)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			consume(ctx, t, h.gw.Client(), h.gw.URL, tc.body, tc.stopAfter, cancel)
			if tc.stopAfter > 0 {
				<-cancelled
			}
			ev := h.rec.last(t)
			if !ev.Stream || ev.APIKeyID != 7 {
				t.Errorf("identity = %+v", ev)
			}
			if ev.Status != tc.wantStatus || ev.Source != tc.wantSource || ev.FinishReason != tc.wantFinish {
				t.Errorf("status=%s source=%s finish=%q, want %s %s %q", ev.Status, ev.Source, ev.FinishReason, tc.wantStatus, tc.wantSource, tc.wantFinish)
			}
			if [2]int{ev.PromptTokens, ev.CompletionTokens} != tc.wantTokens {
				t.Errorf("tokens = %d/%d, want %v", ev.PromptTokens, ev.CompletionTokens, tc.wantTokens)
			}
			if ev.TTFTMS == nil || *ev.TTFTMS < 0 || ev.LatencyMS < *ev.TTFTMS {
				t.Errorf("ttft=%v latency=%d", ev.TTFTMS, ev.LatencyMS)
			}
		})
	}
}

func TestUsageRecorderFailureDoesNotAffectResponse(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)
	h.rec.fail = true
	resp, raw := h.post(t, okReq, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	h.rec.last(t)
	if !bytes.Contains(h.logs.Bytes(), []byte("record usage")) {
		t.Errorf("recorder failure not logged: %s", h.logs)
	}
}

func TestUsageWrittenOnDetachedContext(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "50", mockprovider.HeaderChunkDelay: "20ms"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	consume(ctx, t, h.gw.Client(), h.gw.URL, streamReq, 2, cancel)
	h.rec.last(t)
	h.rec.mu.Lock()
	st := h.rec.ctxState[0]
	h.rec.mu.Unlock()
	// The request context was cancelled by the disconnect; the recorder's
	// must have been live, with its own deadline.
	if st.err != nil {
		t.Fatalf("recorder ctx already cancelled: %v", st.err)
	}
	if !st.deadline {
		t.Error("recorder ctx should carry its own deadline")
	}
}

func TestUsageEstimate(t *testing.T) {
	for in, want := range map[string]int{"": 0, "abcd": 1, "abcde": 2, "tok0 tok1 tok2": 4} {
		if got := usage.Estimate(in); got != want {
			t.Errorf("Estimate(%q) = %d, want %d", in, got, want)
		}
	}
}
