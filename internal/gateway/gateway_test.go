package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"llmgw/internal/auth"
	"llmgw/internal/config"
	"llmgw/internal/gateway"
	"llmgw/internal/middleware"
	"llmgw/internal/mockprovider"
	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/provider/anthropic"
	"llmgw/internal/ratelimit"
	"llmgw/internal/store"
	"llmgw/internal/testutil"
	"llmgw/internal/usage"
)

// harness hosts the gateway and the mock in-process. Mock behavior is set
// per test case by injecting X-Mock-* headers on the way in, since the
// gateway (correctly) doesn't forward client headers upstream.
type harness struct {
	gw    *httptest.Server
	mock  *httptest.Server
	logs  *bytes.Buffer
	rec   *fakeRecorder
	clk   *fakeClock
	sleep *fakeSleeper

	mu       sync.Mutex
	mockHdrs map[string]string
}

// testKey is the only key the fake authenticator accepts.
const testKey = "llmgw_testkey"

type fakeAuth struct{}

func (fakeAuth) LookupKey(_ context.Context, plaintext string) (store.Key, error) {
	if plaintext == testKey {
		return store.Key{ID: 7, Name: "test"}, nil
	}
	return store.Key{}, store.ErrKeyNotFound
}

// fakeRecorder captures usage events; fail makes RecordUsage return an error.
type fakeRecorder struct {
	mu     sync.Mutex
	events []usage.Event
	// ctxState records, at call time, whether ctx was live and had a deadline.
	ctxState []struct {
		err      error
		deadline bool
	}
	fail bool
}

func (f *fakeRecorder) RecordUsage(ctx context.Context, ev usage.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
	_, hasDeadline := ctx.Deadline()
	f.ctxState = append(f.ctxState, struct {
		err      error
		deadline bool
	}{ctx.Err(), hasDeadline})
	if f.fail {
		return errors.New("db down")
	}
	return nil
}

// last waits briefly for exactly one event and returns it.
func (f *fakeRecorder) last(t *testing.T) usage.Event {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.events)
		f.mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.events) != 1 {
		t.Fatalf("want exactly 1 usage event, got %d: %+v", len(f.events), f.events)
	}
	return f.events[0]
}

func (f *fakeRecorder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

func (f *fakeRecorder) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events, f.ctxState = nil, nil
}

func newHarness(t *testing.T, apiKey string, timeout time.Duration) *harness {
	t.Helper()
	return newHarnessWithMock(t, apiKey, timeout, mockprovider.Options{})
}

func newHarnessWithMock(t *testing.T, apiKey string, timeout time.Duration, opts mockprovider.Options) *harness {
	t.Helper()
	return newHarnessFull(t, apiKey, timeout, opts, fakeAuth{}, "")
}

// newHarnessFull additionally takes the authenticator and a `defaults:`
// YAML block (rpm/tpm); the limiter runs on the harness's fake clock.
func newHarnessFull(t *testing.T, apiKey string, timeout time.Duration, opts mockprovider.Options, keys auth.Authenticator, defaults string) *harness {
	t.Helper()
	h := &harness{logs: &bytes.Buffer{}, rec: &fakeRecorder{}, clk: newFakeClock(), sleep: &fakeSleeper{}}
	inner := mockprovider.New(opts).Handler()
	h.mock = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		for k, v := range h.mockHdrs {
			r.Header.Set(k, v)
		}
		h.mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(h.mock.Close)

	logger := slog.New(middleware.NewLogHandler(slog.NewJSONHandler(h.logs, nil)))
	limiter := ratelimit.New(ratelimit.Options{Now: h.clk.now})
	h.gw = httptest.NewServer(newGatewayFull(t, h.mock.URL, apiKey, timeout, logger, h.rec, keys, limiter, h.sleep, defaults).Handler())
	t.Cleanup(h.gw.Close)
	return h
}

// fakeSleeper records requested backoff delays and never waits. It still
// honors an already-cancelled context, as the real one would.
type fakeSleeper struct {
	mu     sync.Mutex
	delays []time.Duration
	// block, if set, is closed by the test to release a Sleep that should
	// observe a cancellation racing with it.
	onSleep func(ctx context.Context) error
}

func (f *fakeSleeper) Sleep(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	f.delays = append(f.delays, d)
	hook := f.onSleep
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	return ctx.Err()
}

func (f *fakeSleeper) slept() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.delays...)
}

