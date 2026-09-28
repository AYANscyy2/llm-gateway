package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"llmgw/internal/cache"
	"llmgw/internal/config"
	"llmgw/internal/gateway"
	"llmgw/internal/middleware"
	"llmgw/internal/mockprovider"
	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/provider/anthropic"
	"llmgw/internal/provider/openaicompat"
	"llmgw/internal/ratelimit"
	"llmgw/internal/store"
	"llmgw/internal/testutil"
	"llmgw/internal/usage"
)

// memStore is an in-memory cache.Store scoped exactly like the real one:
// by (key_id, request_hash), with expiry decided by the caller's now.
type memStore struct {
	mu      sync.Mutex
	entries map[[2]any]cache.Entry
	nextID  int64
	fail    error
}

func newMemStore() *memStore { return &memStore{entries: map[[2]any]cache.Entry{}} }

func (m *memStore) GetExact(_ context.Context, keyID int64, requestHash string, now time.Time) (*cache.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, m.fail
	}
	e, ok := m.entries[[2]any{keyID, requestHash}]
	if !ok || !e.ExpiresAt.After(now) {
		return nil, nil
	}
	return &e, nil
}

func (m *memStore) GetSemantic(_ context.Context, q cache.SemanticQuery) (*cache.Entry, float64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, 0, m.fail
	}
	var best *cache.Entry
	bestSim := -2.0
	for _, e := range m.entries {
		if e.KeyID != q.KeyID || e.Model != q.Model || e.ParamsHash != q.ParamsHash || e.EmbeddingModel != q.EmbeddingModel || !e.ExpiresAt.After(q.Now) {
			continue
		}
		if sim := mockprovider.Cosine(e.Embedding, q.Vector); sim > bestSim {
			cp := e
			best, bestSim = &cp, sim
		}
	}
	if best == nil {
		return nil, 0, nil
	}
	return best, bestSim, nil
}

func (m *memStore) PutEntry(_ context.Context, e cache.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	e.ID = m.nextID
	m.entries[[2]any{e.KeyID, e.RequestHash}] = e
	return nil
}

func (m *memStore) IncrementHits(_ context.Context, id int64) error { return nil }

func (m *memStore) DeleteExpired(_ context.Context, now time.Time, limit int) (int, error) {
	return 0, nil
}

func (m *memStore) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

