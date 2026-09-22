//go:build integration

package store

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"llmgw/internal/cache"
	"llmgw/internal/openai"
	"llmgw/internal/usage"
)

func cacheEntry(keyID int64, hash string, now time.Time) cache.Entry {
	return cache.Entry{
		KeyID: keyID, Model: "gpt-x", ParamsHash: "p", RequestHash: hash,
		Response: &openai.ChatResponse{ID: "chatcmpl-1", Object: "chat.completion", Created: 1, Model: "gpt-x",
			Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: "four <b>"}, FinishReason: "stop"}},
			Usage:   openai.Usage{PromptTokens: 3, CompletionTokens: 1, TotalTokens: 4}},
		Usage: openai.Usage{PromptTokens: 3, CompletionTokens: 1, TotalTokens: 4}, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
}

func TestCacheSchema(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	var ext bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector')`).Scan(&ext); err != nil || !ext {
		t.Fatalf("vector extension: %v %v", ext, err)
	}
	dims, err := s.VectorDims(ctx)
	if err != nil || dims != 1536 {
		t.Fatalf("VectorDims = %d, %v; want 1536", dims, err)
	}
	var idx string
	if err := s.pool.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'cache_entries_embedding_idx'`).Scan(&idx); err != nil {
		t.Fatal(err)
	}
	if want := "USING hnsw (embedding vector_cosine_ops)"; !strings.Contains(idx, want) {
		t.Errorf("index %q lacks %q", idx, want)
	}
	// A vector without its model name is rejected by the CHECK.
	_, key, err := s.CreateKey(ctx, "cache-schema", KeyLimits{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO cache_entries (key_id, model, params_hash, request_hash, embedding, response, usage, created_at, expires_at)
		VALUES ($1, 'm', 'p', 'r', $2::vector, '{}', '{}', now(), now())`, key.ID, "["+strings.TrimSuffix(strings.Repeat("0,", 1536), ",")+"]")
	if err == nil {
		t.Error("embedding without embedding_model should violate cache_entries_embedding_pair")
	}
}

func TestCachePutGetScopedAndExpiring(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, a, err := s.CreateKey(ctx, "a", KeyLimits{})
	if err != nil {
		t.Fatal(err)
	}
	_, b, err := s.CreateKey(ctx, "b", KeyLimits{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.PutEntry(ctx, cacheEntry(a.ID, "h1", now)); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetExact(ctx, a.ID, "h1", now)
	if err != nil || got == nil {
		t.Fatalf("GetExact: %+v %v", got, err)
	}
	if got.Response.Choices[0].Message.Content != "four <b>" || got.Usage.PromptTokens != 3 || got.HitCount != 0 || !got.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Errorf("round trip: %+v", got)
	}
	if other, err := s.GetExact(ctx, b.ID, "h1", now); err != nil || other != nil {
		t.Errorf("key b must not see key a's entry: %+v %v", other, err)
	}
	if missing, err := s.GetExact(ctx, a.ID, "h2", now); err != nil || missing != nil {
		t.Errorf("unknown hash: %+v %v", missing, err)
	}
	if late, err := s.GetExact(ctx, a.ID, "h1", now.Add(time.Hour)); err != nil || late != nil {
		t.Errorf("expired at exactly expires_at should miss: %+v %v", late, err)
	}
	if early, err := s.GetExact(ctx, a.ID, "h1", now.Add(time.Hour-time.Second)); err != nil || early == nil {
		t.Errorf("one second before expiry should hit: %+v %v", early, err)
	}

	// Hits count; an upsert refreshes and resets the count.
	if err := s.IncrementHits(ctx, got.ID); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.GetExact(ctx, a.ID, "h1", now); again.HitCount != 1 {
		t.Errorf("hit_count = %d, want 1", again.HitCount)
	}
	e2 := cacheEntry(a.ID, "h1", now.Add(time.Minute))
	e2.Response.Choices[0].Message.Content = "5"
	if err := s.PutEntry(ctx, e2); err != nil {
		t.Fatal(err)
	}
	fresh, _ := s.GetExact(ctx, a.ID, "h1", now)
	if fresh.ID != got.ID || fresh.Response.Choices[0].Message.Content != "5" || fresh.HitCount != 0 || !fresh.ExpiresAt.Equal(now.Add(time.Hour+time.Minute)) {
		t.Errorf("upsert: %+v", fresh)
	}
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM cache_entries`).Scan(&n); err != nil || n != 1 {
		t.Errorf("upsert should keep one row, have %d", n)
	}
}

func TestCacheDeleteExpiredBatches(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, k, err := s.CreateKey(ctx, "sweep", KeyLimits{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 7; i++ {
		e := cacheEntry(k.ID, "h"+strconv.Itoa(i), now)
		if i < 5 {
			e.ExpiresAt = now.Add(-time.Second) // already expired
		}
		if err := s.PutEntry(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	n1, err := s.DeleteExpired(ctx, now, 2)
	if err != nil || n1 != 2 {
		t.Fatalf("first batch: %d %v", n1, err)
	}
	n2, err := s.DeleteExpired(ctx, now, 10)
	if err != nil || n2 != 3 {
		t.Fatalf("second batch: %d %v", n2, err)
	}
	n3, err := s.DeleteExpired(ctx, now, 10)
	if err != nil || n3 != 0 {
		t.Fatalf("third batch: %d %v", n3, err)
	}
	var left int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM cache_entries`).Scan(&left); err != nil || left != 2 {
		t.Errorf("live rows left = %d, want 2", left)
	}
}

func TestUsageCacheColumns(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, k, err := s.CreateKey(ctx, "usage-cache", KeyLimits{})
	if err != nil {
		t.Fatal(err)
	}
	sim := 0.97
	ev := usage.Event{
		RequestID: "hit", APIKeyID: k.ID, Model: "m", UpstreamModel: "", Provider: "cache", Status: usage.StatusCacheHit,
		Source: usage.SourceProvider, LatencyMS: 1, CacheResult: "semantic-hit", CacheSimilarity: &sim,
		SavedCostNanoUSD: 1234, EmbeddingTokens: 12, EmbeddingCostNanoUSD: 240,
	}
	if err := s.RecordUsage(ctx, ev); err != nil {
		t.Fatal(err)
	}
	var status, result string
	var gotSim float32
	var cost, saved, embCost int64
	var embTok int
	if err := s.pool.QueryRow(ctx, `SELECT status, cache_result, cache_similarity, cost_nanousd, saved_cost_nanousd, embedding_tokens, embedding_cost_nanousd FROM usage_events WHERE request_id = 'hit'`).
		Scan(&status, &result, &gotSim, &cost, &saved, &embTok, &embCost); err != nil {
		t.Fatal(err)
	}
	if status != "cache_hit" || result != "semantic-hit" || gotSim != 0.97 || cost != 0 || saved != 1234 || embTok != 12 || embCost != 240 {
		t.Errorf("row: %s %s %v %d %d %d %d", status, result, gotSim, cost, saved, embTok, embCost)
	}
	ev.RequestID, ev.CacheResult = "bad", "sideways"
	if err := s.RecordUsage(ctx, ev); err == nil {
		t.Error("cache_result outside the CHECK list should be rejected")
	}
	ev.RequestID, ev.CacheResult = "none", ""
	if err := s.RecordUsage(ctx, ev); err != nil {
		t.Errorf("empty cache_result should store NULL: %v", err)
	}
}