// fakeClock drives the limiter in tests; nothing sleeps.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newGateway builds a gateway with one Anthropic provider at mockURL and
// one model "gpt-test" (default_max_tokens 77). Rate limits are set high
// enough that tests not about them never hit one.
func newGateway(t *testing.T, mockURL, apiKey string, timeout time.Duration, logger *slog.Logger, rec usage.Recorder) *gateway.Gateway {
	t.Helper()
	return newGatewayFull(t, mockURL, apiKey, timeout, logger, rec, fakeAuth{}, ratelimit.New(ratelimit.Options{}), &fakeSleeper{}, "")
}

func newGatewayFull(t *testing.T, mockURL, apiKey string, timeout time.Duration, logger *slog.Logger, rec usage.Recorder, keys auth.Authenticator, limiter *ratelimit.Limiter, sleeper *fakeSleeper, defaults string) *gateway.Gateway {
	t.Helper()
	if defaults == "" {
		defaults = "defaults:\n  rpm: 1000000\n  tpm: 10000000\n"
	}
	// Tests not about the breaker must not trip it across cases.
	if !strings.Contains(defaults, "breaker:") {
		defaults += "breaker:\n  failure_threshold: 1000000\n"
	}
	cfg, err := config.Parse([]byte(defaults+`
providers:
  - name: mock
    type: anthropic
    base_url: `+mockURL+`
    api_key_env: KEY
models:
  - name: gpt-test
    targets:
      - provider: mock
        upstream_model: claude-mock
    default_max_tokens: 77
`), keyOnly)
	if err != nil {
		t.Fatal(err)
	}
	gw, err := gateway.New(cfg, map[string]provider.Provider{"mock": anthropic.New(mockURL, apiKey, timeout)}, gateway.Deps{Keys: keys, Usage: rec, Limiter: limiter, Sleeper: sleeper, Now: time.Now}, logger)
	if err != nil {
		t.Fatal(err)
	}
	return gw
}

// newGatewayFor serves a gateway pointed at an arbitrary upstream URL.
func newGatewayFor(t *testing.T, upstreamURL string, timeout time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newGateway(t, upstreamURL, "k", timeout, slog.New(slog.DiscardHandler), &fakeRecorder{}).Handler())
	t.Cleanup(srv.Close)
	return srv
}