// waitEntries blocks until the async writer has landed n entries.
func (m *memStore) waitEntries(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for m.count() < n {
		if time.Now().After(deadline) {
			t.Fatalf("waited for %d cache entries, have %d", n, m.count())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// cacheAuth knows two unlimited keys, for isolation tests.
type cacheAuth struct{}

const otherKey = "llmgw_other"

func (cacheAuth) LookupKey(_ context.Context, plaintext string) (store.Key, error) {
	switch plaintext {
	case testKey:
		return store.Key{ID: 7, Name: "test"}, nil
	case otherKey:
		return store.Key{ID: 9, Name: "other"}, nil
	}
	return store.Key{}, store.ErrKeyNotFound
}

type cacheHarness struct {
	*harness
	m     *mockprovider.Mock
	store *memStore
	cache *cache.Cache
}

// newCacheHarness hosts three models: gpt-cache (cached, OpenAI primary
// with a cross-model Anthropic fallback), gpt-temp (cached, nonzero
// temperature allowed) and gpt-nocache. The cache runs on the harness's
// fake clock and is stopped at cleanup, under the leak check.
func newCacheHarness(t *testing.T, defaults string) *cacheHarness {
	t.Helper()
	ch := &cacheHarness{
		harness: &harness{logs: &bytes.Buffer{}, rec: &fakeRecorder{}, clk: newFakeClock(), sleep: &fakeSleeper{}},
		m:       mockprovider.New(mockprovider.Options{}), store: newMemStore(),
	}
	inner := ch.m.Handler()
	ch.mock = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch.mu.Lock()
		for k, v := range ch.mockHdrs {
			r.Header.Set(k, v)
		}
		ch.mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(ch.mock.Close)
	if defaults == "" {
		defaults = "defaults:\n  rpm: 1000000\n  tpm: 10000000\n"
	}
	defaults += "breaker:\n  failure_threshold: 1000000\n"
	cfg, err := config.Parse([]byte(defaults+`
cache:
  embedding:
    provider: oai
    model: emb
    dims: 64
    timeout: 100ms
    max_input_chars: 200
    pricing: {input_per_million_usd: 0.02}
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
  - name: gpt-cache
    default_max_tokens: 77
    cache: {enabled: true, ttl: 1h}
    targets:
      - provider: oai
        upstream_model: gpt-mini
        pricing: {input_per_million_usd: 0.15, output_per_million_usd: 0.60}
      - provider: mock
        upstream_model: claude-mock
        cross_model: true
        pricing: {input_per_million_usd: 1, output_per_million_usd: 5}
  - name: gpt-temp
    cache: {enabled: true, ttl: 1h, allow_nonzero_temperature: true}
    targets:
      - provider: oai
        upstream_model: gpt-mini
  - name: gpt-nocache
    targets:
      - provider: oai
        upstream_model: gpt-mini
`), keyOnly)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(middleware.NewLogHandler(slog.NewJSONHandler(ch.logs, nil)))
	limiter := ratelimit.New(ratelimit.Options{Now: ch.clk.now})
	providers := map[string]provider.Provider{
		"oai":  openaicompat.New(ch.mock.URL, "k", 2*time.Second),
		"mock": anthropic.New(ch.mock.URL, "k", 2*time.Second),
	}
	emb := cfg.Cache.Embedding
	embedder, ok := providers["oai"].(provider.Embedder)
	if !ok {
		t.Fatalf("the openai-compatible client must implement provider.Embedder")
	}
	ch.cache = cache.New(cache.Options{
		Store: ch.store, Now: ch.clk.now, Logger: logger, JanitorInterval: time.Hour,
		MaxInputChars: emb.MaxInputChars, Embedder: embedder,
		EmbeddingModel: emb.Model, Dims: emb.Dims, EmbeddingTimeout: emb.Timeout,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ch.cache.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	gw, err := gateway.New(cfg, providers, gateway.Deps{Keys: cacheAuth{}, Usage: ch.rec, Limiter: limiter, Sleeper: ch.sleep, Now: ch.clk.now, Cache: ch.cache}, logger)
	if err != nil {
		t.Fatal(err)
	}
	ch.gw = httptest.NewServer(gw.Handler())
	t.Cleanup(ch.gw.Close)
	return ch
}

const cacheReq = `{"model":"gpt-cache","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"what is 2+2"}],"temperature":0}`

func wantCache(t *testing.T, resp *http.Response, tier string) {
	t.Helper()
	if got := resp.Header.Get("x-llmgw-cache"); got != tier {
		t.Errorf("x-llmgw-cache = %q, want %q", got, tier)
	}
}

// events returns the recorded usage rows so far.
func (f *fakeRecorder) all() []usage.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]usage.Event(nil), f.events...)
}

func TestCacheExactHitJSON(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")

	resp1, raw1 := ch.post(t, cacheReq, nil)
	if resp1.StatusCode != 200 {
		t.Fatalf("miss: %d %s", resp1.StatusCode, raw1)
	}
	wantCache(t, resp1, "miss")
	wantAttemptHeaders(t, resp1.Header, "oai", "1")
	ch.store.waitEntries(t, 1)

	resp2, raw2 := ch.post(t, cacheReq, nil)
	if resp2.StatusCode != 200 {
		t.Fatalf("hit: %d %s", resp2.StatusCode, raw2)
	}
	wantCache(t, resp2, "exact-hit")
	wantAttemptHeaders(t, resp2.Header, "cache", "0")
	if resp2.Header.Get("x-llmgw-cache-similarity") != "" {
		t.Error("exact hit must not report a similarity")
	}
	var a, b openai.ChatResponse
	if err := json.Unmarshal(raw1, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw2, &b); err != nil {
		t.Fatal(err)
	}
	if a.Choices[0].Message.Content != b.Choices[0].Message.Content || a.Usage != b.Usage || b.Model != "gpt-cache" || b.Choices[0].FinishReason != "stop" {
		t.Errorf("cached body differs:\n%s\n%s", raw1, raw2)
	}
	if a.ID == b.ID || !strings.HasPrefix(b.ID, "chatcmpl-") {
		t.Errorf("hit must carry a fresh id: %s vs %s", a.ID, b.ID)
	}
	if b.Created != ch.clk.now().Unix() {
		t.Errorf("created = %d, want the gateway clock %d", b.Created, ch.clk.now().Unix())
	}
	if n := ch.m.Calls("gpt-mini"); n != 1 {
		t.Errorf("upstream called %d times, want 1", n)
	}

	evs := ch.rec.all()
	if len(evs) != 2 {
		t.Fatalf("want 2 usage rows, got %d", len(evs))
	}
	miss, hit := evs[0], evs[1]
	if miss.CacheResult != "miss" || miss.Status != usage.StatusCompleted || miss.CostNanoUSD != 150*int64(miss.PromptTokens)+600*int64(miss.CompletionTokens) || miss.CostNanoUSD == 0 {
		t.Errorf("miss row: %+v", miss)
	}
	if hit.CacheResult != "exact-hit" || hit.Status != usage.StatusCacheHit || hit.Provider != "cache" || hit.Attempts != nil ||
		hit.PromptTokens != 0 || hit.CompletionTokens != 0 || hit.CostNanoUSD != 0 || hit.SavedCostNanoUSD != miss.CostNanoUSD || hit.FinishReason != "stop" {
		t.Errorf("hit row: %+v (miss cost %d)", hit, miss.CostNanoUSD)
	}
}

func TestCacheExactHitStream(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")
	streamBody := strings.Replace(cacheReq, `"temperature":0`, `"temperature":0,"stream":true`, 1)
	streamUsage := strings.Replace(streamBody, `"stream":true`, `"stream":true,"stream_options":{"include_usage":true}`, 1)

	// Prime through the stream path: the entry is reassembled from chunks.
	first := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, streamBody, 0, nil)
	if first.resp.StatusCode != 200 || !first.done() {
		t.Fatalf("priming stream: %d done=%v", first.resp.StatusCode, first.done())
	}
	wantCache(t, first.resp, "miss")
	ch.store.waitEntries(t, 1)

	for _, tc := range []struct {
		name      string
		body      string
		wantUsage bool
	}{{"stream hit", streamBody, false}, {"stream hit with usage", streamUsage, true}} {
		t.Run(tc.name, func(t *testing.T) {
			got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, tc.body, 0, nil)
			if got.resp.StatusCode != 200 || got.err != nil {
				t.Fatalf("status %d err %v", got.resp.StatusCode, got.err)
			}
			wantCache(t, got.resp, "exact-hit")
			wantAttemptHeaders(t, got.resp.Header, "cache", "0")
			if !got.done() {
				t.Error("stream must end with [DONE]")
			}
			if got.text() != first.text() {
				t.Errorf("text %q, want %q", got.text(), first.text())
			}
			if got.chunks[0].Choices[0].Delta.Role != "assistant" {
				t.Errorf("first chunk should carry the role: %+v", got.chunks[0])
			}
			var finish, usageChunks int
			for _, c := range got.chunks {
				if len(c.Choices) > 0 && c.Choices[0].FinishReason != nil {
					finish++
				}
				if c.Usage != nil {
					usageChunks++
				}
				if c.ID != got.chunks[0].ID {
					t.Error("chunk ids differ within one stream")
				}
			}
			if finish != 1 || (usageChunks != 0) != tc.wantUsage {
				t.Errorf("finish chunks %d, usage chunks %d (want usage %v)", finish, usageChunks, tc.wantUsage)
			}
			if len(got.chunks) < 3 {
				t.Errorf("want role + content + finish, got %d chunks", len(got.chunks))
			}
		})
	}
	// A JSON request for the same prompt hits the stream-written entry.
	resp, raw := ch.post(t, cacheReq, nil)
	wantCache(t, resp, "exact-hit")
	var r openai.ChatResponse
	if err := json.Unmarshal(raw, &r); err != nil || r.Choices[0].Message.Content != first.text() || r.Usage.CompletionTokens == 0 {
		t.Errorf("json hit from stream entry: %s (%v)", raw, err)
	}
	if n := ch.m.Calls("gpt-mini"); n != 1 {
		t.Errorf("upstream called %d times, want 1", n)
	}
	evs := ch.rec.all()
	if len(evs) != 4 || evs[1].Status != usage.StatusCacheHit || evs[1].TTFTMS == nil || evs[1].Stream != true {
		t.Errorf("usage rows: %+v", evs)
	}
}

