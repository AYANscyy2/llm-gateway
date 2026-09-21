package gateway_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"llmgw/internal/mockprovider"
	"llmgw/internal/openai"
	"llmgw/internal/store"
	"llmgw/internal/testutil"
	"llmgw/internal/usage"
)

// limitedAuth knows two keys: the default one (config limits) and one with
// its own RPM.
type limitedAuth struct{}

const limitedKey = "llmgw_limited"

func (limitedAuth) LookupKey(_ context.Context, plaintext string) (store.Key, error) {
	switch plaintext {
	case testKey:
		return store.Key{ID: 7, Name: "test"}, nil
	case limitedKey:
		one := 1
		return store.Key{ID: 8, Name: "limited", KeyLimits: store.KeyLimits{RPM: &one}}, nil
	}
	return store.Key{}, store.ErrKeyNotFound
}

func newLimitedHarness(t *testing.T, rpm, tpm int) *harness {
	t.Helper()
	defaults := "defaults:\n  rpm: " + itoa(rpm) + "\n  tpm: " + itoa(tpm) + "\n"
	return newHarnessFull(t, "k", 2*time.Second, mockprovider.Options{}, limitedAuth{}, defaults)
}

func itoa(n int) string { return strconv.Itoa(n) }

func (h *harness) postAs(t *testing.T, key, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.gw.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := h.gw.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

// rl reads the six x-ratelimit headers as [limit, remaining, reset] pairs.
type rlHeaders struct {
	limitReq, remReq, resetReq string
	limitTok, remTok, resetTok string
}

func readRL(h http.Header) rlHeaders {
	return rlHeaders{
		h.Get("x-ratelimit-limit-requests"), h.Get("x-ratelimit-remaining-requests"), h.Get("x-ratelimit-reset-requests"),
		h.Get("x-ratelimit-limit-tokens"), h.Get("x-ratelimit-remaining-tokens"), h.Get("x-ratelimit-reset-tokens"),
	}
}

func assertRateLimitError(t *testing.T, resp *http.Response, raw []byte, wantRetryAfter string) {
	t.Helper()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429: %s", resp.StatusCode, raw)
	}
	var body openai.ErrorBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("not an OpenAI error body: %s", raw)
	}
	if body.Error.Type != openai.ErrTypeRateLimit || body.Error.Code == nil || *body.Error.Code != "rate_limit_exceeded" {
		t.Errorf("error = %+v", body.Error)
	}
	if got := resp.Header.Get("Retry-After"); got != wantRetryAfter {
		t.Errorf("Retry-After = %q, want %q", got, wantRetryAfter)
	}
}

func TestRateLimitRPMBurst(t *testing.T) {
	testutil.NoLeaks(t)
	h := newLimitedHarness(t, 3, 100_000)

	// Each request reserves 81 tokens and reconciles to 12 actually used;
	// remaining-tokens is read right after the reservation, before the
	// refund, and reset is the refill time for the shortfall (ms, ceil).
	want := []rlHeaders{
		{"3", "2", "20s", "100000", "99919", "49ms"},
		{"3", "1", "40s", "100000", "99907", "56ms"},
		{"3", "0", "1m0s", "100000", "99895", "63ms"},
		{"3", "0", "1m0s", "100000", "99964", "22ms"},
	}
	for i, w := range want {
		resp, raw := h.postAs(t, testKey, okReq)
		if got := readRL(resp.Header); got != w {
			t.Errorf("request %d headers = %+v, want %+v", i+1, got, w)
		}
		if i < 3 {
			if resp.StatusCode != 200 {
				t.Fatalf("request %d: status %d: %s", i+1, resp.StatusCode, raw)
			}
			continue
		}
		// 3 of 3 used at the same instant, refill is 1 per 20s.
		assertRateLimitError(t, resp, raw, "20")
	}

	// The 4th request left a rate_limited row with zero tokens.
	h.rec.mu.Lock()
	n := len(h.rec.events)
	last := h.rec.events[n-1]
	h.rec.mu.Unlock()
	if n != 4 {
		t.Fatalf("usage rows = %d, want 4", n)
	}
	if last.Status != usage.StatusRateLimited || last.PromptTokens != 0 || last.CompletionTokens != 0 || last.Source != usage.SourceEstimated || last.APIKeyID != 7 || last.Model != "gpt-test" {
		t.Errorf("rate_limited row = %+v", last)
	}

	h.clk.advance(20 * time.Second)
	if resp, raw := h.postAs(t, testKey, okReq); resp.StatusCode != 200 {
		t.Fatalf("after refill: status %d: %s", resp.StatusCode, raw)
	}
}

