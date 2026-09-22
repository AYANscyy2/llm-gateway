package gateway_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"llmgw/internal/mockprovider"
	"llmgw/internal/testutil"
	"llmgw/internal/usage"
)

const breakerDefaults = "defaults:\n  rpm: 1000000\n  tpm: 10000000\nbreaker:\n  failure_threshold: 2\n  cooldown: 30s\n"

// failPrimary drives one request through a primary that 503s twice, which
// with max_attempts 2 is exactly failure_threshold consecutive failures.
func failPrimary(t *testing.T, ch *chainHarness) {
	t.Helper()
	ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, "503"), step(mockprovider.HeaderStatus, "503"))
	resp, _ := ch.post(t, chainReq, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	wantAttemptHeaders(t, resp.Header, "mock", "3")
}

func TestBreakerOpensAndSkips(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, breakerDefaults)
	failPrimary(t, ch)
	if !strings.Contains(ch.logs.String(), `"to":"open"`) || !strings.Contains(ch.logs.String(), `"level":"WARN","msg":"circuit breaker state change"`) {
		t.Errorf("expected a WARN transition log, got:\n%s", ch.logs.String())
	}
	ch.rec.reset()

	// The primary is healthy again but the breaker doesn't know: skipped.
	resp, _ := ch.post(t, chainReq, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	wantAttemptHeaders(t, resp.Header, "mock", "1")
	if ch.m.Calls("gpt-mini") != 2 {
		t.Errorf("primary called %d times, want 2 (skipped while open)", ch.m.Calls("gpt-mini"))
	}
	if !strings.Contains(ch.logs.String(), "target skipped: circuit breaker open") {
		t.Error("skip was not logged")
	}
	if ev := ch.rec.last(t); len(ev.Attempts) != 1 || ev.Attempts[0].Provider != "mock" {
		t.Errorf("usage row = %+v", ev)
	}

	// Streams honor it too.
	got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, chainStreamReq, 0, nil)
	if got.resp.StatusCode != 200 || !got.done() {
		t.Fatalf("stream status %d", got.resp.StatusCode)
	}
	wantAttemptHeaders(t, got.resp.Header, "mock", "1")
	if ch.m.Calls("gpt-mini") != 2 {
		t.Errorf("stream reached the open primary")
	}
}

func TestBreakerProbeAfterCooldown(t *testing.T) {
	testutil.NoLeaks(t)
	t.Run("probe succeeds and closes", func(t *testing.T) {
		ch := newChainHarness(t, breakerDefaults)
		failPrimary(t, ch)
		ch.clk.advance(29 * time.Second)
		resp, _ := ch.post(t, chainReq, nil)
		wantAttemptHeaders(t, resp.Header, "mock", "1")
		ch.clk.advance(time.Second)
		resp, _ = ch.post(t, chainReq, nil)
		wantAttemptHeaders(t, resp.Header, "oai", "1")
		if ch.m.Calls("gpt-mini") != 3 {
			t.Errorf("primary calls = %d, want 3 (two failures + one probe)", ch.m.Calls("gpt-mini"))
		}
		if !strings.Contains(ch.logs.String(), `"from":"half_open","to":"closed"`) {
			t.Errorf("expected half_open>closed, got:\n%s", ch.logs.String())
		}
		// Back to normal: primary serves without probing.
		resp, _ = ch.post(t, chainReq, nil)
		wantAttemptHeaders(t, resp.Header, "oai", "1")
	})
	t.Run("probe fails and reopens", func(t *testing.T) {
		ch := newChainHarness(t, breakerDefaults)
		failPrimary(t, ch)
		ch.rec.reset()
		ch.clk.advance(30 * time.Second)
		ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, "503"))
		resp, _ := ch.post(t, chainReq, nil)
		// The probe fails, reopening the breaker at once: no retry on the
		// same target, the fallback serves.
		wantAttemptHeaders(t, resp.Header, "mock", "2")
		if got := outcomes(ch.rec.last(t)); got != "oai:status_503 mock:ok" {
			t.Errorf("attempts = %s", got)
		}
		if !strings.Contains(ch.logs.String(), `"from":"half_open","to":"open"`) {
			t.Errorf("expected half_open>open, got:\n%s", ch.logs.String())
		}
		ch.clk.advance(29 * time.Second)
		resp, _ = ch.post(t, chainReq, nil)
		wantAttemptHeaders(t, resp.Header, "mock", "1")
	})
}

func TestBreakerSingleProbeUnderConcurrentLoad(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, breakerDefaults)
	failPrimary(t, ch)
	ch.clk.advance(30 * time.Second)
	// Hold the probe open long enough for the other requests to arrive.
	ch.m.Script("gpt-mini", step(mockprovider.HeaderLatency, "300ms"))

	const n = 10
	var wg sync.WaitGroup
	var mu sync.Mutex
	served := map[string]int{}
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, ch.gw.URL+"/v1/chat/completions", strings.NewReader(chainReq))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testKey)
			resp, err := ch.gw.Client().Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			mu.Lock()
			served[resp.Header.Get("x-llmgw-provider")]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if ch.m.Calls("gpt-mini") != 3 {
		t.Errorf("primary calls = %d, want 3 (exactly one probe)", ch.m.Calls("gpt-mini"))
	}
	if served["oai"] != 1 || served["mock"] != n-1 {
		t.Errorf("served by = %v, want oai:1 mock:%d", served, n-1)
	}
}

func TestBreakerAllTargetsOpen(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, breakerDefaults)
	ch.setMock(step(mockprovider.HeaderStatus, "503"))
	resp, _ := ch.post(t, chainReq, nil) // 2 + 2 failures: both breakers open
	if resp.StatusCode != 502 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	ch.rec.reset()
	ch.setMock(nil)
	ch.clk.advance(10 * time.Second)

	resp, raw := ch.post(t, chainReq, nil)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(raw), "all_upstreams_unavailable") {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	if got := resp.Header.Get("Retry-After"); got != "20" {
		t.Errorf("Retry-After = %q, want 20 (remaining cooldown)", got)
	}
	wantAttemptHeaders(t, resp.Header, "oai", "0")
	if ch.m.Calls("gpt-mini") != 2 || ch.m.Calls("claude-mock") != 2 {
		t.Errorf("upstream called while all open: %d / %d", ch.m.Calls("gpt-mini"), ch.m.Calls("claude-mock"))
	}
	ev := ch.rec.last(t)
	if ev.Status != usage.StatusError || len(ev.Attempts) != 0 {
		t.Errorf("usage row = %+v", ev)
	}
}