// newRawMock answers every request with a fixed SSE body and closes.
func newRawMock(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// keyOnly satisfies the config's api_key_env lookup and nothing else.
func keyOnly(k string) (string, bool) {
	switch k {
	case "KEY", "K":
		return "env-key", true
	case "LLMGW_DATABASE_URL":
		return "postgres://unused", true
	}
	return "", false
}

func (h *harness) setMock(hdrs map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.mockHdrs = hdrs
}

func (h *harness) post(t *testing.T, body string, hdrs map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.gw.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey)
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := h.gw.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

const okReq = `{"model":"gpt-test","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi there"}]}`

func TestChatCompletions(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)

	cases := []struct {
		name       string
		body       string
		mock       map[string]string
		wantStatus int
		wantType   string // error.type when wantStatus != 200
		wantParam  string
		wantCode   string
		wantFinish string
		wantUsage  openai.Usage
	}{
		{
			name: "happy path", body: okReq, wantStatus: 200, wantFinish: "stop",
			wantUsage: openai.Usage{PromptTokens: 4, CompletionTokens: 8, TotalTokens: 12},
		},
		{
			name: "max_tokens finish reason", body: okReq,
			mock:       map[string]string{mockprovider.HeaderStopReason: "max_tokens", mockprovider.HeaderOutputTokens: "2"},
			wantStatus: 200, wantFinish: "length",
			wantUsage: openai.Usage{PromptTokens: 4, CompletionTokens: 2, TotalTokens: 6},
		},
		{
			name: "stop sequence finish reason", body: okReq,
			mock:       map[string]string{mockprovider.HeaderStopReason: "stop_sequence"},
			wantStatus: 200, wantFinish: "stop",
			wantUsage: openai.Usage{PromptTokens: 4, CompletionTokens: 8, TotalTokens: 12},
		},
		{name: "unknown model", body: `{"model":"nope","messages":[{"role":"user","content":"x"}]}`, wantStatus: 404, wantType: openai.ErrTypeNotFound, wantParam: "model", wantCode: "model_not_found"},
		{name: "missing model", body: `{"messages":[{"role":"user","content":"x"}]}`, wantStatus: 400, wantType: openai.ErrTypeInvalidRequest, wantParam: "model"},
		{name: "malformed json", body: `{"model":`, wantStatus: 400, wantType: openai.ErrTypeInvalidRequest},
		{name: "unsupported param tools", body: `{"model":"gpt-test","tools":[{"type":"function"}],"messages":[{"role":"user","content":"x"}]}`, wantStatus: 400, wantType: openai.ErrTypeInvalidRequest, wantParam: "tools", wantCode: "unsupported_parameter"},
		{name: "stream_options without stream", body: `{"model":"gpt-test","stream_options":{"include_usage":true},"messages":[{"role":"user","content":"x"}]}`, wantStatus: 400, wantType: openai.ErrTypeInvalidRequest, wantParam: "stream_options"},
		{name: "unsupported n=2", body: `{"model":"gpt-test","n":2,"messages":[{"role":"user","content":"x"}]}`, wantStatus: 400, wantType: openai.ErrTypeInvalidRequest, wantParam: "n"},
		{name: "empty messages", body: `{"model":"gpt-test","messages":[]}`, wantStatus: 400, wantType: openai.ErrTypeInvalidRequest, wantParam: "messages"},
		{name: "upstream 429", body: okReq, mock: map[string]string{mockprovider.HeaderStatus: "429"}, wantStatus: 429, wantType: openai.ErrTypeRateLimit, wantCode: "rate_limit_exceeded"},
		{name: "upstream 500", body: okReq, mock: map[string]string{mockprovider.HeaderStatus: "500"}, wantStatus: 502, wantType: openai.ErrTypeAPI, wantCode: "upstream_error"},
		{name: "upstream 503", body: okReq, mock: map[string]string{mockprovider.HeaderStatus: "503"}, wantStatus: 502, wantType: openai.ErrTypeAPI, wantCode: "upstream_error"},
		{name: "upstream 529 overloaded", body: okReq, mock: map[string]string{mockprovider.HeaderStatus: "529"}, wantStatus: 502, wantType: openai.ErrTypeAPI, wantCode: "upstream_error"},
		{name: "upstream 400 is our bug", body: okReq, mock: map[string]string{mockprovider.HeaderStatus: "400"}, wantStatus: 502, wantType: openai.ErrTypeAPI, wantCode: "upstream_bad_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.setMock(tc.mock)
			resp, raw := h.post(t, tc.body, map[string]string{middleware.HeaderRequestID: "rid-" + tc.name})
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", resp.StatusCode, tc.wantStatus, raw)
			}
			if got := resp.Header.Get(middleware.HeaderRequestID); got != "rid-"+tc.name {
				t.Errorf("X-Request-ID = %q, want echoed", got)
			}
			if tc.wantStatus != 200 {
				var e openai.ErrorBody
				if err := json.Unmarshal(raw, &e); err != nil || e.Error.Message == "" {
					t.Fatalf("not an OpenAI error body: %s", raw)
				}
				if e.Error.Type != tc.wantType {
					t.Errorf("error.type = %q, want %q", e.Error.Type, tc.wantType)
				}
				if tc.wantParam != "" && (e.Error.Param == nil || *e.Error.Param != tc.wantParam) {
					t.Errorf("error.param = %v, want %q", e.Error.Param, tc.wantParam)
				}
				if tc.wantCode != "" && (e.Error.Code == nil || *e.Error.Code != tc.wantCode) {
					t.Errorf("error.code = %v, want %q", e.Error.Code, tc.wantCode)
				}
				return
			}
			var cr openai.ChatResponse
			if err := json.Unmarshal(raw, &cr); err != nil {
				t.Fatalf("bad response: %v: %s", err, raw)
			}
			if cr.Object != "chat.completion" || cr.Model != "gpt-test" || !strings.HasPrefix(cr.ID, "chatcmpl-") || cr.Created == 0 {
				t.Errorf("envelope = %+v", cr)
			}
			if len(cr.Choices) != 1 || cr.Choices[0].FinishReason != tc.wantFinish || cr.Choices[0].Message.Role != "assistant" {
				t.Errorf("choices = %+v, want finish %q", cr.Choices, tc.wantFinish)
			}
			if cr.Usage != tc.wantUsage {
				t.Errorf("usage = %+v, want %+v", cr.Usage, tc.wantUsage)
			}
		})
	}
}

func TestRequestIDGeneratedAndLogged(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 2*time.Second)
	resp, _ := h.post(t, okReq, nil)
	id := resp.Header.Get(middleware.HeaderRequestID)
	if len(id) != 32 {
		t.Fatalf("generated id = %q, want 32 hex chars", id)
	}
	for _, line := range bytes.Split(bytes.TrimSpace(h.logs.Bytes()), []byte("\n")) {
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("bad log line %s", line)
		}
		if rec["request_id"] != id {
			t.Errorf("log line without request_id %q: %s", id, line)
		}
	}
}

