package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llmgw/internal/config"
	"llmgw/internal/gateway"
	"llmgw/internal/middleware"
	"llmgw/internal/mockprovider"
	"llmgw/internal/provider"
	"llmgw/internal/provider/anthropic"
	"llmgw/internal/ratelimit"
	"llmgw/internal/retry"
	"llmgw/internal/testutil"
)

// benchHarness is newHarness with LLMGW_BENCH_METRICS under test control and
// fixed X-Mock-* headers applied to every upstream call, so the upstream
// time a request spends is known to the test.
type benchHarness struct {
	gw      *httptest.Server
	mockURL string
	logs    *bytes.Buffer
}

func newBenchHarness(t *testing.T, on bool, defaults string, mockHdrs map[string]string) *benchHarness {
	t.Helper()
	return newBenchHarnessWithSleeper(t, on, defaults, mockHdrs, &fakeSleeper{})
}

func newBenchHarnessWithSleeper(t *testing.T, on bool, defaults string, mockHdrs map[string]string, sleeper retry.Sleeper) *benchHarness {
	t.Helper()
	inner := mockprovider.Handler()
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range mockHdrs {
			r.Header.Set(k, v)
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(mock.Close)

	env := func(k string) (string, bool) {
		if k == "LLMGW_BENCH_METRICS" {
			if !on {
				return "", false
			}
			return "1", true
		}
		return keyOnly(k)
	}
	if defaults == "" {
		defaults = "defaults:\n  rpm: 1000000\n  tpm: 10000000\n"
	}
	cfg, err := config.Parse([]byte(defaults+`
providers:
  - name: mock
    type: anthropic
    base_url: `+mock.URL+`
    api_key_env: KEY
models:
  - name: gpt-test
    targets:
      - provider: mock
        upstream_model: claude-mock
`), env)
	if err != nil {
		t.Fatal(err)
	}
	h := &benchHarness{logs: &bytes.Buffer{}, mockURL: mock.URL}
	logger := slog.New(middleware.NewLogHandler(slog.NewJSONHandler(h.logs, nil)))
	gw, err := gateway.New(cfg, map[string]provider.Provider{"mock": anthropic.New(mock.URL, "k", 10*time.Second)},
		gateway.Deps{Keys: fakeAuth{}, Usage: &fakeRecorder{}, Limiter: ratelimit.New(ratelimit.Options{}), Sleeper: sleeper, Now: time.Now}, logger)
	if err != nil {
		t.Fatal(err)
	}
	h.gw = httptest.NewServer(gw.Handler())
	t.Cleanup(h.gw.Close)
	return h
}

func (h *benchHarness) post(t *testing.T, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.gw.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// benchLines returns every "bench" log line as a decoded map.
func (h *benchHarness) benchLines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if m["msg"] == "bench" {
			out = append(out, m)
		}
	}
	return out
}

func num(t *testing.T, m map[string]any, k string) float64 {
	t.Helper()
	v, ok := m[k]
	if !ok {
		t.Fatalf("bench line has no %q: %v", k, m)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("bench line %q is %T, want number", k, v)
	}
	return f
}

// TestBenchMetricsOff is the default: the timing line must not appear, so
// the shipped configuration logs no extra line per request.
func TestBenchMetricsOff(t *testing.T) {
	testutil.NoLeaks(t)
	h := newBenchHarness(t, false, "", map[string]string{"X-Mock-Latency": "20ms"})
	if got := h.post(t, `{"model":"gpt-test","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`).StatusCode; got != 200 {
		t.Fatalf("status = %d, want 200", got)
	}
	if lines := h.benchLines(t); len(lines) != 0 {
		t.Fatalf("bench disabled but got %d bench lines: %v", len(lines), lines)
	}
}

// TestBenchMetricsJSON checks the split: a mock that sleeps a known time
// must show up as upstream_us, and the overhead must be the remainder.
func TestBenchMetricsJSON(t *testing.T) {
	testutil.NoLeaks(t)
	const latency = 60 * time.Millisecond
	h := newBenchHarness(t, true, "", map[string]string{"X-Mock-Latency": latency.String()})
	if got := h.post(t, `{"model":"gpt-test","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`).StatusCode; got != 200 {
		t.Fatalf("status = %d, want 200", got)
	}
	lines := h.benchLines(t)
	if len(lines) != 1 {
		t.Fatalf("want 1 bench line, got %d: %v", len(lines), lines)
	}
	m := lines[0]
	total, up, over := num(t, m, "total_us"), num(t, m, "upstream_us"), num(t, m, "overhead_us")
	if want := float64(latency.Microseconds()); up < want {
		t.Errorf("upstream_us = %v, want >= %v (the mock slept that long)", up, want)
	}
	if up > total {
		t.Errorf("upstream_us = %v exceeds total_us = %v", up, total)
	}
	// Each field is truncated to whole microseconds independently, so the
	// three can disagree by one.
	if got := total - up; got-over > 1 || over-got > 1 {
		t.Errorf("overhead_us = %v, want total-upstream = %v", over, got)
	}
	// The gateway's own work is small next to a 60ms upstream; if this ever
	// fails the instrumentation is measuring the wrong span.
	if over > float64(latency.Microseconds()) {
		t.Errorf("overhead_us = %v exceeds the mock's own latency; upstream time is being misattributed", over)
	}
	if m["stream"] != false || m["status"] != "completed" || num(t, m, "attempts") != 1 {
		t.Errorf("bench line misdescribes the request: %v", m)
	}
	if _, ok := m["ttft_us"]; ok {
		t.Errorf("non-streaming request reported ttft_us: %v", m)
	}
}

