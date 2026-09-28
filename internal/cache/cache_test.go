package cache

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"llmgw/internal/mockprovider"
	"llmgw/internal/openai"
	"llmgw/internal/provider"
	"llmgw/internal/testutil"
)

// fakeStore is an in-memory Store keyed by (key, request hash). It can
// fail, block, and count calls.
type fakeStore struct {
	mu      sync.Mutex
	entries map[[2]any]*Entry
	nextID  int64
	fail    error
	// failSemanticOnly makes GetSemantic fail while GetExact still works.
	failSemanticOnly error
	block            chan struct{} // if set, GetExact waits on it (or ctx)
	puts             int
	hits             map[int64]int
	sweeps           []time.Time
	expired          int // rows DeleteExpired pretends to find, decremented per batch
}

func newFakeStore() *fakeStore {
	return &fakeStore{entries: map[[2]any]*Entry{}, hits: map[int64]int{}}
}

func (f *fakeStore) GetExact(ctx context.Context, keyID int64, requestHash string, now time.Time) (*Entry, error) {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	e, ok := f.entries[[2]any{keyID, requestHash}]
	if !ok || !e.ExpiresAt.After(now) {
		return nil, nil
	}
	cp := *e
	return &cp, nil
}

// GetSemantic is a brute-force scan; the real one is an HNSW query.
func (f *fakeStore) GetSemantic(ctx context.Context, q SemanticQuery) (*Entry, float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, 0, f.fail
	}
	if f.failSemanticOnly != nil {
		return nil, 0, f.failSemanticOnly
	}
	var best *Entry
	bestSim := -2.0
	for _, e := range f.entries {
		if e.KeyID != q.KeyID || e.Model != q.Model || e.ParamsHash != q.ParamsHash || e.EmbeddingModel != q.EmbeddingModel || !e.ExpiresAt.After(q.Now) {
			continue
		}
		if sim := mockprovider.Cosine(e.Embedding, q.Vector); sim > bestSim {
			cp := *e
			best, bestSim = &cp, sim
		}
	}
	if best == nil {
		return nil, 0, nil
	}
	return best, bestSim, nil
}

func (f *fakeStore) PutEntry(ctx context.Context, e Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	if f.fail != nil {
		return f.fail
	}
	f.nextID++
	e.ID = f.nextID
	f.entries[[2]any{e.KeyID, e.RequestHash}] = &e
	return nil
}

func (f *fakeStore) IncrementHits(ctx context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.hits[id]++
	return nil
}

func (f *fakeStore) DeleteExpired(ctx context.Context, now time.Time, limit int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sweeps = append(f.sweeps, now)
	if f.fail != nil {
		return 0, f.fail
	}
	n := min(limit, f.expired)
	f.expired -= n
	return n, nil
}

func (f *fakeStore) putCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts
}

func (f *fakeStore) waitPuts(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for f.putCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("waited for %d puts, got %d", n, f.putCount())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var policy = Policy{Enabled: true, TTL: time.Hour}

func entryFor(req *openai.ChatRequest, keyID int64, now time.Time) Entry {
	k := KeyFor(req)
	return Entry{
		KeyID: keyID, Model: req.Model, ParamsHash: k.ParamsHash, RequestHash: k.RequestHash,
		Response: &openai.ChatResponse{ID: "chatcmpl-orig", Object: "chat.completion", Created: 1, Model: req.Model,
			Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: "four"}, FinishReason: "stop"}},
			Usage:   openai.Usage{PromptTokens: 3, CompletionTokens: 1, TotalTokens: 4}},
		Usage: openai.Usage{PromptTokens: 3, CompletionTokens: 1, TotalTokens: 4}, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
}

