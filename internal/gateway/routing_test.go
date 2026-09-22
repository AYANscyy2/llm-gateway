package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"llmgw/internal/config"
	"llmgw/internal/gateway"
	"llmgw/internal/middleware"
	"llmgw/internal/mockprovider"
	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/provider/anthropic"
	"llmgw/internal/provider/openaicompat"
	"llmgw/internal/ratelimit"
	"llmgw/internal/testutil"
	"llmgw/internal/usage"
)

// chainHarness hosts a gateway with two providers, both backed by the one
// mock server (it speaks both wire formats), and records which upstream
// path each request hit.
type chainHarness struct {
	*harness
	m     *mockprovider.Mock
	mu    sync.Mutex
	paths []string
}

func newChainHarness(t *testing.T, defaults string) *chainHarness {
	t.Helper()
	return newChainHarnessTimeout(t, defaults, 2*time.Second)
}

// newChainHarnessTimeout also sets both providers' request_timeout (header
// timeout and stream idle limit).
func newChainHarnessTimeout(t *testing.T, defaults string, timeout time.Duration) *chainHarness {
	t.Helper()
	ch := &chainHarness{harness: &harness{logs: &bytes.Buffer{}, rec: &fakeRecorder{}, clk: newFakeClock(), sleep: &fakeSleeper{}}, m: mockprovider.New(mockprovider.Options{})}
	inner := ch.m.Handler()
	ch.mock = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch.mu.Lock()
		ch.paths = append(ch.paths, r.URL.Path)
		ch.mu.Unlock()
		ch.harness.mu.Lock()
		for k, v := range ch.mockHdrs {
			r.Header.Set(k, v)
		}
		ch.harness.mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(ch.mock.Close)

	if defaults == "" {
		defaults = "defaults:\n  rpm: 1000000\n  tpm: 10000000\n"
	}
	// Tests not about the breaker must not trip it across cases.
	if !strings.Contains(defaults, "breaker:") {
		defaults += "breaker:\n  failure_threshold: 1000000\n"
	}
	cfg, err := config.Parse([]byte(defaults+`
providers:
  - name: oai
    type: openai
    base_url: `+ch.mock.URL+`
    api_key_env: KEY
  - name: mock
    type: anthropic
    base_url: `+ch.mock.URL+`
    api_key_env: KEY
models:
  - name: gpt-chain
    default_max_tokens: 77
    targets:
      - provider: oai
        upstream_model: gpt-mini
      - provider: mock
        upstream_model: claude-mock
        cross_model: true
  - name: claude-chain
    targets:
      - provider: mock
        upstream_model: claude-x
      - provider: oai
        upstream_model: claude-x
`), keyOnly)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(middleware.NewLogHandler(slog.NewJSONHandler(ch.logs, nil)))
	limiter := ratelimit.New(ratelimit.Options{Now: ch.clk.now})
	providers := map[string]provider.Provider{
		"oai":  openaicompat.New(ch.mock.URL, "k", timeout),
		"mock": anthropic.New(ch.mock.URL, "k", timeout),
	}
	gw, err := gateway.New(cfg, providers, gateway.Deps{Keys: fakeAuth{}, Usage: ch.rec, Limiter: limiter, Sleeper: ch.sleep, Now: ch.clk.now}, logger)
	if err != nil {
		t.Fatal(err)
	}
	ch.gw = httptest.NewServer(gw.Handler())
	t.Cleanup(ch.gw.Close)
	return ch
}

func (ch *chainHarness) lastPath(t *testing.T) string {
	t.Helper()
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if len(ch.paths) == 0 {
		t.Fatal("no upstream call recorded")
	}
	return ch.paths[len(ch.paths)-1]
}

func wantAttemptHeaders(t *testing.T, h http.Header, provider string, attempts string) {
	t.Helper()
	if got := h.Get("x-llmgw-provider"); got != provider {
		t.Errorf("x-llmgw-provider = %q, want %q", got, provider)
	}
	if got := h.Get("x-llmgw-attempts"); got != attempts {
		t.Errorf("x-llmgw-attempts = %q, want %q", got, attempts)
	}
}