// TestBenchMetricsStream: the pull loop's Next calls are upstream time, and
// TTFT is reported at microsecond resolution (the usage row's is in ms).
func TestBenchMetricsStream(t *testing.T) {
	testutil.NoLeaks(t)
	h := newBenchHarness(t, true, "", map[string]string{
		"X-Mock-TTFT": "30ms", "X-Mock-Chunk-Delay": "10ms", "X-Mock-Output-Tokens": "4",
	})
	resp := h.post(t, `{"model":"gpt-test","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read stream: %v", err)
	}
	lines := h.benchLines(t)
	if len(lines) != 1 {
		t.Fatalf("want 1 bench line, got %d: %v", len(lines), lines)
	}
	m := lines[0]
	if m["stream"] != true {
		t.Errorf("stream = %v, want true", m["stream"])
	}
	ttft := num(t, m, "ttft_us")
	if want := float64((30 * time.Millisecond).Microseconds()); ttft < want {
		t.Errorf("ttft_us = %v, want >= %v", ttft, want)
	}
	// TTFT + three 10ms inter-chunk gaps are all upstream waits.
	if want := float64((60 * time.Millisecond).Microseconds()); num(t, m, "upstream_us") < want {
		t.Errorf("upstream_us = %v, want >= %v", num(t, m, "upstream_us"), want)
	}
	if num(t, m, "overhead_us") > num(t, m, "upstream_us") {
		t.Errorf("overhead exceeds upstream on a deliberately slow stream: %v", m)
	}
}

// TestBenchMetricsNoUpstream: a request the limiter rejected never called a
// provider, so all of its time is gateway overhead.
func TestBenchMetricsNoUpstream(t *testing.T) {
	testutil.NoLeaks(t)
	h := newBenchHarness(t, true, "defaults:\n  rpm: 1\n  tpm: 10000000\n", nil)
	body := `{"model":"gpt-test","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`
	if got := h.post(t, body).StatusCode; got != 200 {
		t.Fatalf("first status = %d, want 200", got)
	}
	if got := h.post(t, body).StatusCode; got != 429 {
		t.Fatalf("second status = %d, want 429", got)
	}
	lines := h.benchLines(t)
	if len(lines) != 2 {
		t.Fatalf("want 2 bench lines, got %d: %v", len(lines), lines)
	}
	m := lines[1]
	if m["status"] != "rate_limited" {
		t.Fatalf("second line is not the rejected request: %v", m)
	}
	if up := num(t, m, "upstream_us"); up != 0 {
		t.Errorf("upstream_us = %v on a request that never reached a provider", up)
	}
	if d := num(t, m, "total_us") - num(t, m, "overhead_us"); d > 1 || d < -1 {
		t.Errorf("overhead should be the whole request: %v", m)
	}
}

// TestPublicListenerHasNoProfiles: pprof lives on the admin listener only.
// net/http/pprof's init registers on http.DefaultServeMux, which this
// process never serves, but the public mux must not expose it either.
func TestPublicListenerHasNoProfiles(t *testing.T) {
	testutil.NoLeaks(t)
	h := newBenchHarness(t, false, "", nil)
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/profile", "/debug/pprof/heap"} {
		resp, err := http.Get(h.gw.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s on the public listener = %d, want 404", path, resp.StatusCode)
		}
	}
	http.DefaultClient.CloseIdleConnections()
}

// fixedSleeper waits a known amount, so a test can tell retry backoff apart
// from the gateway's own work.
type fixedSleeper struct{ d time.Duration }

func (f fixedSleeper) Sleep(ctx context.Context, _ time.Duration) error {
	select {
	case <-time.After(f.d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestBenchMetricsExcludesRetryBackoff: a retried request spends time
// asleep on purpose. Counting that as overhead would make the retry policy
// look like a performance defect and would swamp the number the harness
// exists to measure.
func TestBenchMetricsExcludesRetryBackoff(t *testing.T) {
	testutil.NoLeaks(t)
	const backoff = 150 * time.Millisecond
	h := newBenchHarnessWithSleeper(t, true, "retry:\n  max_attempts: 2\n  base_delay: 1s\n  max_delay: 1s\n",
		nil, fixedSleeper{d: backoff})
	// One 503, then success: one retry on the same target, one sleep.
	resp, err := http.Post(h.mockURL+"/mock/scripts", "application/json",
		strings.NewReader(`{"model":"claude-mock","steps":[{"X-Mock-Status":"503"},{}]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if got := h.post(t, `{"model":"gpt-test","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`).StatusCode; got != 200 {
		t.Fatalf("status = %d, want 200 after the retry", got)
	}
	lines := h.benchLines(t)
	if len(lines) != 1 {
		t.Fatalf("want 1 bench line, got %d: %v", len(lines), lines)
	}
	m := lines[0]
	if num(t, m, "attempts") != 2 {
		t.Fatalf("attempts = %v, want 2", m["attempts"])
	}
	total, up, over, back := num(t, m, "total_us"), num(t, m, "upstream_us"), num(t, m, "overhead_us"), num(t, m, "backoff_us")
	if back < float64(backoff.Microseconds()) {
		t.Errorf("backoff_us = %v, want >= %v", back, backoff.Microseconds())
	}
	// Four fields, each truncated to whole microseconds on its own, so they
	// can disagree by a few.
	if d := total - up - back - over; d > 3 || d < -3 {
		t.Errorf("overhead_us = %v, want total-upstream-backoff = %v", over, total-up-back)
	}
	// The whole point: the deliberate 150ms is not reported as overhead.
	if over > float64((50 * time.Millisecond).Microseconds()) {
		t.Errorf("overhead_us = %v; the backoff sleep is leaking into it", over)
	}
}