func TestCacheIsolationAcrossKeys(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")
	resp, _ := ch.postAs(t, testKey, cacheReq)
	wantCache(t, resp, "miss")
	ch.store.waitEntries(t, 1)
	resp, _ = ch.postAs(t, otherKey, cacheReq)
	wantCache(t, resp, "miss")
	resp, _ = ch.postAs(t, testKey, cacheReq)
	wantCache(t, resp, "exact-hit")
	if n := ch.m.Calls("gpt-mini"); n != 2 {
		t.Errorf("upstream called %d times, want 2 (one per key)", n)
	}
}

func TestCacheParamMismatch(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")
	ch.post(t, cacheReq, nil)
	ch.store.waitEntries(t, 1)
	cases := []struct{ name, body string }{
		{"max_tokens", strings.Replace(cacheReq, `"temperature":0`, `"temperature":0,"max_tokens":50`, 1)},
		{"top_p", strings.Replace(cacheReq, `"temperature":0`, `"temperature":0,"top_p":0.5`, 1)},
		{"stop", strings.Replace(cacheReq, `"temperature":0`, `"temperature":0,"stop":"x"`, 1)},
		{"temperature absent", strings.Replace(cacheReq, `,"temperature":0`, ``, 1)},
		{"system prompt", strings.Replace(cacheReq, `be brief`, `be verbose`, 1)},
		{"trailing space in content", strings.Replace(cacheReq, `2+2"`, `2+2 "`, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := ch.post(t, tc.body, nil)
			if resp.StatusCode != 200 {
				t.Fatalf("%d %s", resp.StatusCode, raw)
			}
			wantCache(t, resp, "miss")
		})
	}
	// Same messages, key order shuffled, stop as an array: still a hit.
	resp, _ := ch.post(t, `{"temperature":0.0,"messages":[{"content":"be brief","role":"system"},{"content":"what is 2+2","role":"user"}],"model":"gpt-cache","stream":false}`, nil)
	wantCache(t, resp, "exact-hit")
}