func TestRateLimitTPM(t *testing.T) {
	testutil.NoLeaks(t)
	// okReq: 16 prompt chars → 4 tokens, default max_tokens 77 → reserve 81.
	// The mock reports 4/8 → 12 actually used, 69 refunded.
	h := newLimitedHarness(t, 1000, 200)

	resp, raw := h.postAs(t, testKey, okReq)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	if got := readRL(resp.Header); got.remTok != "119" || got.remReq != "999" {
		t.Errorf("first response headers = %+v", got)
	}
	// Level after reconcile is 188; reserving 81 again leaves 107, which
	// proves the refund landed (without it: 38).
	resp, _ = h.postAs(t, testKey, okReq)
	if got := readRL(resp.Header); got.remTok != "107" {
		t.Errorf("second response remaining-tokens = %s, want 107 (reconciled)", got.remTok)
	}
	// Level is 176. Asking for 180 completion tokens (184 total) is under
	// capacity but over what's left: 429 on tokens, and the request
	// bucket is untouched (still 998).
	resp, raw = h.postAs(t, testKey, `{"model":"gpt-test","max_tokens":180,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi there"}]}`)
	assertRateLimitError(t, resp, raw, "3") // 8 tokens short at 200/min = 2.4s → 3
	if got := readRL(resp.Header); got.remReq != "998" || got.remTok != "176" || got.limitTok != "200" {
		t.Errorf("429 headers = %+v", got)
	}
	if !strings.Contains(string(raw), "tokens per minute") {
		t.Errorf("message should name the dimension: %s", raw)
	}
}