func TestDefaultMaxTokensApplied(t *testing.T) {
	testutil.NoLeaks(t)
	var seen int
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seen = req.MaxTokens
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer mock.Close()

	cfg, err := config.Parse([]byte("providers:\n  - {name: m, type: anthropic, base_url: "+mock.URL+", api_key_env: K}\nmodels:\n  - {name: x, targets: [{provider: m, upstream_model: u}], default_max_tokens: 77}\n"),
		keyOnly)
	if err != nil {
		t.Fatal(err)
	}
	gw, err := gateway.New(cfg, map[string]provider.Provider{"m": anthropic.New(mock.URL, "k", time.Second)}, gateway.Deps{Keys: fakeAuth{}, Usage: &fakeRecorder{}, Limiter: ratelimit.New(ratelimit.Options{}), Sleeper: &fakeSleeper{}, Now: time.Now}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"x","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+testKey)
	gw.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if seen != 77 {
		t.Fatalf("upstream max_tokens = %d, want 77 from config", seen)
	}
}

func TestUpstreamTimeout(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", 150*time.Millisecond)
	h.setMock(map[string]string{mockprovider.HeaderLatency: "5s"})
	start := time.Now()
	resp, raw := h.post(t, okReq, nil)
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status %d, want 504: %s", resp.StatusCode, raw)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("took %v; deadline not enforced", el)
	}
	var e openai.ErrorBody
	_ = json.Unmarshal(raw, &e)
	if e.Error.Type != openai.ErrTypeTimeout {
		t.Errorf("error.type = %q", e.Error.Type)
	}
}

func TestUpstreamUnavailable(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", time.Second)
	h.mock.Close() // nothing listening any more
	resp, raw := h.post(t, okReq, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502: %s", resp.StatusCode, raw)
	}
	var e openai.ErrorBody
	_ = json.Unmarshal(raw, &e)
	if e.Error.Code == nil || *e.Error.Code != "upstream_unavailable" {
		t.Errorf("error = %+v", e.Error)
	}
}

func TestUpstreamAuthFailureIsNot401(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "", time.Second) // empty key → mock answers 401
	resp, raw := h.post(t, okReq, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500: %s", resp.StatusCode, raw)
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("upstream status 401")) {
		t.Errorf("expected upstream 401 in logs, got: %s", h.logs)
	}
}

func TestUnknownRoute(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", time.Second)
	req, _ := http.NewRequest(http.MethodGet, h.gw.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := h.gw.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var e openai.ErrorBody
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil || resp.StatusCode != 404 {
		t.Fatalf("status %d err %v", resp.StatusCode, err)
	}
}

func TestAuthRequired(t *testing.T) {
	testutil.NoLeaks(t)
	h := newHarness(t, "k", time.Second)
	cases := []struct {
		name   string
		path   string
		header string
		want   int
	}{
		{"no key on chat", "/v1/chat/completions", "", 401},
		{"bad key on chat", "/v1/chat/completions", "Bearer llmgw_wrong", 401},
		{"no key on unknown v1 route", "/v1/whatever", "", 401},
		{"healthz open", "/healthz", "", 200},
		// expvar publishes process-wide counters, the command line and
		// memstats. It belongs to the operator, on LLMGW_ADMIN_ADDR, and
		// must not be reachable through the public listener at all.
		{"debug vars not public", "/debug/vars", "", 404},
		{"debug vars not public with a key", "/debug/vars", "Bearer " + testKey, 404},
		{"pprof not public", "/debug/pprof/", "", 404},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			method := http.MethodPost
			if tc.path == "/healthz" || strings.HasPrefix(tc.path, "/debug/") {
				method = http.MethodGet
			}
			req, _ := http.NewRequest(method, h.gw.URL+tc.path, strings.NewReader(okReq))
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			req.Header.Set(middleware.HeaderRequestID, "rid-auth")
			resp, err := h.gw.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
			}
			if resp.Header.Get(middleware.HeaderRequestID) != "rid-auth" {
				t.Error("request id not echoed")
			}
			if tc.want == 401 {
				var e openai.ErrorBody
				if json.NewDecoder(resp.Body).Decode(&e) != nil || e.Error.Type != openai.ErrTypeAuthentication {
					t.Errorf("error = %+v", e.Error)
				}
			}
		})
	}
	if h.rec.count() != 0 {
		t.Errorf("unauthenticated requests must not record usage, got %d", h.rec.count())
	}
	if bytes.Contains(h.logs.Bytes(), []byte(testKey)) {
		t.Error("api key leaked into logs")
	}
}
