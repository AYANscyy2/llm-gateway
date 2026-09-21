package mockprovider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llmgw/internal/sse"
	"llmgw/internal/testutil"
)

const streamBody = `{"model":"m","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`

func streamEvents(t *testing.T, srv *httptest.Server, hdr map[string]string) []sse.Event {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(streamBody))
	req.Header.Set("x-api-key", "k")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d content-type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	r := sse.NewReader(resp.Body)
	var out []sse.Event
	for {
		ev, err := r.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
}

func names(evs []sse.Event) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.Name
	}
	return out
}

func TestStream(t *testing.T) {
	testutil.NoLeaks(t)
	srv := httptest.NewServer(Handler())
	defer srv.Close()

	cases := []struct {
		name      string
		hdr       map[string]string
		wantNames string
		wantText  string
		wantStop  string
	}{
		{
			name: "default 3 tokens", hdr: map[string]string{HeaderOutputTokens: "3"},
			wantNames: "message_start content_block_start ping content_block_delta content_block_delta content_block_delta content_block_stop message_delta message_stop",
			wantText:  "tok0 tok1 tok2", wantStop: "end_turn",
		},
		{
			name: "max_tokens stop", hdr: map[string]string{HeaderOutputTokens: "1", HeaderStopReason: "max_tokens"},
			wantNames: "message_start content_block_start ping content_block_delta content_block_stop message_delta message_stop",
			wantText:  "tok0", wantStop: "max_tokens",
		},
		{
			name: "fail after 2", hdr: map[string]string{HeaderOutputTokens: "5", HeaderFailAfter: "2"},
			wantNames: "message_start content_block_start ping content_block_delta content_block_delta error",
			wantText:  "tok0 tok1",
		},
		{
			name: "fail after all deltas", hdr: map[string]string{HeaderOutputTokens: "1", HeaderFailAfter: "1"},
			wantNames: "message_start content_block_start ping content_block_delta error",
			wantText:  "tok0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evs := streamEvents(t, srv, tc.hdr)
			if got := strings.Join(names(evs), " "); got != tc.wantNames {
				t.Fatalf("events:\n got %s\nwant %s", got, tc.wantNames)
			}
			var text strings.Builder
			var stop string
			for _, e := range evs {
				var d struct {
					Delta struct {
						Text       string `json:"text"`
						StopReason string `json:"stop_reason"`
					} `json:"delta"`
				}
				_ = json.Unmarshal([]byte(e.Data), &d)
				switch e.Name {
				case "content_block_delta":
					text.WriteString(d.Delta.Text)
				case "message_delta":
					stop = d.Delta.StopReason
				}
			}
			if text.String() != tc.wantText || stop != tc.wantStop {
				t.Errorf("text %q stop %q, want %q %q", text.String(), stop, tc.wantText, tc.wantStop)
			}
		})
	}
}

func TestStreamTiming(t *testing.T) {
	testutil.NoLeaks(t)
	srv := httptest.NewServer(Handler())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(streamBody))
	req.Header.Set("x-api-key", "k")
	req.Header.Set(HeaderOutputTokens, "5")
	req.Header.Set(HeaderTTFT, "50ms")
	req.Header.Set(HeaderChunkDelay, "100ms")
	start := time.Now()
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	r := sse.NewReader(resp.Body)
	var firstDelta, last time.Duration
	for {
		ev, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if ev.Name == "content_block_delta" && firstDelta == 0 {
			firstDelta = time.Since(start)
		}
		last = time.Since(start)
	}
	if firstDelta < 50*time.Millisecond || firstDelta > 400*time.Millisecond {
		t.Errorf("first delta at %v, want ≈50ms", firstDelta)
	}
	if last < 450*time.Millisecond {
		t.Errorf("stream finished at %v, want ≥ 450ms (4 × 100ms after TTFT)", last)
	}
}

func TestStreamClientCancelObserved(t *testing.T) {
	testutil.NoLeaks(t)
	cancelled := make(chan struct{}, 1)
	srv := httptest.NewServer(New(Options{OnCancel: func(*http.Request) { cancelled <- struct{}{} }}).Handler())
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(streamBody))
	req.Header.Set("x-api-key", "k")
	req.Header.Set(HeaderOutputTokens, "100")
	req.Header.Set(HeaderChunkDelay, "50ms")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r := sse.NewReader(resp.Body)
	for i := 0; i < 5; i++ {
		if _, err := r.Next(); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("mock did not observe cancellation")
	}
}