// run starts c.Run and stops it in Cleanup, proving no goroutine outlives
// the test.
func run(t *testing.T, c *Cache) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func TestLookupHitMissAndIsolation(t *testing.T) {
	testutil.NoLeaks(t)
	st := newFakeStore()
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	c := New(Options{Store: st, Now: clk.now, JanitorInterval: time.Hour})
	run(t, c)
	req := decode(t, base)
	ctx := context.Background()

	if r := c.Lookup(ctx, 1, req, policy, ""); r.Tier != Miss || r.Key.RequestHash == "" {
		t.Fatalf("empty cache: %+v", r)
	}
	c.Put(ctx, entryFor(req, 1, clk.now()))
	st.waitPuts(t, 1)

	r := c.Lookup(ctx, 1, req, policy, "")
	if r.Tier != ExactHit || r.Entry == nil || r.Entry.Response.Choices[0].Message.Content != "four" {
		t.Fatalf("want exact hit, got %+v", r)
	}
	if r2 := c.Lookup(ctx, 2, req, policy, ""); r2.Tier != Miss {
		t.Errorf("key 2 must not see key 1's entry: %+v", r2)
	}
	if r3 := c.Lookup(ctx, 1, req, policy, "bypass"); r3.Tier != Bypass || r3.Reason != ReasonHeader {
		t.Errorf("bypass header: %+v", r3)
	}
	if m := c.Metrics(); m.Get(MetricExactHits) != 1 || m.Get(MetricMisses) != 2 || m.Bypasses(ReasonHeader) != 1 {
		t.Errorf("metrics: hits=%d misses=%d bypass.header=%d", m.Get(MetricExactHits), m.Get(MetricMisses), m.Bypasses(ReasonHeader))
	}
	// The expvar JSON is what /debug/vars serves, so its nesting is part
	// of the contract; decoding into a typed shape states that shape.
	var v struct {
		Bypass map[string]int `json:"bypass"`
	}
	if err := json.Unmarshal([]byte(c.Metrics().Var().String()), &v); err != nil || v.Bypass["header"] != 1 {
		t.Errorf("expvar JSON: %s (%v)", c.Metrics().Var().String(), err)
	}
}

func TestLookupExpiry(t *testing.T) {
	testutil.NoLeaks(t)
	st := newFakeStore()
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	c := New(Options{Store: st, Now: clk.now, JanitorInterval: time.Hour})
	run(t, c)
	req := decode(t, base)
	c.Put(context.Background(), entryFor(req, 1, clk.now()))
	st.waitPuts(t, 1)
	clk.advance(time.Hour - time.Second)
	if r := c.Lookup(context.Background(), 1, req, policy, ""); r.Tier != ExactHit {
		t.Fatalf("just before expiry: %+v", r)
	}
	clk.advance(time.Second)
	if r := c.Lookup(context.Background(), 1, req, policy, ""); r.Tier != Miss {
		t.Fatalf("at expiry: %+v", r)
	}
}

func TestLookupNeverFails(t *testing.T) {
	testutil.NoLeaks(t)
	req := decode(t, base)

	t.Run("store error", func(t *testing.T) {
		st := newFakeStore()
		st.fail = errors.New("db down")
		c := New(Options{Store: st, JanitorInterval: time.Hour})
		r := c.Lookup(context.Background(), 1, req, policy, "")
		if r.Tier != Bypass || r.Reason != ReasonStoreError || r.Key.RequestHash == "" {
			t.Errorf("got %+v", r)
		}
		if c.Metrics().Bypasses(ReasonStoreError) != 1 {
			t.Error("bypass.store_error not counted")
		}
	})
	t.Run("store timeout", func(t *testing.T) {
		st := newFakeStore()
		st.block = make(chan struct{})
		defer close(st.block)
		c := New(Options{Store: st, LookupTimeout: 20 * time.Millisecond, JanitorInterval: time.Hour})
		start := time.Now()
		r := c.Lookup(context.Background(), 1, req, policy, "")
		if r.Tier != Bypass || r.Reason != ReasonStoreError {
			t.Errorf("got %+v", r)
		}
		if took := time.Since(start); took > 500*time.Millisecond {
			t.Errorf("lookup blocked for %s", took)
		}
	})
	t.Run("nil cache", func(t *testing.T) {
		var c *Cache
		if r := c.Lookup(context.Background(), 1, req, policy, ""); r.Tier != Bypass || r.Reason != ReasonDisabled {
			t.Errorf("nil cache: %+v", r)
		}
		c.Put(context.Background(), Entry{})
		c.Run(context.Background())
	})
}