func TestCacheTTL(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")
	ch.post(t, cacheReq, nil)
	ch.store.waitEntries(t, 1)
	ch.clk.advance(59 * time.Minute)
	resp, _ := ch.post(t, cacheReq, nil)
	wantCache(t, resp, "exact-hit")
	ch.clk.advance(time.Minute)
	resp, _ = ch.post(t, cacheReq, nil)
	wantCache(t, resp, "miss")
}

func TestCacheEligibilityBypasses(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")
	cases := []struct {
		name string
		body string
		hdrs map[string]string
		want string
	}{
		{"route disabled", strings.Replace(cacheReq, "gpt-cache", "gpt-nocache", 1), nil, "bypass"},
		{"bypass header", cacheReq, map[string]string{"x-llmgw-cache": "bypass"}, "bypass"},
		{"temperature 0.7", strings.Replace(cacheReq, `"temperature":0`, `"temperature":0.7`, 1), nil, "bypass"},
		{"temperature 0.7 on opted-in route", strings.Replace(strings.Replace(cacheReq, `"temperature":0`, `"temperature":0.7`, 1), "gpt-cache", "gpt-temp", 1), nil, "miss"},
		{"oversized input", strings.Replace(cacheReq, "what is 2+2", strings.Repeat("x", 200), 1), nil, "bypass"},
		{"eligible", cacheReq, nil, "miss"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := ch.post(t, tc.body, tc.hdrs)
			if resp.StatusCode != 200 {
				t.Fatalf("%d %s", resp.StatusCode, raw)
			}
			wantCache(t, resp, tc.want)
			wantAttemptHeaders(t, resp.Header, "oai", "1")
		})
	}
	// Bypassed requests are never written: only the two misses landed.
	ch.store.waitEntries(t, 2)
	time.Sleep(20 * time.Millisecond)
	if n := ch.store.count(); n != 2 {
		t.Errorf("%d entries written, want 2 (the eligible misses)", n)
	}
	m := ch.cache.Metrics()
	if m.Bypasses(cache.ReasonDisabled) != 1 || m.Bypasses(cache.ReasonHeader) != 1 || m.Bypasses(cache.ReasonTemperature) != 1 || m.Bypasses(cache.ReasonOversized) != 1 || m.Get(cache.MetricMisses) != 2 {
		t.Errorf("counters: %s", m.Var())
	}
}

