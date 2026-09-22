package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"llmgw/internal/mockprovider"
	"llmgw/internal/openai"
	"llmgw/internal/testutil"
	"llmgw/internal/usage"
)

const chainReq = `{"model":"gpt-chain","messages":[{"role":"user","content":"hi there"}]}`

func step(kv ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func outcomes(ev usage.Event) string {
	parts := make([]string, len(ev.Attempts))
	for i, a := range ev.Attempts {
		parts[i] = a.Provider + ":" + a.Outcome
	}
	return strings.Join(parts, " ")
}

func TestFailoverPrimaryRetriedThenFallbackServes(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "defaults:\n  rpm: 100\n  tpm: 10000\n")
	ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, "503"), step(mockprovider.HeaderStatus, "503"))

	resp, raw := ch.post(t, chainReq, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	wantAttemptHeaders(t, resp.Header, "mock", "3")
	var out openai.ChatResponse
	_ = json.Unmarshal(raw, &out)
	// The fallback is cross_model: the client learns what actually answered.
	if out.Model != "claude-mock" {
		t.Errorf("model = %q, want claude-mock", out.Model)
	}
	if ch.m.Calls("gpt-mini") != 2 || ch.m.Calls("claude-mock") != 1 {
		t.Errorf("calls: gpt-mini %d claude-mock %d", ch.m.Calls("gpt-mini"), ch.m.Calls("claude-mock"))
	}
	// One backoff between the two primary attempts, within the first
	// ceiling; none before failing over.
	d := ch.sleep.slept()
	if len(d) != 1 || d[0] < 0 || d[0] >= 200*time.Millisecond {
		t.Errorf("sleeps = %v, want one in [0,200ms)", d)
	}
	ev := ch.rec.last(t)
	if ev.Provider != "mock" || ev.UpstreamModel != "claude-mock" || ev.Model != "gpt-chain" || ev.Status != usage.StatusCompleted {
		t.Errorf("usage row = %+v", ev)
	}
	if got := outcomes(ev); got != "oai:status_503 oai:status_503 mock:ok" {
		t.Errorf("attempts = %s", got)
	}
	if ev.Attempts[0].Status != 503 || ev.Attempts[2].Status != 200 {
		t.Errorf("attempt statuses = %+v", ev.Attempts)
	}

	// Rate limit: one request slot and one token reservation for the whole
	// thing, reconciled once. "hi there" ≈ 2 tokens + default 77 = 79
	// reserved; the mock reports 2 + 8 = 10 actual. A second request then
	// sees 100-2 requests and 10000-10-79 tokens remaining.
	resp, _ = ch.post(t, chainReq, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("second request status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("x-ratelimit-remaining-requests"); got != "98" {
		t.Errorf("remaining requests = %s, want 98 (one slot per client request, not per attempt)", got)
	}
	if got := resp.Header.Get("x-ratelimit-remaining-tokens"); got != "9911" {
		t.Errorf("remaining tokens = %s, want 9911 (one reservation, one reconcile)", got)
	}
}

func TestFailoverRetryAfter(t *testing.T) {
	testutil.NoLeaks(t)
	t.Run("honored when within cap", func(t *testing.T) {
		ch := newChainHarness(t, "")
		ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, "429", mockprovider.HeaderRetryAfter, "1"))
		resp, _ := ch.post(t, chainReq, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		wantAttemptHeaders(t, resp.Header, "oai", "2")
		if d := ch.sleep.slept(); len(d) != 1 || d[0] != time.Second {
			t.Errorf("sleeps = %v, want [1s]", d)
		}
	})
	t.Run("over cap fails over without waiting", func(t *testing.T) {
		ch := newChainHarness(t, "")
		ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, "429", mockprovider.HeaderRetryAfter, "60"))
		resp, _ := ch.post(t, chainReq, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		wantAttemptHeaders(t, resp.Header, "mock", "2")
		if d := ch.sleep.slept(); len(d) != 0 {
			t.Errorf("sleeps = %v, want none", d)
		}
		if ch.m.Calls("gpt-mini") != 1 {
			t.Errorf("primary called %d times, want 1", ch.m.Calls("gpt-mini"))
		}
	})
	t.Run("final 429 carries a capped Retry-After", func(t *testing.T) {
		ch := newChainHarness(t, "")
		ch.setMock(step(mockprovider.HeaderStatus, "429", mockprovider.HeaderRetryAfter, "3"))
		resp, raw := ch.post(t, chainReq, nil)
		if resp.StatusCode != 429 || !strings.Contains(string(raw), "rate_limit_exceeded") {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
		wantAttemptHeaders(t, resp.Header, "mock", "4")
		if got := resp.Header.Get("Retry-After"); got != "3" {
			t.Errorf("Retry-After = %q, want 3", got)
		}
		if d := ch.sleep.slept(); len(d) != 2 || d[0] != 3*time.Second || d[1] != 3*time.Second {
			t.Errorf("sleeps = %v, want [3s 3s]", d)
		}
	})
}

