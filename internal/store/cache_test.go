//go:build integration

package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"llmgw/internal/cache"
	"llmgw/internal/mockprovider"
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

func semanticEntry(keyID int64, hash, text string, now time.Time) cache.Entry {
	e := cacheEntry(keyID, hash, now)
	e.Response.Choices[0].Message.Content = text
	e.EmbeddingModel = "emb"
	e.Embedding = mockprovider.Embed(text, 1536)
	return e
}

func semQuery(keyID int64, text string, now time.Time) cache.SemanticQuery {
	return cache.SemanticQuery{
		KeyID: keyID, Model: "gpt-x", ParamsHash: "p", EmbeddingModel: "emb",
		Vector: mockprovider.Embed(text, 1536), Now: now, EFSearch: 40, MaxScanTuples: 20_000,
	}
}

func TestCacheSemanticLookup(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, a, _ := s.CreateKey(ctx, "a", KeyLimits{})
	_, b, _ := s.CreateKey(ctx, "b", KeyLimits{})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.PutEntry(ctx, semanticEntry(a.ID, "h1", "@group=g what is 2+2", now)); err != nil {
		t.Fatal(err)
	}
	// Round trip through the binary codec: the stored vector is the one
	// we wrote (cosine with itself is 1 within float32 error).
	got, sim, err := s.GetSemantic(ctx, semQuery(a.ID, "@group=g what is 2+2", now))
	if err != nil || got == nil || sim < 0.9999 || got.EmbeddingModel != "emb" || got.Response.Choices[0].Message.Content != "@group=g what is 2+2" {
		t.Fatalf("self lookup: %+v sim=%v err=%v", got, sim, err)
	}
	got, sim, err = s.GetSemantic(ctx, semQuery(a.ID, "@group=g @dist=0.04 what's two plus two", now))
	if err != nil || got == nil || sim < 0.9599 || sim > 0.9601 {
		t.Fatalf("near lookup: sim=%v err=%v", sim, err)
	}
	cases := []struct {
		name string
		q    cache.SemanticQuery
	}{
		{"other key", semQuery(b.ID, "@group=g what is 2+2", now)},
		{"expired", semQuery(a.ID, "@group=g what is 2+2", now.Add(time.Hour))},
	}
	q := semQuery(a.ID, "@group=g what is 2+2", now)
	q.Model = "other-model"
	cases = append(cases, struct {
		name string
		q    cache.SemanticQuery
	}{"other model", q})
	q = semQuery(a.ID, "@group=g what is 2+2", now)
	q.ParamsHash = "p2"
	cases = append(cases, struct {
		name string
		q    cache.SemanticQuery
	}{"other params", q})
	q = semQuery(a.ID, "@group=g what is 2+2", now)
	q.EmbeddingModel = "emb-v2"
	cases = append(cases, struct {
		name string
		q    cache.SemanticQuery
	}{"other embedding model", q})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := s.GetSemantic(ctx, tc.q)
			if err != nil || got != nil {
				t.Errorf("want no candidate, got %+v err=%v", got, err)
			}
		})
	}
	// An exact-only entry (NULL embedding) is never a semantic candidate,
	// and upserting it with a vector makes it one.
	if err := s.PutEntry(ctx, cacheEntry(b.ID, "h2", now)); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.GetSemantic(ctx, semQuery(b.ID, "four <b>", now)); got != nil {
		t.Errorf("NULL-embedding row returned: %+v", got)
	}
	if err := s.PutEntry(ctx, semanticEntry(b.ID, "h2", "four <b>", now)); err != nil {
		t.Fatal(err)
	}
	if got, sim, _ := s.GetSemantic(ctx, semQuery(b.ID, "four <b>", now)); got == nil || sim < 0.9999 {
		t.Errorf("upsert with vector: %+v %v", got, sim)
	}
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM cache_entries WHERE key_id = $1`, b.ID).Scan(&n); err != nil || n != 1 {
		t.Errorf("upsert should keep one row, have %d", n)
	}
}

// TestCacheSemanticRecallUnderFilter is the filtered-ANN case: key A owns
// many entries closer to the query than key B's one relevant entry, so a
// plain HNSW scan's top ef_search candidates are all A's and the key_id
// filter leaves nothing. The store's iterative scan must still find B's
// row. The control run, same query with iterative scan off, must miss,
// or the test would not be proving anything.
//
// Key B also owns many unrelated rows. With a single row per key the
// planner never touches HNSW at all: it walks the (key_id, request_hash)
// B-tree, sorts the handful of rows by distance, and is exact. The ANN
// problem only exists once a key has enough rows that the planner picks
// the vector index, which is the case this test constructs and asserts
// via EXPLAIN.
func TestCacheSemanticRecallUnderFilter(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, a, _ := s.CreateKey(ctx, "crowd", KeyLimits{})
	_, b, _ := s.CreateKey(ctx, "target", KeyLimits{})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	const crowd = 400
	for i := 0; i < crowd; i++ {
		// All within similarity 0.995..0.999 of the centroid: strictly
		// nearer than B's row at 0.98.
		text := fmt.Sprintf("@group=g @dist=0.00%d crowd row %d", 1+i%5, i)
		if err := s.PutEntry(ctx, semanticEntry(a.ID, fmt.Sprintf("a%d", i), text, now)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < crowd; i++ {
		text := fmt.Sprintf("@group=elsewhere @dist=0.1 unrelated row %d", i)
		if err := s.PutEntry(ctx, semanticEntry(b.ID, fmt.Sprintf("b%d", i), text, now)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutEntry(ctx, semanticEntry(b.ID, "b", "@group=g @dist=0.02 the one we want", now)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `ANALYZE cache_entries`); err != nil {
		t.Fatal(err)
	}
	q := semQuery(b.ID, "@group=g centroid query", now)

	// Control: no iterative scan. Force the index so the planner cannot
	// rescue the query with a sequential scan on a small table.
	control := func(iterative string) (found bool, plan string) {
		t.Helper()
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		for _, stmt := range []string{
			"SET LOCAL enable_seqscan = off",
			"SET LOCAL hnsw.ef_search = 40",
			"SET LOCAL hnsw.iterative_scan = " + iterative,
		} {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		const query = `SELECT id FROM cache_entries
			WHERE key_id = $2 AND model = $3 AND params_hash = $4 AND embedding_model = $5 AND expires_at > $6
			ORDER BY embedding <=> $1 LIMIT 1`
		args := []any{pgvector.NewVector(q.Vector), q.KeyID, q.Model, q.ParamsHash, q.EmbeddingModel, q.Now}
		rows, err := tx.Query(ctx, "EXPLAIN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			_ = rows.Scan(&line)
			plan += line + "\n"
		}
		rows.Close()
		var id int64
		err = tx.QueryRow(ctx, query, args...).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, plan
		}
		if err != nil {
			t.Fatal(err)
		}
		return true, plan
	}
	found, plan := control("off")
	if !strings.Contains(plan, "cache_entries_embedding_idx") {
		t.Fatalf("control did not use the HNSW index; the test proves nothing:\n%s", plan)
	}
	if found {
		t.Fatalf("control (iterative_scan off) found the target; the crowd is not crowding:\n%s", plan)
	}

	// The real lookup, with iterative scan.
	got, sim, err := s.GetSemantic(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.KeyID != b.ID || got.RequestHash != "b" {
		t.Fatalf("iterative scan missed the target: %+v", got)
	}
	if sim < 0.9799 || sim > 0.9801 {
		t.Errorf("similarity %.5f, want 0.98", sim)
	}
}