func TestCacheNeverWritesIncomplete(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")
	streamBody := strings.Replace(cacheReq, `"temperature":0`, `"temperature":0,"stream":true`, 1)

	t.Run("finish_reason length", func(t *testing.T) {
		ch.setMock(map[string]string{mockprovider.HeaderStopReason: "max_tokens"})
		defer ch.setMock(nil)
		resp, _ := ch.post(t, cacheReq, nil)
		wantCache(t, resp, "miss")
	})
	t.Run("cancelled stream", func(t *testing.T) {
		ch.setMock(map[string]string{mockprovider.HeaderChunkDelay: "20ms", mockprovider.HeaderOutputTokens: "50"})
		defer ch.setMock(nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		got := consume(ctx, t, ch.gw.Client(), ch.gw.URL, streamBody, 3, cancel)
		wantCache(t, got.resp, "miss")
	})
	t.Run("stream error after commit", func(t *testing.T) {
		ch.setMock(map[string]string{mockprovider.HeaderFailAfter: "2", mockprovider.HeaderOutputTokens: "6"})
		defer ch.setMock(nil)
		got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, streamBody, 0, nil)
		if got.errorEvent() == nil || got.done() {
			t.Fatalf("expected an error event without [DONE]: %+v", got.events)
		}
	})
	t.Run("cross-model fallback", func(t *testing.T) {
		ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, "500"), step(mockprovider.HeaderStatus, "500"))
		resp, raw := ch.post(t, cacheReq, nil)
		if resp.StatusCode != 200 || !strings.Contains(string(raw), `"model":"claude-mock"`) {
			t.Fatalf("expected the cross-model fallback to serve: %d %s", resp.StatusCode, raw)
		}
		wantCache(t, resp, "miss")
		wantAttemptHeaders(t, resp.Header, "mock", "3")
	})

	// Give the writer a chance to (wrongly) land anything, then prove the
	// next identical request still misses.
	time.Sleep(50 * time.Millisecond)
	if n := ch.store.count(); n != 0 {
		t.Fatalf("%d entries written from incomplete responses", n)
	}
	resp, _ := ch.post(t, cacheReq, nil)
	wantCache(t, resp, "miss")
}