func TestWriterDropsWhenFullAndLogsErrors(t *testing.T) {
	testutil.NoLeaks(t)
	st := newFakeStore()
	// No Run: nothing drains the queue, so the third Put must drop.
	c := New(Options{Store: st, QueueSize: 2, JanitorInterval: time.Hour})
	for i := 0; i < 3; i++ {
		c.Put(context.Background(), Entry{KeyID: 1, RequestHash: "h"})
	}
	if got := c.Metrics().Get(MetricWriteDrops); got != 1 {
		t.Errorf("write_drops = %d, want 1", got)
	}

	st.fail = errors.New("db down")
	run(t, c)
	st.waitPuts(t, 2)
	deadline := time.Now().Add(time.Second)
	for c.Metrics().Get(MetricWriteErrors) < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := c.Metrics().Get(MetricWriteErrors); got != 2 {
		t.Errorf("write_errors = %d, want 2", got)
	}
}

func TestWriterDrainsOnShutdown(t *testing.T) {
	testutil.NoLeaks(t)
	st := newFakeStore()
	c := New(Options{Store: st, QueueSize: 16, JanitorInterval: time.Hour})
	// Queue before Run so the worker meets a cancelled context with work
	// already pending: it must still write what was accepted.
	for i := 0; i < 5; i++ {
		c.Put(context.Background(), Entry{KeyID: 1, RequestHash: strings.Repeat("x", i+1)})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Run(ctx)
	if got := st.putCount(); got != 5 {
		t.Errorf("drained %d of 5 queued writes", got)
	}
}

func TestJanitorBatchesAndStops(t *testing.T) {
	testutil.NoLeaks(t)
	st := newFakeStore()
	st.expired = 2500
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	c := New(Options{Store: st, Now: clk.now, JanitorInterval: 5 * time.Millisecond, SweepBatch: 1000})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		n, left := len(st.sweeps), st.expired
		st.mu.Unlock()
		if left == 0 && n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("janitor did not sweep: sweeps=%d left=%d", n, left)
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return after cancel")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	// 2500 rows at batch 1000: 1000, 1000, 500 (short → stop), then
	// later ticks find 0. Every call carried the injected clock.
	if len(st.sweeps) < 3 {
		t.Errorf("want at least 3 DeleteExpired calls, got %d", len(st.sweeps))
	}
	for _, at := range st.sweeps {
		if !at.Equal(clk.now()) {
			t.Errorf("sweep used %v, want injected clock %v", at, clk.now())
		}
	}
}

func TestHitCountQueued(t *testing.T) {
	testutil.NoLeaks(t)
	st := newFakeStore()
	c := New(Options{Store: st, JanitorInterval: time.Hour})
	run(t, c)
	req := decode(t, base)
	c.Put(context.Background(), entryFor(req, 1, time.Now()))
	st.waitPuts(t, 1)
	r := c.Lookup(context.Background(), 1, req, policy, "")
	if r.Tier != ExactHit {
		t.Fatalf("%+v", r)
	}
	deadline := time.Now().Add(time.Second)
	for {
		st.mu.Lock()
		n := st.hits[r.Entry.ID]
		st.mu.Unlock()
		if n == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("hit_count for %d = %d, want 1", r.Entry.ID, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// fakeEmbedder uses the mock's geometry directly; fail/delay drive the
// error paths.
type fakeEmbedder struct {
	dims  int
	fail  error
	delay time.Duration
	calls int
	mu    sync.Mutex
}

func (f *fakeEmbedder) Embed(ctx context.Context, model, input string, dims int) (provider.Embedding, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return provider.Embedding{}, provider.ErrUpstreamTimeout
		}
	}
	if f.fail != nil {
		return provider.Embedding{}, f.fail
	}
	d := f.dims
	if d == 0 {
		d = dims
	}
	return provider.Embedding{Vector: mockprovider.Embed(input, d), Tokens: len(strings.Fields(input))}, nil
}

func semanticCache(t *testing.T, st *fakeStore, emb *fakeEmbedder) *Cache {
	t.Helper()
	c := New(Options{Store: st, JanitorInterval: time.Hour, Embedder: emb, EmbeddingModel: "emb", Dims: 64, EmbeddingTimeout: 50 * time.Millisecond})
	run(t, c)
	return c
}

func semReq(t *testing.T, content string) *openai.ChatRequest {
	t.Helper()
	return decode(t, `{"model":"m","messages":[{"role":"user","content":"`+content+`"}],"temperature":0}`)
}

func TestSemanticTier(t *testing.T) {
	testutil.NoLeaks(t)
	st := newFakeStore()
	emb := &fakeEmbedder{}
	c := semanticCache(t, st, emb)
	ctx := context.Background()
	pol := Policy{Enabled: true, TTL: time.Hour, Threshold: 0.95}

	// A miss carries the vector so the write can reuse it.
	orig := semReq(t, "@group=g what is 2+2")
	r := c.Lookup(ctx, 1, orig, pol, "")
	if r.Tier != Miss || len(r.Embedding.Vector) != 64 || r.Embedding.Tokens != 4 {
		t.Fatalf("miss: %+v", r)
	}
	e := entryFor(orig, 1, time.Now())
	e.EmbeddingModel, e.Embedding = "emb", r.Embedding.Vector
	c.Put(ctx, e)
	st.waitPuts(t, 1)

	cases := []struct {
		name    string
		content string
		keyID   int64
		tier    Tier
	}{
		{"exact repeat skips embedding", "@group=g what is 2+2", 1, ExactHit},
		{"just above threshold", "@group=g @dist=0.04 what's two plus two", 1, SemanticHit},
		{"just below threshold", "@group=g @dist=0.06 what's two plus two", 1, Miss},
		{"other group", "@group=h what is 2+2 really", 1, Miss},
		{"other key", "@group=g @dist=0.04 what's two plus two", 2, Miss},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := emb.calls
			r := c.Lookup(ctx, tc.keyID, semReq(t, tc.content), pol, "")
			if r.Tier != tc.tier {
				t.Fatalf("tier %s (sim %.4f), want %s", r.Tier, r.Similarity, tc.tier)
			}
			if tc.tier == SemanticHit && (r.Similarity < 0.95 || r.Similarity > 0.97 || r.Entry.Response.Choices[0].Message.Content != "four") {
				t.Errorf("hit: sim %.4f entry %+v", r.Similarity, r.Entry)
			}
			if embedded := emb.calls-before == 1; embedded == (tc.tier == ExactHit) {
				t.Errorf("embedder called: %v", embedded)
			}
		})
	}
	// Same messages, different params: the params_hash filter keeps them apart.
	other := decode(t, `{"model":"m","messages":[{"role":"user","content":"@group=g @dist=0.01 x"}],"temperature":0,"max_tokens":5}`)
	if r := c.Lookup(ctx, 1, other, pol, ""); r.Tier != Miss {
		t.Errorf("different params should miss: %+v", r)
	}
	if m := c.Metrics(); m.Get(MetricExactHits) != 1 || m.Get(MetricSemanticHits) != 1 || m.Get(MetricMisses) != 5 {
		t.Errorf("counters: %s", m.Var())
	}
}