func TestRateLimitOversized(t *testing.T) {
	testutil.NoLeaks(t)
	h := newLimitedHarness(t, 1000, 200)
	resp, raw := h.postAs(t, testKey, `{"model":"gpt-test","max_tokens":1000,"messages":[{"role":"user","content":"x"}]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", resp.StatusCode, raw)
	}
	var body openai.ErrorBody
	_ = json.Unmarshal(raw, &body)
	if body.Error.Type != openai.ErrTypeInvalidRequest || body.Error.Param == nil || *body.Error.Param != "max_tokens" || body.Error.Code == nil || *body.Error.Code != "tokens_exceed_rate_limit" {
		t.Errorf("error = %+v", body.Error)
	}
	if resp.Header.Get("Retry-After") != "" {
		t.Error("oversized must not carry Retry-After: waiting won't help")
	}
	if n := h.rec.count(); n != 0 {
		t.Errorf("usage rows = %d, want 0 (rejected before upstream)", n)
	}
}

func TestRateLimitDebt(t *testing.T) {
	testutil.NoLeaks(t)
	h := newLimitedHarness(t, 1000, 200)
	// Reserve 4+1 = 5; the mock then reports 250 output tokens: 254 used.
	// Level goes to 200 - 254 = -54: debt, not a post-hoc rejection.
	h.setMock(map[string]string{mockprovider.HeaderOutputTokens: "250"})
	resp, raw := h.postAs(t, testKey, `{"model":"gpt-test","max_tokens":1,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi there"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	h.rec.last(t)
	h.setMock(nil)
	resp, raw = h.postAs(t, testKey, `{"model":"gpt-test","max_tokens":1,"messages":[{"role":"user","content":"x"}]}`)
	// Needs 2 tokens, gauge is at -54: 56 short at 200/min = 16.8s → 17.
	assertRateLimitError(t, resp, raw, "17")
	if got := readRL(resp.Header); got.remTok != "0" || got.resetTok != "1m16.2s" {
		t.Errorf("debt headers = %+v", got)
	}
	h.clk.advance(17 * time.Second)
	if resp, raw := h.postAs(t, testKey, `{"model":"gpt-test","max_tokens":1,"messages":[{"role":"user","content":"x"}]}`); resp.StatusCode != 200 {
		t.Fatalf("after debt recovery: status %d: %s", resp.StatusCode, raw)
	}
}

func TestRateLimitStreamReconciles(t *testing.T) {
	testutil.NoLeaks(t)
	cancelled := make(chan struct{}, 1)
	defaults := "defaults:\n  rpm: 1000\n  tpm: 200\n"
	h := newHarnessFull(t, "k", 2*time.Second, mockprovider.Options{
		OnCancel: func(*http.Request) {
			select {
			case cancelled <- struct{}{}:
			default:
			}
		},
	}, limitedAuth{}, defaults)

	// streamReq: "hi there" → 2 prompt tokens + 77 = 79 reserved.
	cases := []struct {
		name      string
		mock      map[string]string
		stopAfter int
		wantRem   string // remaining-tokens on the *next* request's headers
	}{
		// 3 output tokens reported: actual 5, level 195, next reserve → 116.
		{name: "completed", mock: map[string]string{mockprovider.HeaderOutputTokens: "3"}, wantRem: "116"},
		// Cancelled after the role chunk + 2 content chunks: completion
		// estimated at 3 (9 bytes), actual 5 again.
		{name: "client cancelled", mock: map[string]string{mockprovider.HeaderOutputTokens: "50", mockprovider.HeaderChunkDelay: "30ms"}, stopAfter: 3, wantRem: "116"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.rec.reset()
			h.clk.advance(2 * time.Minute) // fresh, full bucket
			h.setMock(tc.mock)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			got := consume(ctx, t, h.gw.Client(), h.gw.URL, streamReq, tc.stopAfter, cancel)
			if got.resp.StatusCode != 200 {
				t.Fatalf("stream status %d", got.resp.StatusCode)
			}
			if rl := readRL(got.resp.Header); rl.remTok != "121" || rl.remReq != "999" {
				t.Errorf("streamed 200 headers = %+v", rl)
			}
			if tc.stopAfter > 0 {
				<-cancelled
			}
			ev := h.rec.last(t) // reconcile happens before the row is written
			if ev.PromptTokens+ev.CompletionTokens != 5 {
				t.Fatalf("row tokens = %d/%d, want 5 total", ev.PromptTokens, ev.CompletionTokens)
			}
			h.setMock(nil)
			resp, _ := h.postAs(t, testKey, streamReq)
			if rl := readRL(resp.Header); rl.remTok != tc.wantRem {
				t.Errorf("after %s: remaining-tokens = %s, want %s", tc.name, rl.remTok, tc.wantRem)
			}
		})
	}
}

func TestRateLimitUpstreamErrorRefunds(t *testing.T) {
	testutil.NoLeaks(t)
	h := newLimitedHarness(t, 1000, 200)
	h.setMock(map[string]string{mockprovider.HeaderStatus: "500"})
	resp, _ := h.postAs(t, testKey, okReq)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", resp.StatusCode)
	}
	h.rec.last(t)
	h.setMock(nil)
	// Nothing was counted for the failed call, so the full 81 came back.
	resp, _ = h.postAs(t, testKey, okReq)
	if got := readRL(resp.Header); got.remTok != "119" {
		t.Errorf("remaining-tokens = %s, want 119 (full refund)", got.remTok)
	}
}

func TestRateLimitPerKeyOverrideAndIsolation(t *testing.T) {
	testutil.NoLeaks(t)
	h := newLimitedHarness(t, 100, 100_000)
	if resp, raw := h.postAs(t, limitedKey, okReq); resp.StatusCode != 200 || readRL(resp.Header).limitReq != "1" {
		t.Fatalf("limited key first request: %d %+v %s", resp.StatusCode, readRL(resp.Header), raw)
	}
	resp, raw := h.postAs(t, limitedKey, okReq)
	assertRateLimitError(t, resp, raw, "60")
	// Key 7 uses the config default and is unaffected by key 8's state.
	resp, raw = h.postAs(t, testKey, okReq)
	if resp.StatusCode != 200 || readRL(resp.Header).limitReq != "100" || readRL(resp.Header).remReq != "99" {
		t.Fatalf("default key: %d %+v %s", resp.StatusCode, readRL(resp.Header), raw)
	}
}