func TestCacheHitRefundsTPMKeepsRPM(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "defaults:\n  rpm: 100\n  tpm: 1000\n")
	body := strings.Replace(cacheReq, `"temperature":0`, `"temperature":0,"max_tokens":100`, 1)

	r1, _ := ch.post(t, body, nil)
	wantCache(t, r1, "miss")
	ch.store.waitEntries(t, 1)
	r2, _ := ch.post(t, body, nil)
	wantCache(t, r2, "exact-hit")
	r3, _ := ch.post(t, body, nil)
	wantCache(t, r3, "exact-hit")

	h1, h2, h3 := readRL(r1.Header), readRL(r2.Header), readRL(r3.Header)
	// RPM: every request, hit or not, takes a slot.
	if h1.remReq != "99" || h2.remReq != "98" || h3.remReq != "97" {
		t.Errorf("remaining requests: %s %s %s, want 99 98 97", h1.remReq, h2.remReq, h3.remReq)
	}
	// TPM: the header shows the reservation at admission; if the hit had
	// been reconciled against real tokens instead of refunded, r3 would
	// see less than r2 did. The clock never moves, so nothing refills.
	miss := ch.rec.all()[0]
	used := miss.PromptTokens + miss.CompletionTokens
	if used == 0 {
		t.Fatal("miss recorded no tokens")
	}
	want := itoa(1000 - used - (usage.EstimateBytes(len("be brief")+len("what is 2+2")) + 100))
	if h2.remTok != want || h3.remTok != want {
		t.Errorf("remaining tokens after hit: r2=%s r3=%s, want %s (cap 1000 − miss %d − reservation)", h2.remTok, h3.remTok, want, used)
	}
}

func TestCacheStoreErrorBypasses(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")
	ch.store.fail = errors.New("db down")
	resp, raw := ch.post(t, cacheReq, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	wantCache(t, resp, "bypass")
	wantAttemptHeaders(t, resp.Header, "oai", "1")
	if ch.cache.Metrics().Bypasses(cache.ReasonStoreError) != 1 {
		t.Error("bypass.store_error not counted")
	}
	if !strings.Contains(ch.logs.String(), "cache lookup failed") {
		t.Error("lookup failure not logged")
	}
	if ev := ch.rec.all(); len(ev) != 1 || ev[0].CacheResult != "bypass" || ev[0].Status != usage.StatusCompleted {
		t.Errorf("usage row: %+v", ev)
	}
}

func TestCacheHeaderOnEveryResponse(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")
	resp, _ := ch.post(t, `{"model":"nope","messages":[{"role":"user","content":"x"}]}`, nil)
	wantCache(t, resp, "bypass")
	ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, "400"))
	resp, _ = ch.post(t, cacheReq, nil)
	if resp.StatusCode == 200 {
		t.Fatal("expected an upstream error")
	}
	wantCache(t, resp, "miss")
	// A request upstream would reject is never looked up (or embedded):
	// a cached answer would hide the 400, and its embedding would be
	// billed to a request that leaves no usage row.
	before := ch.m.Calls("emb")
	resp, _ = ch.post(t, `{"model":"gpt-cache","messages":[{"role":"user","content":"x"}],"temperature":0,"tools":[]}`, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("tools should still be rejected: %d", resp.StatusCode)
	}
	wantCache(t, resp, "bypass")
	if ch.m.Calls("emb") != before || ch.cache.Metrics().Bypasses(cache.ReasonInvalid) != 1 {
		t.Error("invalid request was embedded or not counted as bypass.invalid_request")
	}
}

const semReqA = `{"model":"gpt-cache","messages":[{"role":"user","content":"@group=math what is 2+2"}],"temperature":0}`

func semReqAt(dist string) string {
	return `{"model":"gpt-cache","messages":[{"role":"user","content":"@group=math @dist=` + dist + ` what's two plus two"}],"temperature":0}`
}