func TestFailoverFatalStatusesReturnImmediately(t *testing.T) {
	testutil.NoLeaks(t)
	for _, status := range []string{"400", "404", "413", "422"} {
		t.Run(status, func(t *testing.T) {
			ch := newChainHarness(t, "")
			ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, status))
			resp, raw := ch.post(t, chainReq, nil)
			if resp.StatusCode != 502 {
				t.Fatalf("status %d: %s", resp.StatusCode, raw)
			}
			wantAttemptHeaders(t, resp.Header, "oai", "1")
			if ch.m.Calls("gpt-mini") != 1 || ch.m.Calls("claude-mock") != 0 {
				t.Errorf("calls: gpt-mini %d claude-mock %d", ch.m.Calls("gpt-mini"), ch.m.Calls("claude-mock"))
			}
			if d := ch.sleep.slept(); len(d) != 0 {
				t.Errorf("sleeps = %v", d)
			}
			if got := outcomes(ch.rec.last(t)); got != "oai:status_"+status {
				t.Errorf("attempts = %s", got)
			}
		})
	}
}

func TestFailoverCredentialErrorSkipsTarget(t *testing.T) {
	testutil.NoLeaks(t)
	for _, status := range []string{"401", "403"} {
		t.Run(status, func(t *testing.T) {
			ch := newChainHarness(t, "")
			ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, status))
			resp, _ := ch.post(t, chainReq, nil)
			if resp.StatusCode != 200 {
				t.Fatalf("status %d", resp.StatusCode)
			}
			wantAttemptHeaders(t, resp.Header, "mock", "2")
			if ch.m.Calls("gpt-mini") != 1 {
				t.Errorf("primary retried on a credential error: %d calls", ch.m.Calls("gpt-mini"))
			}
			if d := ch.sleep.slept(); len(d) != 0 {
				t.Errorf("sleeps = %v", d)
			}
			logs := ch.logs.String()
			if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, "rejected the gateway's credentials") || !strings.Contains(logs, `"provider":"oai"`) {
				t.Errorf("expected an ERROR log naming the provider, got:\n%s", logs)
			}
		})
	}
}

func TestFailoverClientCancelDuringBackoff(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "")
	ch.setMock(step(mockprovider.HeaderStatus, "503"))
	entered := make(chan struct{})
	ch.sleep.onSleep = func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ch.gw.URL+"/v1/chat/completions", strings.NewReader(chainReq))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey)
	done := make(chan error, 1)
	go func() {
		resp, err := ch.gw.Client().Do(req)
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway never reached the backoff sleep")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("client err = %v, want Canceled", err)
	}
	ev := ch.rec.last(t)
	if ev.Status != usage.StatusCancelled || len(ev.Attempts) != 1 {
		t.Errorf("usage row = %+v", ev)
	}
	if ch.m.Calls("gpt-mini") != 1 || ch.m.Calls("claude-mock") != 0 {
		t.Errorf("upstream calls after cancel: gpt-mini %d claude-mock %d", ch.m.Calls("gpt-mini"), ch.m.Calls("claude-mock"))
	}
}

func TestFailoverConnectionDrops(t *testing.T) {
	testutil.NoLeaks(t)
	t.Run("before headers is retried on the same target", func(t *testing.T) {
		ch := newChainHarness(t, "")
		ch.m.Script("gpt-mini", step(mockprovider.HeaderDrop, mockprovider.DropBeforeHeaders))
		resp, _ := ch.post(t, chainReq, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		wantAttemptHeaders(t, resp.Header, "oai", "2")
		if got := outcomes(ch.rec.last(t)); got != "oai:unavailable oai:ok" {
			t.Errorf("attempts = %s", got)
		}
	})
	t.Run("after headers on a JSON call is a body read failure, retried", func(t *testing.T) {
		ch := newChainHarness(t, "")
		ch.m.Script("gpt-mini", step(mockprovider.HeaderDrop, mockprovider.DropAfterHeaders))
		resp, _ := ch.post(t, chainReq, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		wantAttemptHeaders(t, resp.Header, "oai", "2")
		if got := outcomes(ch.rec.last(t)); got != "oai:unavailable oai:ok" {
			t.Errorf("attempts = %s", got)
		}
	})
	t.Run("header timeout is retried", func(t *testing.T) {
		ch := newChainHarnessTimeout(t, "", 150*time.Millisecond)
		ch.m.Script("gpt-mini", step(mockprovider.HeaderLatency, "5s"))
		resp, _ := ch.post(t, chainReq, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		wantAttemptHeaders(t, resp.Header, "oai", "2")
		if got := outcomes(ch.rec.last(t)); got != "oai:timeout oai:ok" {
			t.Errorf("attempts = %s", got)
		}
	})
}