func TestSemanticTierNeverFails(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := context.Background()
	pol := Policy{Enabled: true, TTL: time.Hour, Threshold: 0.9}
	req := semReq(t, "@group=g hello")
	cases := []struct {
		name   string
		emb    *fakeEmbedder
		store  error
		reason string
	}{
		{"embedding error", &fakeEmbedder{fail: &provider.UpstreamError{Status: 500}}, nil, ReasonEmbeddingError},
		{"embedding timeout", &fakeEmbedder{delay: time.Second}, nil, ReasonEmbeddingError},
		{"wrong dimension", &fakeEmbedder{dims: 8}, nil, ReasonEmbeddingError},
		{"semantic store error", &fakeEmbedder{}, errors.New("db down"), ReasonStoreError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore()
			c := semanticCache(t, st, tc.emb)
			if tc.store != nil {
				// Exact lookup must succeed for the semantic tier to run.
				st.failSemanticOnly = tc.store
			}
			start := time.Now()
			r := c.Lookup(ctx, 1, req, pol, "")
			if r.Tier != Bypass || r.Reason != tc.reason || r.Key.RequestHash == "" {
				t.Errorf("got %+v", r)
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Error("lookup blocked past the embedding timeout")
			}
			if c.Metrics().Bypasses(tc.reason) != 1 {
				t.Errorf("bypass.%s not counted", tc.reason)
			}
			if tc.reason == ReasonEmbeddingError && c.Metrics().Get(MetricEmbeddingErrors) != 1 {
				t.Error("embedding_errors not counted")
			}
		})
	}
}