func TestCacheSemanticHit(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")

	resp, raw := ch.post(t, semReqA, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	wantCache(t, resp, "miss")
	ch.store.waitEntries(t, 1)
	if n := ch.m.Calls("emb"); n != 1 {
		t.Fatalf("a miss should embed exactly once (write reuses the vector), embed calls = %d", n)
	}
	// Threshold 0.95 (config default): 0.96 hits, 0.94 misses.
	resp, raw = ch.post(t, semReqAt("0.04"), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	wantCache(t, resp, "semantic-hit")
	wantAttemptHeaders(t, resp.Header, "cache", "0")
	if sim := resp.Header.Get("x-llmgw-cache-similarity"); !strings.HasPrefix(sim, "0.96") {
		t.Errorf("x-llmgw-cache-similarity = %q, want 0.96xx", sim)
	}
	var r openai.ChatResponse
	if err := json.Unmarshal(raw, &r); err != nil || !strings.HasPrefix(r.Choices[0].Message.Content, "tok0") {
		t.Errorf("semantic hit body: %s", raw)
	}
	resp, _ = ch.post(t, semReqAt("0.06"), nil)
	wantCache(t, resp, "miss")
	// Streaming request, semantic hit, synthesized SSE.
	got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, strings.Replace(semReqAt("0.03"), `"temperature":0`, `"temperature":0,"stream":true`, 1), 0, nil)
	wantCache(t, got.resp, "semantic-hit")
	if !got.done() || !strings.HasPrefix(got.text(), "tok0") {
		t.Errorf("stream hit: done=%v text=%q", got.done(), got.text())
	}
	if n := ch.m.Calls("gpt-mini"); n != 2 {
		t.Errorf("upstream chat calls = %d, want 2 (two misses)", n)
	}

	evs := ch.rec.all()
	if len(evs) != 4 {
		t.Fatalf("want 4 usage rows, got %d", len(evs))
	}
	// Canonical input for the hit request: [{"role":"user","content":"@group=math @dist=0.04 what's two plus two"}] → 6 words.
	hit := evs[1]
	if hit.Status != usage.StatusCacheHit || hit.CacheResult != "semantic-hit" || hit.CacheSimilarity == nil || *hit.CacheSimilarity < 0.95 ||
		hit.EmbeddingTokens != 6 || hit.EmbeddingCostNanoUSD != 6*20 || hit.SavedCostNanoUSD == 0 {
		t.Errorf("semantic hit row: %+v", hit)
	}
	if miss := evs[0]; miss.EmbeddingTokens != 4 || miss.EmbeddingCostNanoUSD != 80 || miss.CostNanoUSD == 0 {
		t.Errorf("miss row should bill the embedding too: %+v", miss)
	}
}

func TestCacheEmbeddingFailureBypasses(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newCacheHarness(t, "")
	cases := []struct {
		name string
		step map[string]string
	}{
		{"embedding 500", step(mockprovider.HeaderStatus, "500")},
		{"embedding timeout", step(mockprovider.HeaderLatency, "400ms")},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch.m.Script("emb", tc.step)
			start := time.Now()
			resp, raw := ch.post(t, semReqA, nil)
			if resp.StatusCode != 200 {
				t.Fatalf("%d %s", resp.StatusCode, raw)
			}
			wantCache(t, resp, "bypass")
			wantAttemptHeaders(t, resp.Header, "oai", "1")
			if took := time.Since(start); took > 300*time.Millisecond {
				t.Errorf("request took %s; the embedding timeout is 100ms", took)
			}
			if got := ch.cache.Metrics().Get(cache.MetricEmbeddingErrors); got != int64(i+1) {
				t.Errorf("embedding_errors = %d, want %d", got, i+1)
			}
			ev := ch.rec.all()[i]
			if ev.CacheResult != "bypass" || ev.Status != usage.StatusCompleted || ev.EmbeddingTokens != 0 {
				t.Errorf("usage row: %+v", ev)
			}
		})
	}
	// Nothing was written during the bypasses; the next request embeds fine and misses.
	if ch.store.count() != 0 {
		t.Errorf("bypassed requests must not be written")
	}
	resp, _ := ch.post(t, semReqA, nil)
	wantCache(t, resp, "miss")
	if !strings.Contains(ch.logs.String(), "embedding failed, bypassing") {
		t.Error("embedding failure not logged")
	}
}