func TestChainDispatchesPrimary(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "")
	cases := []struct {
		model, wantProvider, wantPath, wantUpstream string
	}{
		{"gpt-chain", "oai", "/v1/chat/completions", "gpt-mini"},
		{"claude-chain", "mock", "/v1/messages", "claude-x"},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			ch.rec.reset()
			resp, raw := ch.post(t, `{"model":"`+tc.model+`","messages":[{"role":"user","content":"hi there"}]}`, nil)
			if resp.StatusCode != 200 {
				t.Fatalf("status %d: %s", resp.StatusCode, raw)
			}
			wantAttemptHeaders(t, resp.Header, tc.wantProvider, "1")
			if got := ch.lastPath(t); got != tc.wantPath {
				t.Errorf("upstream path = %s, want %s", got, tc.wantPath)
			}
			var out openai.ChatResponse
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
			// Primary targets are never cross-model: the client sees its own name.
			if out.Model != tc.model || out.Choices[0].Message.Content != "tok0 tok1 tok2 tok3 tok4 tok5 tok6 tok7" {
				t.Errorf("response = %+v", out)
			}
			if out.Usage != (openai.Usage{PromptTokens: 2, CompletionTokens: 8, TotalTokens: 10}) {
				t.Errorf("usage = %+v", out.Usage)
			}
			ev := ch.rec.last(t)
			if ev.Provider != tc.wantProvider || ev.UpstreamModel != tc.wantUpstream || ev.Model != tc.model || ev.Status != usage.StatusCompleted || ev.Source != usage.SourceProvider {
				t.Errorf("usage row = %+v", ev)
			}
		})
	}
}

func TestChainStreamViaOpenAI(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "")
	ch.setMock(map[string]string{mockprovider.HeaderOutputTokens: "3"})

	body := `{"model":"gpt-chain","stream":true,"messages":[{"role":"user","content":"hi there"}]}`
	got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, body, 0, nil)
	if got.resp.StatusCode != 200 || got.err != nil || !got.done() {
		t.Fatalf("status %d err %v done %t", got.resp.StatusCode, got.err, got.done())
	}
	wantAttemptHeaders(t, got.resp.Header, "oai", "1")
	if got.text() != "tok0 tok1 tok2" {
		t.Errorf("text = %q", got.text())
	}
	// role + 3 content + finish; the usage chunk the adapter requested on
	// the client's behalf must not leak through.
	if len(got.chunks) != 5 {
		t.Fatalf("want 5 chunks, got %d", len(got.chunks))
	}
	for i, c := range got.chunks {
		if c.Model != "gpt-chain" || c.Usage != nil {
			t.Errorf("chunk %d = %+v", i, c)
		}
	}
	ev := ch.rec.last(t)
	if ev.Provider != "oai" || !ev.Stream || ev.Status != usage.StatusCompleted || ev.Source != usage.SourceProvider ||
		ev.PromptTokens != 2 || ev.CompletionTokens != 3 {
		t.Errorf("usage row = %+v", ev)
	}

	// With include_usage the same chunk is forwarded.
	body = `{"model":"gpt-chain","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi there"}]}`
	got = consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, body, 0, nil)
	if !got.done() || len(got.chunks) != 6 || got.chunks[5].Usage == nil || got.chunks[5].Usage.TotalTokens != 5 {
		t.Fatalf("include_usage: done %t chunks %d last %+v", got.done(), len(got.chunks), got.chunks[len(got.chunks)-1])
	}
}

func TestAttemptHeadersOnErrors(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "")
	// Every target 503s: both are tried twice, the last one is reported.
	ch.setMock(map[string]string{mockprovider.HeaderStatus: "503"})

	resp, raw := ch.post(t, `{"model":"gpt-chain","messages":[{"role":"user","content":"x"}]}`, nil)
	if resp.StatusCode != 502 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	wantAttemptHeaders(t, resp.Header, "mock", "4")
	if ev := ch.rec.last(t); ev.Status != usage.StatusError || ev.Provider != "mock" || len(ev.Attempts) != 4 {
		t.Errorf("usage row = %+v", ev)
	}

	// A stream that fails before the commit point is a JSON error with
	// the same headers.
	got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL,
		`{"model":"gpt-chain","stream":true,"messages":[{"role":"user","content":"x"}]}`, 0, nil)
	if got.resp.StatusCode != 502 {
		t.Fatalf("stream status %d", got.resp.StatusCode)
	}
	wantAttemptHeaders(t, got.resp.Header, "mock", "4")
}

func TestAttemptHeadersAbsentWhenRateLimited(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "defaults:\n  rpm: 1\n  tpm: 1000000\n")
	body := `{"model":"gpt-chain","messages":[{"role":"user","content":"x"}]}`
	if resp, _ := ch.post(t, body, nil); resp.StatusCode != 200 {
		t.Fatalf("first request status %d", resp.StatusCode)
	}
	resp, _ := ch.post(t, body, nil)
	if resp.StatusCode != 429 {
		t.Fatalf("second request status %d, want 429", resp.StatusCode)
	}
	// No upstream was attempted, so claiming a provider would be a lie.
	if resp.Header.Get("x-llmgw-provider") != "" || resp.Header.Get("x-llmgw-attempts") != "" {
		t.Errorf("rate-limited response carries attempt headers: %v", resp.Header)
	}
}
